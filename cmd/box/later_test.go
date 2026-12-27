package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// laterEnv is an App whose PC holds pct% of 32 CPUs, with a clock the test moves.
type laterEnv struct {
	pushEnv
	now  time.Time
	pct  int
	mode string
	down bool
}

func newLaterEnv(t *testing.T) *laterEnv {
	e := &laterEnv{pushEnv: newPushEnv(t, &fakePC{}, "t1"), now: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC), mode: "full"}
	e.a.Now = func() time.Time { return e.now }
	e.a.dashboardURL = "https://pc.test"
	e.a.HTTP = func(*http.Request) (*http.Response, error) {
		if e.down {
			return nil, errors.New("no route")
		}
		body := fmt.Sprintf(`{"machines":[{"mode":%q,"caps":{"cpu":100}}],
			"boxes":[{"name":"busy","cpus":%d},{"name":"idle","cpus":50}],
			"jobs":[{"box":"busy","state":"running"},{"box":"busy","state":"running"},{"box":"idle","state":"done"},{"box":"idle","machine":"cloud","state":"running"},{"box":"new","state":"queued"}]}`, e.mode, e.pct)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	return e
}

// join puts a thread in line with the defaults.
func (e *laterEnv) join(t *testing.T, thread, task string) string {
	t.Helper()
	e.a.Getenv = func(k string) string {
		if k == "T3CODE_THREAD_ID" {
			return thread
		}
		return ""
	}
	told, err := e.a.later(context.Background(), task, laterUnder, laterFor, laterMax)
	if err != nil {
		t.Fatal(err)
	}
	return told
}

// pass looks at the PC every 30 seconds for d.
func (e *laterEnv) pass(l *laterLine, d time.Duration) {
	for end := e.now.Add(d); e.now.Before(end); {
		e.now = e.now.Add(laterPoll)
		e.a.laterTick(context.Background(), l)
	}
}

func (e *laterEnv) woken() string {
	var ids []string
	for _, m := range e.push.sent {
		ids = append(ids, m.thread)
	}
	return strings.Join(ids, " ")
}

func TestLaterWakesOneAgentAtATime(t *testing.T) {
	e := newLaterEnv(t)
	e.pct = 80
	told := e.join(t, "t1", "fix the first thing")
	if !strings.Contains(told, "1st in line") || !strings.Contains(told, "at 80% (80/100 CPUs, Full) now") || !strings.Contains(told, "stays under 50% for 10m, or in 12h") {
		t.Errorf("told = %q", told)
	}
	e.now = e.now.Add(time.Second)
	if told := e.join(t, "mcp:launch:t2", "fix the second"); !strings.Contains(told, "2nd in line") {
		t.Errorf("told = %q", told)
	}
	var l laterLine
	e.pass(&l, time.Hour)
	e.pct = 49
	e.pass(&l, 9*time.Minute)
	e.pct = 50 // not under 50: the 10 minutes start again
	e.pass(&l, time.Minute)
	e.pct = 10
	e.pass(&l, 10*time.Minute)
	if e.woken() != "" {
		t.Fatalf("woke %q before 10 quiet minutes", e.woken())
	}
	e.pass(&l, time.Minute)
	if e.woken() != "t1" {
		t.Fatalf("woke %q, want t1 alone", e.woken())
	}
	if m := e.push.sent[0].msg; !strings.HasPrefix(m, "box: the PC has room now (10%, 10/100 CPUs, Full)") || !strings.HasSuffix(m, "\n\nfix the first thing") {
		t.Errorf("message = %q", m)
	}
	e.pass(&l, 9*time.Minute)
	if e.woken() != "t1" {
		t.Fatalf("woke %q: the next agent waits 10 more minutes", e.woken())
	}
	e.pass(&l, 2*time.Minute)
	if e.woken() != "t1 mcp:launch:t2" || len(e.a.laterEntries()) != 0 {
		t.Fatalf("woke %q, %d left", e.woken(), len(e.a.laterEntries()))
	}
}

func TestLaterStartsAnywayAfterItsLongestWait(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(e *laterEnv)
		want string
	}{
		{"busy", func(e *laterEnv) { e.pct = 90 }, "though the PC is still busy (90%, 90/100 CPUs, Full)"},
		{"My PC", func(e *laterEnv) { e.mode = "mypc" }, "though the PC is in My PC mode (paused)"},
		{"unreachable", func(e *laterEnv) { e.down = true }, "though the PC can't be reached"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newLaterEnv(t)
			e.join(t, "t1", "one")
			e.join(t, "t2", "two")
			c.set(e)
			var l laterLine
			e.pass(&l, 12*time.Hour-time.Minute)
			if e.woken() != "" {
				t.Fatalf("woke %q early", e.woken())
			}
			e.pass(&l, 5*time.Minute)
			if len(e.push.sent) != 1 || !strings.Contains(e.push.sent[0].msg, c.want) || !strings.Contains(e.push.sent[0].msg, "waited 12h and reached your --max limit") {
				t.Fatalf("sent %q", e.push.sent)
			}
			e.pass(&l, 10*time.Minute)
			if len(e.push.sent) != 2 {
				t.Fatalf("woke %q, want both, 10 minutes apart", e.woken())
			}
		})
	}
}

func TestLaterKeepsThePlaceOfAThreadItCantStart(t *testing.T) {
	e := newLaterEnv(t)
	e.join(t, "t1", "one")
	e.now = e.now.Add(time.Second)
	e.join(t, "t2", "two")
	e.push.busy = func(asked int) bool { return asked == 1 } // t1 is in a turn when it is due
	var l laterLine
	e.pass(&l, 11*time.Minute)
	if e.woken() != "t2" {
		t.Fatalf("woke %q, want t2 while t1 is busy", e.woken())
	}
	e.push.setErr(errors.New("the thread is archived"))
	e.pass(&l, 20*time.Minute)
	if len(e.a.laterEntries()) != 1 {
		t.Fatal("a failed send took t1 out of line")
	}
	e.push.setErr(nil)
	e.pass(&l, time.Minute)
	if e.woken() != "t2 t1" {
		t.Fatalf("woke %q", e.woken())
	}

	e.join(t, "gone", "a deleted thread")
	e.push.mute = errors.New("no such thread")
	e.pass(&l, laterDrop)
	if len(e.a.laterEntries()) != 1 {
		t.Error("dropped a thread T3 couldn't show for less than a week")
	}
	e.pass(&l, time.Hour)
	if n := len(e.a.laterEntries()); n != 0 {
		t.Errorf("%d entries left for a thread T3 doesn't have", n)
	}
}

func TestLaterCommand(t *testing.T) {
	e := newLaterEnv(t)
	run := func(stdin string, args ...string) (int, string, string) {
		out := e.a.Out.(interface {
			Reset()
			String() string
		})
		errOut := e.a.Err.(interface {
			Reset()
			String() string
		})
		out.Reset()
		errOut.Reset()
		code := run(context.Background(), e.a, append([]string{"later"}, args...), strings.NewReader(stdin))
		return code, out.String(), errOut.String()
	}
	spawned := 0
	e.a.SpawnLater = func(string) error { spawned++; return nil }
	if code, out, _ := run("", "first task", "--for", "5m", "--under", "40%", "--max", "9h"); code != 0 || !strings.Contains(out, "stays under 40% for 5m, or in 9h") || spawned != 1 {
		t.Fatalf("exit %d, spawned %d: %s", code, spawned, out)
	}
	// Non-default thresholds appear in the list.
	if _, out, _ := run(""); !strings.Contains(out, "<40% for 5m") || !strings.Contains(out, "(this thread)") {
		t.Errorf("list with custom thresholds = %q", out)
	}
	e.now = e.now.Add(90 * time.Minute)
	if code, out, _ := run("from stdin\nline 2\n", "-"); code != 0 || !strings.Contains(out, "Updated your entry (still 1st in line)") {
		t.Fatalf("exit %d: %s", code, out)
	}
	es := e.a.laterEntries()
	if len(es) != 1 || es[0].Task != "from stdin\nline 2" || e.now.Sub(es[0].At) != 90*time.Minute || es[0].By != e.now.Add(12*time.Hour) {
		t.Fatalf("a second box later should replace the task and keep the place: %+v", es)
	}
	if _, out, _ := run(""); !strings.Contains(out, "PC: 0% (0/100 CPUs, Full) · 1 waiting") ||
		!strings.Contains(out, "1. "+es[0].id()) ||
		!strings.Contains(out, "waited 1h30m") ||
		!strings.Contains(out, "starts by ") ||
		strings.Contains(out, "<50% for 10m ·") ||
		!strings.Contains(out, "\n   from stdin\n") {
		t.Errorf("list = %q", out)
	}
	// Joining while the PC is in My PC mode says so without calling it busy.
	e.mode = "mypc"
	if code, out, _ := run("", "while paused"); code != 0 || !strings.Contains(out, "in My PC mode now (paused)") || !strings.Contains(out, "once it leaves My PC and stays under 50% for 10m") {
		t.Fatalf("mypc join: exit %d: %s", code, out)
	}
	e.mode = "full"

	if code, _, _ := run("", "--cancel", "nope"); code == 0 {
		t.Error("cancelled an id that isn't there")
	}
	if code, out, _ := run("", "--cancel", es[0].id()); code != 0 || !strings.Contains(out, "removed "+es[0].id()+" from the line") || len(e.a.laterEntries()) != 0 {
		t.Errorf("--cancel <id>: exit %d, out=%q, left=%d", code, out, len(e.a.laterEntries()))
	}
	// Self-cancel prints "no longer waiting to start".
	if code, _, _ := run("", "again"); code != 0 {
		t.Fatalf("rejoin exit %d", code)
	}
	if code, out, _ := run("", "--cancel"); code != 0 || !strings.Contains(out, "no longer waiting to start") || len(e.a.laterEntries()) != 0 {
		t.Errorf("--cancel didn't take this thread out: exit %d, out=%q", code, out)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{" "}, "say what to start"},
		{[]string{"--under", "abc"}, "1 to 100"},
		{[]string{"x", "--under", "0"}, "1 to 100"},
		{[]string{"x", "--under", "abc%"}, "1 to 100"},
		{[]string{"x", "--for", "-1m"}, "--for can't be negative"},
		{[]string{"x", "--max", "0s"}, "--max must be greater than 0"},
	} {
		if code, _, errOut := run("", tc.args...); code == 0 || !strings.Contains(errOut, tc.want) {
			t.Errorf("%q: exit %d, err=%q (want %q)", tc.args, code, errOut, tc.want)
		}
	}
	e.down = true
	if code, _, errOut := run("", "x"); code == 0 || len(e.a.laterEntries()) != 0 {
		t.Errorf("joined with no PC to watch: %s", errOut)
	}
	e.down = false
	savedPush := e.a.Push
	e.a.Push = nil
	if code, _, errOut := run("", "x"); code == 0 || !strings.Contains(errOut, "T3 Code CLI") {
		t.Errorf("missing t3 CLI: exit %d, err=%q", code, errOut)
	}
	e.a.Push = savedPush
	e.a.Getenv = func(string) string { return "" }
	if code, _, errOut := run("", "x"); code == 0 || !strings.Contains(errOut, "T3 Code thread") {
		t.Errorf("outside T3: exit %d, err=%q", code, errOut)
	}
}

func TestLaterDirLabel(t *testing.T) {
	e := newLaterEnv(t)
	e.a.SpawnLater = func(string) error { return nil }
	// Inside a git worktree with an opaque folder name, laterDir uses the origin repo name even from a subfolder.
	wt := filepath.Join(t.TempDir(), "t3-opaque-hash")
	if err := os.MkdirAll(filepath.Join(wt, "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"remote", "add", "origin", "https://github.com/example/my-project.git"},
	} {
		if _, err := git(context.Background(), e.a.R, wt, nil, args...); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(filepath.Join(wt, "web"))
	e.join(t, "t1", "from repo subfolder")
	if es := e.a.laterEntries(); len(es) != 1 || es[0].Dir != "my-project" {
		t.Fatalf("git repo Dir = %+v, want my-project", es)
	}

	// Outside any git repo, laterDir falls back to the folder basename.
	plain := filepath.Join(t.TempDir(), "scratch-folder")
	if err := os.Mkdir(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(plain)
	e.join(t, "t2", "outside git")
	es := e.a.laterEntries()
	var got string
	for _, entry := range es {
		if entry.Thread == "t2" {
			got = entry.Dir
		}
	}
	if got != "scratch-folder" {
		t.Fatalf("non-git Dir = %q, want scratch-folder", got)
	}
}

// A thread that never takes its message doesn't hold up the ones behind it.
func TestLaterGoesOnPastAFailedSend(t *testing.T) {
	e := newLaterEnv(t)
	e.join(t, "archived", "one")
	e.now = e.now.Add(time.Second)
	e.join(t, "t2", "two")
	e.push.fails = 1
	var l laterLine
	e.pass(&l, 11*time.Minute)
	if e.woken() != "t2" || len(e.a.laterEntries()) != 1 {
		t.Fatalf("woke %q, %d left", e.woken(), len(e.a.laterEntries()))
	}
}

// Of the processes that try, one keeps the line, another takes over when it stops, and the
// detached one ends with the line.
func TestLaterHasOneKeeper(t *testing.T) {
	e := newLaterEnv(t)
	e.join(t, "t1", "one")
	var looks atomic.Int32
	get := e.a.HTTP
	e.a.HTTP = func(r *http.Request) (*http.Response, error) { looks.Add(1); return get(r) }
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("timed out: " + what)
			}
		}
	}
	first, stop := context.WithCancel(context.Background())
	firstDone := make(chan struct{})
	go func() { e.a.keepLater(first, true); close(firstDone) }()
	wait("the first keeper looks", func() bool { return looks.Load() > 0 })

	other := *e.a
	var otherLooks atomic.Int32
	other.HTTP = func(r *http.Request) (*http.Response, error) { otherLooks.Add(1); return get(r) }
	otherDone := make(chan struct{})
	go func() { other.keepLater(context.Background(), false); close(otherDone) }()
	n := looks.Load()
	wait("the first goes on", func() bool { return looks.Load() > n+20 })
	if otherLooks.Load() != 0 {
		t.Error("two processes keep the line at once")
	}
	stop()
	<-firstDone
	wait("the other takes over", func() bool { return otherLooks.Load() > 0 })
	if _, err := e.a.cancelLater(""); err != nil {
		t.Fatal(err)
	}
	select {
	case <-otherDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the detached keeper outlived the line")
	}
}
