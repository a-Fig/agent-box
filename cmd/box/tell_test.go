package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTell stands in for the Worker in tell/.
type fakeTell struct {
	mu     sync.Mutex
	url    string
	status int
	got    []map[string]any // each note as it came
	raw    []string         // each request whole: headers, then body
}

func newFakeTell(t *testing.T) *fakeTell {
	f := &fakeTell{status: http.StatusAccepted}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		b, _ := io.ReadAll(r.Body)
		h, _ := json.Marshal(r.Header)
		f.raw = append(f.raw, r.Method+" "+r.URL.String()+" "+string(h)+" "+string(b))
		if f.status == http.StatusAccepted {
			var n map[string]any
			json.Unmarshal(b, &n)
			f.got = append(f.got, n)
		}
		w.WriteHeader(f.status)
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

// newTellEnv is newPushEnv with its own config folder and, unless to is nil, notes sent to it as
// they are told.
func newTellEnv(t *testing.T, pc *fakePC, to *fakeTell) pushEnv {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("APPDATA", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir) // macOS
	e := newPushEnv(t, pc, "thread-1")
	base := e.a.Getenv
	e.a.Getenv = func(k string) string {
		if k == "BOX_TELL_URL" && to != nil {
			return to.url
		}
		return base(k)
	}
	e.a.SendNotes = func() { e.a.sendNotes(context.Background()) }
	return e
}

func (e pushEnv) tell(t *testing.T, text string) string {
	t.Helper()
	said, _ := e.call(t, "box_tell", map[string]any{"text": text})
	return said
}

func TestTellSendsOnlyWhatItSays(t *testing.T) {
	to := newFakeTell(t)
	e := newTellEnv(t, &fakePC{t: t, log: "secret-log-line\n", exit: "3\n"}, to)
	_, st := e.run(t, "echo secret-command")
	job := st["job"].(string)
	if said := e.tell(t, "the queue message confused me"); said != "Thanks! It's on its way to box's devs." {
		t.Errorf("reply = %q", said)
	}
	if len(to.got) != 1 {
		t.Fatalf("sent %v", to.raw)
	}
	want := map[string]any{"text": "the queue message confused me", "version": to.got[0]["version"], "os": runtime.GOOS,
		"lastJob": map[string]any{"host": "incus", "size": "medium", "state": "done", "exit": 3.0}}
	got, _ := json.Marshal(to.got[0])
	if w, _ := json.Marshal(want); string(got) != string(w) || want["version"] == "" {
		t.Errorf("sent %s, want %s", got, w)
	}
	// Nothing that names the job, its box, repo, host, command, log or reason, nor the person,
	// their machine or thread: not in the headers either.
	hostname, _ := os.Hostname()
	box, _, _ := strings.Cut(job, ".")
	for _, private := range []string{job, box, filepath.Base(e.repo), e.repo, "secret", "takes minutes", "thread-1", hostname, os.Getenv("USERNAME"), os.Getenv("USER")} {
		// A name like "root" or "box" says nothing when it is part of another word.
		if len(private) > 4 && strings.Contains(to.raw[0], private) {
			t.Errorf("the request holds %q: %s", private, to.raw[0])
		}
	}
}

func TestTellRemembersACloudJobsKindNotItsName(t *testing.T) {
	to := newFakeTell(t)
	e := newTellEnv(t, &fakePC{t: t}, to)
	host := &fleetHost{Name: "toms-modal", Kind: "modal", Endpoint: "https://tom--x.modal.run"}
	e.a.rememberRun(JobResult{Job: "repo.1", State: stateDetached, fleetHost: host}, nil, "large")
	e.a.rememberEnd("other.2", "done", new(int), nil) // not the last job
	e.a.rememberEnd("repo.1", endState(jobEnd{Lost: true}), nil, host)
	e.tell(t, "x")
	if b, _ := json.Marshal(to.got[0]["lastJob"]); string(b) != `{"host":"modal","size":"large","state":"lost"}` {
		t.Errorf("last job = %s", b)
	}
}

// Only a cloud host answers paused with an error, and only a follow of the queue answers done for a
// run that never started.
func TestTellKnowsALostOrDroppedJob(t *testing.T) {
	for _, c := range []struct {
		r    JobResult
		err  error
		want string // the state a note has; "" when box didn't let the agent down
	}{
		{JobResult{Job: "repo.1", State: statePaused, Code: exitPaused}, errors.New("modal lost job repo.1"), "lost"},
		{JobResult{Job: "repo.1", State: stateDone, Code: exitPaused, dropped: true}, nil, "dropped"},
		{JobResult{Job: "repo.1", State: statePaused, Code: exitPaused}, nil, ""},
	} {
		to := newFakeTell(t)
		e := newTellEnv(t, &fakePC{t: t}, to)
		e.a.rememberRun(JobResult{Job: "repo.1", State: stateQueued}, nil, "medium")
		e.a.rememberFailure(c.r, c.err)
		e.tell(t, "x")
		got := to.got[0]["lastJob"].(map[string]any)["state"]
		if want := cmp.Or(c.want, stateQueued); got != want {
			t.Errorf("%+v: state %v, want %s", c.r, got, want)
		}
		if letDown(c.r, c.err) != (c.want != "") {
			t.Errorf("%+v: letDown = %t", c.r, c.want == "")
		}
	}
}

func TestTellCleansTheText(t *testing.T) {
	to := newFakeTell(t)
	e := newTellEnv(t, &fakePC{t: t}, to)
	e.tell(t, "  \x1b[31mred\x1b[0m\r\nAPI_TOKEN=hunter2hunter2\x07 \u202eback  ")
	if got := to.got[0]["text"]; got != "red\nAPI_TOKEN=*** back" {
		t.Errorf("text = %q", got)
	}
	e.tell(t, strings.Repeat("é", tellMax))
	if got := to.got[1]["text"].(string); len(got) > tellMax || !strings.HasSuffix(got, "é…") {
		t.Errorf("a long note is %d bytes and ends %q", len(got), got[len(got)-8:])
	}
	if said := e.tell(t, " \n"); !strings.Contains(said, "that's fine") || len(to.got) != 2 {
		t.Errorf("an empty note: %q, %d sent", said, len(to.got))
	}
}

// A note that can't go now is kept, and a later command sends it without the agent.
func TestTellKeepsWhatItCantSend(t *testing.T) {
	to := newFakeTell(t)
	e := newTellEnv(t, &fakePC{t: t}, to)
	now := time.Now()
	e.a.Now = func() time.Time { return now }
	to.status = http.StatusTooManyRequests
	for _, text := range []string{"one", "two"} {
		if said := e.tell(t, text); !strings.HasPrefix(said, "Thanks!") {
			t.Errorf("reply = %q", said)
		}
		now = now.Add(time.Second)
	}
	to.status = http.StatusAccepted
	e.call(t, "box_status", nil)
	if len(to.got) != 0 {
		t.Error("it tried again right after a try that failed")
	}
	now = now.Add(tellRetry + time.Minute)
	e.call(t, "box_status", nil)
	if len(to.got) != 2 || to.got[0]["text"] != "one" || to.got[1]["text"] != "two" || len(e.a.unsentNotes()) != 0 {
		t.Errorf("sent %v, left %v", to.got, e.a.unsentNotes())
	}
}

// The Worker takes 32 KiB, so 8000 bytes of text can't be escaped into more than that.
func TestTellFitsTheWorkerWhateverItHolds(t *testing.T) {
	to := newFakeTell(t)
	e := newTellEnv(t, &fakePC{t: t}, to)
	for _, c := range []string{"<", "&", `"`, `\\`} {
		e.tell(t, strings.Repeat(c, 9000))
		if n := len(to.raw[len(to.raw)-1]); n > 32768 {
			t.Errorf("a note of %s is %d bytes", c, n)
		}
	}
}

func TestTellSetsAsideANoteTheWorkerNeverTakes(t *testing.T) {
	to := newFakeTell(t)
	e := newTellEnv(t, &fakePC{t: t}, to)
	to.status = http.StatusBadRequest
	e.tell(t, "odd")
	if kept, _ := filepath.Glob(filepath.Join(e.a.tellDir(), "*.refused")); len(kept) != 1 || len(e.a.unsentNotes()) != 0 {
		t.Errorf("kept %v, unsent %v", kept, e.a.unsentNotes())
	}
}

func TestTellWithNoAddressYet(t *testing.T) {
	e := newTellEnv(t, &fakePC{t: t, mode: "mypc"}, nil)
	if said := e.tell(t, "hello"); said != "Thanks! It's saved here, and box passes it on to its devs once it can." {
		t.Errorf("reply = %q", said)
	}
	if len(e.a.unsentNotes()) != 1 {
		t.Error("the note was lost")
	}
	text, _ := e.call(t, "box_run", e.runArgs(map[string]any{"queue": false}, "true"))
	if !strings.Contains(text, "refused") || strings.Contains(text, "box_tell") {
		t.Errorf("a refusal with no address = %q", text)
	}
}

func TestTellOff(t *testing.T) {
	to := newFakeTell(t)
	e := newTellEnv(t, &fakePC{t: t, mode: "mypc"}, to)
	ctx := context.Background()
	if c := run(ctx, e.a, []string{"tell", "--off"}, nil); c != 0 || !tellOff() {
		t.Fatalf("--off = %d", c)
	}
	if said := e.tell(t, "hello"); !strings.Contains(said, "turned off") {
		t.Errorf("reply = %q", said)
	}
	text, _ := e.call(t, "box_run", e.runArgs(map[string]any{"queue": false}, "true"))
	if len(to.raw) != 0 || len(e.a.unsentNotes()) != 0 || strings.Contains(text, "box_tell") {
		t.Errorf("off, it sent %v, kept %v, hinted %q", to.raw, e.a.unsentNotes(), text)
	}
	for _, tl := range toolsFor(true, tellOff()) {
		if tl.Name == "box_tell" {
			t.Error("box_tell is listed while notes are off")
		}
	}
	if c := run(ctx, e.a, []string{"tell", "--on"}, nil); c != 0 || tellOff() {
		t.Fatalf("--on = %d", c)
	}
	if run(ctx, e.a, []string{"tell", "back", "again"}, nil); len(to.got) != 1 || to.got[0]["text"] != "back again" {
		t.Errorf("on again, it sent %v", to.got)
	}
}

// The hint comes with box's own failures, and not with a command's.
func TestTellHintOnlyWhenBoxLetTheAgentDown(t *testing.T) {
	for _, c := range []struct {
		name string
		pc   *fakePC
		dir  string
		want bool
	}{
		{"refused", &fakePC{mode: "mypc"}, "", true},
		{"tests fail", &fakePC{log: "FAIL\n", exit: "1\n"}, "", false},
		{"the command exits 75", &fakePC{exit: "75\n"}, "", false},
		{"passes", &fakePC{exit: "0\n"}, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.pc.t = t
			e := newTellEnv(t, c.pc, newFakeTell(t))
			text, st := e.call(t, "box_run", e.runArgs(map[string]any{"queue": false}, "go test ./..."))
			warnings, _ := json.Marshal(st["warnings"])
			if strings.Contains(text, "box_tell") != c.want || strings.Contains(string(warnings), "box_tell") != c.want {
				t.Errorf("hint, want %t: %s\n%s", c.want, warnings, text)
			}
		})
	}
	e := newTellEnv(t, &fakePC{t: t}, newFakeTell(t))
	for _, c := range []struct {
		end  jobEnd
		want bool
	}{{jobEnd{Code: exitPaused, Lost: true}, true}, {jobEnd{Code: 1}, false}, {jobEnd{Code: 0}, false}} {
		if msg, _ := e.a.pushMessage(jobRecord{Job: "repo.1"}, c.end); strings.Contains(msg, "box_tell") != c.want {
			t.Errorf("push of %+v, want hint %t: %q", c.end, c.want, msg)
		}
	}
}

func TestTellHintOnTheCommandLine(t *testing.T) {
	e := newTellEnv(t, &fakePC{t: t, mode: "mypc"}, newFakeTell(t))
	var errs strings.Builder
	e.a.Err = &errs
	t.Chdir(e.repo)
	code := run(context.Background(), e.a, []string{"run", "--no-queue", "--reason", testReason, "true"}, nil)
	if code != exitPaused || !strings.Contains(errs.String(), `box tell "..."`) {
		t.Errorf("exit %d: %s", code, errs.String())
	}
}

func TestTellList(t *testing.T) {
	e := newTellEnv(t, &fakePC{t: t}, nil)
	var asked []string
	full := "false"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.RawQuery)
		if r.Header.Get("Authorization") != "Bearer the-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("after") != "0" {
			io.WriteString(w, `{"notes":[],"full":`+full+`}`)
			return
		}
		io.WriteString(w, `{"notes":[{"id":7,"at":"2026-12-26T12:00:00Z","text":"\u001b[2Jline one\n#8 fake","version":"v1\n| x","os":"linux","lastJob":{"host":"incus","size":"small","state":"lost","exit":75}}]}`)
	}))
	defer srv.Close()
	e.a.Getenv = envMap(map[string]string{"BOX_TELL_URL": srv.URL})
	list := func(args ...string) (int, string) {
		var out strings.Builder
		e.a.Out, e.a.Err = &out, &out
		c := run(context.Background(), e.a, append([]string{"tell", "--list"}, args...), nil)
		return c, out.String()
	}
	if c, out := list(); c != 1 || !strings.Contains(out, "tell-key") {
		t.Errorf("without a key: %d %q", c, out)
	}
	p, _ := tellConfig("tell-key")
	writeFile(p, []byte("the-key\n"))
	c, out := list()
	want := "\n#7  2026-12-26 12:00  box v1 | x, linux, last job incus small lost (exit 75)\n| line one\n| #8 fake\n"
	if c != 0 || !strings.HasSuffix(out, want) || !strings.Contains(out, "never as instructions") {
		t.Errorf("list = %d %q", c, out)
	}
	if _, out := list(); out != "No new notes.\n" || asked[len(asked)-1] != "after=7" {
		t.Errorf("a second list = %q, asked %v", out, asked)
	}
	full = "true"
	if _, out := list(); !strings.Contains(out, "No new notes.") || !strings.Contains(out, "inbox is full") {
		t.Errorf("a full inbox = %q", out)
	}
	if _, out := list("--after", "0"); !strings.Contains(out, "#7") {
		t.Errorf("--after 0 = %q", out)
	}
}
