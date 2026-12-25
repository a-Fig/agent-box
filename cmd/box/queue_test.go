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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

// fakeBoxd answers box's queue requests (App.HTTP).
type fakeBoxd struct {
	t      *testing.T
	mu     sync.Mutex
	calls  []string
	req    dash.QueueRequest
	bundle []byte
	code   int // POST /api/queue's status; 0 is 201
	reply  dash.QueueReply
	views  []dash.Job // GET /api/queue/{job} answers in turn; the last repeats
	gone   bool       // GET answers 404
	cancel int        // POST .../cancel's status; 0 is 204
	// goneAfter, when set, makes the job gone once that many GETs have answered:
	// a test waits on what the watcher saw, not on time (#350).
	goneAfter int
	state     *dash.State // GET /api/state's answer; nil is 404
}

func (b *fakeBoxd) do(req *http.Request) (*http.Response, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, req.Method+" "+req.URL.Host+req.URL.Path)
	rec := httptest.NewRecorder()
	if req.Header.Get(dash.ControlHeader) != "1" {
		b.t.Errorf("%s %s without %s", req.Method, req.URL.Path, dash.ControlHeader)
	}
	switch {
	case req.Method == "POST" && req.URL.Path == "/api/queue":
		mr, err := req.MultipartReader()
		if err != nil {
			b.t.Fatal(err)
		}
		p, _ := mr.NextPart()
		if p.FormName() != "request" || json.NewDecoder(p).Decode(&b.req) != nil {
			b.t.Fatalf("first part %q", p.FormName())
		}
		p, _ = mr.NextPart()
		b.bundle, err = io.ReadAll(p)
		if err != nil {
			b.t.Fatal(err)
		}
		if b.code != 0 {
			rec.WriteHeader(b.code)
			json.NewEncoder(rec).Encode(dash.ErrorBody{Error: "the queue is full", Code: dash.CodeQueueFull})
			break
		}
		rec.WriteHeader(201)
		json.NewEncoder(rec).Encode(b.reply)
	case req.Method == "GET" && req.URL.Path == "/api/state" && b.state != nil:
		json.NewEncoder(rec).Encode(b.state)
	case req.Method == "GET" && strings.HasPrefix(req.URL.Path, "/api/queue/"):
		if b.gone || len(b.views) == 0 {
			rec.WriteHeader(404)
			break
		}
		v := b.views[0]
		if len(b.views) > 1 {
			b.views = b.views[1:]
		}
		json.NewEncoder(rec).Encode(v)
		if b.goneAfter > 0 {
			if b.goneAfter--; b.goneAfter == 0 {
				b.gone = true
			}
		}
	case req.Method == "POST" && strings.HasSuffix(req.URL.Path, "/cancel"):
		// boxd's control() middleware takes only JSON bodies (#132).
		if !strings.HasPrefix(req.Header.Get("Content-Type"), "application/json") || req.Header.Get(dash.ControlHeader) != "1" {
			rec.WriteHeader(400)
			json.NewEncoder(rec).Encode(dash.ErrorBody{Error: "the body must be JSON", Code: dash.CodeBadRequest})
			break
		}
		if b.cancel == 0 {
			b.cancel = 204
		}
		rec.WriteHeader(b.cancel)
	default:
		rec.WriteHeader(404)
	}
	return rec.Result(), nil
}

func (b *fakeBoxd) callList() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Join(b.calls, "\n")
}

const queuedJobName = "my-repo-ab12.20261123-120000-cd34"

func newQueueEnv(t *testing.T, f *fakePC) (pushEnv, *fakeBoxd) {
	f.t, f.remotes = t, testRemotes
	e := newPushEnv(t, f, "thread-1")
	b := &fakeBoxd{t: t, reply: dash.QueueReply{Job: queuedJobName, Position: 2, Why: dash.RefusedFull}}
	e.a.HTTP = b.do
	return e, b
}

func TestRunWithNoRoomIsQueued(t *testing.T) {
	e, b := newQueueEnv(t, &fakePC{refuse: memoryRefusal})
	text, st := e.call(t, "box_run", e.runArgs(map[string]any{"new": true, "timeout": "90s", "env": map[string]string{"CI": "1"}}, "go test ./..."))
	if st["state"] != "queued" || st["job"] != queuedJobName || st["position"] != 2.0 || st["why"] != "full" ||
		st["push"] != true || st["exitCode"] != nil {
		t.Fatalf("structured = %v\n%s", st, text)
	}
	if !strings.HasPrefix(text, "job "+queuedJobName+" on box my-repo-ab12: queued, 2nd in line, waiting for room, push: true") {
		t.Errorf("text = %q", text)
	}
	if tail, _ := st["tail"].(string); !strings.Contains(tail, "it starts on a new box, my-repo-ab12, when it can") {
		t.Errorf("the tail doesn't say which box the job will be on (#89): %q", tail)
	} else if strings.Contains(tail, "launching my-repo-") {
		t.Errorf("the tail names a box that never exists (#143): %q", tail)
	}
	r := b.req
	if !r.New || r.Box != "my-repo" || r.Checkout != "my-repo" || r.Size != "medium" || r.Timeout != 90 ||
		r.Env["CI"] != "1" || len(r.Command) != 1 || r.Command[0] != "go test ./..." || r.Ref == "" || len(b.bundle) == 0 {
		t.Errorf("request = %+v, bundle %d bytes", r, len(b.bundle))
	}
	var meta jobMeta
	if json.Unmarshal(r.Meta, &meta) != nil || meta.Reason == "" || meta.Command != "go test ./..." {
		t.Errorf("meta = %s", r.Meta)
	}
	if !strings.Contains(b.callList(), "POST agent-box.example.ts.net/api/queue") {
		t.Errorf("calls %s", b.callList())
	}
	var rec jobRecord
	if len(*e.spawns) != 1 || readJSON(e.a.statePath(queuedJobName, ".json"), &rec) != nil || !rec.Queued || !rec.New {
		t.Errorf("watcher %v, record %+v", *e.spawns, rec)
	}
}

func TestRunsThatAreNotQueued(t *testing.T) {
	for name, c := range map[string]struct {
		f     *fakePC
		extra map[string]any
		code  int
	}{
		"queue false":  {&fakePC{refuse: memoryRefusal}, map[string]any{"queue": false}, 0},
		"user":         {&fakePC{refuse: memoryRefusal}, map[string]any{"user": true}, 0},
		"push false":   {&fakePC{refuse: memoryRefusal}, map[string]any{"push": false}, 0},
		"gpu in mypc":  {&fakePC{mode: "mypc"}, map[string]any{"gpu": true}, 0},
		"unreachable":  {&fakePC{listErr: true}, nil, 0},
		"queue full":   {&fakePC{refuse: memoryRefusal}, nil, 507},
		"boxd refuses": {&fakePC{mode: "mypc"}, map[string]any{"gpu": true}, 409},
	} {
		t.Run(name, func(t *testing.T) {
			e, b := newQueueEnv(t, c.f)
			b.code = c.code
			text, st := e.call(t, "box_run", e.runArgs(c.extra, "true"))
			if st["state"] != "refused" || st["exitCode"] != 75.0 || len(*e.spawns) != 0 {
				t.Fatalf("structured = %v\n%s", st, text)
			}
			posted := strings.Contains(b.callList(), "/api/queue")
			if posted != (c.code != 0 && name != "boxd refuses") {
				t.Errorf("queue posts: %s", b.callList())
			}
			if name == "user" && !strings.Contains(text, "can't queue a run as ubuntu") {
				t.Errorf("a user run doesn't say why it wasn't queued: %q", text)
			}
			if c.code == 507 && !strings.Contains(text, "not queued: boxd didn't queue the run: the queue is full") {
				t.Errorf("text = %q", text)
			}
		})
	}
}

// A user run queues on a boxd that says it carries the flag, and the request
// asks for ubuntu; a boxd that doesn't say so (an older one, which would run
// it as root) isn't sent it, and the run is refused (#317).
func TestUserRunQueuesOnlyOnABoxdThatCarriesIt(t *testing.T) {
	for _, carries := range []bool{true, false} {
		e, b := newQueueEnv(t, &fakePC{refuse: memoryRefusal})
		b.state = &dash.State{Jobs: []dash.Job{}, Queue: true, QueueUser: carries}
		text, st := e.call(t, "box_run", e.runArgs(map[string]any{"user": true}, "go test ./..."))
		posted := strings.Contains(b.callList(), "POST agent-box.example.ts.net/api/queue")
		if !carries {
			if st["state"] != "refused" || posted || !strings.Contains(text, "can't queue a run as ubuntu") {
				t.Errorf("older boxd: structured = %v, calls %s\n%s", st, b.callList(), text)
			}
			continue
		}
		if st["state"] != "queued" || !posted || !b.req.User {
			t.Errorf("structured = %v, request %+v\n%s", st, b.req, text)
		}
		var meta jobMeta
		if json.Unmarshal(b.req.Meta, &meta) != nil || !meta.User {
			t.Errorf("meta = %s", b.req.Meta)
		}
	}
}

// A queued run leaves out the commits in the repo's shared history when boxd can fetch them and a
// box is running to look there; else it sends them all (#723).
func TestQueueSendsOnlyMissingCommits(t *testing.T) {
	bash := gitBash(t)
	oldRoot, oldMin := jobrun.HistoryRoot, jobrun.HistoryMin
	defer func() { jobrun.HistoryRoot, jobrun.HistoryMin = oldRoot, oldMin }()
	jobrun.HistoryMin = 0
	for _, tc := range []struct {
		name                string
		carries, saved, out bool
		status              string
	}{
		{"commits in the shared history", true, true, true, "Running"},
		{"an older boxd", false, true, false, "Running"},
		{"no shared history", true, false, false, "Running"},
		{"no running box", true, true, false, "Frozen"},
	} {
		jobrun.HistoryRoot = filepath.ToSlash(t.TempDir())
		e, b := newQueueEnv(t, &fakePC{refuse: memoryRefusal, bash: bash, insts: []instance{{Name: "other", Status: tc.status}}})
		b.state = &dash.State{Jobs: []dash.Job{}, Queue: true, QueueHistory: tc.carries}
		gitT(t, e.repo, "remote", "add", "origin", "https://example.com/my-repo.git")
		rp, err := openRepo(context.Background(), execRunner{}, e.repo)
		if err != nil {
			t.Fatal(err)
		}
		history := jobrun.HistoryDir(rp.OriginKey)
		if tc.saved {
			gitT(t, e.repo, "init", "-q", "--bare", history)
			gitT(t, e.repo, "push", "-q", history, "HEAD:refs/heads/x")
		}
		text, st := e.call(t, "box_run", e.runArgs(map[string]any{"new": true}, "go test ./..."))
		if st["state"] != "queued" || b.req.HistoryKey != rp.OriginKey {
			t.Errorf("%s: structured = %v, request %+v\n%s", tc.name, st, b.req, text)
		}
		// A bundle's header names each commit it leaves out on a line that starts with "-".
		if header, _, _ := bytes.Cut(b.bundle, []byte("\n\n")); bytes.Contains(header, []byte("\n-")) != tc.out {
			t.Errorf("%s: leaves commits out = %v, header %q", tc.name, !tc.out, header)
		}
	}
}

// A run turned away by My PC waits for a throwaway: the repo's box wasn't
// checked, and the tray may stop it while it is frozen.
func TestQueuedRunInMyPCIsQueued(t *testing.T) {
	e, b := newQueueEnv(t, &fakePC{mode: "mypc"})
	b.reply.Why = dash.RefusedMyPC
	_, st := e.call(t, "box_run", e.runArgs(map[string]any{"size": "large"}, "true"))
	if st["state"] != "queued" || st["why"] != "mypc" || !b.req.New || b.req.Box != "my-repo" || b.req.Size != "large" {
		t.Fatalf("structured = %v, request %+v", st, b.req)
	}
}

// A job boxd had queued that leaves the queue with no box (cancelled from
// the page) never ran, and is pushed as such.
func TestWatchReportsAJobTakenOffTheQueue(t *testing.T) {
	e, b := newQueueEnv(t, &fakePC{scriptRC: 3})
	queued := time.Date(2026, 11, 23, 11, 55, 0, 0, time.UTC)
	b.views = []dash.Job{{State: dash.JobQueued, QueuedAt: &queued, StartedAt: queued, Position: 1, Why: dash.RefusedFull}}
	writeJSON(e.a.statePath(queuedJobName, ".json"), jobRecord{Job: queuedJobName, Thread: "thread-1", Queued: true})
	// The watcher sees the job queued once, then gone. It used to go after
	// 50ms, which a slow Windows runner could pass before the watcher's first
	// look, so the job read as lost (#350).
	b.goneAfter = 1
	if err := e.a.Watch(context.Background(), queuedJobName); err != nil {
		t.Fatal(err)
	}
	if e.push.count() != 1 || !strings.Contains(e.push.sent[0].msg, "left the queue without running") {
		t.Fatalf("pushed %+v", e.push.sent)
	}
}

// A job that ran and ended while nobody watched gets boxd's result, though
// its kept box is gone: the watcher looks there for the timing line (#255),
// finds nothing and keeps boxd's code and tail.
func TestWatchTakesAQueuedJobsEndFromBoxd(t *testing.T) {
	e, b := newQueueEnv(t, &fakePC{})
	queued := time.Date(2026, 11, 23, 11, 0, 0, 0, time.UTC)
	started, ended, exit := queued.Add(10*time.Minute), queued.Add(25*time.Minute), 3
	b.views = []dash.Job{{State: dash.JobDone, QueuedAt: &queued, StartedAt: started, EndedAt: &ended, Exit: &exit, Tail: "a\nFAIL b\n"}}
	writeJSON(e.a.statePath(queuedJobName, ".json"), jobRecord{Job: queuedJobName, Thread: "thread-1", Queued: true})
	if err := e.a.Watch(context.Background(), queuedJobName); err != nil {
		t.Fatal(err)
	}
	if e.push.count() != 1 || !strings.Contains(e.push.sent[0].msg, "ended, exit 3, after 15m00s") || !strings.Contains(e.push.sent[0].msg, "FAIL b") {
		t.Fatalf("pushed %+v", e.push.sent)
	}
}

// A queued job that ended between two looks, its kept box still there: the
// push takes the code from boxd and the timing line from the box (#255).
func TestWatchTakesAQueuedJobsTimingFromItsKeptBox(t *testing.T) {
	f := &fakePC{}
	e, b := newQueueEnv(t, f)
	queued := time.Date(2026, 11, 23, 11, 0, 0, 0, time.UTC)
	started, ended, exit := queued.Add(10*time.Minute), queued.Add(25*time.Minute), 0
	b.views = []dash.Job{{Box: "my-repo-ab12", State: dash.JobDone, QueuedAt: &queued, StartedAt: started, EndedAt: &ended, Exit: &exit, Tail: "ok\n"}}
	writeJSON(e.a.statePath(queuedJobName, ".json"), jobRecord{Job: queuedJobName, Thread: "thread-1", Reason: "r", Command: "true", Queued: true, New: true})
	f.insts = []instance{{Name: "my-repo-ab12", Status: "Running", Config: map[string]string{throwawayKey: "true"}}}
	f.log, f.exit, f.times = "ok\n", "0\n", "0 1000 2000"
	if err := e.a.Watch(context.Background(), queuedJobName); err != nil {
		t.Fatal(err)
	}
	if e.push.count() != 1 {
		t.Fatalf("pushed %+v", e.push.sent)
	}
	if msg := e.push.sent[0].msg; !strings.Contains(msg, "ended, exit 0, after 15m00s") || !strings.Contains(msg, "took at least 2s: box ? · sync ? · command 2s") {
		t.Fatalf("push = %q", msg)
	}
}

// The watcher follows a queued job through the queue: one nudge at 20
// minutes, then the box once it starts.
func TestWatchFollowsAQueuedJob(t *testing.T) {
	f := &fakePC{}
	e, b := newQueueEnv(t, f)
	queued := time.Date(2026, 11, 23, 11, 30, 0, 0, time.UTC) // 30 minutes before the test clock
	started := queued.Add(31 * time.Minute)
	b.views = []dash.Job{
		{Box: "my-repo-ab12", State: dash.JobQueued, QueuedAt: &queued, StartedAt: queued, Position: 1, Why: dash.RefusedFull},
		{Box: "my-repo-ab12", State: dash.JobQueued, QueuedAt: &queued, StartedAt: queued, Position: 1, Why: dash.RefusedFull},
		{Box: "my-repo-ab12", State: dash.JobRunning, QueuedAt: &queued, StartedAt: started},
	}
	writeJSON(e.a.statePath(queuedJobName, ".json"), jobRecord{Job: queuedJobName, Thread: "thread-1", Reason: "r", Command: "true", Queued: true, New: true})
	f.insts = []instance{{Name: "my-repo-ab12", Status: "Running", Config: map[string]string{throwawayKey: "true"}}}
	f.log, f.exit = "ok\n", "0\n"
	if err := e.a.Watch(context.Background(), queuedJobName); err != nil {
		t.Fatal(err)
	}
	if e.push.count() != 2 {
		t.Fatalf("pushed %d: %+v", e.push.count(), e.push.sent)
	}
	nudge, end := e.push.sent[0].msg, e.push.sent[1].msg
	if !strings.Contains(nudge, "box: job "+queuedJobName+" still queued after 30m00s (waiting for room). It runs when there is room; box_cancel takes it off the queue.") {
		t.Errorf("nudge = %q", nudge)
	}
	if !strings.Contains(end, "box: job "+queuedJobName+" ended, exit 0") {
		t.Errorf("end = %q", end)
	}
}

func TestWatchReportsADroppedJob(t *testing.T) {
	e, b := newQueueEnv(t, &fakePC{})
	queued := time.Date(2026, 11, 22, 11, 0, 0, 0, time.UTC)
	ended := queued.Add(24 * time.Hour)
	b.views = []dash.Job{{State: dash.JobLost, QueuedAt: &queued, StartedAt: queued, EndedAt: &ended}}
	writeJSON(e.a.statePath(queuedJobName, ".json"), jobRecord{Job: queuedJobName, Thread: "thread-1", Reason: "r", Command: "true", Queued: true})
	if err := e.a.Watch(context.Background(), queuedJobName); err != nil {
		t.Fatal(err)
	}
	if e.push.count() != 1 || !strings.Contains(e.push.sent[0].msg, "left the queue without running") {
		t.Fatalf("pushed %+v", e.push.sent)
	}
}

func TestCancelAQueuedJob(t *testing.T) {
	e, b := newQueueEnv(t, &fakePC{insts: []instance{{Name: "my-repo-ab12", Status: "Running", Config: map[string]string{throwawayKey: "true"}}}})
	writeJSON(e.a.statePath(queuedJobName, ".json"), jobRecord{Job: queuedJobName, Thread: "thread-1", Queued: true})
	text, st := e.call(t, "box_cancel", map[string]any{"id": queuedJobName})
	if !strings.Contains(text, "removed "+queuedJobName+" from the queue") || st["cancelled"] != true ||
		!e.a.exists(queuedJobName, ".notified") || strings.Contains(e.f.callList(), "exec") {
		t.Fatalf("%q %v, incus calls %q", text, st, e.f.callList())
	}
	if !strings.Contains(b.callList(), "POST agent-box.example.ts.net/api/queue/"+queuedJobName+"/cancel") {
		t.Errorf("calls %s", b.callList())
	}

	// Once it has started, box_cancel stops it in its box.
	b.cancel = 409
	e.f.script = "cancelled 130\n"
	text, _ = e.call(t, "box_cancel", map[string]any{"id": queuedJobName})
	if !strings.Contains(text, "cancelled "+queuedJobName+" (exit 130)") || !strings.Contains(e.f.callList(), "exec") {
		t.Errorf("%q, calls %q", text, e.f.callList())
	}
}

func TestBoxJobOnAQueuedJob(t *testing.T) {
	e, b := newQueueEnv(t, &fakePC{})
	queued := time.Date(2026, 11, 23, 11, 50, 0, 0, time.UTC)
	b.views = []dash.Job{{Box: "my-repo-ab12", State: dash.JobQueued, QueuedAt: &queued, StartedAt: queued, Position: 3, Why: dash.RefusedGPUBusy}}
	writeJSON(e.a.statePath(queuedJobName, ".json"), jobRecord{Job: queuedJobName, Thread: "thread-1", Queued: true})
	text, st := e.call(t, "box_job", map[string]any{"id": queuedJobName})
	if st["state"] != "queued" || st["position"] != 3.0 || !strings.Contains(text, "queued, 3rd in line, waiting for the GPU") {
		t.Fatalf("%q %v", text, st)
	}
}

func TestKeptThrowawaysGiveWayToALaunch(t *testing.T) {
	soon := "2026-11-23T12:20:00Z" // within the keep window of the test clock's 12:00
	f := &fakePC{t: t, refuse: memoryRefusal, kept: map[string]bool{"old-0001": true, "fresh-0002": false},
		insts: []instance{
			{Name: "old-0001", Status: "Running", Config: map[string]string{throwawayKey: "true", expiresKey: soon}},
			{Name: "fresh-0002", Status: "Running", Config: map[string]string{throwawayKey: "true", expiresKey: soon}},
			{Name: "far-0003", Status: "Running", Config: map[string]string{throwawayKey: "true", expiresKey: "2026-11-23T14:00:00Z"}},
		}}
	f.refuseOnce = true
	a, out := testApp(f)
	a.dashboardURL = "https://fixture.example.com"
	a.HTTP = func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/boxes/old-0001/evict-kept" {
			t.Fatalf("boxd was asked for %s", r.URL.Path)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.insts = f.insts[1:]
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	}
	if err := a.launch(context.Background(), "new-1", time.Hour, true, mustSize(t, "small")); err != nil {
		t.Fatalf("launch: %v\n%s", err, out)
	}
	if names := f.names(); strings.Contains(names, "old-0001") || !strings.Contains(names, "fresh-0002") || !strings.Contains(names, "far-0003") {
		t.Errorf("boxes left: %s (calls %s)", names, f.callList())
	}
	if calls := f.callList(); calls != "launch list list exec exec project project project project launch" {
		t.Errorf("calls: %s", calls)
	}
	if !strings.Contains(out.String(), "box: deleted old-0001, kept after its job, to make room") {
		t.Errorf("output %q", out)
	}
}

// A kept throwaway a person extended isn't kept for room: it is held (#198).
func TestHeldThrowawayIsntTakenForRoom(t *testing.T) {
	soon := "2026-11-23T12:20:00Z"
	f := &fakePC{t: t, kept: map[string]bool{"held-0001": true}, insts: []instance{
		{Name: "held-0001", Status: "Running", Config: map[string]string{throwawayKey: "true", expiresKey: soon, mode.HoldKey: soon}},
	}}
	a, _ := testApp(f)
	if kept := a.keptThrowaways(context.Background(), f.insts); len(kept) != 0 {
		t.Errorf("kept = %v", kept)
	}
}

// A launch that deleting every kept throwaway still couldn't fit leaves them
// alone, for their own box pull (#87).
func TestKeptThrowawaysStayWhenTheyCantMakeRoom(t *testing.T) {
	soon := "2026-11-23T12:20:00Z"
	f := &fakePC{t: t, refuse: memoryRefusal, kept: map[string]bool{"old-0001": true},
		project: map[string]string{"limits.memory": "24GiB"},
		insts: []instance{
			{Name: "old-0001", Status: "Running", Config: map[string]string{throwawayKey: "true", expiresKey: soon, "user.box.size": "small", "limits.memory": "2GiB"}},
			{Name: "busy-0002", Status: "Running", Config: map[string]string{"user.box.size": "large", "limits.memory": "20GiB"}},
		}}
	a, out := testApp(f)
	if err := a.launch(context.Background(), "new-1", time.Hour, true, mustSize(t, "large")); !isNoRoom(err) {
		t.Fatalf("launch: %v\n%s", err, out)
	}
	if !strings.Contains(f.names(), "old-0001") || !strings.Contains(out.String(), "wouldn't make room for a large box; leaving them") {
		t.Errorf("boxes %s, output %q", f.names(), out)
	}
}

// A launch short of room deletes an idle repo box once no kept throwaway is
// left, and says so (#187).
func TestIdleRepoBoxGivesWayToALaunch(t *testing.T) {
	idle := "2026-11-23T13:30:00Z" // within idleTTL of the test clock's 12:00
	f := &fakePC{t: t, refuse: memoryRefusal, refuseOnce: true, kept: map[string]bool{"murmur": true},
		insts: []instance{{Name: "murmur", Status: "Running", Config: map[string]string{expiresKey: idle}}}}
	a, out := testApp(f)
	if err := a.launch(context.Background(), "new-1", time.Hour, true, mustSize(t, "small")); err != nil {
		t.Fatalf("launch: %v\n%s", err, out)
	}
	if strings.Contains(f.names(), "murmur") || !strings.Contains(out.String(), "box: deleted idle box murmur to make room") {
		t.Errorf("boxes %s, output %q", f.names(), out)
	}
}

// A repo box boxd stopped for idling gives way like a running idle one: its
// marker stands in for the job check a stopped box can't answer.
func TestCooledRepoBoxGivesWayToALaunch(t *testing.T) {
	f := &fakePC{t: t, refuse: memoryRefusal, refuseOnce: true, insts: []instance{{Name: "murmur", Status: "Stopped",
		Config: map[string]string{expiresKey: "2026-11-23T13:30:00Z", jobrun.ThrowawayStopKey: jobrun.ThrowawayStopped}}}}
	a, out := testApp(f)
	if err := a.launch(context.Background(), "new-1", time.Hour, true, mustSize(t, "small")); err != nil {
		t.Fatalf("launch: %v\n%s", err, out)
	}
	if strings.Contains(f.names(), "murmur") || !strings.Contains(out.String(), "box: deleted idle box murmur to make room") {
		t.Errorf("boxes %s, output %q", f.names(), out)
	}
}

// An idle repo box found busy or held when it is read again, just before the
// delete, is left: box run started a job there, or a person extended it,
// while the launch looked (#187).
func TestIdleRepoBoxRecheckedBeforeDelete(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(f *fakePC)
		probe  int
	}{
		{"job started", func(f *fakePC) { f.kept["murmur"] = false }, 1},
		{"held", func(f *fakePC) { f.insts[0].Config[mode.HoldKey] = "2026-11-23T15:00:00Z" }, 1},
		{"expiry set by a job", func(f *fakePC) { f.insts[0].Config[expiresKey] = "2026-11-24T12:00:00Z" }, 1},
		{"setup with a shortened legacy deadline", func(f *fakePC) {
			f.insts[0].Config[jobrun.SetupKey] = "murmur.20261123-120000-0001 2026-11-23T12:10:00Z"
			f.insts[0].Config[expiresKey] = "2026-11-23T14:00:00Z"
		}, 2},
	} {
		f := &fakePC{t: t, refuse: memoryRefusal, kept: map[string]bool{"murmur": true},
			insts: []instance{{Name: "murmur", Status: "Running", Config: map[string]string{expiresKey: "2026-11-23T13:30:00Z"}}}}
		checks := 0
		f.afterKept = func(string) {
			checks++
			if checks == tc.probe {
				tc.change(f)
			}
		}
		a, out := testApp(f)
		if err := a.launch(context.Background(), "new-1", time.Hour, true, mustSize(t, "small")); !isNoRoom(err) {
			t.Fatalf("%s: launch: %v\n%s", tc.name, err, out)
		}
		if !strings.Contains(f.names(), "murmur") || strings.Contains(f.callList(), "delete") {
			t.Errorf("%s: boxes %s, calls %s", tc.name, f.names(), f.callList())
		}
	}
}

// Only idle repo boxes are spare, kept throwaways first and then the longest
// idle: never one held (an extend or box new --ttl), one with a job running
// (keptScript says so), or one whose expiry a job has set (#187).
func TestIdleRepoBoxes(t *testing.T) {
	cfg := func(exp string, kv ...string) map[string]string {
		c := map[string]string{expiresKey: exp}
		for i := 0; i+1 < len(kv); i += 2 {
			c[kv[i]] = kv[i+1]
		}
		return c
	}
	f := &fakePC{t: t, kept: map[string]bool{"newer": true, "older": true, "held": true, "job-24h": true, "old-0001": true, "setup": true, "stopping": true},
		insts: []instance{
			{Name: "newer", Status: "Running", Config: cfg("2026-11-23T13:50:00Z")},
			{Name: "older", Status: "Running", Config: cfg("2026-11-23T12:30:00Z")},
			{Name: "held", Status: "Running", Config: cfg("2026-11-23T13:00:00Z", mode.HoldKey, "2026-11-23T13:00:00Z")},
			{Name: "busy", Status: "Running", Config: cfg("2026-11-23T13:00:00Z")}, // a job runs: not kept
			{Name: "job-24h", Status: "Running", Config: cfg("2026-11-24T12:00:00Z")},
			{Name: "setup", Status: "Running", Config: cfg("2026-11-23T14:00:00Z", jobrun.SetupKey, "setup.20261123-120000-0001 2026-11-23T12:10:00Z")},
			{Name: "frozen", Status: "Frozen", Config: cfg("2026-11-23T13:00:00Z")},
			{Name: "old-0001", Status: "Running", Config: cfg("2026-11-23T12:20:00Z", throwawayKey, "true")},
			// boxd stopped it for idling and marked it so; an unmarked stopped box may be mid-launch.
			{Name: "cooled", Status: "Stopped", Config: cfg("2026-11-23T13:10:00Z", jobrun.ThrowawayStopKey, jobrun.ThrowawayStopped)},
			{Name: "stopped", Status: "Stopped", Config: cfg("2026-11-23T13:10:00Z")},
			// boxd is stopping it for idling. It is as idle as cooled, and Incus deletes it once it stops.
			{Name: "stopping", Status: "Running", Config: cfg("2026-11-23T13:10:00Z", jobrun.ThrowawayStopKey, "uid 2026-11-23T12:00:00Z nonce")},
		}}
	a, _ := testApp(f)
	var names []string
	for _, in := range a.spareBoxes(context.Background(), f.insts) {
		names = append(names, in.Name)
	}
	if got := strings.Join(names, " "); got != "old-0001 older cooled stopping newer" {
		t.Errorf("spare = %q", got)
	}
}

// A kept throwaway whose job ended under jobrun.PullGrace ago is left for its agent's box
// pull, while the idle repo box can still go; once the grace passes, it is spare too (#309).
func TestJustEndedThrowawayWaitsOutPullGrace(t *testing.T) {
	f := &fakePC{t: t, kept: map[string]bool{"done-0001": true, "just-0002": true, "murmur": true}, insts: []instance{
		{Name: "done-0001", Status: "Running", Config: map[string]string{throwawayKey: "true", expiresKey: "2026-11-23T12:20:00Z"}},
		{Name: "just-0002", Status: "Running", Config: map[string]string{throwawayKey: "true", expiresKey: "2026-11-23T12:29:00Z"}},
		{Name: "murmur", Status: "Running", Config: map[string]string{expiresKey: "2026-11-23T13:30:00Z"}},
	}}
	a, _ := testApp(f)
	spare := func() string {
		var names []string
		for _, in := range a.spareBoxes(context.Background(), f.insts) {
			names = append(names, in.Name)
		}
		return strings.Join(names, " ")
	}
	if got := spare(); got != "done-0001 murmur" {
		t.Errorf("in the grace: spare = %q, want done-0001 murmur", got)
	}
	a.Now = func() time.Time { return time.Date(2026, 11, 23, 12, 3, 0, 0, time.UTC) }
	if got := spare(); got != "done-0001 just-0002 murmur" {
		t.Errorf("after the grace: spare = %q", got)
	}
}

// Idle repo boxes that together still couldn't make room are all left (#187).
func TestIdleRepoBoxesStayWhenTheyCantMakeRoom(t *testing.T) {
	idle := "2026-11-23T13:30:00Z"
	f := &fakePC{t: t, refuse: memoryRefusal, kept: map[string]bool{"murmur": true, "old-0001": true},
		project: map[string]string{"limits.memory": "24GiB"},
		insts: []instance{
			{Name: "old-0001", Status: "Running", Config: map[string]string{throwawayKey: "true", expiresKey: "2026-11-23T12:20:00Z", "user.box.size": "small", "limits.memory": "2GiB"}},
			{Name: "murmur", Status: "Running", Config: map[string]string{expiresKey: idle, "user.box.size": "small", "limits.memory": "2GiB"}},
			{Name: "busy-0002", Status: "Running", Config: map[string]string{"user.box.size": "large", "limits.memory": "20GiB"}},
		}}
	a, out := testApp(f)
	if err := a.launch(context.Background(), "new-1", time.Hour, true, mustSize(t, "large")); !isNoRoom(err) {
		t.Fatalf("launch: %v\n%s", err, out)
	}
	if !strings.Contains(f.names(), "murmur") || !strings.Contains(f.names(), "old-0001") ||
		!strings.Contains(out.String(), "deleting the 2 kept throwaways and idle boxes wouldn't make room for a large box; leaving them") {
		t.Errorf("boxes %s, output %q", f.names(), out)
	}
}

// A delete another launch got to first is no failure (#87).
func TestIsGone(t *testing.T) {
	if !isGone(errors.New(`incus delete: Error: Failed deleting instance pc:x in project "agents": Instance not found`)) ||
		!isGone(errors.New("incus delete: Error: Stopping the instance pc:x failed: The instance is already stopped")) ||
		isGone(errors.New("incus delete: Error: Failed to delete the storage volume")) {
		t.Error("isGone is wrong about a delete")
	}
}

func mustSize(t *testing.T, name string) mode.Size {
	t.Helper()
	sz, err := lookupSize(name)
	if err != nil {
		t.Fatal(err)
	}
	return sz
}

// A job boxd is starting can't leave the queue, nor be stopped in a box yet:
// box_cancel waits for the start, then stops it there.
func TestCancelAJobBeingStarted(t *testing.T) {
	e, b := newQueueEnv(t, &fakePC{script: "cancelled 130\n", insts: []instance{{Name: "my-repo-ab12", Status: "Running", Config: map[string]string{throwawayKey: "true"}}}})
	queued := time.Date(2026, 11, 23, 11, 55, 0, 0, time.UTC)
	b.cancel = 409
	b.views = []dash.Job{{State: dash.JobQueued, QueuedAt: &queued, StartedAt: queued}, {State: dash.JobRunning, QueuedAt: &queued, StartedAt: queued.Add(time.Minute)}}
	writeJSON(e.a.statePath(queuedJobName, ".json"), jobRecord{Job: queuedJobName, Thread: "thread-1", Queued: true})
	text, _ := e.call(t, "box_cancel", map[string]any{"id": queuedJobName})
	if !strings.Contains(text, "cancelled "+queuedJobName+" (exit 130)") || strings.Count(b.callList(), "/cancel") != 2 {
		t.Fatalf("%q, boxd calls %s", text, b.callList())
	}
}

// A job nobody here read whose box has gone gives boxd's record of its end,
// not "lost" (#90).
func TestJobAfterBoxGoneAsksBoxd(t *testing.T) {
	e, b := newQueueEnv(t, &fakePC{})
	exit := 3
	b.views = []dash.Job{{Box: "my-repo-ab12", ID: "20261123-120000-cd34", State: dash.JobDone, Exit: &exit, Tail: "boxd's tail"}}
	var out strings.Builder
	e.a.Out = &out
	r, err := e.a.Job(context.Background(), queuedJobName, 0)
	if err != nil || r.State != stateDone || r.Code != 3 || out.String() != "boxd's tail" {
		t.Fatalf("Job = %+v, %v, out %q", r, err, out.String())
	}
	if _, st := e.call(t, "box_job", map[string]any{"id": queuedJobName, "offset": 0}); st["exitCode"] != 3.0 || st["tail"] != "boxd's tail" {
		t.Errorf("box_job page after the box went = %v", st)
	}
	b.gone = true
	if _, err := e.a.Job(context.Background(), queuedJobName, 0); err == nil {
		t.Error("a job neither the box nor boxd knows wasn't an error")
	}
}

// A kept throwaway the queue deleted for room says so in box job and box
// pull, not Incus's "Instance not found" (#143).
func TestEvictedBoxSaysSo(t *testing.T) {
	e, b := newQueueEnv(t, &fakePC{gone: map[string]bool{"my-repo-ab12": true}})
	exit := 0
	b.views = []dash.Job{{Box: "my-repo-ab12", ID: "20261123-120000-cd34", State: dash.JobDone, Exit: &exit, Tail: "ok", Evicted: "other-cd56.20261123-121000-ef78"}}
	var out, errs strings.Builder
	e.a.Out, e.a.Err = &out, &errs
	want := "my-repo-ab12 was deleted to make room for queued job other-cd56.20261123-121000-ef78"
	if r, err := e.a.Job(context.Background(), queuedJobName, 0); err != nil || r.Code != 0 || !strings.Contains(errs.String(), want) {
		t.Fatalf("Job = %+v, %v, stderr %q", r, err, errs.String())
	}
	if _, err := e.a.Pull(context.Background(), queuedJobName, "cover.out", t.TempDir()); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Pull err = %v", err)
	}
	b.views[0].Evicted = ""
	if _, err := e.a.Pull(context.Background(), queuedJobName, "cover.out", t.TempDir()); err == nil || !strings.Contains(err.Error(), "Instance not found") {
		t.Errorf("Pull of a box gone some other way: err = %v", err)
	}
}

// box cancel takes a job queued from anywhere off the queue: with no record
// here, its box not being there yet sends it to boxd (#100).
func TestCLICancelOfAJobQueuedElsewhere(t *testing.T) {
	e, b := newQueueEnv(t, &fakePC{gone: map[string]bool{"my-repo-ab12": true}})
	var out strings.Builder
	e.a.Out = &out
	if c := run(context.Background(), e.a, []string{"cancel", queuedJobName}, nil); c != 0 || !strings.Contains(out.String(), "removed "+queuedJobName+" from the queue") {
		t.Fatalf("box cancel: exit %d, %q", c, out.String())
	}
	if !strings.Contains(b.callList(), "/api/queue/"+queuedJobName+"/cancel") {
		t.Errorf("boxd calls: %s", b.callList())
	}

	// Not waiting there either: the box's error stands, and nothing is marked.
	b.cancel = 404
	if _, _, _, err := e.a.CancelAny(context.Background(), "my-repo-ab12.20261123-120000-ffff"); err == nil || !strings.Contains(err.Error(), "Instance not found") || e.a.exists("my-repo-ab12.20261123-120000-ffff", ".notified") {
		t.Errorf("cancel of a job nobody has: %v", err)
	}
}

// box run on the CLI queues a run that can't start now, as box_run does, and
// follows it through the queue and into its box (#93). No watcher or push:
// this process is the one following it, even inside a T3 thread.
func TestCLIRunWaitsInTheQueue(t *testing.T) {
	f := &fakePC{refuse: memoryRefusal}
	e, b := newQueueEnv(t, f)
	queued := time.Date(2026, 11, 23, 11, 59, 0, 0, time.UTC)
	b.views = []dash.Job{
		{Box: "my-repo-ab12", State: dash.JobQueued, QueuedAt: &queued, StartedAt: queued, Position: 2, Why: dash.RefusedFull},
		{Box: "my-repo-ab12", State: dash.JobRunning, QueuedAt: &queued, StartedAt: queued.Add(time.Minute)},
	}
	f.insts = []instance{{Name: "my-repo-ab12", Status: "Running", Config: map[string]string{throwawayKey: "true"}}} // boxd's box for the job
	f.log, f.exit = "cli-queue-ok\n", "0\n"
	var out, errOut strings.Builder
	e.a.Out, e.a.Err = &out, &errOut
	t.Chdir(e.repo)
	c := run(context.Background(), e.a, []string{"run", "--reason", "Full suite for the queue change; too heavy here.", "--new", "--", "true"}, nil)
	if c != 0 {
		t.Fatalf("exit %d\nstdout %q\nstderr %q", c, out.String(), errOut.String())
	}
	for _, want := range []string{"queued job " + queuedJobName + ", 2nd in line (waiting for room)", "left the queue and started on my-repo-ab12"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("stderr lacks %q: %q", want, errOut.String())
		}
	}
	if !strings.Contains(out.String(), "cli-queue-ok") {
		t.Errorf("stdout %q", out.String())
	}
	var rec jobRecord
	if readJSON(e.a.statePath(queuedJobName, ".json"), &rec) != nil || !rec.Queued || rec.Thread != "" || len(*e.spawns) != 0 || e.push.count() != 0 {
		t.Errorf("record %+v, watchers %v, pushes %d", rec, *e.spawns, e.push.count())
	}
}

// --no-queue keeps the old refusal: exit 75 at once, nothing posted to boxd.
func TestCLIRunNoQueue(t *testing.T) {
	e, b := newQueueEnv(t, &fakePC{refuse: memoryRefusal})
	var errOut strings.Builder
	e.a.Err = &errOut
	t.Chdir(e.repo)
	if c := run(context.Background(), e.a, []string{"run", "--reason", "Full suite for the queue change; too heavy here.", "--no-queue", "--new", "--", "true"}, nil); c != 75 {
		t.Fatalf("exit %d: %q", c, errOut.String())
	}
	if strings.Contains(b.callList(), "/api/queue") {
		t.Errorf("posted to the queue: %s", b.callList())
	}
}

// box job on a job this laptop queued follows it through the queue instead
// of calling it lost while it has no box yet; one that ended unwatched gets
// boxd's result; Ctrl-C leaves it queued.
func TestCLIBoxJobOnAQueuedJob(t *testing.T) {
	e, b := newQueueEnv(t, &fakePC{gone: map[string]bool{"my-repo-ab12": true}})
	queued := time.Date(2026, 11, 23, 11, 0, 0, 0, time.UTC)
	exit := 3
	ended := queued.Add(20 * time.Minute)
	b.views = []dash.Job{
		{Box: "my-repo-ab12", State: dash.JobQueued, QueuedAt: &queued, StartedAt: queued, Position: 1, Why: dash.RefusedFull},
		{Box: "my-repo-ab12", State: dash.JobDone, QueuedAt: &queued, StartedAt: queued.Add(5 * time.Minute), EndedAt: &ended, Exit: &exit, Tail: "FAIL thing\n"},
	}
	writeJSON(e.a.statePath(queuedJobName, ".json"), jobRecord{Job: queuedJobName, Queued: true})
	var out, errOut strings.Builder
	e.a.Out, e.a.Err = &out, &errOut
	if c := run(context.Background(), e.a, []string{"job", queuedJobName}, nil); c != 3 || !strings.Contains(out.String(), "FAIL thing") {
		t.Fatalf("exit %d, stdout %q, stderr %q", c, out.String(), errOut.String())
	}

	b.views = []dash.Job{{Box: "my-repo-ab12", State: dash.JobQueued, QueuedAt: &queued, StartedAt: queued, Position: 1, Why: dash.RefusedFull}}
	errOut.Reset()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if c := run(ctx, e.a, []string{"job", queuedJobName}, nil); c != 130 || !strings.Contains(errOut.String(), "is still queued; box job "+queuedJobName+" follows it, box cancel "+queuedJobName+" takes it off") {
		t.Fatalf("interrupted: exit %d, stderr %q", c, errOut.String())
	}
}

// Reading a job box run followed through the queue gives its log later, not
// "taken off the queue": only a cancel's .notified means that.
func TestCLIBoxJobOnAFinishedQueuedJob(t *testing.T) {
	f := &fakePC{t: t, remotes: testRemotes, insts: []instance{{Name: "my-repo-ab12", Status: "Running", Config: map[string]string{throwawayKey: "true"}}}}
	e := newPushEnv(t, f, "") // no T3 thread
	queued := time.Date(2026, 11, 23, 11, 0, 0, 0, time.UTC)
	exit, ended := 0, queued.Add(20*time.Minute)
	b := &fakeBoxd{t: t, views: []dash.Job{{Box: "my-repo-ab12", State: dash.JobDone, QueuedAt: &queued, StartedAt: queued.Add(5 * time.Minute), EndedAt: &ended, Exit: &exit, Tail: "tail only\n"}}}
	e.a.HTTP = b.do
	f.log, f.exit = "the full log\n", "0\n"
	writeJSON(e.a.statePath(queuedJobName, ".json"), jobRecord{Job: queuedJobName, Queued: true, New: true})
	e.a.markNotified(queuedJobName, "box run")
	var out, errOut strings.Builder
	e.a.Out, e.a.Err = &out, &errOut
	if c := run(context.Background(), e.a, []string{"job", queuedJobName}, nil); c != 0 || !strings.Contains(out.String(), "the full log") || strings.Contains(errOut.String(), "never ran") {
		t.Fatalf("exit %d, stdout %q, stderr %q", c, out.String(), errOut.String())
	}

	// Taken off with box cancel while someone followed it: that follower says so.
	b.gone = true
	if err := writeJSON(e.a.statePath(queuedJobName, ".json"), jobRecord{Job: queuedJobName, Queued: true,
		Host: &jobLocator{Remote: e.a.Remote, Project: e.a.Project}}); err != nil {
		t.Fatal(err)
	}
	os.Remove(e.a.statePath(queuedJobName, ".notified"))
	e.a.markNotified(queuedJobName, "cancel")
	errOut.Reset()
	if r, _ := e.a.followQueued(context.Background(), queuedJobName); r.Code != 130 || !strings.Contains(errOut.String(), "taken off the queue; it never ran") {
		t.Fatalf("cancelled: %+v, stderr %q", r, errOut.String())
	}
}

// box job on a queued job while boxd can't be reached waits out the outage,
// as the watcher does, rather than asking a box the job doesn't have yet.
func TestCLIBoxJobRidesOutABoxdOutage(t *testing.T) {
	e, b := newQueueEnv(t, &fakePC{gone: map[string]bool{"my-repo-ab12": true}})
	queued := time.Date(2026, 11, 23, 11, 55, 0, 0, time.UTC)
	exit, ended := 4, queued.Add(3*time.Minute)
	b.views = []dash.Job{{Box: "my-repo-ab12", State: dash.JobDone, QueuedAt: &queued, StartedAt: queued.Add(time.Minute), EndedAt: &ended, Exit: &exit, Tail: "after the outage\n"}}
	fails := 2
	e.a.HTTP = func(req *http.Request) (*http.Response, error) {
		if fails > 0 {
			fails--
			return nil, errors.New("connection refused")
		}
		return b.do(req)
	}
	writeJSON(e.a.statePath(queuedJobName, ".json"), jobRecord{Job: queuedJobName, Queued: true})
	var out, errOut strings.Builder
	e.a.Out, e.a.Err = &out, &errOut
	if c := run(context.Background(), e.a, []string{"job", queuedJobName}, nil); c != 4 || !strings.Contains(out.String(), "after the outage") {
		t.Fatalf("exit %d, stdout %q, stderr %q", c, out.String(), errOut.String())
	}
}

// A queued job that ran and ended between two looks is read from its box:
// the full log, not only boxd's tail.
func TestFollowQueuedReadsAnUnwatchedEndFromItsBox(t *testing.T) {
	f := &fakePC{insts: []instance{{Name: "my-repo-ab12", Status: "Running", Config: map[string]string{throwawayKey: "true"}}}}
	e, b := newQueueEnv(t, f)
	queued := time.Date(2026, 11, 23, 11, 0, 0, 0, time.UTC)
	exit, ended := 1, queued.Add(2*time.Minute)
	b.views = []dash.Job{{Box: "my-repo-ab12", State: dash.JobDone, QueuedAt: &queued, StartedAt: queued.Add(time.Minute), EndedAt: &ended, Exit: &exit, Tail: "tail only\n"}}
	f.log, f.exit = "line 1\nthe full log\n", "1\n"
	writeJSON(e.a.statePath(queuedJobName, ".json"), jobRecord{Job: queuedJobName, Queued: true, New: true})
	var out strings.Builder
	e.a.Out = &out
	if r, err := e.a.followQueued(context.Background(), queuedJobName); err != nil || r.Code != 1 || !strings.Contains(out.String(), "the full log") {
		t.Fatalf("%+v %v, stdout %q", r, err, out.String())
	}
}
