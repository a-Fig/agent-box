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
	"github.com/a-Fig/agent-box/internal/mask"
)

// Cloud hosts on the page (#280; dash/cloud.go says how the reports flow). boxd only keeps the hosts'
// reports in memory: a restart forgets them, and the next probe reports again.
//
// A cloud host's jobs (#753) go into the history with the PC's (#846), and are kept as long. They
// have no box to poll, so what box reports of one is all boxd knows, and nothing that decides about
// boxes sees them.
//
// The pause lives in boxd's memory too, unless boxd has a fleet controller: then the controller
// holds it (docs/dashboard-cloud.md, "The cloud-launch pause"), this page's switch sets it there,
// and boxd mirrors it, so the tailnet page and the Cloudflare page show one switch.

//
// The same goes for the tier list, which hosts are off (#568), the cloud hosts' limits (#564) and the
// fleet's queue (#844), but only with a controller: without one they aren't kept anywhere, and the page can't set them.

// fleetTimeout bounds a call to the controller from the page.
const fleetTimeout = 5 * time.Second

func (s *Server) cloudRoutes(mux *http.ServeMux) {
	mux.Handle("POST /api/cloud/usage", control(http.HandlerFunc(s.cloudUsage)))
	mux.Handle("POST /api/cloud/pause", control(http.HandlerFunc(s.cloudPause)))
	mux.Handle("POST /api/fleet/priorities", control(http.HandlerFunc(s.fleetPriorities)))
	mux.Handle("POST /api/hosts/{id}/off", control(http.HandlerFunc(s.hostOff)))
	mux.Handle("POST /api/hosts/{id}/limits", control(http.HandlerFunc(s.hostLimits)))
	mux.Handle("POST /api/fleet/queue/{job}/front", control(http.HandlerFunc(s.fleetTicket)))
	mux.Handle("POST /api/fleet/queue/{job}/cancel", control(http.HandlerFunc(s.fleetTicket)))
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
		writeError(w, http.StatusBadRequest, dash.CodeBadRequest, "boxd keeps at most "+itoa(dash.MaxCloudHosts)+" cloud hosts and as many overflow hosts")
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

// hostLimits sets a cloud host's limits on the controller; box gives them to the runner (#564).
func (s *Server) hostLimits(w http.ResponseWriter, r *http.Request) {
	var l dash.HostLimits
	if !decode(w, r, &l) {
		return
	}
	id := r.PathValue("id")
	l.By, l.At = by(r), nil
	s.setFleet(w, r, func(ctx context.Context) (any, error) {
		got, err := s.Controller.SetHostLimits(ctx, id, l)
		if err != nil {
			return nil, err
		}
		s.W.setFleet(func(f *dash.FleetState) {
			f.HostLimits = maps.Clone(f.HostLimits)
			if f.HostLimits == nil {
				f.HostLimits = map[string]dash.HostLimits{}
			}
			f.HostLimits[id] = got
		})
		// The host's month has the correction in it, and the cap.
		if f, err := s.Controller.Fleet(ctx); err == nil {
			s.W.setFleet(func(st *dash.FleetState) { st.CloudSpend = f.Spend })
		}
		return got, nil
	})
}

// fleetTicket moves a run waiting in the controller's queue to the front, or takes it out (#844).
func (s *Server) fleetTicket(w http.ResponseWriter, r *http.Request) {
	job, front := r.PathValue("job"), strings.HasSuffix(r.URL.Path, "/front")
	s.setFleet(w, r, func(ctx context.Context) (any, error) {
		var got controller.TicketAnswer
		var err error
		if front {
			got, err = s.Controller.FrontTicket(ctx, job, by(r))
		} else if got, err = s.Controller.DropTicket(ctx, job); err == nil && got.State == controller.TicketGone {
			err = &controller.APIError{Status: http.StatusNotFound, Code: "not_queued"}
		}
		if err != nil {
			return nil, err
		}
		// Every place in the line may have changed, so the page takes the whole line.
		if f, err := s.Controller.Fleet(ctx); err == nil {
			s.W.setFleet(func(st *dash.FleetState) { st.FleetQueue = f.Queue })
		}
		go s.W.checkTickets(context.WithoutCancel(ctx)) // it may wait in this PC's queue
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
	case api != nil && (api.Code == "not_queued" || api.Code == "started"):
		writeError(w, http.StatusConflict, dash.CodeNotRunning, "the job isn't waiting: it has started or gone")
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
func readFleet(ctx context.Context, c *controller.Client) (controller.CloudPause, *dash.FleetState, error) {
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
	st := &dash.FleetState{Priorities: &list, HostLimits: f.Limits, FleetQueue: f.Queue, CloudSpend: f.Spend}
	for id, off := range f.Off {
		if st.HostsOff == nil {
			st.HostsOff = map[string]dash.HostOff{}
		}
		st.HostsOff[id] = dash.HostOff(off)
	}
	return f.CloudPause, st, nil
}

// SyncFleet mirrors the controller's pause on cloud launches, tier list and hosts off into w, now
// and then every interval until ctx ends, so a change made on the Cloudflare page shows here, and
// survives a boxd restart. A failed read keeps what boxd last knew. It costs one controller request
// a minute. box reads the controller itself, so the mirror only feeds the page.
func SyncFleet(ctx context.Context, w *Watcher, c *controller.Client, interval time.Duration) {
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

// ReportCloud keeps a cloud or overflow host's report and announces it. It is false when the report names a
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
		c.ReportedAt, c.ReportedBy = w.Now().UTC(), by
		w.cloud[c.Name] = c
	}
	if h := b.Overflow; h != nil {
		if w.overflow == nil {
			w.overflow = map[string]dash.OverflowHost{}
		}
		if _, ok := w.overflow[h.ID]; !ok && len(w.overflow) >= dash.MaxCloudHosts {
			return false
		}
		o := *h
		o.ReportedAt, o.ReportedBy = w.Now().UTC(), by
		w.overflow[o.ID] = o
	}
	if b.Controller != nil {
		w.controller = b.Controller
	}
	if b.Host != nil || b.Overflow != nil || b.Controller != nil {
		w.emit(dash.Event{Name: dash.EventCloud, Data: w.cloudState()})
	}
	if b.Job != nil {
		w.reportCloudJob(*b.Job)
	}
	if h := b.Host; h != nil && h.Running == 0 {
		w.loseCloudJobs(dash.CloudMachine + h.Name)
	}
	return true
}

// cloudJobGrace is how long after its start a cloud job may be missing from its host's count: a
// probe made before the start can report after it.
const cloudJobGrace = time.Minute

// cloudJobMax is longer than a cloud host runs any job: Modal and Daytona stop one at 24 hours.
const cloudJobMax = 25 * time.Hour

// reportCloudJob records and announces what box said of a cloud host's job. With w.mu held.
func (w *Watcher) reportCloudJob(j dash.Job) {
	w.init()
	if old, ok := w.Hist.Job(j.Key); ok {
		if j.State == dash.JobRunning {
			return
		}
		// The box that saw it end may not be the one that started it, and then knows less of it.
		old.State, old.Exit, old.EndedAt = j.State, j.Exit, j.EndedAt
		if j.Tail != "" { // a cancel's report has none, and can follow the watcher's
			old.Tail = j.Tail
		}
		j = old
	}
	j.Command, j.Reason, j.Tail, j.Repo = mask.Mask(j.Command), mask.Mask(j.Reason), mask.Mask(j.Tail), mask.Mask(j.Repo)
	j.Kind = dash.Classify(j.Command, j.GPU)
	w.putCloudJob(j)
}

// putCloudJob records a cloud job's start or end, and announces it. The record's time is now, not
// the job's: the files are read back by day, and the end of a job that was called lost can come a
// day later than it was. With w.mu held.
func (w *Watcher) putCloudJob(j dash.Job) {
	if j.State == dash.JobRunning {
		w.cloudJobs[j.Key] = j
		w.record(record{Type: recJobStart, Job: &j})
	} else {
		delete(w.cloudJobs, j.Key)
		w.record(record{Type: recJobEnd, Job: &j, Seconds: j.EndedAt.Sub(j.StartedAt).Seconds()})
	}
	w.emit(dash.Event{Name: dash.EventJob, Data: j})
}

// loseCloudJobs marks lost the jobs still shown running on a cloud host that says it runs none: no
// box saw them end, say because the laptop slept. One that box reads the end of later is put
// right. With w.mu held.
func (w *Watcher) loseCloudJobs(machine string) {
	w.init()
	now := w.Now().UTC()
	for _, j := range w.cloudJobs {
		if j.Machine == machine && now.Sub(j.StartedAt) > cloudJobGrace {
			j.State, j.EndedAt = dash.JobLost, &now
			w.putCloudJob(j)
		}
	}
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

// cloudState is the cloud fields, hosts by name; w.mu is held. What its pointers hold is
// replaced whole, never changed.
func (w *Watcher) cloudState() dash.CloudState {
	st := dash.CloudState{Cloud: []dash.CloudHost{}, CloudPaused: w.cloudPaused, Controller: w.controller}
	for _, c := range w.cloud {
		st.Cloud = append(st.Cloud, c)
	}
	slices.SortFunc(st.Cloud, func(a, b dash.CloudHost) int { return strings.Compare(a.Name, b.Name) })
	for _, o := range w.overflow {
		st.Overflow = append(st.Overflow, o)
	}
	slices.SortFunc(st.Overflow, func(a, b dash.OverflowHost) int { return strings.Compare(a.Name, b.Name) })
	return st
}
