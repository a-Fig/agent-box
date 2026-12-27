package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
)

// lineEnv is a fleet of alpha, beta and gamma, all full, with a real fleet manager.
type lineEnv struct {
	a                  *App
	out                *bytes.Buffer
	dir                string
	alpha, beta, gamma *fakeFleetHost
	push               *fakePusher
	owner, client      *controller.Client
	down               atomic.Bool  // the manager doesn't answer
	later              atomic.Int64 // added to the clock

	mu    sync.Mutex
	asked []string // the manager's requests: method, path and body
}

var fullHost = map[string]string{"limits.instances": "0"}

func newLineEnv(t *testing.T) *lineEnv {
	t.Helper()
	host := func(remote string) *fakeFleetHost {
		return &fakeFleetHost{remote: remote, project: mode.Project, mode: "full", keys: fullHost, execStdout: "ran on " + remote + "\n"}
	}
	e := &lineEnv{alpha: host("alpha"), beta: host("beta"), gamma: host("gamma")}
	e.alpha.queueCapable = true
	ff := newFakeFleet(t, e.alpha, e.beta, e.gamma)
	var hosts []fleetHost
	for _, h := range []*fakeFleetHost{e.alpha, e.beta, e.gamma} {
		addr := "https://" + h.remote + ".example.com"
		ff.dashHosts[addr] = h
		hosts = append(hosts, fleetHost{Name: h.remote, Remote: h.remote, Project: mode.Project, DashboardURL: addr})
	}
	e.a, e.out, e.dir = fleetDispatchTestApp(t, ff, hosts)
	e.a.HTTP = ff.httpDo
	e.manage(t)
	for _, h := range []*fakeFleetHost{e.alpha, e.beta, e.gamma} {
		e.room(t, h, 0)
	}
	return e
}

// manage gives e's app a manager, whose clock runs with the app's.
func (e *lineEnv) manage(t *testing.T) {
	t.Helper()
	base, start := e.a.Now(), time.Now()
	e.a.Now = func() time.Time { return base.Add(time.Since(start) + time.Duration(e.later.Load())) }
	e.a.WatchPoll = time.Millisecond
	e.push = &fakePusher{}
	e.a.Push = e.push
	ms := &controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret", Now: e.a.Now}
	srv := httptest.NewServer(ms)
	t.Cleanup(srv.Close)
	cfg, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	writeControllerConfigInDir(t, filepath.Join(cfg, "agent-box"), srv.URL, "client-secret")
	e.owner = &controller.Client{URL: srv.URL, Token: "host-secret"}
	e.client = &controller.Client{URL: srv.URL, Token: "client-secret"}
	others := e.a.HTTP
	e.a.HTTP = func(req *http.Request) (*http.Response, error) {
		if !strings.HasPrefix(req.URL.String(), srv.URL) {
			return others(req)
		}
		if e.down.Load() {
			return nil, errors.New("connection refused")
		}
		var body []byte
		if req.Body != nil {
			body, _ = io.ReadAll(req.Body)
			req.Body = io.NopCloser(bytes.NewReader(body))
		}
		e.mu.Lock()
		e.asked = append(e.asked, req.Method+" "+req.URL.Path+" "+string(body))
		e.mu.Unlock()
		return http.DefaultClient.Do(req)
	}
}

func (e *lineEnv) requests(prefix string) (out []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range e.asked {
		if strings.HasPrefix(r, prefix) {
			out = append(out, r)
		}
	}
	return out
}

// report sends the manager h's state, with room for n more boxes.
func (e *lineEnv) report(t *testing.T, h *fakeFleetHost, n int) {
	t.Helper()
	free := &dash.Space{CPU: -1, Memory: -1, Instances: n, Disk: -1}
	st := dash.State{Machines: []dash.Machine{{Mode: dash.ModeFull, Free: free, MostFree: &dash.Space{CPU: -1, Memory: -1, Instances: 4, Disk: -1},
		Config: dash.Config{Sizes: []dash.SizeSpec{{Name: "medium", CPUs: 1, Memory: 1, Disk: 1}}}}}}
	now := e.a.Now()
	if err := e.owner.PutState(context.Background(), h.remote, controller.PutStateRequest{ID: h.remote, Name: h.remote, Seq: now.UnixNano(), SentAt: now, State: st}); err != nil {
		t.Error(err)
	}
}

// room makes h have room for n more boxes, and tells the manager.
func (e *lineEnv) room(t *testing.T, h *fakeFleetHost, n int) {
	t.Helper()
	h.mu.Lock()
	if h.keys = nil; n == 0 {
		h.keys = fullHost
	}
	h.mu.Unlock()
	e.report(t, h, n)
}

func (e *lineEnv) opts(host string) RunOpts {
	return RunOpts{Dir: e.dir, Cmd: []string{"go test ./..."}, Env: map[string]string{"SHARD": "2"}, Host: host, Queue: true, Wake: true, Reason: "Test the fleet's queue."}
}

// queue runs a command that has to wait.
func (e *lineEnv) queue(t *testing.T, host string) JobResult {
	t.Helper()
	r, err := e.a.Run(context.Background(), e.opts(host))
	if err != nil || r.State != stateQueued || r.fleetHost != nil || !e.a.isTicket(r.Job) {
		t.Fatalf("Run = %+v, %v\n%s", r, err, e.out)
	}
	return r
}

func (e *lineEnv) info(r JobResult) jobMeta {
	return jobMeta{Reason: "Test the fleet's queue.", Command: "go test ./...", Agent: agentInfo{Worktree: e.dir}, Source: r.Source}
}

func (e *lineEnv) record(r JobResult) { // as box run does
	e.a.recordQueuedOnHost(e.info(r), r.Job, r.fleetHost, false, r.throwaway)
}

// watch has a watcher follow r, as after box_run, and returns what it pushed.
func (e *lineEnv) watch(t *testing.T, r JobResult) string {
	t.Helper()
	e.a.Thread = "thread-1"
	e.a.Spawn = func(string, string) error { return nil }
	if !e.a.startWatch(e.info(r), r.Job, r.fleetHost, false, r.throwaway, true) {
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

func (e *lineEnv) line(t *testing.T) []dash.Ticket {
	t.Helper()
	f, err := e.client.Fleet(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return f.Queue
}

// state is where the manager has job.
func (e *lineEnv) state(t *testing.T, job string) string {
	t.Helper()
	ans, err := e.client.CheckTickets(context.Background(), []string{job})
	if err != nil || len(ans) != 1 {
		t.Fatalf("CheckTickets = %+v, %v", ans, err)
	}
	return ans[0].State
}

// Even with room free, a run asks the manager first, and tells it when it ends. The manager gets
// no command, env or path.
func TestRunAsksTheManagerForItsTurn(t *testing.T) {
	e := newLineEnv(t)
	e.room(t, e.beta, 1)
	r, err := e.a.Run(context.Background(), e.opts(""))
	if err != nil || r.State != stateDone || r.Host != "beta" || len(e.beta.startJobs) != 1 {
		t.Fatalf("Run = %+v, %v\n%s", r, err, e.out)
	}
	id, _ := parseJobID(r.Job)
	var got []string
	for _, req := range append(e.requests("POST /v1/queue"), e.requests("DELETE /v1/queue")...) {
		method, rest, _ := strings.Cut(req, " ")
		path, _, _ := strings.Cut(rest, " ")
		got = append(got, method+" "+path)
		for _, secret := range []string{"SHARD", "go test", "Test the fleet", filepath.Base(filepath.Dir(e.dir))} {
			if strings.Contains(req, secret) {
				t.Errorf("the manager was sent %q: %s", secret, req)
			}
		}
	}
	want := "POST /v1/queue, POST /v1/queue/" + id.Bare + "/start, DELETE /v1/queue/" + id.Bare
	if strings.Join(got, ", ") != want {
		t.Fatalf("requests = %s\nwant %s", strings.Join(got, ", "), want)
	}
	if s := e.state(t, id.Bare); s != controller.TicketGone {
		t.Fatalf("the ended job's ticket is %s", s)
	}
}

// A run that waits starts on whichever host gets room first, and its old ID leads to the job.
func TestWaitingRunStartsWhereRoomOpens(t *testing.T) {
	e := newLineEnv(t)
	r := e.queue(t, "")
	if len(e.alpha.enqueued) != 0 || r.Position != 1 || !strings.Contains(e.out.String(), "box: queued job "+r.Job+", 1st in line in the fleet's queue (waiting for room)") {
		t.Fatalf("%+v\n%s", r, e.out)
	}
	e.room(t, e.beta, 1)
	msg := e.watch(t, r)
	if len(e.beta.startJobs) != 1 || !strings.Contains(e.beta.startJobs[0], "SHARD") {
		t.Fatalf("started on beta: %v", e.beta.startJobs)
	}
	next := e.a.movedTo(r.Job)
	if next == "" || !strings.Contains(msg, "box: job "+next+" on beta (was "+r.Job+") ended, exit 0") || !strings.Contains(msg, "ran on beta") {
		t.Fatalf("started as %q, pushed:\n%s", next, msg)
	}
	t.Log("\n" + msg)
	for _, ext := range []string{".plan", ".waiting", ".starting"} {
		if e.a.exists(r.Job, ext) {
			t.Errorf("%s outlived the wait", ext)
		}
	}
	rec, err := e.a.readWatchRecord(next)
	if err != nil || rec.Host.Name != "beta" || rec.Queued || rec.Source.SnapshotCommit != r.Source.SnapshotCommit {
		t.Fatalf("record = %+v, %v", rec, err)
	}
	var warned string
	e.a.Warn = func(s string) { warned = s }
	l, err := e.a.lookupJob(r.Job)
	if err != nil || l.id.ID != next || l.host != "beta" || warned != "box: job "+r.Job+" started on beta as job "+next {
		t.Fatalf("lookup = %+v, %v, warned %q", l, err, warned)
	}
	if s := e.state(t, r.Job); s != controller.TicketGone {
		t.Fatalf("the ended job's ticket is %s", s)
	}
}

func TestBoxRunFollowsItsWaitingRun(t *testing.T) {
	e := newLineEnv(t)
	r := e.queue(t, "")
	e.room(t, e.beta, 1)
	e.record(r)
	got, err := e.a.followQueuedResult(context.Background(), r)
	if err != nil || got.State != stateDone || got.Host != "beta" || got.Job != e.a.movedTo(r.Job) {
		t.Fatalf("follow = %+v, %v\n%s", got, err, e.out)
	}
	if want := "box: job " + r.Job + " left the queue and started on beta as job " + got.Job; !strings.Contains(e.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, e.out)
	}
}

// A pin to several hosts keeps the run to those.
func TestWaitingRunKeepsToItsPin(t *testing.T) {
	e := newLineEnv(t)
	r := e.queue(t, "alpha,gamma")
	e.room(t, e.beta, 1)
	e.room(t, e.gamma, 1)
	e.watch(t, r)
	if len(e.beta.startJobs) != 0 || len(e.gamma.startJobs) != 1 {
		t.Fatalf("started on beta = %d, gamma = %d", len(e.beta.startJobs), len(e.gamma.startJobs))
	}
}

// The turn can pass while a run is set up. It then starts nothing, and takes its next turn.
func TestLateStartIsRefused(t *testing.T) {
	e := newLineEnv(t)
	e.room(t, e.beta, 1)
	late := true
	e.beta.onBundle = func() {
		if late {
			late = false
			e.later.Add(int64(2 * controller.TicketTTL))
		}
	}
	r, err := e.a.Run(context.Background(), e.opts(""))
	if err != nil || r.State != stateDone || late || len(e.beta.startJobs) != 1 || len(e.requests("POST /v1/queue/")) < 3 {
		t.Fatalf("Run = %+v, %v; started %d times\n%s", r, err, len(e.beta.startJobs), e.out)
	}
}

// A host can turn away a run the manager sent it. The run goes to the next one, and waits when
// there is none.
func TestTurnedAwayRunGoesToTheNextHost(t *testing.T) {
	e := newLineEnv(t)
	e.room(t, e.beta, 1)
	e.room(t, e.gamma, 1)
	e.beta.refuseLaunch = "Error: Failed instance creation: Reached maximum number of instances"
	r, err := e.a.Run(context.Background(), e.opts(""))
	if err != nil || r.State != stateDone || r.Host != "gamma" {
		t.Fatalf("Run = %+v, %v\n%s", r, err, e.out)
	}

	e = newLineEnv(t)
	e.report(t, e.beta, 1) // it hasn't: another run just took it
	if r = e.queue(t, ""); r.Why != refusedFull {
		t.Fatalf("why = %q", r.Why)
	}
}

func TestNoQueueRunIsRefusedAsBefore(t *testing.T) {
	e := newLineEnv(t)
	o := e.opts("")
	o.Queue, o.Wake = false, false
	r, err := e.a.Run(context.Background(), o)
	if err != nil || r.State != statePaused || r.Code != exitPaused || r.Job != "" || !strings.Contains(e.out.String(), "refused: no eligible host (alpha: no room for a medium box") {
		t.Fatalf("Run = %+v, %v\n%s", r, err, e.out)
	}
	if q := e.line(t); len(q) != 0 {
		t.Fatalf("the refused run is in the line: %+v", q)
	}
}

// With a manager that doesn't answer, a run goes to the PC, and its queue, as with none.
func TestRunWithoutItsManager(t *testing.T) {
	e := newLineEnv(t)
	e.down.Store(true)
	var warned []string
	e.a.Warn = func(s string) { warned = append(warned, s) }
	r, err := e.a.Run(context.Background(), e.opts(""))
	if err != nil || r.State != stateQueued || r.Host != "alpha" || len(e.alpha.enqueued) != 1 || e.a.isTicket(r.Job) {
		t.Fatalf("Run = %+v, %v\n%s", r, err, e.out)
	}
	if !strings.Contains(strings.Join(warned, "\n"), "the fleet's queue didn't answer") {
		t.Fatalf("warned %q", warned)
	}
}

func TestCancelAWaitingRun(t *testing.T) {
	for _, down := range []bool{false, true} {
		e := newLineEnv(t)
		r := e.queue(t, "")
		e.record(r)
		e.down.Store(down)
		removed, _, _, err := e.a.CancelAny(context.Background(), r.Job)
		if err != nil || !removed || e.a.exists(r.Job, ".plan") {
			t.Fatalf("CancelAny = %v, %v", removed, err)
		}
		e.down.Store(false)
		if q := e.line(t); !down && len(q) != 0 {
			t.Fatalf("still in the line: %+v", q)
		}
		e.room(t, e.beta, 1)
		got, err := e.a.followQueuedResult(context.Background(), r)
		if err != nil || got.Code != exitDetached || len(e.beta.startJobs) != 0 {
			t.Fatalf("follow = %+v, %v; started %d", got, err, len(e.beta.startJobs))
		}
		if _, err := (jobLookup{app: e.a, id: jobID{ID: r.Job, Bare: r.Job, Box: "widget"}, ticket: true}).job(context.Background(), 0); err == nil || !strings.Contains(err.Error(), "was cancelled before it started") {
			t.Fatalf("job = %v", err)
		}
	}
}

// box_cancel with the ID a run waited under stops the job it became.
func TestCancelByTheWaitingIDStopsTheJob(t *testing.T) {
	e := newLineEnv(t)
	r := e.queue(t, "")
	e.record(r)
	e.room(t, e.beta, 1)
	if _, err := e.a.followQueuedResult(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	next, _ := parseJobID(e.a.movedTo(r.Job))
	if next.Bare == "" {
		t.Fatal("not started")
	}
	if _, _, _, err := e.a.CancelAny(context.Background(), r.Job); err != nil {
		t.Fatal(err)
	}
	if e.a.notifiedBy(next.ID) != "cancel" || e.a.notifiedBy(r.Job) != "moved" {
		t.Fatalf("%s was notified by %q, %s by %q", next.ID, e.a.notifiedBy(next.ID), r.Job, e.a.notifiedBy(r.Job))
	}
}

// Stopping what follows a waiting run leaves the run its place.
func TestInterruptedFollowKeepsThePlace(t *testing.T) {
	e := newLineEnv(t)
	r := e.queue(t, "")
	e.record(r)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	got, err := e.a.followQueuedResult(ctx, r)
	if err != nil || got.State != stateQueued || got.Code != exitDetached || !strings.Contains(e.out.String(), "keeps its place in the queue, and starts only while something here follows it") {
		t.Fatalf("follow = %+v, %v\n%s", got, err, e.out)
	}
	if q := e.line(t); len(q) != 1 || q[0].Job != r.Job {
		t.Fatalf("line = %+v", q)
	}
	l, _ := e.a.lookupJob(r.Job)
	j, queued, err := l.queued(context.Background())
	if err != nil || !queued || j.Position != 1 {
		t.Fatalf("queued = %+v, %v, %v", j, queued, err)
	}
}

// A start box was killed in, after the manager's yes, is picked up by the next follower.
func TestStartCutOffIsPickedUp(t *testing.T) {
	e := newLineEnv(t)
	r := e.queue(t, "")
	e.record(r)
	e.room(t, e.beta, 1)
	if s := e.state(t, r.Job); s != controller.TicketReserved {
		t.Fatalf("state = %s", s)
	}
	if _, err := e.client.StartTicket(context.Background(), r.Job, "beta", nil); err != nil {
		t.Fatal(err)
	}
	host := fleetHost{Name: "beta", Remote: "beta", Project: mode.Project, DashboardURL: "https://beta.example.com"}
	pub, err := qualifyJobID(host, r.Job)
	if err != nil {
		t.Fatal(err)
	}
	writeJSON(e.a.statePath(r.Job, ".starting"), startingJob{Job: pub.ID, Host: &host})
	got, err := e.a.followQueuedResult(context.Background(), r)
	if err != nil || got.Job != pub.ID || got.State != stateDone || len(e.beta.startJobs) != 0 {
		t.Fatalf("follow = %+v, %v\n%s", got, err, e.out)
	}
}

// So do box job and box_cancel, which don't wait for the run, and one the manager never heard of.
func TestStartCutOffIsFoundByEveryCommand(t *testing.T) {
	for _, confirmed := range []bool{true, false} {
		e := newLineEnv(t)
		r := e.queue(t, "")
		e.record(r)
		e.room(t, e.beta, 1)
		if s := e.state(t, r.Job); s != controller.TicketReserved {
			t.Fatalf("state = %s", s)
		}
		if confirmed {
			if _, err := e.client.StartTicket(context.Background(), r.Job, "beta", nil); err != nil {
				t.Fatal(err)
			}
		}
		host := fleetHost{Name: "beta", Remote: "beta", Project: mode.Project, DashboardURL: "https://beta.example.com"}
		pub, err := qualifyJobID(host, r.Job)
		if err != nil {
			t.Fatal(err)
		}
		writeJSON(e.a.statePath(r.Job, ".starting"), startingJob{Job: pub.ID, Host: &host})
		rec, err := e.a.readWatchRecord(r.Job)
		if err != nil {
			t.Fatal(err)
		}
		// A follower that asked before the start was cut off doesn't start it again.
		if err := e.a.startTurn(context.Background(), rec, jobID{ID: r.Job, Bare: r.Job, Box: "widget"}, controller.TicketAnswer{Job: r.Job, State: controller.TicketReserved, Host: "beta"}); err != nil || len(e.beta.startJobs) != 0 {
			t.Fatalf("startTurn = %v; started %d", err, len(e.beta.startJobs))
		}
		if confirmed {
			for range 2 { // two commands may find it at once
				if l, err := e.a.lookupJob(r.Job); err != nil || l.ticket || l.id.ID != pub.ID || l.host != "beta" {
					t.Fatalf("lookupJob = %+v, %v", l, err)
				}
				if err := e.a.recordStart(r.Job, startingJob{Job: pub.ID, Host: &host}, nil); err != nil || e.a.movedTo(pub.ID) != "" {
					t.Fatalf("recordStart = %v; the job moved to %q", err, e.a.movedTo(pub.ID))
				}
			}
			continue
		}
		if _, _, _, err := e.a.CancelAny(context.Background(), r.Job); err != nil {
			t.Fatal(err)
		}
		if e.a.notifiedBy(pub.ID) != "cancel" || e.a.notifiedBy(r.Job) != "moved" {
			t.Fatalf("%s was notified by %q, %s by %q", pub.ID, e.a.notifiedBy(pub.ID), r.Job, e.a.notifiedBy(r.Job))
		}
	}
}

// A T3 thread's run whose watcher died is started by the box job that follows it.
func TestFollowerStartsWhenTheWatcherIsGone(t *testing.T) {
	e := newLineEnv(t)
	r := e.queue(t, "")
	e.a.Thread = "thread-1"
	e.a.Spawn = func(string, string) error { return nil }
	if !e.a.startWatch(e.info(r), r.Job, r.fleetHost, false, r.throwaway, true) {
		t.Fatal("no watcher")
	}
	lease, err := e.a.acquireLease(context.Background(), r.Job, ".watch", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if e.a.starts(r.Job, false) {
		t.Fatal("a follower starts the run of a live watcher")
	}
	e.a.releaseLease(r.Job, ".watch", lease)
	e.room(t, e.beta, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if got, err := e.a.followQueuedResult(ctx, r); err != nil || got.State != stateDone || len(e.beta.startJobs) != 1 {
		t.Fatalf("follow = %+v, %v; started %d\n%s", got, err, len(e.beta.startJobs), e.out)
	}
}

// Ctrl-C while a host is asked is no success, and leaves no ticket.
func TestInterruptedWhileAHostIsAsked(t *testing.T) {
	e := newLineEnv(t)
	e.report(t, e.beta, 1) // the host itself is full
	ctx, cancel := context.WithCancel(context.Background())
	others := e.a.HTTP
	e.a.HTTP = func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.String(), "https://beta") {
			cancel()
			return nil, context.Canceled
		}
		return others(req)
	}
	r, err := e.a.Run(ctx, e.opts(""))
	if !errors.Is(err, context.Canceled) || r.Code == 0 {
		t.Fatalf("Run = %+v, %v\n%s", r, err, e.out)
	}
	if q := e.line(t); len(q) != 0 {
		t.Fatalf("line = %+v", q)
	}
}

// One request asks after every run that waits here.
func TestWaitingRunsAreAskedAfterTogether(t *testing.T) {
	e := newLineEnv(t)
	one, two := e.queue(t, ""), e.queue(t, "")
	e.a.WatchPoll = 0
	ctx := context.Background()
	for _, r := range []JobResult{one, two} {
		if ans, err := e.a.askTicket(ctx, r.Job); err != nil || ans.State != controller.TicketWaiting {
			t.Fatalf("askTicket = %+v, %v", ans, err)
		}
	}
	e.later.Add(int64(ticketPoll))
	before := len(e.requests("POST /v1/queue/check"))
	for i, r := range []JobResult{one, two} {
		if ans, err := e.a.askTicket(ctx, r.Job); err != nil || ans.Job != r.Job || ans.Position != i+1 {
			t.Fatalf("askTicket = %+v, %v", ans, err)
		}
	}
	if n := len(e.requests("POST /v1/queue/check")) - before; n != 1 {
		t.Fatalf("%d requests, want 1", n)
	}
}

// A waiting run whose worktree is gone can't start, and says so.
func TestWaitingRunWhoseWorktreeIsGone(t *testing.T) {
	e := newLineEnv(t)
	r := e.queue(t, "")
	var plan queuePlan
	if err := readJSON(e.a.statePath(r.Job, ".plan"), &plan); err != nil {
		t.Fatal(err)
	}
	plan.Repo.Top = filepath.Join(t.TempDir(), "gone")
	writeJSON(e.a.statePath(r.Job, ".plan"), plan)
	e.room(t, e.beta, 1)
	msg := e.watch(t, r)
	if !strings.Contains(msg, "left the queue without running (its snapshot can't be read from ") || len(e.line(t)) != 0 {
		t.Fatalf("pushed:\n%s", msg)
	}
}

// A host whose setup fails isn't tried again, and with no other host its error is the end.
func TestWaitingRunWhoseSetupFails(t *testing.T) {
	e := newLineEnv(t)
	r := e.queue(t, "beta")
	e.room(t, e.beta, 1)
	e.beta.preStartError = "bundle"
	msg := e.watch(t, r)
	if e.a.movedTo(r.Job) != "" || !strings.Contains(msg, "it couldn't start: beta: ") || !strings.Contains(msg, "connection reset") {
		t.Fatalf("pushed:\n%s", msg)
	}
}

func TestWaitingRunIsDroppedAfterADay(t *testing.T) {
	e := newLineEnv(t)
	r := e.queue(t, "")
	e.later.Add(int64(dash.QueueMaxAge + time.Minute))
	if msg := e.watch(t, r); !strings.Contains(msg, "left the queue without running (it waited 24h") {
		t.Fatalf("pushed:\n%s", msg)
	}
}

// A held box_run follows its run to the host it starts on and gives its end; the watcher pushes
// nothing.
func TestHeldRunFollowsItsTurn(t *testing.T) {
	e := newLineEnv(t)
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
		e.room(t, e.beta, 1)
		w := *e.a
		go func() { defer close(done); w.Watch(context.Background(), job) }()
		return nil
	}
	args, _ := json.Marshal(map[string]any{"name": "box_run", "arguments": map[string]any{
		"dir": e.dir, "command": "go test ./...", "reason": "Test a held run that waits."}})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res := callTool(ctx, e.a, args, nil)
	<-done
	text := res["content"].([]map[string]any)[0]["text"].(string)
	raw, _ := json.Marshal(res["structuredContent"])
	if !strings.Contains(string(raw), `"host":"beta"`) || !strings.Contains(string(raw), `"exitCode":0`) || !strings.Contains(text, " started on beta as job ") || !strings.Contains(text, "ran on beta") {
		t.Fatalf("held result = %s\n%s", raw, text)
	}
	if e.push.count() != 0 {
		t.Fatalf("pushed too: %q", e.push.sent)
	}
	t.Log("\n" + text)
}

// A full PC's run goes to the cloud at once, and with both full to the first with room.
func TestRunGoesFromAFullPCToTheCloud(t *testing.T) {
	srv := newFakeRunnerV1(t)
	pc := &fakeFleetHost{remote: "pc", project: mode.Project, mode: "full", keys: fullHost, queueCapable: true}
	ff := newFakeFleet(t, pc)
	ff.dashHosts["https://pc.example.com"] = pc
	a, _, errOut, repo := cloudDispatchTestApp(t, ff, []fleetHost{
		{Name: "pc", Remote: "pc", Project: mode.Project, DashboardURL: "https://pc.example.com"},
		{Name: "modal", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: srv.writeTokenFile(t, t.TempDir(), "token"), Mode: "function", Priority: -2},
	}, func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.String(), srv.endpoint()) {
			return srv.doHTTP(req)
		}
		return ff.httpDo(req)
	})
	e := &lineEnv{a: a, out: errOut, dir: repo, alpha: pc}
	e.manage(t)
	e.room(t, pc, 0)
	r, err := a.Run(context.Background(), RunOpts{Dir: repo, Cmd: []string{"go", "test"}, Reason: "Go to the cloud.", Queue: true, Wake: true})
	if err != nil || r.Host != "modal" || r.State != stateDone || srv.startHits != 1 {
		t.Fatalf("Run = %+v, %v\n%s", r, err, errOut)
	}
	id, _ := parseJobID(r.Job)
	if s := e.state(t, id.Bare); s != controller.TicketGone {
		t.Fatalf("the ended cloud job's ticket is %s", s)
	}

	srv.maxConcurrent = 0 // busy
	a.Rand = func() string { return "c3d4" }
	r, err = a.Run(context.Background(), RunOpts{Dir: repo, Cmd: []string{"go", "test"}, Reason: "Wait for the PC or Modal.", Queue: true, Wake: true})
	if err != nil || r.State != stateQueued {
		t.Fatalf("Run = %+v, %v\n%s", r, err, errOut)
	}
	srv.maxConcurrent = 4
	e.later.Add(int64(3 * time.Minute)) // the manager asks Modal again
	if msg := e.watch(t, r); srv.startHits != 2 || !strings.Contains(msg, "on modal (was "+r.Job+") ended, exit 0") {
		t.Fatalf("started on modal %d times, pushed:\n%s", srv.startHits, msg)
	}
}

func TestPruneRemovesAWaitingRunsFiles(t *testing.T) {
	e := newLineEnv(t)
	r := e.queue(t, "")
	e.a.pruneWatchRecord(r.Job)
	if e.a.exists(r.Job, ".plan") || e.a.exists(r.Job, ".ticket") {
		t.Fatal("files outlived the job's record")
	}
}

// Only the host token moves a run to the front, and the lists show the line.
func TestFrontAndListings(t *testing.T) {
	e := newLineEnv(t)
	e.a.Remote = "alpha"
	one, two := e.queue(t, ""), e.queue(t, "")
	ctx := context.Background()
	if c := run(ctx, e.a, []string{"front", two.Job}, nil); c != 1 || !strings.Contains(e.out.String(), "no host token") {
		t.Fatalf("without the host token: exit %d\n%s", c, e.out)
	}
	cfg, _ := os.UserConfigDir()
	write(t, filepath.Join(cfg, "agent-box", "controller-host-token"), "host-secret\n")
	if c := run(ctx, e.a, []string{"front", two.Job}, nil); c != 0 || !strings.Contains(e.out.String(), "job "+two.Job+" is 1st in line") {
		t.Fatalf("exit %d\n%s", c, e.out)
	}
	if q := e.line(t); len(q) != 2 || q[0].Job != two.Job || q[1].Job != one.Job {
		t.Fatalf("line = %+v", q)
	}
	if c := run(ctx, e.a, []string{"front", "widget.20261126-120000-ffff"}, nil); c != 1 || !strings.Contains(e.out.String(), "isn't waiting in the fleet's queue") {
		t.Fatalf("exit %d\n%s", c, e.out)
	}
	e.out.Reset()
	if c := run(ctx, e.a, []string{"jobs"}, nil); c != 0 || strings.Count(e.out.String(), "queued") != 2 || !strings.Contains(e.out.String(), one.Job) {
		t.Fatalf("exit %d\n%s", c, e.out)
	}
	e.out.Reset()
	if c := run(ctx, e.a, []string{"status"}, nil); c != exitPaused || !strings.Contains(e.out.String(), "fleet queue: 2 waiting") {
		t.Fatalf("exit %d\n%s", c, e.out)
	}
}

// A run that only the PC can take waits in the PC's queue, with its place in the fleet's (#850).
func TestRunForOneHostWaitsThere(t *testing.T) {
	e := newLineEnv(t)
	e.a.Remote = "alpha"
	e.alpha.queueTicket = true
	ctx := context.Background()
	first := e.queue(t, "") // may use any host, so it waits here
	o := e.opts("alpha")
	o.Keep, o.KeepFor = []string{"out"}, time.Hour
	r, err := e.a.Run(ctx, o)
	if err != nil || r.State != stateQueued || r.Host != "alpha" || r.fleetHost == nil || len(e.alpha.enqueued) != 1 {
		t.Fatalf("Run = %+v, %v\n%s", r, err, e.out)
	}
	if q := e.alpha.enqueued[0]; !slices.Equal(q.Keep, o.Keep) || !strings.Contains(string(q.Meta), `"keepSec":3600`) {
		t.Errorf("sent keep %q, meta %s", q.Keep, q.Meta)
	}
	ticket := e.alpha.enqueued[0].Ticket
	if q := e.line(t); len(q) != 2 || q[0].Job != first.Job || q[1].Job != ticket {
		t.Fatalf("line = %+v, want %s then %s", q, first.Job, ticket)
	}
	if e.a.isTicket(ticket) || e.a.isTicket(r.Job) {
		t.Error("this computer still follows the ticket")
	}
	if !strings.Contains(e.out.String(), "even while this computer is closed") {
		t.Errorf("output:\n%s", e.out)
	}

	id, err := parseJobID(r.Job)
	if err != nil {
		t.Fatal(err)
	}
	at := jobStart(id.Bare)
	_, ref, _ := strings.Cut(id.Bare, ".")
	e.alpha.queuedJobs = []dash.Job{{ID: ref, Box: id.Box, State: dash.JobQueued, StartedAt: at, QueuedAt: &at, Ticket: ticket}}
	jobs, err := e.a.listJobs(ctx, "")
	if err != nil || len(jobs) != 2 {
		t.Errorf("jobs = %+v, %v, want each run once", jobs, err)
	}
	cfg, _ := os.UserConfigDir()
	write(t, filepath.Join(cfg, "agent-box", "controller-host-token"), "host-secret\n")
	if err := e.a.front(ctx, r.Job); err != nil {
		t.Fatal(err)
	}
	if q := e.line(t); q[0].Job != ticket || !q[0].Front {
		t.Errorf("line = %+v, want %s first", q, ticket)
	}
}

// In My PC the repo's box is frozen, so the run gets one of its own.
func TestRunForAPCInMyPCWaitsThere(t *testing.T) {
	e := newLineEnv(t)
	e.alpha.queueTicket, e.alpha.mode = true, "mypc"
	r, err := e.a.Run(context.Background(), e.opts("alpha"))
	if err != nil || r.State != stateQueued || len(e.alpha.enqueued) != 1 || !e.alpha.enqueued[0].New || e.alpha.enqueued[0].Ticket == "" {
		t.Fatalf("Run = %+v, %v; sent %+v\n%s", r, err, e.alpha.enqueued, e.out)
	}
}

func TestRunItsHostCantHoldWaitsHere(t *testing.T) {
	for name, set := range map[string]func(*fakeFleetHost){
		"an older boxd":  func(h *fakeFleetHost) { h.queueTicket = false },
		"no space there": func(h *fakeFleetHost) { h.queueHTTPCode = http.StatusInsufficientStorage },
	} {
		t.Run(name, func(t *testing.T) {
			e := newLineEnv(t)
			e.alpha.queueTicket = true
			set(e.alpha)
			if r := e.queue(t, "alpha"); e.state(t, r.Job) != controller.TicketWaiting {
				t.Errorf("job %s is %s", r.Job, e.state(t, r.Job))
			}
		})
	}
}

// The host may have the run though its answer was lost. Its ticket is dropped, so the host drops it.
func TestLostAnswerDropsTheTicket(t *testing.T) {
	e := newLineEnv(t)
	e.alpha.queueTicket, e.alpha.loseQueueReply = true, true
	r, err := e.a.Run(context.Background(), e.opts("alpha"))
	if err == nil || !strings.Contains(err.Error(), "could not be confirmed") {
		t.Fatalf("Run = %+v, %v", r, err)
	}
	if got := e.state(t, e.alpha.enqueued[0].Ticket); got != controller.TicketGone {
		t.Errorf("the ticket is %s", got)
	}
}
