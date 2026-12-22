package boxd

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"reflect"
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

//
// The same goes for the tier list and which hosts are off (#568), but only with a controller:
// without one they aren't kept anywhere, and the page has no order or On/Off.

// FleetManager reads and sets what the fleet controller keeps for every laptop: the pause on cloud
// launches, the tier list and which hosts are off. *controller.Client is one.
type FleetManager interface {
	CloudPause(ctx context.Context) (controller.CloudPause, error)
	SetCloudPause(ctx context.Context, paused bool, by string) (controller.CloudPause, error)
	Fleet(ctx context.Context) (controller.Fleet, error)
	PutPriorities(ctx context.Context, hosts map[string]int, by string) (controller.Priorities, error)
	SetHostOff(ctx context.Context, id string, off bool, by string) (controller.HostOffChange, error)
}

// fleetTimeout bounds a call to the controller from the page.
const fleetTimeout = 5 * time.Second

func (s *Server) cloudRoutes(mux *http.ServeMux) {
	mux.Handle("POST /api/cloud/usage", control(http.HandlerFunc(s.cloudUsage)))
	mux.Handle("POST /api/cloud/pause", control(http.HandlerFunc(s.cloudPause)))
	mux.Handle("POST /api/fleet/priorities", control(http.HandlerFunc(s.fleetPriorities)))
	mux.Handle("POST /api/hosts/{id}/off", control(http.HandlerFunc(s.hostOff)))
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
		// SyncFleet's read from landing in between with the old value.
		s.W.pauseMu.Lock()
		defer s.W.pauseMu.Unlock()
		ctx, cancel := context.WithTimeout(r.Context(), fleetTimeout)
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

// fleetPriorities replaces the fleet's tier list, and hostOff turns a host off or on, both on the
// controller with this host's token, as the page's pause does (#568).
func (s *Server) fleetPriorities(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Hosts map[string]*int `json:"hosts"`
	}
	if !decode(w, r, &b) {
		return
	}
	// {"hosts": {}} clears the list, and a body without it mustn't; nor is a null a 0.
	hosts := map[string]int{}
	ok := b.Hosts != nil
	for id, n := range b.Hosts {
		if ok = ok && n != nil; ok {
			hosts[id] = *n
		}
	}
	if !ok {
		writeError(w, http.StatusBadRequest, dash.CodeBadRequest, "the body is {hosts}, each with a number")
		return
	}
	s.setFleet(w, r, func(ctx context.Context) (any, error) {
		p, err := s.Controller.PutPriorities(ctx, hosts, by(r))
		if err != nil {
			return nil, err
		}
		list := dash.Priorities(p)
		s.W.setFleet(func(f *dash.FleetState) { f.Priorities = &list })
		return list, nil
	})
}

func (s *Server) hostOff(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Off *bool `json:"off"`
	}
	if !decode(w, r, &b) {
		return
	}
	if b.Off == nil {
		writeError(w, http.StatusBadRequest, dash.CodeBadRequest, "the body is {off}")
		return
	}
	id := r.PathValue("id")
	s.setFleet(w, r, func(ctx context.Context) (any, error) {
		got, err := s.Controller.SetHostOff(ctx, id, *b.Off, by(r))
		if err != nil {
			return nil, err
		}
		s.W.setFleet(func(f *dash.FleetState) {
			f.HostsOff = maps.Clone(f.HostsOff)
			if !*b.Off {
				delete(f.HostsOff, id)
				return
			}
			if f.HostsOff == nil {
				f.HostsOff = map[string]dash.HostOff{}
			}
			f.HostsOff[id] = dash.HostOff{By: got.By, At: got.At}
		})
		return got, nil
	})
}

// setFleet answers with what save returns once the controller has taken a change, under pauseMu as
// cloudPause is.
func (s *Server) setFleet(w http.ResponseWriter, r *http.Request, save func(context.Context) (any, error)) {
	if s.Controller == nil {
		writeError(w, http.StatusNotFound, dash.CodeNoManager, "This needs a fleet controller, and boxd has none.")
		return
	}
	s.W.pauseMu.Lock()
	defer s.W.pauseMu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), fleetTimeout)
	defer cancel()
	got, err := save(ctx)
	if err == nil {
		writeJSON(w, http.StatusOK, got)
		return
	}
	s.W.logf("boxd: %s on the controller: %v", r.URL.Path, err)
	var api *controller.APIError
	switch errors.As(err, &api); {
	case api != nil && api.Status == http.StatusBadRequest:
		writeError(w, http.StatusBadRequest, dash.CodeBadRequest, api.Message)
	case api != nil && (api.Status == http.StatusNotFound || api.Status == http.StatusMethodNotAllowed):
		writeError(w, http.StatusBadGateway, dash.CodeController, "The fleet controller is too old for this, so nothing changed. Update it first.")
	default:
		writeError(w, http.StatusBadGateway, dash.CodeController, "The fleet controller didn't take the change, so nothing changed. Try again.")
	}
}

// setFleet changes the page's copy of the controller's tier list and hosts off, announcing it if
// it is now another.
func (w *Watcher) setFleet(change func(*dash.FleetState)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	was := w.fleet
	change(&w.fleet)
	if !reflect.DeepEqual(was, w.fleet) {
		w.emit(dash.Event{Name: dash.EventFleet, Data: w.fleet})
	}
}

// readFleet is the controller's pause, and its tier list and hosts off, nil from a controller that
// can't give them (one from before #537, or one that can't read its list): the pause still counts.
func readFleet(ctx context.Context, c FleetManager) (controller.CloudPause, *dash.FleetState, error) {
	ctx, cancel := context.WithTimeout(ctx, fleetTimeout)
	defer cancel()
	f, err := c.Fleet(ctx)
	var api *controller.APIError
	if errors.As(err, &api) {
		p, err := c.CloudPause(ctx)
		return p, nil, err
	}
	if err != nil {
		return controller.CloudPause{}, nil, err
	}
	list := dash.Priorities(f.Priorities)
	st := &dash.FleetState{Priorities: &list}
	if len(f.Off) > 0 {
		st.HostsOff = make(map[string]dash.HostOff, len(f.Off))
		for id, off := range f.Off {
			st.HostsOff[id] = dash.HostOff(off)
		}
	}
	return f.CloudPause, st, nil
}

// SyncFleet mirrors the controller's pause on cloud launches, tier list and hosts off into w, now
// and then every interval until ctx ends, so a change made on the Cloudflare page shows here, and
// survives a boxd restart. A failed read keeps what boxd last knew. It costs one controller request
// a minute. box reads the controller itself, so the mirror only feeds the page.
func SyncFleet(ctx context.Context, w *Watcher, c FleetManager, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		// Under pauseMu, as a press on this page changes the controller and then w, so
		// the read and its apply never straddle a press.
		w.pauseMu.Lock()
		p, fleet, err := readFleet(ctx, c)
		if err == nil && fleet != nil {
			w.setFleet(func(f *dash.FleetState) { *f = *fleet })
		}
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
	changed := w.cloudPaused != paused
	if changed {
		w.cloudPaused = paused
		action := "cloud resume"
		if paused {
			action = "cloud pause"
		}
		w.record(record{Type: recControl, At: w.Now().UTC(), Control: &controlRec{Action: action, Target: "cloud", By: by}})
	}
	st := w.cloudState()
	if changed {
		w.emit(dash.Event{Name: dash.EventCloud, Data: st})
	}
	return st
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
