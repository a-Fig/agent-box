package boxd

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
)

// Cloud hosts on the page (#280; dash/cloud.go says how the reports flow). boxd only keeps what box
// reported, in memory: a restart forgets the reports, and the next probe reports again.
//
// The pause lives in boxd's memory too, unless boxd has a fleet controller: then the controller
// holds it (docs/dashboard-cloud.md, "The cloud-launch pause"), this page's switch sets it there,
// and boxd mirrors it, so the tailnet page and the Cloudflare page show one switch.

// CloudPauser reads and sets the fleet controller's pause on cloud launches; *controller.Client
// is one.
type CloudPauser interface {
	CloudPause(ctx context.Context) (controller.CloudPause, error)
	SetCloudPause(ctx context.Context, paused bool, by string) (controller.CloudPause, error)
}

// cloudPauseTimeout bounds a call to the controller from the page's switch.
const cloudPauseTimeout = 5 * time.Second

func (s *Server) cloudRoutes(mux *http.ServeMux) {
	mux.Handle("POST /api/cloud/usage", control(http.HandlerFunc(s.cloudUsage)))
	mux.Handle("POST /api/cloud/pause", control(http.HandlerFunc(s.cloudPause)))
}

func (s *Server) cloudUsage(w http.ResponseWriter, r *http.Request) {
	var b dash.CloudUsageBody
	if !decode(w, r, &b) {
		return
	}
	if err := b.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, dash.CodeBadRequest, err.Error())
		return
	}
	if !s.W.ReportCloud(b, s.device(r)) {
		writeError(w, http.StatusBadRequest, dash.CodeBadRequest, "boxd keeps at most "+itoa(dash.MaxCloudHosts)+" cloud hosts")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) cloudPause(w http.ResponseWriter, r *http.Request) {
	var b dash.CloudPauseBody
	if !decode(w, r, &b) {
		return
	}
	paused := b.Paused
	if s.Controller != nil {
		// The controller's pause is the one box reads, so it must take the change first: if it
		// can't, nothing changes here either and the page shows the error. pauseMu keeps
		// SyncCloudPause's read from landing in between with the old value.
		s.W.pauseMu.Lock()
		defer s.W.pauseMu.Unlock()
		ctx, cancel := context.WithTimeout(r.Context(), cloudPauseTimeout)
		defer cancel()
		p, err := s.Controller.SetCloudPause(ctx, b.Paused, by(r))
		if err != nil {
			s.W.logf("boxd: setting the controller's cloud pause: %v", err)
			writeError(w, http.StatusBadGateway, dash.CodeController, "The fleet controller didn't take the change, so nothing changed. Try again.")
			return
		}
		paused = p.Paused
	}
	writeJSON(w, http.StatusOK, s.W.PauseCloud(paused, s.device(r)))
}

// SyncCloudPause mirrors the controller's pause on cloud launches into w, now and then every
// interval until ctx ends, so a pause set on the Cloudflare page shows here, and survives a boxd
// restart. A failed read keeps what boxd last knew. It costs one controller request a minute. box reads the controller itself, so the
// mirror only feeds the page.
func SyncCloudPause(ctx context.Context, w *Watcher, c CloudPauser, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		// Under pauseMu, as a press on this page sets the controller's pause and then w's, so
		// the read and its apply never straddle a press.
		w.pauseMu.Lock()
		rctx, cancel := context.WithTimeout(ctx, cloudPauseTimeout)
		p, err := c.CloudPause(rctx)
		cancel()
		if err == nil {
			// A change found here was pressed elsewhere: on the Cloudflare page, or on another
			// host's page. This page's own presses reach w at once and leave nothing to change.
			// The history names who pressed it, as the controller has it.
			by := p.By
			if by == "" {
				by = "controller"
			}
			w.PauseCloud(p.Paused, by)
		}
		w.pauseMu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ReportCloud keeps a cloud usage report and announces it. It is false when the report names a
// host past dash.MaxCloudHosts.
func (w *Watcher) ReportCloud(b dash.CloudUsageBody, by string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if h := b.Host; h != nil {
		if w.cloud == nil {
			w.cloud = map[string]dash.CloudHost{}
		}
		if _, ok := w.cloud[h.Name]; !ok && len(w.cloud) >= dash.MaxCloudHosts {
			return false
		}
		c := *h
		if c.Budget != nil {
			g := *c.Budget
			c.Budget = &g
		}
		c.ReportedAt, c.ReportedBy = w.Now().UTC(), by
		w.cloud[c.Name] = c
	}
	if b.Controller != nil {
		u := *b.Controller
		w.controller = &u
	}
	w.emit(dash.Event{Name: dash.EventCloud, Data: w.cloudState()})
	return true
}

// PauseCloud sets the page's cloud pause, announcing and recording a change.
func (w *Watcher) PauseCloud(paused bool, by string) dash.CloudState {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cloudPaused != paused {
		w.cloudPaused = paused
		action := "cloud resume"
		if paused {
			action = "cloud pause"
		}
		w.record(record{Type: recControl, At: w.Now().UTC(), Control: &controlRec{Action: action, Target: "cloud", By: by}})
		w.emit(dash.Event{Name: dash.EventCloud, Data: w.cloudState()})
	}
	return w.cloudState()
}

// cloudState copies the cloud fields, hosts by name; w.mu is held.
func (w *Watcher) cloudState() dash.CloudState {
	st := dash.CloudState{Cloud: []dash.CloudHost{}, CloudPaused: w.cloudPaused}
	for _, c := range w.cloud {
		if c.Budget != nil {
			g := *c.Budget
			c.Budget = &g
		}
		st.Cloud = append(st.Cloud, c)
	}
	slices.SortFunc(st.Cloud, func(a, b dash.CloudHost) int { return strings.Compare(a.Name, b.Name) })
	if w.controller != nil {
		u := *w.controller
		st.Controller = &u
	}
	return st
}
