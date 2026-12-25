package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// newHoldEnv is a pushEnv whose client moves long calls to the background,
// with watchers that run.
func newHoldEnv(t *testing.T, f *fakePC, thread string) pushEnv {
	t.Helper()
	e := newPushEnv(t, f, thread)
	e.a.Client = clientInfo{Name: "claude-code", Version: "2.1.355"}
	was := e.a.Getenv
	e.a.Getenv = func(k string) string {
		if k == autoBackground {
			return "1"
		}
		return was(k)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var mu sync.Mutex // calls held side by side each start watchers
	var watchers []chan struct{}
	e.a.Spawn = func(dir, job string) error {
		w := *e.a
		done := make(chan struct{})
		mu.Lock()
		watchers = append(watchers, done)
		mu.Unlock()
		go func() { defer close(done); w.Watch(ctx, job) }()
		return errWatcherInJob
	}
	t.Cleanup(func() {
		cancel()
		mu.Lock()
		defer mu.Unlock()
		for _, w := range watchers {
			<-w
		}
	})
	return e
}

// start calls box_run and returns once the call is held, with its job.
func (e pushEnv) start(t *testing.T, ctx context.Context, extra map[string]any) (job string, result chan map[string]any) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"name": "box_run", "arguments": e.runArgs(extra, "sleep 600")})
	held := make(chan string, 1)
	result = make(chan map[string]any, 1)
	go func() {
		result <- callTool(ctx, e.a, b, func(n jobNotice) {
			if n.Event == noticeHolding {
				select {
				case held <- n.Job:
				default:
				}
			}
		})
	}()
	select {
	case job = <-held:
	case res := <-result:
		t.Fatalf("the call returned: %v", res)
	case <-time.After(20 * time.Second):
		t.Fatal("the call was never held")
	}
	return job, result
}

func await(t *testing.T, result chan map[string]any) (string, map[string]any) {
	t.Helper()
	select {
	case res := <-result:
		var st map[string]any
		raw, _ := json.Marshal(res["structuredContent"])
		json.Unmarshal(raw, &st)
		return res["content"].([]map[string]any)[0]["text"].(string), st
	case <-time.After(20 * time.Second):
		t.Fatal("the held call never returned")
		return "", nil
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 2000 {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(what)
}

// A held box_run returns its job's end, and nothing else tells it: not the
// watcher, the hook or another call's "finished since" line.
func TestHeldRunReturnsTheJobsEnd(t *testing.T) {
	e := newHoldEnv(t, &fakePC{t: t, block: true}, "thread-1")
	job, result := e.start(t, context.Background(), nil)
	e.f.finish("3", "boom\n")
	text, st := await(t, result)
	if st["state"] != "done" || st["exitCode"] != 3.0 || st["push"] != nil || !strings.Contains(text, "boom") || strings.Contains(text, "watcher") {
		t.Fatalf("structured = %v\n%s", st, text)
	}
	if by := e.a.notifiedBy(job); by != "box_run" {
		t.Errorf("notified by %q", by)
	}
	if e.a.exists(job, ".attached") {
		t.Error("the lease outlived the call")
	}
	eventually(t, "the watcher never finished", func() bool { return !e.a.leaseHeld(job, ".watch") })
	if e.push.count() != 0 {
		t.Errorf("pushed too: %v", e.push.sent)
	}
}

func TestAttachedEndIsLeftToItsCall(t *testing.T) {
	const job = "widget.20261123-115000-aaaa"
	e := newPushEnv(t, &fakePC{t: t}, "thread-a")
	hookJob(t, e.a, job, "thread-a", &jobEnd{Code: 1, Took: 260}, false)
	detach, ok := e.a.holdJob(context.Background(), job, "")
	if !ok {
		t.Fatal("no lease")
	}
	var out bytes.Buffer
	rec, _ := e.a.readWatchRecord(job)
	told := func() bool {
		out.Reset()
		e.a.Hook(nil, &out)
		return out.Len() > 0
	}
	if told() || e.a.safetyNet("") != "" || len(e.a.takeOwedEnds(context.Background(), jobRecord{Job: "x", Thread: rec.Thread, T3BaseDir: rec.T3BaseDir})) != 0 {
		t.Error("something else told an attached job's end")
	}
	detach()
	if e.a.safetyNet("") == "" || !told() {
		t.Error("nothing tells the end once the call is gone")
	}
}

// When the client drops the call, the job goes on and its end is pushed.
func TestDroppedHeldRunIsPushed(t *testing.T) {
	e := newHoldEnv(t, &fakePC{t: t, block: true}, "thread-1")
	ctx, cancel := context.WithCancel(context.Background())
	job, result := e.start(t, ctx, nil)
	cancel()
	await(t, result)
	if e.a.exists(job, ".attached") || e.a.exists(job, ".notified") {
		t.Fatal("a dropped call kept the job")
	}
	e.f.finish("0", "ok\n")
	eventually(t, "the end was never pushed", func() bool { return e.push.count() == 1 })
}

// An end that is there when the client has gone isn't taken: the answer would
// be dropped, and the job marked as told.
func TestCancelledCallLeavesTheEnd(t *testing.T) {
	const job = "widget.20261123-115000-aaaa"
	e := newPushEnv(t, &fakePC{t: t}, "thread-a")
	hookJob(t, e.a, job, "thread-a", &jobEnd{Code: 1, Took: 260}, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := e.a.awaitEnd(ctx, job); ok {
		t.Error("a cancelled call took the end")
	}
}

// The agent stops a run, whose job goes on, and reruns the command: the
// rerun's result tells the first one's end, which isn't pushed as well.
func TestHeldRerunTellsTheStoppedRunsEnd(t *testing.T) {
	for _, late := range []bool{false, true} {
		e := newHoldEnv(t, &fakePC{t: t, block: true}, "thread-1")
		ctx, cancel := context.WithCancel(context.Background())
		first, dropped := e.start(t, ctx, nil)
		cancel()
		await(t, dropped)
		second, result := e.start(t, context.Background(), map[string]any{"new": true})
		want := "(also ended: " + first + " exit 0, superseded by " + second + ")"
		if late { // the rerun ends first
			want = "(also: " + first + ", an earlier run"
			writeJSON(e.a.statePath(second, ".ended"), jobEnd{Tail: "ok\n", Locator: here(e.a)})
		} else {
			writeJSON(e.a.statePath(first, ".ended"), jobEnd{Tail: "old\n", Locator: here(e.a)})
			writeJSON(e.a.statePath(second, ".ended"), jobEnd{Tail: "ok\n", Locator: here(e.a)})
		}
		text, _ := await(t, result)
		if !strings.Contains(text, want) {
			t.Fatalf("late %v: want %q in\n%s", late, want, text)
		}
		e.f.finish("0", "ok\n")
		eventually(t, "the watchers never finished", func() bool {
			return !e.a.leaseHeld(first, ".watch") && !e.a.leaseHeld(second, ".watch")
		})
		if line := e.a.safetyNet(""); line != "" || e.push.count() != 0 || !strings.HasPrefix(e.a.notifiedBy(first), "superseded") {
			t.Errorf("late %v: told again: %q, %v; first notified by %q", late, line, e.push.sent, e.a.notifiedBy(first))
		}
	}
}

// A rerun beside a run whose own call is still open leaves that run's end to
// its call, and to the push once that call goes.
func TestHeldRunIsNotSupersededWhileItsCallIsOpen(t *testing.T) {
	e := newHoldEnv(t, &fakePC{t: t, block: true}, "thread-1")
	ctx, cancel := context.WithCancel(context.Background())
	first, dropped := e.start(t, ctx, nil)
	eventually(t, "the first run has no watcher", func() bool { return e.a.leaseHeld(first, ".watch") }) // so the rerun sees its record
	second, result := e.start(t, context.Background(), map[string]any{"new": true})
	writeJSON(e.a.statePath(second, ".ended"), jobEnd{Tail: "ok\n", Locator: here(e.a)})
	if text, _ := await(t, result); strings.Contains(text, first) {
		t.Errorf("the rerun told of a run whose call is open:\n%s", text)
	}
	cancel()
	await(t, dropped)
	e.f.finish("1", "boom\n")
	eventually(t, "the first run's end was never pushed", func() bool { return e.push.count() == 1 })
}

// join claims only what its settings do, given the user's own.
func TestBackgroundEnvSaysWhatMoves(t *testing.T) {
	for env, want := range map[string]string{
		`{}`:                                "long box_run calls, and subagents, now move",
		`{"` + autoBackgroundMS + `":"0"}`:  "subagents now move",
		`{"` + noBackgroundAtAll + `":"1"}`: "set " + autoBackground,
		`{"` + autoBackground + `":"0"}`:    "set " + autoBackgroundMS,
	} {
		p := filepath.Join(t.TempDir(), "settings.json")
		write(t, p, `{"env":`+env+`}`)
		if did, err := setBackgroundEnv(p, false); err != nil || !strings.HasPrefix(did, want) {
			t.Errorf("%s: %q, %v; want %q", env, did, err, want)
		}
	}
}

// A cancelled job records no end; the held call still returns.
func TestHeldRunReturnsWhenItsJobIsCancelled(t *testing.T) {
	e := newHoldEnv(t, &fakePC{t: t, block: true}, "thread-1")
	job, result := e.start(t, context.Background(), nil)
	e.a.markNotified(job, "cancel")
	text, st := await(t, result)
	if st["exitCode"] != float64(exitDetached) || !strings.Contains(text, "cancelled") {
		t.Fatalf("structured = %v\n%s", st, text)
	}
}

// Without a watcher (push: false, or no T3 thread) the call follows the job.
func TestHeldRunWithoutAWatcherFollowsTheJob(t *testing.T) {
	for _, c := range []struct {
		thread string
		extra  map[string]any
	}{{"thread-1", map[string]any{"push": false}}, {"", nil}} {
		e := newHoldEnv(t, &fakePC{t: t, block: true}, c.thread)
		job, result := e.start(t, context.Background(), c.extra)
		e.f.finish("0", "fine\n")
		text, st := await(t, result)
		if st["state"] != "done" || st["exitCode"] != 0.0 || strings.Count(text, "fine") != 1 {
			t.Fatalf("thread %q: structured = %v\n%s", c.thread, st, text)
		}
		if e.a.exists(job, ".json") || e.a.exists(job, ".attached") || e.push.count() != 0 {
			t.Errorf("thread %q: left a watch record or a lease, or pushed", c.thread)
		}
	}
}

func TestHeldResultOfALostOrDroppedJobIsAnError(t *testing.T) {
	for _, end := range []jobEnd{{Code: exitPaused, Lost: true}, {Code: exitPaused, Dropped: true}} {
		if r, err := heldResult(JobResult{Job: "j", State: stateDetached}, end); err == nil || r.Code != exitPaused || r.State == stateDone {
			t.Errorf("%+v: %+v, %v", end, r, err)
		}
	}
}

func TestHoldsRunsOnlyWhereTheClientTakesOver(t *testing.T) {
	for _, c := range []struct {
		client string
		env    map[string]string
		want   bool
	}{
		{"claude-code", map[string]string{autoBackground: "1"}, true},
		{"claude-code", map[string]string{autoBackground: "true", autoBackgroundMS: "60000"}, true},
		{"claude-code", nil, false},
		{"claude-code", map[string]string{autoBackground: "0"}, false},
		{"claude-code", map[string]string{autoBackground: "1", autoBackgroundMS: "0"}, false},
		{"claude-code", map[string]string{autoBackground: "1", noBackgroundAtAll: "1"}, false},
		{"codex", map[string]string{autoBackground: "1"}, false}, // started from a Claude agent's shell
	} {
		a := &App{Client: clientInfo{Name: c.client}, Getenv: func(k string) string { return c.env[k] }}
		if got := a.holdsRuns(); got != c.want {
			t.Errorf("%s %v: %v", c.client, c.env, got)
		}
	}
}

func TestToolsForAHoldingClient(t *testing.T) {
	find := func(ts []tool) tool {
		for _, tl := range ts {
			if tl.Name == "box_run" {
				return tl
			}
		}
		return tool{}
	}
	held, pushed := find(toolsFor(true)), find(toolsFor(false))
	if !strings.Contains(held.Description, boxRunHeld) || strings.Contains(held.Description, "push") {
		t.Errorf("held description: %s", held.Description)
	}
	desc := func(tl tool) string {
		return tl.InputSchema["properties"].(map[string]any)["push"].(map[string]any)["description"].(string)
	}
	if desc(held) != pushHeld || desc(pushed) == pushHeld || !strings.Contains(pushed.Description, boxRunPushed) {
		t.Error("the two lists share their box_run")
	}
}

// Through the server: a held call reports progress against its token, and a
// client that goes away leaves the job to the push.
func TestServerReportsProgressAndLetsGoAtEOF(t *testing.T) {
	e := newHoldEnv(t, &fakePC{t: t, block: true}, "thread-1")
	args, _ := json.Marshal(e.runArgs(nil, "sleep 600"))
	in, client := io.Pipe()
	out, server := io.Pipe()
	served := make(chan error, 1)
	go func() { served <- serveMCP(context.Background(), e.a, in, server); server.Close() }()
	go io.WriteString(client, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"claude-code"}}}`+"\n"+
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"box_run","arguments":`+string(args)+`,"_meta":{"progressToken":7}}}`+"\n")
	type message struct {
		ID     int
		Method string
		Params struct {
			ProgressToken, Progress int
			Message                 string
		}
	}
	msgs := make(chan message, 1024)
	go func() {
		defer close(msgs)
		for d := json.NewDecoder(out); ; {
			var m message
			if d.Decode(&m) != nil {
				return
			}
			msgs <- m
		}
	}()
	last := 0
	for m := range msgs {
		if m.Method != "notifications/progress" {
			continue
		}
		if m.Params.ProgressToken != 7 || m.Params.Progress <= last || !strings.Contains(m.Params.Message, "job ") {
			t.Fatalf("progress = %+v", m)
		}
		if last = m.Params.Progress; last == 2 {
			break
		}
	}
	client.Close()
	for m := range msgs {
		if m.ID == 2 {
			t.Error("answered a call after its client went away")
		}
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	e.f.finish("0", "ok\n")
	eventually(t, "the end was never pushed", func() bool { return e.push.count() == 1 })
}

// join turns backgrounding on in the settings and leave turns it off, and
// neither touches a value the user chose.
func TestBackgroundEnvInSettings(t *testing.T) {
	for _, c := range []struct{ name, before, joined, left string }{
		{"none", ``, `{"env":{"` + autoBackground + `":"1","` + autoBackgroundMS + `":"60000"}}`, `{}`},
		{"others kept", `{"a":1,"env":{"A":"1"}}`, `{"a":1,"env":{"A":"1","` + autoBackground + `":"1","` + autoBackgroundMS + `":"60000"}}`, `{"a":1,"env":{"A":"1"}}`},
		{"user's own", `{"env":{"` + autoBackground + `":"0","` + autoBackgroundMS + `":"0"}}`, `{"env":{"` + autoBackground + `":"0","` + autoBackgroundMS + `":"0"}}`, `{"env":{"` + autoBackground + `":"0","` + autoBackgroundMS + `":"0"}}`},
		{"user's own off", `{"env":{"` + autoBackground + `":"0"}}`, `{"env":{"` + autoBackground + `":"0","` + autoBackgroundMS + `":"60000"}}`, `{"env":{"` + autoBackground + `":"0"}}`},
	} {
		p := filepath.Join(t.TempDir(), "settings.json")
		if c.before != "" {
			write(t, p, c.before)
		}
		for i, leave := range []bool{false, false, true, true} {
			did, err := setBackgroundEnv(p, leave)
			if err != nil {
				t.Fatal(err)
			}
			if again := i%2 == 1; again && did != "" {
				t.Errorf("%s: a second time did %q", c.name, did)
			}
			want := c.joined
			if leave {
				want = c.left
			}
			b, _ := os.ReadFile(p)
			var got bytes.Buffer
			if json.Compact(&got, b); got.String() != want {
				t.Errorf("%s, leave %v: %s, want %s", c.name, leave, got.String(), want)
			}
		}
	}
}
