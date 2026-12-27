package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

// The fleet controller's queue of the page's controls, as phase B has it
// (docs/dashboard-cloud.md): a control is queued for the host X-Agent-Box-Host
// names and answered 202, and GET /api/commands/{id} says how it stands. A host
// still reporting collects it after commandDelay and runs it through the
// devserver's own handler, as boxd runs it through its own. A stale host never
// collects it, so it expires: after a minute on the controller, after
// commandExpiry here, so trying it doesn't take a minute.
const (
	commandDelay  = time.Second
	commandExpiry = 3 * time.Second
)

// commandPaths are the controls the controller carries that the devserver has.
var commandPaths = map[string]func(*server, *http.Request, []byte) (int, any, error){
	"POST /api/mode":                 (*server).handleMode,
	"POST /api/machine/name":         (*server).handleName,
	"POST /api/machine/updates":      (*server).handleUpdates,
	"POST /api/machine/updates/back": (*server).handleBack,
	"POST /api/machine/history":      (*server).handleHistoryDays,
	"POST /api/updates/check":        (*server).handleUpdatesCheck,
	"POST /api/jobs/{key}/cancel":    (*server).handleCancel,
	"POST /api/queue/{job}/cancel":   (*server).handleQueueCancel,
	"POST /api/queue/{job}/front":    (*server).handleQueueFront,
	"POST /api/boxes/{name}/delete":  (*server).handleDelete,
	"POST /api/boxes/{name}/extend":  (*server).handleExtend,
}

// pageCommand is GET /api/commands/{id}'s answer (page-command.json).
type pageCommand struct {
	ID        string         `json:"id"`
	Host      string         `json:"host"`
	Status    string         `json:"status"` // queued, done or expired
	CreatedAt time.Time      `json:"createdAt"`
	Result    *commandResult `json:"result,omitempty"`

	path string
	body []byte
}

type commandResult struct {
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body,omitempty"`
}

type commandQueue struct {
	mu   sync.Mutex
	next int
	byID map[string]*pageCommand
	host http.Handler // the controls as the host's boxd answers them
}

// commandRoutes serves the queue on mux.
func (s *server) commandRoutes(api func(string, http.HandlerFunc)) {
	inner := http.NewServeMux()
	for pattern, fn := range commandPaths {
		inner.Handle(pattern, s.control(func(r *http.Request, b []byte) (int, any, error) { return fn(s, r, b) }))
		api(pattern, s.queueCommand)
	}
	s.cmds = &commandQueue{byID: map[string]*pageCommand{}, host: inner}
	api("GET /api/commands/{id}", s.handleCommand)
}

// handlePriorities replaces the fleet's tier list, and handleHostOff turns a host off or on, as the
// Worker does, and boxd for a fleet controller, without their checks.
func (s *server) handlePriorities(w http.ResponseWriter, r *http.Request) {
	var b dash.Priorities
	if r.Header.Get(dash.ControlHeader) != "1" || json.NewDecoder(r.Body).Decode(&b) != nil || b.Hosts == nil {
		writeJSON(w, http.StatusBadRequest, controllerError{"bad_request", "The body needs hosts, an object of host IDs to priorities, and optionally a string by."})
		return
	}
	now := s.now().UTC().Truncate(time.Second) // as the Worker writes times
	b.By, b.At = "owner@example.com", &now
	s.mu.Lock()
	s.sc.State.Priorities = &b
	s.publishFleet()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, b)
}

func (s *server) handleHostOff(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Off *bool `json:"off"`
	}
	if r.Header.Get(dash.ControlHeader) != "1" || json.NewDecoder(r.Body).Decode(&b) != nil || b.Off == nil {
		writeJSON(w, http.StatusBadRequest, controllerError{"bad_request", "The body needs a boolean off, and optionally a string by."})
		return
	}
	now, by := s.now().UTC().Truncate(time.Second), "owner@example.com"
	s.mu.Lock()
	st := &s.sc.State
	st.HostsOff = maps.Clone(st.HostsOff) // a published one is being sent
	if *b.Off {
		if st.HostsOff == nil {
			st.HostsOff = map[string]dash.HostOff{}
		}
		st.HostsOff[r.PathValue("id")] = dash.HostOff{By: by, At: &now}
	} else {
		delete(st.HostsOff, r.PathValue("id"))
	}
	s.publishFleet()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"off": *b.Off, "by": by, "at": now})
}

// handleHostLimits sets a cloud host's limits, as handleHostOff does. No box here gives them to a
// runner, so they stay waiting.
func (s *server) handleHostLimits(w http.ResponseWriter, r *http.Request) {
	var b dash.HostLimits
	if r.Header.Get(dash.ControlHeader) != "1" || json.NewDecoder(r.Body).Decode(&b) != nil {
		writeJSON(w, http.StatusBadRequest, controllerError{"bad_request", "The body needs numbers: capUSD, maxConcurrent, maxTimeoutSec, keepSec, queueWaitSec or a spentAdjust of {month, usd}, and optionally a string by."})
		return
	}
	now, id := s.now().UTC().Truncate(time.Second), r.PathValue("id")
	s.mu.Lock()
	st := &s.sc.State
	had := st.HostLimits[id]
	b.CapUSD, b.MaxConcurrent = cmp.Or(b.CapUSD, had.CapUSD), cmp.Or(b.MaxConcurrent, had.MaxConcurrent)
	b.MaxTimeoutSec, b.KeepSec = cmp.Or(b.MaxTimeoutSec, had.MaxTimeoutSec), cmp.Or(b.KeepSec, had.KeepSec)
	b.QueueWaitSec, b.SpentAdjust = cmp.Or(b.QueueWaitSec, had.QueueWaitSec), cmp.Or(b.SpentAdjust, had.SpentAdjust)
	b.By, b.At = "owner@example.com", &now
	next := map[string]dash.HostLimits{id: b}
	for k, v := range st.HostLimits {
		if k != id {
			next[k] = v
		}
	}
	st.HostLimits = next
	if v, ok := st.CloudSpend[id]; ok { // as the controller counts them
		if b.SpentAdjust != nil && b.SpentAdjust.Month == v.Month {
			v.SpentUSD, v.AdjustUSD = v.SpentUSD-v.AdjustUSD+b.SpentAdjust.USD, b.SpentAdjust.USD
		}
		if b.CapUSD != nil {
			v.CapUSD = *b.CapUSD
		}
		if b.MaxConcurrent != nil {
			v.MaxConcurrent = *b.MaxConcurrent
		}
		st.CloudSpend = maps.Clone(st.CloudSpend)
		st.CloudSpend[id] = v
	}
	s.publishFleet()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, b)
}

// handleTicket moves a run in the fleet's queue to the front, or takes it out.
func (s *server) handleTicket(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(dash.ControlHeader) != "1" {
		writeJSON(w, http.StatusBadRequest, controllerError{"bad_request", "The control header is missing."})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	q := slices.Clone(s.sc.State.FleetQueue)
	i := slices.IndexFunc(q, func(t dash.Ticket) bool { return t.Job == r.PathValue("job") })
	if i < 0 {
		writeJSON(w, http.StatusConflict, controllerError{dash.CodeNotRunning, "the job isn't waiting: it has started or gone"})
		return
	}
	t := q[i]
	q = slices.Delete(q, i, i+1)
	if r.PathValue("what") == "front" {
		t.Front = true
		q = append([]dash.Ticket{t}, q...)
	}
	n := 0
	for i := range q {
		if q[i].State == "waiting" && !q[i].Asleep {
			n++
			q[i].Position = n
		}
	}
	s.sc.State.FleetQueue = q
	s.publishFleet()
	writeJSON(w, http.StatusOK, map[string]string{"job": t.Job, "state": t.State})
}

// publishFleet sends what the fleet controller keeps; s.mu is held.
func (s *server) publishFleet() {
	st := &s.sc.State
	s.publish(dash.EventFleet, dash.FleetState{Priorities: st.Priorities, HostsOff: st.HostsOff, HostLimits: st.HostLimits, FleetQueue: st.FleetQueue, CloudSpend: st.CloudSpend})
}

func (s *server) queueCommand(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(dash.ControlHeader) != "1" {
		writeJSON(w, http.StatusForbidden, controllerError{"forbidden", "A control needs the " + dash.ControlHeader + " header."})
		return
	}
	host := r.Header.Get("X-Agent-Box-Host")
	s.mu.Lock()
	known := false
	for _, m := range s.sc.State.Machines {
		known = known || m.ID == host
	}
	now := s.now().UTC()
	s.mu.Unlock()
	if !known {
		writeJSON(w, http.StatusBadRequest, controllerError{"bad_request", "X-Agent-Box-Host must name a host."})
		return
	}
	var body bytes.Buffer
	if _, err := body.ReadFrom(http.MaxBytesReader(w, r.Body, 16<<10)); err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, controllerError{"too_large", "A control's body is at most 16 KiB."})
		return
	}
	q := s.cmds
	q.mu.Lock()
	q.next++
	c := &pageCommand{ID: fmt.Sprintf("c-%012x", q.next), Host: host, Status: "queued", CreatedAt: now, path: r.URL.EscapedPath(), body: body.Bytes()}
	q.byID[c.ID] = c
	q.mu.Unlock()
	// A host collects it whether or not the page asks after it.
	if !s.hostStale(host) {
		time.AfterFunc(commandDelay, func() {
			q.mu.Lock()
			defer q.mu.Unlock()
			q.collect(c)
		})
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"id": c.ID, "status": c.Status})
}

func (s *server) handleCommand(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	now := s.now().UTC()
	s.mu.Unlock()
	q := s.cmds
	q.mu.Lock()
	defer q.mu.Unlock()
	c, ok := q.byID[r.PathValue("id")]
	if !ok {
		writeJSON(w, http.StatusNotFound, controllerError{"not_found", "No such command."})
		return
	}
	if c.Status == "queued" {
		age := now.Sub(c.CreatedAt)
		stale := s.hostStale(c.Host)
		switch {
		case stale && age >= commandExpiry:
			c.Status = "expired"
		case !stale && age >= commandDelay:
			q.collect(c)
		}
	}
	writeJSON(w, http.StatusOK, c)
}

// hostStale says whether the controller has stopped hearing from host.
func (s *server) hostStale(host string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.sc.State.Machines {
		if m.ID == host {
			return m.Stale
		}
	}
	return true
}

// collect runs c once, as its host does when it collects it. q.mu is held.
func (q *commandQueue) collect(c *pageCommand) {
	if c.Status != "queued" {
		return
	}
	c.Result = q.run(c)
	c.Status = "done"
}

// run sends c to the host's handler, as boxd runs a collected control.
func (q *commandQueue) run(c *pageCommand) *commandResult {
	req := httptest.NewRequest(http.MethodPost, c.path, bytes.NewReader(c.body))
	req.Header.Set(dash.ControlHeader, "1")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	q.host.ServeHTTP(rec, req)
	out := &commandResult{Status: rec.Code}
	if b := bytes.TrimSpace(rec.Body.Bytes()); len(b) > 0 {
		out.Body = b
	}
	return out
}
