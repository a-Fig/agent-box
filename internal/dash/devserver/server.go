package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/a-Fig/agent-box/internal/boxd"
	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/dash/fixture"
	"github.com/a-Fig/agent-box/internal/update"
)

// server holds the scenario as it plays: the state boxd would hold, the finished jobs its
// history would, and the logs on the boxes.
type server struct {
	mu   sync.Mutex
	now  func() time.Time
	sc   fixture.Scenario
	done []dash.Job // finished jobs, newest first: the history behind /api/jobs
	logs map[string]string
	subs map[chan dash.Event]bool
	down bool
	fail bool

	player  *fixture.Player
	plan    map[string]time.Time // when each running job will end
	tick    int
	applyAt time.Time     // when the tray picks up a mode request
	cmds    *commandQueue // the controller's queue of the page's controls, in the controller scenario
	name    string        // the fixture's own name for the machine, which a rename to "" goes back to

	clients []dash.Client // the computers that may use the host

	nextPort int // the last tailnet port handlePort gave out, past 7810, wrapping inside 7800-7899
}

// newest orders finished jobs as /api/jobs pages them: by startedAt, then key, newest first.
func newest(a, b dash.Job) int {
	if c := b.StartedAt.Compare(a.StartedAt); c != 0 {
		return c
	}
	return strings.Compare(b.Key, a.Key)
}

func newServer(sc fixture.Scenario, now func() time.Time) *server {
	if sc.State.Updates == nil {
		sc.State.Updates = &dash.UpdateInfo{} // not checked yet, as a boxd just started
	}
	done := slices.Clone(sc.Jobs.Jobs)
	slices.SortStableFunc(done, newest)
	s := &server{
		now: now, sc: sc, done: done, logs: sc.Logs,
		subs: map[chan dash.Event]bool{}, player: fixture.NewPlayer(uint64(len(sc.Name)) * 7919),
		plan:    map[string]time.Time{},
		clients: []dash.Client{{Fingerprint: strings.Repeat("7be2c945", 8)}, {Name: "dev-laptop", Fingerprint: strings.Repeat("3f9a17c0", 8)}},
	}
	if s.logs == nil {
		s.logs = map[string]string{}
	}
	t := now()
	for i, j := range sc.State.Jobs {
		if j.State == dash.JobRunning || j.State == dash.JobPaused {
			s.plan[j.Key] = t.Add(time.Duration(40+25*i) * time.Second)
		}
	}
	return s
}

func (s *server) machine() *dash.Machine {
	if len(s.sc.State.Machines) == 0 {
		return nil
	}
	return &s.sc.State.Machines[0]
}

func (s *server) setDown(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = v
	if v {
		for c := range s.subs {
			close(c)
			delete(s.subs, c)
		}
	}
}

// publish sends an event to every open stream. A stream too slow to keep up is dropped; its page
// starts over from the state.
func (s *server) publish(name string, data any) {
	e := dash.Event{Name: name, Data: data}
	for c := range s.subs {
		select {
		case c <- e:
		default:
			close(c)
			delete(s.subs, c)
		}
	}
}

func (s *server) snapshot() dash.State {
	st := s.sc.State
	st.Now = s.now().UTC()
	if st.Source == dash.SourceController {
		st.Now = st.Now.Truncate(time.Second) // as the Worker writes times
	}
	st.Machines = slices.Clone(st.Machines)
	st.Boxes = slices.Clone(st.Boxes)
	st.Jobs = slices.Clone(st.Jobs)
	st.Cloud = slices.Clone(st.Cloud)
	if st.Source == dash.SourceController {
		// As the controller's cache: a host that is still reporting pushed within its last 15s, the
		// others keep the time of their last report, and Stale follows from it.
		for i := range st.Machines {
			m := &st.Machines[i]
			if !m.Stale {
				seen := st.Now.Truncate(15 * time.Second)
				m.SeenAt = &seen
			}
			m.Stale = m.SeenAt != nil && st.Now.Sub(*m.SeenAt) > dash.HostStaleAfter
		}
	}
	return st
}

func (s *server) handleState(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	st := s.snapshot()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, st)
}

func (s *server) handleEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "no-stream", "streaming unsupported")
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	c := make(chan dash.Event, 64)
	s.mu.Lock()
	first := dash.Event{Name: dash.EventState, Data: s.snapshot()}
	s.subs[c] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.subs[c] {
			delete(s.subs, c)
			close(c)
		}
		s.mu.Unlock()
	}()
	first.WriteTo(w)
	fl.Flush()
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			w.Write([]byte(": ping\n\n"))
			fl.Flush()
		case e, ok := <-c:
			if !ok {
				return
			}
			e.WriteTo(w)
			fl.Flush()
		}
	}
}

// handleJobs filters the finished jobs as boxd's history will: by repo (its URL or last path
// element), agent (the session), kind, machine, result, box (one box, by box, machine, uid and
// created; the page also gets the box's last-ended job), q (a substring of the reason, command or
// branch) and limit. before is the last job of the page before, by key: the jobs after it in
// (startedAt, key) order, newest first, so jobs that started in the same second aren't skipped.
func (s *server) handleJobs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 50
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			writeErr(w, http.StatusBadRequest, dash.CodeBadRequest, "limit must be 1 to 200")
			return
		}
		limit = n
	}
	var before *dash.Job
	if v := q.Get("before"); v != "" {
		t, err := time.Parse(time.RFC3339, v[strings.LastIndex(v, "/")+1:])
		if err != nil {
			writeErr(w, http.StatusBadRequest, dash.CodeBadRequest, "before must be a job's key, box/id/startedAt")
			return
		}
		before = &dash.Job{Key: v, StartedAt: t}
	}
	var since, until *time.Time
	for _, p := range []struct {
		name string
		t    **time.Time
	}{{"since", &since}, {"until", &until}} {
		if v := q.Get(p.name); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				writeErr(w, http.StatusBadRequest, dash.CodeBadRequest, p.name+" must be an RFC 3339 time")
				return
			}
			*p.t = &t
		}
	}
	if v := q.Get("result"); v != "" && !slices.Contains(dash.Results, v) {
		writeErr(w, http.StatusBadRequest, dash.CodeBadRequest, "result must be one of "+strings.Join(dash.Results, ", "))
		return
	}
	var box dash.Box
	if q.Get("box") != "" || q.Get("uid") != "" {
		b, err := dash.ParseBoxQuery(q)
		if err != nil {
			writeErr(w, http.StatusBadRequest, dash.CodeBadRequest, err.Error())
			return
		}
		box = b
	}
	text := q.Get("q")
	s.mu.Lock()
	defer s.mu.Unlock()
	page := dash.JobsPage{Jobs: []dash.Job{}}
	for _, j := range s.done {
		if box.UID != "" && j.RanOn(box) && (page.Last == nil || endOf(j).After(endOf(*page.Last))) {
			page.Last = &j
		}
	}
	for _, j := range s.done {
		u := strings.TrimSuffix(strings.TrimSuffix(j.Repo, "/"), ".git")
		short := u[strings.LastIndex(u, "/")+1:]
		switch {
		case q.Get("repo") != "" && q.Get("repo") != j.Repo && q.Get("repo") != short,
			q.Get("agent") != "" && q.Get("agent") != j.Agent.Session,
			q.Get("kind") != "" && q.Get("kind") != j.Kind,
			q.Get("machine") != "" && q.Get("machine") != j.Machine,
			q.Get("result") != "" && q.Get("result") != j.Result(),
			since != nil && j.StartedAt.Before(*since), until != nil && !j.StartedAt.Before(*until),
			box.UID != "" && !j.RanOn(box),
			before != nil && newest(*before, j) >= 0,
			text != "" && !matchesText(text, j.Reason, j.Command, j.Branch):
			continue
		}
		if len(page.Jobs) == limit {
			page.More = true
			break
		}
		page.Jobs = append(page.Jobs, j)
	}
	writeJSON(w, http.StatusOK, page)
}

func endOf(j dash.Job) time.Time {
	if j.EndedAt != nil {
		return *j.EndedAt
	}
	return j.StartedAt
}

func (s *server) findJob(key string) (*dash.Job, bool) {
	for i := range s.sc.State.Jobs {
		if s.sc.State.Jobs[i].Key == key {
			return &s.sc.State.Jobs[i], true
		}
	}
	for i := range s.done {
		if s.done[i].Key == key {
			return &s.done[i], false
		}
	}
	return nil, false
}

func (s *server) findBox(name string) int {
	return slices.IndexFunc(s.sc.State.Boxes, func(b dash.Box) bool { return b.Name == name })
}

// jobBox is the box j ran on, or -1: the box of that name made no later than dash.JobBoxGrace
// after j started. Names get reused, and a newer box of the same name holds none of j's log.
func (s *server) jobBox(j *dash.Job) int {
	i := s.findBox(j.Box)
	if i < 0 || s.sc.State.Boxes[i].CreatedAt.After(j.StartedAt.Add(dash.JobBoxGrace)) {
		return -1
	}
	return i
}

// handleJob answers one job by key, running or from history, for a page that has let it go.
func (s *server) handleJob(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	s.mu.Lock()
	defer s.mu.Unlock()
	j, _ := s.findJob(key)
	if j == nil {
		writeErr(w, http.StatusNotFound, dash.CodeNotFound, "no job "+key)
		return
	}
	writeJSON(w, http.StatusOK, *j)
}

// fakeTree is every job's checkout in the devserver: a few folders and files (#461).
var fakeTree = map[string][]dash.FileEntry{
	"":              {{Name: "cmd", Type: "dir"}, {Name: "coverage", Type: "dir"}, {Name: "go.mod", Type: "file", Size: 812}, {Name: ".keep", Type: "file"}, {Name: "README.md", Type: "file", Size: 6_420}, {Name: "latest", Type: "link"}},
	"cmd":           {{Name: "main.go", Type: "file", Size: 3_118}},
	"coverage":      {{Name: "html", Type: "dir"}, {Name: "coverage.out", Type: "file", Size: 184_220}},
	"coverage/html": {{Name: "index.html", Type: "file", Size: 1_204_331}},
}

// jobFilesCheck answers for a job's files as boxd does, or says why not: a job whose box is gone
// or frozen. The caller holds s.mu.
func (s *server) jobFilesCheck(w http.ResponseWriter, r *http.Request) (string, bool) {
	j, _ := s.findJob(r.PathValue("key"))
	if j == nil {
		writeErr(w, http.StatusNotFound, dash.CodeNotFound, "no such job")
		return "", false
	}
	bi := s.jobBox(j)
	if bi < 0 {
		writeErr(w, http.StatusNotFound, dash.CodeNotFound, "the job's box is gone, and its files with it")
		return "", false
	}
	if s.sc.State.Boxes[bi].State == dash.BoxFrozen {
		writeErr(w, http.StatusConflict, dash.CodeFrozen, "the box is paused for My PC; its files show again when it runs")
		return "", false
	}
	return strings.TrimPrefix(path.Clean("/"+r.URL.Query().Get("path")), "/"), true
}

func (s *server) handleFiles(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.jobFilesCheck(w, r)
	if !ok {
		return
	}
	es, ok := fakeTree[p]
	if !ok {
		writeErr(w, http.StatusNotFound, dash.CodeNotFound, "nothing at "+p)
		return
	}
	writeJSON(w, http.StatusOK, dash.FileList{Path: p, Entries: es})
}

func (s *server) handleFile(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.jobFilesCheck(w, r)
	if !ok {
		return
	}
	dir, name := path.Split(p)
	for _, e := range fakeTree[strings.TrimSuffix(dir, "/")] {
		if e.Name == name && e.Type == "file" {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Content-Disposition", "attachment; filename="+strconv.Quote(name))
			fmt.Fprintf(w, "devserver's stand-in for %s\n", p)
			return
		}
	}
	writeErr(w, http.StatusNotFound, dash.CodeNotFound, "nothing at "+p)
}

// handleLog answers a page of a job's log from offset: at most 64KiB, cut at a character's start,
// paused while the box is frozen, and 404 once the box is gone: unlike boxd, the devserver keeps no
// copy.
func (s *server) handleLog(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	off, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if r.URL.Query().Get("offset") == "" {
		off, err = 0, nil
	}
	if err != nil || off < 0 {
		writeErr(w, http.StatusBadRequest, dash.CodeBadRequest, "offset must be a byte count")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	j, _ := s.findJob(key)
	if j == nil {
		writeErr(w, http.StatusNotFound, dash.CodeNotFound, "no job "+key)
		return
	}
	bi := s.jobBox(j)
	if bi < 0 {
		writeErr(w, http.StatusNotFound, dash.CodeNotFound, "box "+j.Box+" is gone, and the devserver keeps no copy of its log; the job keeps its tail")
		return
	}
	if s.sc.State.Boxes[bi].State == dash.BoxFrozen {
		writeJSON(w, http.StatusOK, dash.LogChunk{Offset: off, Paused: true})
		return
	}
	log := s.logs[key]
	if off > int64(len(log)) {
		off = int64(len(log))
	}
	end := min(int64(len(log)), off+dash.MaxLogChunk)
	for end > off && end < int64(len(log)) && !utf8.RuneStart(log[end]) {
		end--
	}
	writeJSON(w, http.StatusOK, dash.LogChunk{Offset: end, Data: log[off:end], EOF: end == int64(len(log))})
}

func (s *server) handleHistory(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.URL.Query().Get("range") {
	case dash.RangeDay, "":
		writeJSON(w, http.StatusOK, s.sc.Day)
	case dash.RangeWeek:
		writeJSON(w, http.StatusOK, s.sc.Week)
	case dash.RangeMonth:
		writeJSON(w, http.StatusOK, s.sc.Month)
	default:
		writeErr(w, http.StatusBadRequest, dash.CodeBadRequest, "range must be day, week or month")
	}
}

// The controls.

func decode(body []byte, v any) error {
	if err := json.Unmarshal(body, v); err != nil {
		return fail(http.StatusBadRequest, dash.CodeBadRequest, "the body isn't the JSON this control takes: %v", err)
	}
	return nil
}

// handleMode writes a mode request, as boxd writes user.agent-box.mode-request; the tray applies
// it within a tick, or never while it is down. The reply is the
// machine with the request on it: 202, as nothing has changed yet.
func (s *server) handleMode(r *http.Request, body []byte) (int, any, error) {
	var b dash.ModeBody
	if err := decode(body, &b); err != nil {
		return 0, nil, err
	}
	if !slices.Contains(dash.Modes, b.Mode) {
		return 0, nil, fail(http.StatusBadRequest, dash.CodeBadRequest, "mode must be one of %s", strings.Join(dash.Modes, ", "))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.machine()
	now := s.now().UTC().Truncate(time.Second)
	m.ModeRequested = &dash.ModeRequest{Mode: b.Mode, At: now, By: "devserver-browser"}
	if m.TrayAlive(now) {
		s.applyAt = s.now().Add(2 * time.Second)
	}
	s.publish(dash.EventMachine, *m)
	return http.StatusAccepted, *m, nil
}

// handleUpdates sets the host's update channel, as boxd's POST /api/machine/updates (#329).
func (s *server) handleUpdates(r *http.Request, body []byte) (int, any, error) {
	var b dash.UpdatesBody
	if err := decode(body, &b); err != nil {
		return 0, nil, err
	}
	if !update.ValidChannel(b.Channel) {
		return 0, nil, fail(http.StatusBadRequest, dash.CodeBadRequest, "updates are off, stable or nightly")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.machine()
	u := dash.UpdateSetting{Channel: b.Channel}
	if m.Updates != nil {
		u.Hold = m.Updates.Hold
	}
	m.Updates = &u
	s.publish(dash.EventMachine, *m)
	return http.StatusOK, *m, nil
}

// handleHistoryDays sets how long the host keeps its history, as boxd's POST /api/machine/history
// (#337). The fixture's history stays as it is.
func (s *server) handleHistoryDays(r *http.Request, body []byte) (int, any, error) {
	var b dash.HistoryDaysBody
	if err := decode(body, &b); err != nil {
		return 0, nil, err
	}
	if !slices.Contains(dash.HistoryDays, b.Days) {
		return 0, nil, fail(http.StatusBadRequest, dash.CodeBadRequest, "days is one of %v", dash.HistoryDays)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.machine()
	m.HistoryDays = b.Days
	s.publish(dash.EventMachine, *m)
	return http.StatusOK, *m, nil
}

// handleBack is Go back to stable, as boxd's POST /api/machine/updates/back: it holds the nightly
// boxd and the tray run. Nothing goes back here; on a real host each part does at its hourly check.
func (s *server) handleBack(r *http.Request, body []byte) (int, any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.machine()
	hold := boxd.BackFrom(*m)
	if hold == "" {
		return 0, nil, fail(http.StatusConflict, dash.CodeBadRequest, "neither boxd nor the tray runs a nightly")
	}
	u := dash.UpdateSetting{Channel: update.ChannelStable}
	if m.Updates != nil {
		u = *m.Updates
	}
	u.Hold = hold
	m.Updates = &u
	s.publish(dash.EventMachine, *m)
	return http.StatusOK, *m, nil
}

// handleName renames the machine, as boxd's POST /api/machine/name: a label on the page, checked
// as boxd checks it, and "" goes back to the fixture's name.
func (s *server) handleName(r *http.Request, body []byte) (int, any, error) {
	var b dash.NameBody
	if err := decode(body, &b); err != nil {
		return 0, nil, err
	}
	name := strings.TrimSpace(b.Name)
	if !dash.ValidMachineName(name) {
		return 0, nil, fail(http.StatusBadRequest, dash.CodeBadRequest, "a name is at most %d characters, on one line", dash.MaxMachineName)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.machine()
	if s.name == "" {
		s.name = m.Name
	}
	m.Name = name
	if name == "" {
		m.Name = s.name
	}
	s.publish(dash.EventMachine, *m)
	return http.StatusOK, *m, nil
}

func (s *server) handleCancel(r *http.Request, body []byte) (int, any, error) {
	key := r.PathValue("key")
	s.mu.Lock()
	defer s.mu.Unlock()
	j, live := s.findJob(key)
	switch {
	case j == nil:
		return 0, nil, fail(http.StatusNotFound, dash.CodeNotFound, "no job %s", key)
	case j.State == dash.JobQueued:
		return 0, nil, fail(http.StatusConflict, dash.CodeNotRunning, "job %s.%s is waiting in the queue, not running: cancel it with /api/queue/%s.%s/cancel", j.Box, j.ID, j.Box, j.ID)
	case !live || j.State == dash.JobDone || j.State == dash.JobLost:
		return 0, nil, fail(http.StatusConflict, dash.CodeNotRunning, "job %s has already ended", j.ID)
	case j.State == dash.JobPaused:
		return 0, nil, fail(http.StatusConflict, dash.CodeFrozen, "box %s is frozen in My PC mode, so its job can't be stopped; switch to Shared or Full first", j.Box)
	}
	s.end(j, 130)
	return http.StatusOK, *j, nil
}

// matchesText is the jobs search: q in any one field, case folded by strings.ToLower (Unicode's
// simple lower-case mapping, code point by code point). The page folds the same way.
func matchesText(q string, fields ...string) bool {
	q = strings.ToLower(q)
	for _, f := range fields {
		if strings.Contains(strings.ToLower(f), q) {
			return true
		}
	}
	return false
}

// thisBox finds the box a control names: the path's name, made at createdAt. A box of that name
// made at another time is a replacement, which the control was never meant for.
func (s *server) thisBox(name string, createdAt time.Time) (int, error) {
	if createdAt.IsZero() {
		return -1, fail(http.StatusBadRequest, dash.CodeBadRequest, "box controls need the box's createdAt")
	}
	i := s.findBox(name)
	switch {
	case i < 0:
		return -1, fail(http.StatusNotFound, dash.CodeNotFound, "no box %s", name)
	case !s.sc.State.Boxes[i].CreatedAt.Equal(createdAt):
		return -1, fail(http.StatusConflict, dash.CodeGone, "box %s was replaced by a newer box of the same name; nothing was done", name)
	}
	return i, nil
}

func (s *server) handleDelete(r *http.Request, body []byte) (int, any, error) {
	name := r.PathValue("name")
	var b dash.DeleteBody
	if err := decode(body, &b); err != nil {
		return 0, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i, err := s.thisBox(name, b.CreatedAt)
	if err != nil {
		return 0, nil, err
	}
	if !b.Confirmed {
		jobs := append(slices.Clone(s.sc.State.Jobs), s.done...)
		if warn := dash.DeleteRisk(jobs, s.sc.State.Boxes[i], s.now().UTC()); warn.Any() {
			return http.StatusConflict, dash.DeleteConflictBody{Error: warn.Message(name), Code: dash.CodeNeedsConfirm, Warning: warn}, nil
		}
	}
	s.removeBox(name)
	return http.StatusNoContent, nil, nil
}

func (s *server) handleExtend(r *http.Request, body []byte) (int, any, error) {
	name := r.PathValue("name")
	var b dash.ExtendBody
	if err := decode(body, &b); err != nil {
		return 0, nil, err
	}
	if !slices.Contains(dash.ExtendHours, b.Hours) {
		return 0, nil, fail(http.StatusBadRequest, dash.CodeBadRequest, "hours must be 1, 4 or 24")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i, err := s.thisBox(name, b.CreatedAt)
	if err != nil {
		return 0, nil, err
	}
	bx := &s.sc.State.Boxes[i]
	from := s.now().UTC().Truncate(time.Second)
	if bx.ExpiresAt != nil && bx.ExpiresAt.After(from) {
		from = *bx.ExpiresAt
	}
	t := from.Add(time.Duration(b.Hours) * time.Hour)
	bx.ExpiresAt = &t
	s.publish(dash.EventBox, *bx)
	return http.StatusOK, *bx, nil
}

// handlePort publishes a box's port, or closes it for 0 (#460). boxd's ports loop opens the address
// a few seconds later; here it answers at once, at the next port of the range.
func (s *server) handlePort(r *http.Request, body []byte) (int, any, error) {
	var b dash.PortBody
	if err := decode(body, &b); err != nil {
		return 0, nil, err
	}
	if b.Port < 0 || b.Port > 65535 {
		return 0, nil, fail(http.StatusBadRequest, dash.CodeBadRequest, "port is 1 to 65535, or 0 to close it")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i, err := s.thisBox(r.PathValue("name"), b.CreatedAt)
	if err != nil {
		return 0, nil, err
	}
	bx := &s.sc.State.Boxes[i]
	bx.Port, bx.PublicPort = b.Port, 0
	if b.Port != 0 {
		s.nextPort = (s.nextPort + 1) % 90
		bx.PublicPort = 7810 + s.nextPort
	}
	s.publish(dash.EventBox, *bx)
	return http.StatusOK, *bx, nil
}

// handleJobEnded is box's report that a run ended, sent before it deletes a throwaway. Only a
// job running now is ended by it. The devserver's tails are made up, so it masks nothing; boxd
// masks this tail as it masks every tail.
func (s *server) handleJobEnded(r *http.Request, body []byte) (int, any, error) {
	var b dash.JobEndedBody
	if err := decode(body, &b); err != nil {
		return 0, nil, err
	}
	if b.Box == "" || b.ID == "" || b.EndedAt.IsZero() {
		return 0, nil, fail(http.StatusBadRequest, dash.CodeBadRequest, "box, id and endedAt are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.sc.State.Jobs {
		j := &s.sc.State.Jobs[i]
		if j.Box == b.Box && j.ID == b.ID && (j.State == dash.JobRunning || j.State == dash.JobPaused) {
			if b.Tail != "" {
				s.logs[j.Key] = b.Tail
			}
			s.end(j, b.Exit)
			ended := b.EndedAt.UTC()
			j.EndedAt = &ended
			if b.Tail != "" {
				j.Tail = fixture.Tail(b.Tail)
			}
			s.done[slices.IndexFunc(s.done, func(d dash.Job) bool { return d.Key == j.Key })] = *j
			s.publish(dash.EventJob, *j)
			return http.StatusNoContent, nil, nil
		}
	}
	return 0, nil, fail(http.StatusNotFound, dash.CodeNotFound, "no running job %s on %s", b.ID, b.Box)
}

func (s *server) handleRefusal(r *http.Request, body []byte) (int, any, error) {
	var b dash.RefusalBody
	if err := decode(body, &b); err != nil {
		return 0, nil, err
	}
	if !slices.Contains(dash.Refusals, b.Why) {
		return 0, nil, fail(http.StatusBadRequest, dash.CodeBadRequest, "why must be one of %s", strings.Join(dash.Refusals, ", "))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, h := range []*dash.History{&s.sc.Day, &s.sc.Week, &s.sc.Month} {
		if n := len(h.Buckets); n > 0 {
			h.Buckets[n-1].Refusals.ByWhy[b.Why]++
		}
	}
	return http.StatusNoContent, nil, nil
}

func (s *server) handleUpdatesCheck(_ *http.Request, _ []byte) (int, any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return 0, nil, fail(http.StatusBadGateway, dash.CodeUpdateCheck, dash.UpdateCheckFailed)
	}
	u := dash.UpdateInfo{Latest: "v0.3.1", CheckedAt: s.now().UTC()}
	s.sc.State.Updates = &u
	s.publish(dash.EventUpdates, u)
	return http.StatusOK, u, nil
}

// end finishes a running job with an exit code, moving it to the finished jobs.
func (s *server) end(j *dash.Job, exit int) {
	now := s.now().UTC().Truncate(time.Second)
	j.State, j.Exit, j.EndedAt = dash.JobDone, &exit, &now
	if exit == 130 {
		s.logs[j.Key] += "^C\nbox: cancelled\n"
	} else {
		j.Exit = &exit
		s.logs[j.Key] += s.player.End(*j)
	}
	j.Tail = fixture.Tail(s.logs[j.Key])
	delete(s.plan, j.Key)
	s.done = append([]dash.Job{*j}, s.done...)
	slices.SortStableFunc(s.done, newest)
	s.publish(dash.EventJob, *j)
	if i := s.findBox(j.Box); i >= 0 {
		b := &s.sc.State.Boxes[i]
		exp := now.Add(2 * time.Hour)
		b.ExpiresAt, b.CPUPct = &exp, 1.5
		s.publish(dash.EventBox, *b)
	}
}

// removeBox deletes a box: its running jobs are lost, and its logs go with it.
func (s *server) removeBox(name string) {
	now := s.now().UTC().Truncate(time.Second)
	for i := range s.sc.State.Jobs {
		j := &s.sc.State.Jobs[i]
		if j.Box == name && (j.State == dash.JobRunning || j.State == dash.JobPaused) {
			j.State, j.EndedAt = dash.JobLost, &now
			j.Tail = fixture.Tail(s.logs[j.Key])
			delete(s.plan, j.Key)
			s.done = append([]dash.Job{*j}, s.done...)
			slices.SortStableFunc(s.done, newest)
			s.publish(dash.EventJob, *j)
		}
		if j.Box == name {
			delete(s.logs, j.Key)
		}
	}
	i := s.findBox(name)
	gone := s.sc.State.Boxes[i]
	s.sc.State.Boxes = slices.Delete(s.sc.State.Boxes, i, i+1)
	s.publish(dash.EventBoxGone, dash.BoxGone{Name: name, Machine: gone.Machine})
	s.reallot()
}

func (s *server) reallot() {
	m := s.machine()
	fixture.Allot(m, s.sc.State.Boxes)
	for _, b := range s.sc.State.Boxes {
		s.publish(dash.EventBox, b)
	}
	s.publish(dash.EventMachine, *m)
}

// cloudState is the scenario's cloud fields; s.mu is held.
func (s *server) cloudState() dash.CloudState {
	st := dash.CloudState{Cloud: slices.Clone(s.sc.State.Cloud), CloudPaused: s.sc.State.CloudPaused, Controller: s.sc.State.Controller}
	if st.Cloud == nil {
		st.Cloud = []dash.CloudHost{}
	}
	return st
}

// handleCloudUsage keeps a cloud report as boxd's POST /api/cloud/usage does.
func (s *server) handleCloudUsage(r *http.Request, body []byte) (int, any, error) {
	var b dash.CloudUsageBody
	if err := decode(body, &b); err != nil {
		return 0, nil, err
	}
	if err := b.Validate(); err != nil {
		return 0, nil, fail(http.StatusBadRequest, dash.CodeBadRequest, "%s", err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if h := b.Host; h != nil {
		c := *h
		c.ReportedAt, c.ReportedBy = s.now().UTC().Truncate(time.Second), "devserver"
		i := slices.IndexFunc(s.sc.State.Cloud, func(x dash.CloudHost) bool { return x.Name == c.Name })
		if i < 0 {
			s.sc.State.Cloud = append(s.sc.State.Cloud, c)
		} else {
			s.sc.State.Cloud[i] = c
		}
	}
	if b.Controller != nil {
		u := *b.Controller
		s.sc.State.Controller = &u
	}
	if b.Host != nil || b.Controller != nil {
		s.publish(dash.EventCloud, s.cloudState())
	}
	if b.Job != nil {
		j := *b.Job
		if i := slices.IndexFunc(s.sc.State.Jobs, func(x dash.Job) bool { return x.Key == j.Key }); i < 0 {
			s.sc.State.Jobs = append(s.sc.State.Jobs, j)
		} else {
			old := s.sc.State.Jobs[i]
			old.State, old.Exit, old.EndedAt, old.Tail = j.State, j.Exit, j.EndedAt, j.Tail
			j, s.sc.State.Jobs[i] = old, old
		}
		s.publish(dash.EventJob, j)
	}
	return http.StatusNoContent, nil, nil
}

// handleAsk answers a computer that asks to connect. One let in is trusted at once here; on a host
// that waits for its box setup to use the token.
func (s *server) handleAsk(r *http.Request, body []byte) (int, any, error) {
	var b dash.AskAnswerBody
	if err := decode(body, &b); err != nil {
		return 0, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.sc.State.Asks, func(a dash.Ask) bool { return a.Code == r.PathValue("code") })
	if i < 0 {
		return 0, nil, fail(http.StatusNotFound, dash.CodeNotFound, "That computer isn't asking any more.")
	}
	if b.Approve {
		a := s.sc.State.Asks[i]
		s.clients = append(s.clients, dash.Client{Name: a.Name, Fingerprint: strings.Repeat("b0"+a.Code+"d2", 8)})
	}
	s.sc.State.Asks = slices.Delete(slices.Clone(s.sc.State.Asks), i, i+1)
	s.publish(dash.EventAsks, s.sc.State.Asks)
	return http.StatusOK, s.sc.State.Asks, nil
}

func (s *server) handleClientRemove(r *http.Request, _ []byte) (int, any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.clients, func(c dash.Client) bool { return c.Fingerprint == r.PathValue("fingerprint") })
	if i < 0 {
		return 0, nil, fail(http.StatusNotFound, dash.CodeNotFound, "That computer isn't connected any more.")
	}
	s.clients = slices.Delete(slices.Clone(s.clients), i, i+1)
	return http.StatusOK, s.clients, nil
}

// handleCloudPause sets the page's cloud pause, as boxd's POST /api/cloud/pause.
func (s *server) handleCloudPause(r *http.Request, body []byte) (int, any, error) {
	var b dash.CloudPauseBody
	if err := decode(body, &b); err != nil {
		return 0, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sc.State.CloudPaused != b.Paused {
		s.sc.State.CloudPaused = b.Paused
		s.publish(dash.EventCloud, s.cloudState())
	}
	return http.StatusOK, s.cloudState(), nil
}
