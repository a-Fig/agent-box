package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
)

// moveEnv is a fleet of alpha, whose queue holds a job, and beta and gamma, which were full too
// when the run was queued.
type moveEnv struct {
	a                  *App
	out                *bytes.Buffer
	dir                string
	alpha, beta, gamma *fakeFleetHost
	push               *fakePusher
}

var fullHost = map[string]string{"limits.instances": "0"}

func newMoveEnv(t *testing.T) *moveEnv {
	t.Helper()
	host := func(remote string) *fakeFleetHost {
		return &fakeFleetHost{remote: remote, project: mode.Project, mode: "full", keys: fullHost, execStdout: "ran on " + remote + "\n"}
	}
	e := &moveEnv{alpha: host("alpha"), beta: host("beta"), gamma: host("gamma"), push: &fakePusher{}}
	e.alpha.queueCapable = true
	ff := newFakeFleet(t, e.alpha, e.beta, e.gamma)
	var hosts []fleetHost
	for _, h := range []*fakeFleetHost{e.alpha, e.beta, e.gamma} {
		addr := "https://" + h.remote + ".example.com"
		ff.dashHosts[addr] = h
		hosts = append(hosts, fleetHost{Name: h.remote, Remote: h.remote, Project: mode.Project, DashboardURL: addr})
	}
	e.a, e.out, e.dir = fleetDispatchTestApp(t, ff, hosts)
	e.a.WatchPoll = time.Millisecond
	e.a.Push = e.push
	return e
}

// queue runs a command that waits in alpha's queue.
func (e *moveEnv) queue(t *testing.T, host string) JobResult {
	t.Helper()
	r, err := e.a.Run(context.Background(), RunOpts{Dir: e.dir, Cmd: []string{"go test ./..."}, Env: map[string]string{"SHARD": "2"}, Host: host, Queue: true, Reason: "Test a queued run's move."})
	if err != nil || r.State != stateQueued || r.Host != "alpha" {
		t.Fatalf("Run = %+v, %v\n%s", r, err, e.out)
	}
	id, err := parseJobID(r.Job)
	if err != nil {
		t.Fatal(err)
	}
	box, ref, _ := strings.Cut(id.Bare, ".")
	at := e.a.Now()
	e.alpha.queuedJobs = []dash.Job{{ID: ref, Box: box, State: dash.JobQueued, StartedAt: at, QueuedAt: &at}}
	return r
}

func (e *moveEnv) info(r JobResult) jobMeta {
	return jobMeta{Reason: "Test a queued run's move.", Command: "go test ./...", Agent: agentInfo{Worktree: e.dir}, Source: r.Source}
}

// watch has a watcher follow r, as after box_run, and returns what it pushed.
func (e *moveEnv) watch(t *testing.T, r JobResult) string {
	t.Helper()
	e.a.Thread = "thread-1"
	e.a.Spawn = func(string, string) error { return nil }
	if !e.a.startWatchOnHost(e.info(r), r.Job, *r.fleetHost, false, r.throwaway, true) {
		t.Fatal("no watcher")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := e.a.Watch(ctx, r.Job); err != nil {
		t.Fatal(err)
	}
	if e.push.count() != 1 {
		t.Fatalf("pushed %d messages, want 1: %q", e.push.count(), e.push.sent)
	}
	return e.push.sent[0].msg
}

// A run waiting in one host's queue goes to another it allows once that one has room, and its old
// ID still leads to it.
func TestQueuedRunMovesToAHostWithRoom(t *testing.T) {
	e := newMoveEnv(t)
	r := e.queue(t, "")
	e.beta.keys = nil // room now
	msg := e.watch(t, r)

	id, _ := parseJobID(r.Job)
	if len(e.alpha.cancelled) != 1 || e.alpha.cancelled[0] != id.Bare || len(e.beta.startJobs) != 1 {
		t.Fatalf("cancelled on alpha = %v, started on beta = %d", e.alpha.cancelled, len(e.beta.startJobs))
	}
	if !strings.Contains(e.beta.startJobs[0], "SHARD") {
		t.Fatalf("the moved run lost its env: %s", e.beta.startJobs[0])
	}
	next := e.a.movedTo(r.Job)
	if next == "" || !strings.Contains(msg, "box: job "+next+" on beta (was "+r.Job+") ended, exit 0") || !strings.Contains(msg, "ran on beta") {
		t.Fatalf("moved to %q, pushed:\n%s", next, msg)
	}
	t.Log("\n" + msg)
	if e.a.exists(r.Job, ".plan") || e.a.exists(next, ".plan") {
		t.Fatal("the plan outlived the job's wait")
	}
	rec, err := e.a.readWatchRecord(next)
	if err != nil || rec.Host.Name != "beta" || rec.Queued || rec.Source.SnapshotCommit != r.Source.SnapshotCommit {
		t.Fatalf("record = %+v, %v", rec, err)
	}
	var warned string
	e.a.Warn = func(s string) { warned = s }
	l, err := e.a.lookupJob(r.Job)
	if err != nil || l.id.ID != next || l.host != "beta" || warned != "box: job "+r.Job+" moved to beta as job "+next {
		t.Fatalf("lookup = %+v, %v, warned %q", l, err, warned)
	}
}

func TestWaitingBoxRunMovesItsQueuedJob(t *testing.T) {
	e := newMoveEnv(t)
	r := e.queue(t, "")
	e.beta.keys = nil
	e.a.recordQueuedOnHost(e.info(r), r.Job, r.fleetHost, false, r.throwaway)
	got, err := e.a.followQueuedResult(context.Background(), r)
	if err != nil || got.State != stateDone || got.Host != "beta" || got.Job != e.a.movedTo(r.Job) {
		t.Fatalf("follow = %+v, %v\n%s", got, err, e.out)
	}
	if want := "box: job " + r.Job + " left this queue for beta, which has room, as job " + got.Job; !strings.Contains(e.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, e.out)
	}
	t.Log("\n" + e.out.String())
}

// A pin to several hosts keeps the run to those.
func TestQueuedRunMovesOnlyToHostsItsPinNames(t *testing.T) {
	e := newMoveEnv(t)
	r := e.queue(t, "alpha,gamma")
	e.beta.keys, e.gamma.keys = nil, nil
	e.watch(t, r)
	if len(e.beta.startJobs) != 0 || len(e.gamma.startJobs) != 1 {
		t.Fatalf("started on beta = %d, gamma = %d", len(e.beta.startJobs), len(e.gamma.startJobs))
	}
}

func TestQueuedRunPinnedToOneHostStays(t *testing.T) {
	e := newMoveEnv(t)
	r := e.queue(t, "alpha")
	if e.a.exists(r.Job, ".plan") {
		t.Fatal("a run pinned to one host has a plan to move")
	}
}

// boxd refuses the cancel of a job it has started, and the job runs where it is.
func TestQueuedRunThatStartedIsNotMoved(t *testing.T) {
	e := newMoveEnv(t)
	r := e.queue(t, "")
	e.beta.keys, e.alpha.notQueued = nil, true
	rec := jobRecord{Job: r.Job, Host: locateJobHost(*r.fleetHost)}
	id, _ := parseJobID(r.Job)
	moved, end, tried := e.a.jobHostApp(*r.fleetHost).moveQueued(context.Background(), rec, id)
	if moved != "" || end != nil || !tried || len(e.beta.startJobs) != 0 || !e.a.exists(r.Job, ".plan") {
		t.Fatalf("moveQueued = %q, %+v, %v; started on beta %d", moved, end, tried, len(e.beta.startJobs))
	}
	if e.a.leaseHeld(r.Job, ".moving") || e.a.leaseHeld("queue", ".move") {
		t.Fatal("a lease is left")
	}
}

// The room can go to another run in between. The job then waits in a queue again, with no second
// move, or says why it never ran when no queue takes it.
func TestMovedRunThatIsTurnedAway(t *testing.T) {
	e := newMoveEnv(t)
	r := e.queue(t, "")
	e.beta.keys, e.beta.refuseLaunch = nil, "Error: Failed instance creation: Reached maximum number of instances"
	msg := e.watch(t, r) // the fake's boxd starts it at once
	next := e.a.movedTo(r.Job)
	if len(e.alpha.enqueued) != 2 || !strings.Contains(msg, "job "+next+" on alpha (was "+r.Job+") ended") || e.a.exists(next, ".plan") {
		t.Fatalf("enqueued %d times, pushed:\n%s", len(e.alpha.enqueued), msg)
	}

	e = newMoveEnv(t)
	r = e.queue(t, "")
	e.beta.keys, e.beta.refuseLaunch = nil, "Error: Failed instance creation: Reached maximum number of instances"
	e.alpha.queueHTTPCode = http.StatusInsufficientStorage
	msg = e.watch(t, r)
	if !strings.Contains(msg, "job "+r.Job+" on alpha left the queue without running (it was taken off the queue to move to another host, and couldn't start there: ") {
		t.Fatalf("pushed:\n%s", msg)
	}
	t.Log("\n" + msg)
}

func TestCancelFollowsAMovedJob(t *testing.T) {
	e := newMoveEnv(t)
	r := e.queue(t, "")
	e.beta.keys, e.beta.refuseLaunch = nil, "Error: Failed instance creation: Reached maximum number of instances"
	e.a.recordQueuedOnHost(e.info(r), r.Job, r.fleetHost, false, r.throwaway)
	id, _ := parseJobID(r.Job)
	rec, _ := e.a.readWatchRecord(r.Job)
	moved, end, _ := e.a.jobHostApp(*r.fleetHost).moveQueued(context.Background(), rec, id)
	if moved == "" {
		t.Fatalf("not moved: %+v", end)
	}
	removed, _, _, err := e.a.CancelAny(context.Background(), r.Job)
	next, _ := parseJobID(moved)
	if err != nil || !removed || e.alpha.cancelled[len(e.alpha.cancelled)-1] != next.Bare {
		t.Fatalf("CancelAny = %v, %v; cancelled %v", removed, err, e.alpha.cancelled)
	}
}

// A held box_run follows its job to the new host and gives its end; the watcher pushes nothing.
func TestHeldRunFollowsAMove(t *testing.T) {
	e := newMoveEnv(t)
	e.a.Thread = "thread-1"
	e.a.Client = clientInfo{Name: "claude-code"}
	e.a.Getenv = func(k string) string {
		if k == autoBackground {
			return "1"
		}
		return ""
	}
	done := make(chan struct{})
	e.a.Spawn = func(_, job string) error {
		id, _ := parseJobID(job)
		box, ref, _ := strings.Cut(id.Bare, ".")
		at := e.a.Now()
		e.alpha.mu.Lock()
		e.alpha.queuedJobs = []dash.Job{{ID: ref, Box: box, State: dash.JobQueued, StartedAt: at, QueuedAt: &at}}
		e.alpha.mu.Unlock()
		e.beta.mu.Lock()
		e.beta.keys = nil
		e.beta.mu.Unlock()
		w := *e.a
		go func() { defer close(done); w.Watch(context.Background(), job) }()
		return nil
	}
	args, _ := json.Marshal(map[string]any{"name": "box_run", "arguments": map[string]any{
		"dir": e.dir, "command": "go test ./...", "reason": "Test a held run whose job moves."}})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res := callTool(ctx, e.a, args, nil)
	<-done
	text := res["content"].([]map[string]any)[0]["text"].(string)
	raw, _ := json.Marshal(res["structuredContent"])
	if !strings.Contains(string(raw), `"host":"beta"`) || !strings.Contains(string(raw), `"exitCode":0`) || !strings.Contains(text, " moved to beta as job ") || !strings.Contains(text, "ran on beta") {
		t.Fatalf("held result = %s\n%s", raw, text)
	}
	if e.push.count() != 0 {
		t.Fatalf("pushed too: %q", e.push.sent)
	}
	t.Log("\n" + text)
}

func TestQueuedRunMovesToACloudHost(t *testing.T) {
	srv := newFakeRunnerV1(t)
	srv.maxConcurrent = 0 // busy
	dir := t.TempDir()
	pc := &fakeFleetHost{remote: "pc", project: mode.Project, mode: "full", keys: fullHost, queueCapable: true}
	ff := newFakeFleet(t, pc)
	ff.dashHosts["https://pc.example.com"] = pc
	a, _, _, repo := cloudDispatchTestApp(t, ff, []fleetHost{
		{Name: "pc", Remote: "pc", Project: mode.Project, DashboardURL: "https://pc.example.com"},
		{Name: "modal", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: srv.writeTokenFile(t, dir, "token"), Mode: "function", Priority: -2},
	}, func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.String(), srv.endpoint()) {
			return srv.doHTTP(req)
		}
		return ff.httpDo(req)
	})
	e := &moveEnv{a: a, out: new(bytes.Buffer), dir: repo, alpha: pc, push: &fakePusher{}}
	a.Push = e.push
	r, err := a.Run(context.Background(), RunOpts{Dir: repo, Cmd: []string{"go", "test"}, Reason: "Wait for the PC or Modal.", Queue: true})
	if err != nil || r.State != stateQueued || r.Host != "pc" {
		t.Fatalf("Run = %+v, %v", r, err)
	}
	id, _ := parseJobID(r.Job)
	box, ref, _ := strings.Cut(id.Bare, ".")
	at := a.Now()
	pc.queuedJobs = []dash.Job{{ID: ref, Box: box, State: dash.JobQueued, StartedAt: at, QueuedAt: &at}}
	srv.maxConcurrent = 4
	a.Rand = func() string { return "c3d4" }
	msg := e.watch(t, r)
	if srv.startHits != 1 || !strings.Contains(msg, "on modal (was "+r.Job+") ended, exit 0") {
		t.Fatalf("started on modal %d times, pushed:\n%s", srv.startHits, msg)
	}
}

// A pause read as a queued run looks for room holds as it moves. Here the PC that said so is the one
// it leaves, whose boxd stops answering once the job is off its queue.
func TestCloudPauseHoldsForAMove(t *testing.T) {
	srv := newFakeRunnerV1(t)
	host := func(remote string) *fakeFleetHost {
		return &fakeFleetHost{remote: remote, project: mode.Project, mode: "full", keys: fullHost}
	}
	pc, pc2 := host("pc"), host("pc2")
	pc.queueCapable, pc.cloudPaused = true, true
	ff := newFakeFleet(t, pc, pc2)
	ff.dashHosts["https://pc.example.com"], ff.dashHosts["https://pc2.example.com"] = pc, pc2
	a, out, _, repo := cloudDispatchTestApp(t, ff, []fleetHost{
		{Name: "pc", Remote: "pc", Project: mode.Project, DashboardURL: "https://pc.example.com"},
		{Name: "pc2", Remote: "pc2", Project: mode.Project, DashboardURL: "https://pc2.example.com"},
		{Name: "modal", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: srv.writeTokenFile(t, t.TempDir(), "token"), Mode: "function", Priority: 1},
	}, func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.String(), srv.endpoint()) {
			return srv.doHTTP(req)
		}
		pc.mu.Lock()
		gone := len(pc.cancelled) != 0
		pc.mu.Unlock()
		if gone && req.URL.Host == "pc.example.com" {
			return nil, errors.New("connection refused")
		}
		return ff.httpDo(req)
	})
	seq := 0
	a.Rand = func() string { seq++; return fmt.Sprintf("%04x", seq) }
	e := &moveEnv{a: a, out: out, dir: repo, alpha: pc, push: &fakePusher{}}
	a.Push = e.push
	r, err := a.Run(context.Background(), RunOpts{Dir: repo, Cmd: []string{"go", "test"}, Reason: "Wait for a PC or Modal.", Queue: true})
	if err != nil || r.State != stateQueued || r.Host != "pc" {
		t.Fatalf("Run = %+v, %v", r, err)
	}
	id, _ := parseJobID(r.Job)
	box, ref, _ := strings.Cut(id.Bare, ".")
	at := a.Now()
	pc.queuedJobs = []dash.Job{{ID: ref, Box: box, State: dash.JobQueued, StartedAt: at, QueuedAt: &at}}
	pc2.keys = nil // room now
	msg := e.watch(t, r)
	if len(pc.cancelled) != 1 || srv.startHits != 0 || len(pc2.startJobs) != 1 {
		t.Fatalf("cancelled %v, started %d on modal and %d on pc2, pushed:\n%s", pc.cancelled, srv.startHits, len(pc2.startJobs), msg)
	}
}

func TestPruneRemovesAPlan(t *testing.T) {
	e := newMoveEnv(t)
	r := e.queue(t, "")
	if _, err := os.Stat(e.a.statePath(r.Job, ".plan")); err != nil {
		t.Fatal(err)
	}
	e.a.pruneWatchRecord(r.Job)
	if e.a.exists(r.Job, ".plan") {
		t.Fatal("the plan outlived its job's record")
	}
}

// A host whose repo box is running a job would only make the queued one wait again, so it is no
// room, even on the host that comes first.
func TestQueuedRunDoesNotMoveBehindARunningJob(t *testing.T) {
	first := 5
	for _, room := range []bool{false, true} {
		e := newMoveEnv(t)
		r := e.queue(t, "")
		e.beta.priority = &first
		e.beta.insts = []instance{{Name: "widget", Status: "Running", Config: map[string]string{
			mode.SizeKey: "medium"}}}
		e.beta.repoBusy = true
		if room {
			e.gamma.keys = nil
		}
		id, _ := parseJobID(r.Job)
		moved, end, _ := e.a.jobHostApp(*r.fleetHost).moveQueued(context.Background(), jobRecord{Job: r.Job, Host: locateJobHost(*r.fleetHost)}, id)
		if !room && (moved != "" || end != nil || len(e.alpha.cancelled) != 0) {
			t.Errorf("no room anywhere: moveQueued = %q, %+v, cancelled %v", moved, end, e.alpha.cancelled)
		}
		if started := len(e.gamma.startJobs); len(e.beta.startJobs) != 0 || room != (started == 1) {
			t.Errorf("room on gamma %v: started on beta %d, gamma %d", room, len(e.beta.startJobs), started)
		}
	}
}

// Ctrl-C as the job leaves its queue doesn't lose it.
func TestInterruptedMoveGoesOn(t *testing.T) {
	e := newMoveEnv(t)
	r := e.queue(t, "")
	e.beta.keys = nil
	e.a.recordQueuedOnHost(e.info(r), r.Job, r.fleetHost, false, r.throwaway)
	ctx, cancel := context.WithCancel(context.Background())
	do := e.a.HTTP
	e.a.HTTP = func(req *http.Request) (*http.Response, error) {
		res, err := do(req)
		if strings.HasSuffix(req.URL.Path, "/cancel") {
			cancel()
			if req.Context().Err() != nil {
				return nil, req.Context().Err()
			}
		}
		return res, err
	}
	if _, err := e.a.followQueuedResult(ctx, r); err != nil && ctx.Err() == nil {
		t.Fatal(err)
	}
	if next := e.a.movedTo(r.Job); next == "" || len(e.beta.startJobs) != 1 || strings.Contains(e.out.String(), r.Job+" is still queued") {
		t.Fatalf("moved to %q, started on beta %d\n%s", next, len(e.beta.startJobs), e.out)
	}
}

// A host that fails before the job starts leaves no job to follow, so its error is the end.
func TestMoveWhoseSetupFails(t *testing.T) {
	e := newMoveEnv(t)
	r := e.queue(t, "")
	e.beta.keys, e.beta.preStartError, e.alpha.queueHTTPCode = nil, "bundle", http.StatusInsufficientStorage
	msg := e.watch(t, r)
	if e.a.movedTo(r.Job) != "" || !strings.Contains(msg, "couldn't start there: ") || !strings.Contains(msg, "connection reset") {
		t.Fatalf("pushed:\n%s", msg)
	}
}
