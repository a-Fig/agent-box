package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

// fakeSandboxes is a sandbox service whose sandboxes are this machine: its commands run in bash
// here, under the host's root, which the tests make a temporary directory.
type fakeSandboxes struct {
	mu       sync.Mutex
	live     map[string]string // sandbox ID to job
	created  int
	killed   []string
	kept     []time.Duration
	extended []time.Duration

	createErr, execErr, keepErr, killErr, checkErr, readErr error
	slowRead                                                func(context.Context) // before a read's end
	onCreate, onExtend                                      func()
	afterExec                                               func(script string) error
	maxLife                                                 time.Duration // 0: a day
}

func (f *fakeSandboxes) limits() sandboxLimits {
	return sandboxLimits{Sizes: []string{"mini", "small", "medium", "large"}, MaxLife: cmp.Or(f.maxLife, 24*time.Hour), MaxSandboxes: 100}
}
func (f *fakeSandboxes) rate(sz mode.Size) float64 { return 0.001 * float64(sz.CPUs) }
func (f *fakeSandboxes) check(context.Context) error {
	return f.checkErr
}
func (f *fakeSandboxes) image(context.Context, mode.Size) (string, error) { return "img", nil }

func (f *fakeSandboxes) create(_ context.Context, spec sandboxSpec) (sandboxRef, error) {
	if f.createErr != nil {
		return sandboxRef{}, f.createErr
	}
	f.mu.Lock()
	f.created++
	id := "sbx-" + spec.Job
	f.live[id] = spec.Job
	f.mu.Unlock()
	if f.onCreate != nil {
		f.onCreate()
	}
	return sandboxRef{ID: id}, nil
}

func (f *fakeSandboxes) list(context.Context) ([]sandboxInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []sandboxInfo
	for id, job := range f.live {
		out = append(out, sandboxInfo{Ref: sandboxRef{ID: id}, Job: job})
	}
	return out, nil
}

func (f *fakeSandboxes) alive(ref sandboxRef) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.live[ref.ID]; !ok {
		return errSandboxGone
	}
	return nil
}

func (f *fakeSandboxes) extend(_ context.Context, ref sandboxRef, d time.Duration) error {
	f.extended = append(f.extended, d)
	if f.onExtend != nil {
		f.onExtend()
	}
	return f.alive(ref)
}

func (f *fakeSandboxes) keep(_ context.Context, ref sandboxRef, d time.Duration) error {
	if f.keepErr != nil {
		return f.keepErr
	}
	f.kept = append(f.kept, d)
	return f.alive(ref)
}

func (f *fakeSandboxes) kill(_ context.Context, ref sandboxRef) error {
	if f.killErr != nil {
		return f.killErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.killed = append(f.killed, ref.ID)
	delete(f.live, ref.ID)
	return nil
}

func (f *fakeSandboxes) exec(ctx context.Context, ref sandboxRef, script string) ([]byte, int, error) {
	if f.execErr != nil {
		return nil, 0, f.execErr
	}
	if err := f.alive(ref); err != nil {
		return nil, 0, err
	}
	out, err := exec.CommandContext(ctx, "bash", "-c", script).Output()
	if f.afterExec != nil {
		if err := f.afterExec(script); err != nil {
			return nil, 0, err
		}
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out, ee.ExitCode(), nil
	}
	return out, 0, err
}

func (f *fakeSandboxes) write(_ context.Context, ref sandboxRef, p string, body io.ReadSeeker) error {
	if err := f.alive(ref); err != nil {
		return err
	}
	raw, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, raw, 0o644)
}

type readerFunc func([]byte) (int, error)

func (r readerFunc) Read(b []byte) (int, error) { return r(b) }

func (f *fakeSandboxes) read(ctx context.Context, ref sandboxRef, p string) (io.ReadCloser, error) {
	if err := f.alive(ref); err != nil {
		return nil, err
	}
	if f.readErr != nil {
		return nil, f.readErr
	}
	file, err := os.Open(p)
	if err != nil || f.slowRead == nil {
		return file, err
	}
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(io.LimitReader(file, 3), readerFunc(func([]byte) (int, error) {
		f.slowRead(ctx)
		return 0, cmp.Or(ctx.Err(), io.EOF)
	}), file), file}, nil
}

type sandboxTest struct {
	t      *testing.T
	h      *sandboxHost
	p      *fakeSandboxes
	c      *cloudHost
	bundle []byte
	ref    string
	skew   time.Duration // how far the host's clock is ahead
}

// newSandboxTest has a host and a one-commit bundle whose README.md says "hello".
func newSandboxTest(t *testing.T) *sandboxTest {
	t.Helper()
	s := &sandboxTest{t: t, p: &fakeSandboxes{live: map[string]string{}}, ref: "20261224-101112-ab12"}
	h, err := newSandboxHost("rented", t.TempDir(), s.p, func() time.Time { return time.Now().Add(s.skew) })
	if err != nil {
		t.Fatal(err)
	}
	h.root = filepath.ToSlash(t.TempDir())
	s.h = h
	s.c = &cloudHost{host: fleetHost{Name: "rented", Kind: "daytona", Mode: cloudModeSandbox, Endpoint: "https://sandboxes.invalid"}, do: h.do,
		app: &App{Out: io.Discard, Err: io.Discard, Now: h.now, StateDir: t.TempDir()}}

	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(t.TempDir(), "b")
	for _, args := range [][]string{
		{"init", "-q"}, {"-c", "core.autocrlf=false", "add", "."},
		{"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "x"},
		{"update-ref", "refs/agent-box/" + s.ref, "HEAD"},
		{"bundle", "create", "-q", bundle, "refs/agent-box/" + s.ref},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if s.bundle, err = os.ReadFile(bundle); err != nil {
		t.Fatal(err)
	}
	return s
}

// needSandboxShell skips a test whose job really runs: that takes Linux's setsid and /proc.
func needSandboxShell(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the sandbox's scripts run on Linux")
	}
}

func (s *sandboxTest) spec(cmd ...string) cloudJobSpec {
	return cloudJobSpec{ID: "repo." + s.ref, Repo: "repo", Ref: s.ref, Cmd: cmd, Size: "small", TimeoutSec: 60}
}

func (s *sandboxTest) submit(spec cloudJobSpec) (int, string) {
	s.t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	w, _ := mw.CreateFormField("spec")
	json.NewEncoder(w).Encode(spec)
	w, _ = mw.CreateFormFile("bundle", "b")
	w.Write(s.bundle)
	mw.Close()
	resp, err := s.c.doRequest(s.t.Context(), http.MethodPost, "/v1/jobs", mw.FormDataContentType(), &body)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func (s *sandboxTest) mustSubmit(spec cloudJobSpec) {
	s.t.Helper()
	if code, body := s.submit(spec); code != http.StatusCreated {
		s.t.Fatalf("submit = %d %s", code, body)
	}
}

// wait follows the job until it ends.
func (s *sandboxTest) wait(id string) cloudJob {
	s.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		j, err := s.c.job(s.t.Context(), id, 5)
		if err != nil {
			s.t.Fatal(err)
		}
		if j.State != "queued" && j.State != "running" {
			return j
		}
	}
	s.t.Fatal("the job didn't end")
	return cloudJob{}
}

func (s *sandboxTest) logText(id string) string {
	s.t.Helper()
	chunk, err := s.c.logChunk(s.t.Context(), id, 0, dash.MaxLogChunk)
	if err != nil {
		s.t.Fatal(err)
	}
	raw, err := decodeLogChunkData(chunk)
	if err != nil {
		s.t.Fatal(err)
	}
	return string(raw)
}

// A service with storage gets a repo's commits once: the next bundle leaves them out, and the job
// still has them. Once they are gone from there, the run is turned away and the next sends them all.
func TestSandboxHostHistory(t *testing.T) {
	needSandboxShell(t)
	defer func(n int64) { jobrun.HistoryMin = n }(jobrun.HistoryMin)
	jobrun.HistoryMin = 1
	s := newSandboxTest(t)
	s.h.hist = t.TempDir()
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commit := func(name string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", ".")
		git("commit", "-qm", name)
		return git("rev-parse", "HEAD")
	}
	run := 0
	// submit sends a snapshot on top of the last commit in a new sandbox, without the commits in out.
	submit := func(out ...string) (spec cloudJobSpec, snap string, code int, body string) {
		t.Helper()
		run++
		s.h.root = filepath.ToSlash(t.TempDir())
		s.ref = fmt.Sprintf("20261227-10111%d-ab12", run)
		base := git("rev-parse", "HEAD")
		snap = commit("uncommitted")
		ref, file := "refs/agent-box/"+s.ref, filepath.Join(t.TempDir(), "b")
		git("update-ref", ref, snap)
		git("reset", "-q", "--hard", base)
		args := []string{"bundle", "create", "-q", file, ref}
		for _, c := range out {
			args = append(args, "^"+c)
		}
		git(args...)
		var err error
		if s.bundle, err = os.ReadFile(file); err != nil {
			t.Fatal(err)
		}
		spec = s.spec("git log --format=%s | tr '\\n' ' '; cat uncommitted")
		spec.HistoryKey = "k1"
		code, body = s.submit(spec)
		return spec, snap, code, body
	}
	ask := func(key string, commits ...string) []string {
		t.Helper()
		var got struct{ Have []string }
		if err := s.c.doJSON(t.Context(), http.MethodPost, "/v1/history", map[string]any{"key": key, "commits": commits}, &got); err != nil {
			t.Fatal(err)
		}
		return got.Have
	}

	git("init", "-q")
	one, two := commit("one"), commit("two")
	if have := ask("k1", two, one); len(have) != 0 {
		t.Errorf("before any job it has %v", have)
	}
	spec, snap, code, body := submit()
	if code != http.StatusCreated {
		t.Fatalf("submit = %d %s", code, body)
	}
	if j := s.wait(spec.ID); s.logText(spec.ID) != "uncommitted two one uncommitted\n" {
		t.Errorf("%+v, log %q", j, s.logText(spec.ID))
	}
	if have := ask("k1", snap, two, one); !slices.Equal(have, []string{two, one}) {
		t.Errorf("after a job it has %v, want %s and %s", have, two, one)
	}
	if have := ask("k2", two); len(have) != 0 {
		t.Errorf("another repo has %v", have)
	}
	idx, _ := filepath.Glob(filepath.Join(s.h.hist, "pack", "*.idx"))
	if len(idx) != 1 {
		t.Fatalf("packs: %v", idx)
	}
	if objects := git("verify-pack", "-v", idx[0]); !strings.Contains(objects, one) || strings.Contains(objects, snap) {
		t.Errorf("the history holds the snapshot %s, or lacks %s:\n%s", snap, one, objects)
	}

	three := commit("three")
	if spec, _, code, body = submit(two); code != http.StatusCreated {
		t.Fatalf("submit without what it has = %d %s", code, body)
	}
	if j := s.wait(spec.ID); s.logText(spec.ID) != "uncommitted three two one uncommitted\n" {
		t.Errorf("%+v, log %q", j, s.logText(spec.ID))
	}
	if have := ask("k1", three, two); !slices.Equal(have, []string{three, two}) {
		t.Errorf("after the second job it has %v", have)
	}

	// A branch from before the last one, sent whole, as another computer would: only its own commit
	// is added.
	git("reset", "-q", "--hard", two)
	side := commit("side")
	if spec, _, code, body = submit(); code != http.StatusCreated {
		t.Fatalf("submit a branch = %d %s", code, body)
	}
	s.wait(spec.ID)
	if have := ask("k1", side, three, two, one); !slices.Equal(have, []string{side, three, two, one}) {
		t.Errorf("after the branch's job it has %v", have)
	}
	idx, _ = filepath.Glob(filepath.Join(s.h.hist, "pack", "*.idx"))
	for i := range idx {
		if objects := git("verify-pack", "-v", idx[i]); strings.Contains(objects, side) && strings.Contains(objects, one) {
			t.Errorf("the branch's pack repeats what was there:\n%s", objects)
		}
	}

	hist := s.h.hist
	s.h.hist = t.TempDir() // someone deleted the volume
	if spec, _, code, body = submit(side); code != http.StatusConflict || !strings.Contains(body, "the next run sends all of it") {
		t.Errorf("submit without what it lost = %d %s", code, body)
	}
	// The queue sends the same job again when its turn comes.
	s.h.hist = hist
	if code, body = s.submit(spec); code != http.StatusCreated {
		t.Errorf("the turned away job, sent again = %d %s", code, body)
	}
	if j := s.wait(spec.ID); j.State != "done" {
		t.Errorf("the turned away job, sent again: %+v", j)
	}

	s.h.hist = t.TempDir()
	if _, _, code, _ = submit(side); code != http.StatusConflict {
		t.Errorf("submit without what it lost again = %d", code)
	}
	if have := ask("k1", three, two); len(have) != 0 {
		t.Errorf("after losing them it has %v", have)
	}
}

func TestSandboxHostRunsAJob(t *testing.T) {
	needSandboxShell(t)
	s := newSandboxTest(t)
	spec := s.spec(`cat README.md; echo "$GREETING"; false | cat; echo piped=$?; mkdir -p out/deep; echo made >out/deep/f; ln out/deep/f out/deep/twin; exit 3`)
	spec.Env = map[string]string{"GREETING": "it's $HOME"}
	spec.ReportCmd = "cat out/deep/f"
	s.mustSubmit(spec)
	j := s.wait(spec.ID)
	if j.State != "done" || j.Exit == nil || *j.Exit != 3 {
		t.Fatalf("job = %+v", j)
	}
	if want := "hello\nit's $HOME\npiped=1\n"; s.logText(spec.ID) != want || j.Tail != want || j.LogBytes != int64(len(want)) {
		t.Errorf("log = %q, tail = %q, %d bytes", s.logText(spec.ID), j.Tail, j.LogBytes)
	}
	if j.Report != "made\n" {
		t.Errorf("report = %q", j.Report)
	}
	if j.Cost == nil || j.Cost.USD < 0.6 || j.Budget == nil || j.Budget.SpentUSD != j.Cost.USD || j.Budget.RunningUSD != 0 {
		t.Errorf("cost = %+v, budget = %+v; want five minutes' keep billed", j.Cost, j.Budget)
	}
	if !slices.Equal(s.p.kept, []time.Duration{5 * time.Minute}) || !slices.Equal(s.p.extended, []time.Duration{36 * time.Minute}) {
		t.Errorf("kept %v, extended %v", s.p.kept, s.p.extended)
	}

	// The same submission again finds the job.
	if code, _ := s.submit(spec); code != http.StatusOK || s.p.created != 1 {
		t.Errorf("resubmit = %d with %d sandboxes", code, s.p.created)
	}

	dest := t.TempDir()
	got, err := s.c.pullToDir(t.Context(), spec.ID, "out/deep", dest)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"f", "twin"} { // two names of one file
		if raw, _ := os.ReadFile(filepath.Join(got, name)); string(raw) != "made\n" {
			t.Errorf("pulled %s = %q", name, raw)
		}
	}
	if len(s.p.kept) != 2 || s.p.kept[1] > 5*time.Minute {
		t.Errorf("after the pull, kept %v", s.p.kept)
	}
	if _, err := s.c.pullToDir(t.Context(), spec.ID, "out/none", dest); err == nil || !strings.Contains(err.Error(), "not in the job's checkout") {
		t.Errorf("pulling a missing path: %v", err)
	}

	// tar exits 1 when a file changed as it was read, and the archive is good; 2 is a failure.
	realTar, err := exec.LookPath("tar")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	for _, exit := range []int{1, 2} {
		if err := os.WriteFile(filepath.Join(bin, "tar"), fmt.Appendf(nil, "#!/bin/sh\n%s \"$@\"\nexit %d\n", realTar, exit), 0o755); err != nil {
			t.Fatal(err)
		}
		got, err := s.c.pullToDir(t.Context(), spec.ID, "out/deep/f", t.TempDir())
		if exit == 2 {
			if err == nil || !strings.Contains(err.Error(), "couldn't pack") {
				t.Errorf("pulling when tar fails: %v", err)
			}
		} else if raw, _ := os.ReadFile(got); err != nil || string(raw) != "made\n" {
			t.Errorf("pulling a file that changed: %q, %v", raw, err)
		}
	}
	s.skew = 10 * time.Minute
	if _, err := s.c.pullToDir(t.Context(), spec.ID, "README.md", dest); err == nil || !strings.Contains(err.Error(), sandboxGoneMessage) {
		t.Errorf("pulling after the keep window: %v", err)
	}
}

func TestSandboxHostFollowsARunningJob(t *testing.T) {
	needSandboxShell(t)
	s := newSandboxTest(t)
	spec := s.spec("echo one; while [ ! -e ../go ]; do sleep 0.1; done; printf 'two\\xff'")
	s.mustSubmit(spec)
	started := time.Now()
	for {
		j, err := s.c.job(t.Context(), spec.ID, 20)
		if err != nil {
			t.Fatal(err)
		}
		if j.LogBytes > 0 {
			if j.State != "running" || j.Tail != "one\n" || j.Budget.RunningUSD <= 0 {
				t.Fatalf("job = %+v", j)
			}
			break
		}
	}
	if d := time.Since(started); d > 10*time.Second {
		t.Errorf("the first output took %v to show", d)
	}
	if got := s.logText(spec.ID); got != "one\n" {
		t.Errorf("log while running = %q", got)
	}
	if err := os.WriteFile(filepath.Join(s.h.root, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if j := s.wait(spec.ID); j.State != "done" || *j.Exit != 0 {
		t.Fatalf("job = %+v", j)
	}
	if got := s.logText(spec.ID); got != "one\ntwo\xff" {
		t.Errorf("log = %q", got)
	}
}

func TestSandboxHostTimesOut(t *testing.T) {
	needSandboxShell(t)
	s := newSandboxTest(t)
	spec := s.spec("echo start; sleep 60")
	spec.TimeoutSec = 1
	s.mustSubmit(spec)
	j := s.wait(spec.ID)
	if j.State != "done" || *j.Exit != 124 || s.logText(spec.ID) != "start\n\n[box] timed out after 1s\n" {
		t.Fatalf("job = %+v, log %q", j, s.logText(spec.ID))
	}
}

func TestSandboxHostLosesADeadJob(t *testing.T) {
	needSandboxShell(t)
	s := newSandboxTest(t)
	spec := s.spec(`echo last words; kill -9 $(cat ../.agent-box/pid); sleep 1`)
	s.mustSubmit(spec)
	if j := s.wait(spec.ID); j.State != "lost" || j.Exit != nil || !strings.Contains(s.logText(spec.ID), "last words") {
		t.Fatalf("job = %+v, log %q", j, s.logText(spec.ID))
	}
	if len(s.p.live) != 0 {
		t.Errorf("its sandbox is still there: %v", s.p.live)
	}
}

func TestSandboxHostCancels(t *testing.T) {
	needSandboxShell(t)
	s := newSandboxTest(t)
	spec := s.spec("echo working; sleep 60")
	s.mustSubmit(spec)
	for s.logText(spec.ID) == "" {
		time.Sleep(20 * time.Millisecond)
	}
	r, err := s.c.cancel(t.Context(), spec.ID)
	if err != nil || !r.Cancelled || r.Exit != 137 {
		t.Fatalf("cancel = %+v, %v", r, err)
	}
	if j := s.wait(spec.ID); j.State != "cancelled" || *j.Exit != 137 || j.Tail != "working\n" {
		t.Fatalf("job = %+v", j)
	}
	if len(s.p.live) != 0 {
		t.Errorf("its sandbox is still there: %v", s.p.live)
	}
	if r, err = s.c.cancel(t.Context(), spec.ID); err != nil || !r.Cancelled {
		t.Errorf("cancelling again = %+v, %v", r, err)
	}
}

// record puts a running job on the books without running anything.
func (s *sandboxTest) record(id string, change func(*sandboxJob)) {
	s.t.Helper()
	now := s.h.now()
	j := &sandboxJob{ID: id, Size: "small", State: "running", Sandbox: sandboxRef{ID: "sbx-" + id}, RateUSD: 0.002, CreatedAt: now, StartedAt: &now, Deadline: now.Add(time.Hour)}
	s.p.live[j.Sandbox.ID] = id
	if change != nil {
		change(j)
	}
	if err := s.h.update(s.t.Context(), func(st *sandboxState) error { st.Jobs = append(st.Jobs, j); return nil }); err != nil {
		s.t.Fatal(err)
	}
}

func TestSandboxHostTurnsRunsAway(t *testing.T) {
	s := newSandboxTest(t)
	s.p.execErr = errors.New("connection reset") // the recorded job can't be asked after
	put := func(body map[string]any) {
		t.Helper()
		if err := s.c.doJSON(t.Context(), http.MethodPut, "/v1/config", body, nil); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want int, text string) {
		t.Helper()
		if code, body := s.submit(s.spec("true")); code != want || !strings.Contains(body, text) {
			t.Errorf("submit = %d %s, want %d with %q", code, body, want, text)
		}
	}
	if err := s.c.pause(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	check(http.StatusLocked, "paused")
	if err := s.c.pause(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	s.record("other."+s.ref, nil)
	put(map[string]any{"maxConcurrent": 1})
	check(http.StatusConflict, "(1/1)")
	put(map[string]any{"maxConcurrent": 5, "capUSD": 3})
	s.skew = 30 * time.Minute // 1800 s at $0.002
	check(http.StatusPaymentRequired, "Monthly spend cap ($3.00) reached.")
	put(map[string]any{"capUSD": 100, "maxTimeoutSec": 30})
	check(http.StatusBadRequest, "timeout_cap")
	if s.p.created != 0 {
		t.Errorf("%d sandboxes were created", s.p.created)
	}
}

func TestSandboxHostRefusesASizeItLacks(t *testing.T) {
	s := newSandboxTest(t)
	spec := s.spec("true")
	spec.Size = "gpu"
	if code, body := s.submit(spec); code != http.StatusBadRequest {
		t.Errorf("submit = %d %s", code, body)
	}
}

func TestSandboxHostStartFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		set  func(*fakeSandboxes)
		want int
	}{
		"no credit":      {func(p *fakeSandboxes) { p.createErr = &cloudHTTPStatusError{status: 402, msg: "suspended"} }, 402},
		"over the limit": {func(p *fakeSandboxes) { p.createErr = &cloudHTTPStatusError{status: 429, msg: "slow down"} }, 409},
		"unreachable":    {func(p *fakeSandboxes) { p.createErr = errors.New("no route") }, 409},
		"bad key":        {func(p *fakeSandboxes) { p.createErr = &cloudHTTPStatusError{status: 401, msg: "who"} }, 401},
		"refused":        {func(p *fakeSandboxes) { p.createErr = &cloudHTTPStatusError{status: 400, msg: "bad"} }, 424},
		"launch":         {func(p *fakeSandboxes) { p.execErr = errors.New("reset") }, 409},
	} {
		s := newSandboxTest(t)
		tc.set(s.p)
		spec := s.spec("true")
		if code, body := s.submit(spec); code != tc.want {
			t.Errorf("%s: submit = %d %s, want %d", name, code, body, tc.want)
		}
		if len(s.p.live) != 0 {
			t.Errorf("%s: left sandboxes %v", name, s.p.live)
		}
		j, err := s.c.job(t.Context(), spec.ID, 0)
		if err != nil || j.State != "lost" {
			t.Errorf("%s: job = %+v, %v", name, j, err)
		}
		// Only a create that nobody answered may have left a sandbox, which lives half an hour.
		if billed := j.Cost.USD > 1; billed != (name == "unreachable") {
			t.Errorf("%s: cost = $%.2f", name, j.Cost.USD)
		}
		if name == "launch" { // its next turn in the queue starts it anew, which fails again on Windows
			s.p.execErr = nil
			if code, body := s.submit(spec); code == http.StatusOK {
				t.Errorf("%s: sent again = %d %s", name, code, body)
			}
		}
	}
}

func TestSandboxHostCancelWhileStarting(t *testing.T) {
	s := newSandboxTest(t)
	spec := s.spec("true")
	s.p.onCreate = func() {
		if r, err := s.c.cancel(t.Context(), spec.ID); err != nil || !r.Cancelled {
			t.Errorf("cancel = %+v, %v", r, err)
		}
	}
	if code, body := s.submit(spec); code != http.StatusFailedDependency || !strings.Contains(body, "was cancelled") {
		t.Errorf("submit = %d %s", code, body)
	}
	if j, err := s.c.job(t.Context(), spec.ID, 0); err != nil || j.State != "cancelled" || len(s.p.live) != 0 {
		t.Errorf("job = %+v, %v, sandboxes %v", j, err, s.p.live)
	}
}

func TestSandboxHostLostSandboxes(t *testing.T) {
	s := newSandboxTest(t)
	s.record("gone."+s.ref, func(j *sandboxJob) { delete(s.p.live, j.Sandbox.ID) })
	s.record("expired."+s.ref, func(j *sandboxJob) { j.Deadline = j.CreatedAt.Add(time.Minute) })
	s.skew = 2 * time.Minute
	for _, id := range []string{"gone", "expired"} {
		j, err := s.c.job(t.Context(), id+"."+s.ref, 0)
		if err != nil || j.State != "lost" {
			t.Errorf("%s = %+v, %v", id, j, err)
		}
		if id == "expired" && (j.Cost.USD < 0.1199 || j.Cost.USD > 0.1201) {
			t.Errorf("expired cost = %v, want its minute", j.Cost.USD)
		}
	}

	// A service that can't be reached says nothing about the job.
	s.record("fine."+s.ref, nil)
	for _, e := range []error{errors.New("reset"), &cloudHTTPStatusError{status: 429, msg: "slow"}} {
		s.p.execErr = e
		_, err := s.c.job(t.Context(), "fine."+s.ref, 0)
		var se *cloudHTTPStatusError
		if !errors.As(err, &se) || !passingStatus(se.status) {
			t.Errorf("with %v, job error = %v", e, err)
		}
	}
	s.p.killErr = errors.New("reset")
	if _, err := s.c.cancel(t.Context(), "fine."+s.ref); err == nil {
		t.Error("a cancel that couldn't delete the sandbox said it had")
	}
}

// box dies after it gave the sandbox its long life and before it launched the job.
func TestSandboxHostDiesBeforeTheLaunch(t *testing.T) {
	needSandboxShell(t)
	s := newSandboxTest(t)
	spec := s.spec("true")
	s.p.onExtend = func() { // what another box process sees from here on
		j, err := s.c.job(t.Context(), spec.ID, 0)
		if err != nil || j.State != "running" || s.logText(spec.ID) != "" {
			t.Errorf("just after: job = %+v, %v", j, err)
		}
		s.skew = 3 * time.Minute
		if j, err = s.c.job(t.Context(), spec.ID, 0); err != nil || j.State != "lost" || len(s.p.live) != 0 {
			t.Errorf("later: job = %+v, %v, sandboxes %v", j, err, s.p.live)
		}
	}
	s.submit(spec)
}

// The launch worked, its answer was lost, and the sandbox can't be deleted.
func TestSandboxHostUnsureOfTheLaunch(t *testing.T) {
	needSandboxShell(t)
	s := newSandboxTest(t)
	s.p.killErr = errors.New("reset")
	s.p.afterExec = func(script string) error {
		if strings.Contains(script, "setsid") {
			return errors.New("reset")
		}
		return nil
	}
	spec := s.spec("exit 3")
	if code, body := s.submit(spec); code != http.StatusBadGateway {
		t.Fatalf("submit = %d %s; a turned-away job runs again elsewhere", code, body)
	}
	if j := s.wait(spec.ID); j.State != "done" || *j.Exit != 3 {
		t.Errorf("job = %+v", j)
	}
}

func TestSandboxHostDeletesALostSandbox(t *testing.T) {
	s := newSandboxTest(t)
	s.record("there."+s.ref, nil)
	s.p.execErr, s.p.killErr = errSandboxGone, errors.New("reset")
	_, err := s.c.job(t.Context(), "there."+s.ref, 0)
	var se *cloudHTTPStatusError
	if !errors.As(err, &se) || !passingStatus(se.status) {
		t.Errorf("a sandbox that couldn't be deleted: %v", err)
	}
	s.p.killErr = nil
	if j, err := s.c.job(t.Context(), "there."+s.ref, 0); err != nil || j.State != "lost" || len(s.p.live) != 0 {
		t.Errorf("job = %+v, %v, sandboxes %v", j, err, s.p.live)
	}

	s.record("late."+s.ref, nil)
	s.p.killErr = &cloudHTTPStatusError{status: 401, msg: "who"}
	s.skew = 2 * time.Hour
	if j, err := s.c.job(t.Context(), "late."+s.ref, 0); err != nil || j.State != "lost" || j.Cost.USD < 7.1 || j.Cost.USD > 7.3 {
		t.Errorf("past its time limit, job = %+v, %v; want its hour billed", j, err)
	}
}

func TestSandboxHostLogTrouble(t *testing.T) {
	needSandboxShell(t)
	s := newSandboxTest(t)
	spec := s.spec("echo last words; exit 3")
	s.mustSubmit(spec)
	s.p.readErr = errors.New("reset")
	s.ended()
	_, err := s.c.job(t.Context(), spec.ID, 0)
	var se *cloudHTTPStatusError
	if !errors.As(err, &se) || !passingStatus(se.status) {
		t.Errorf("a log that can't be read yet: %v", err)
	}
	s.skew = 2 * time.Minute
	j, err := s.c.job(t.Context(), spec.ID, 0)
	if err != nil || j.State != "done" || *j.Exit != 3 {
		t.Fatalf("job = %+v, %v; want its exit code without its log", j, err)
	}
	if got := s.logText(spec.ID); !strings.Contains(got, "couldn't be copied") || !strings.HasSuffix(got, "\nlast words\n") {
		t.Errorf("log = %q", got)
	}

	s = newSandboxTest(t)
	s.h.maxLog = 4
	spec = s.spec("echo first; echo last")
	s.mustSubmit(spec)
	s.wait(spec.ID)
	if got := s.logText(spec.ID); !strings.HasPrefix(got, "first\n[box] this log is longer") || !strings.HasSuffix(got, "\nfirst\nlast\n") {
		t.Errorf("a long log = %q", got)
	}
}

// An asker with little time, long after the job ended, whose copy of the log is cut short.
func TestSandboxHostLogOutlastsAnAsker(t *testing.T) {
	needSandboxShell(t)
	s := newSandboxTest(t)
	spec := s.spec("echo a whole log; exit 3")
	s.mustSubmit(spec)
	s.ended()
	s.skew = 2 * time.Minute
	s.p.slowRead = func(ctx context.Context) { <-ctx.Done() }
	short, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if _, err := s.c.job(short, spec.ID, 0); err == nil {
		t.Error("a log cut short by its asker was recorded")
	}
	// Meanwhile another asker reads all of it, and records the end first.
	s.p.slowRead = func(context.Context) {
		s.p.slowRead = nil
		if j, err := s.c.job(t.Context(), spec.ID, 0); err != nil || j.State != "done" {
			t.Errorf("job = %+v, %v", j, err)
		}
	}
	if j, err := s.c.job(t.Context(), spec.ID, 0); err != nil || *j.Exit != 3 || s.logText(spec.ID) != "a whole log\n" {
		t.Errorf("job = %+v, %v, log %q", j, err, s.logText(spec.ID))
	}
	if left, _ := filepath.Glob(filepath.Join(s.h.dir, "logs", ".log-*")); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// ended waits until the job in the sandbox wrote its exit code.
func (s *sandboxTest) ended() {
	s.t.Helper()
	for range 300 {
		if _, err := os.Stat(s.h.control("exit")); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.t.Fatal("the job didn't end")
}

func TestSandboxHostCancelsAnEndedJob(t *testing.T) {
	needSandboxShell(t)
	s := newSandboxTest(t)
	spec := s.spec("echo result; exit 3")
	s.mustSubmit(spec)
	s.ended()
	if r, err := s.c.cancel(t.Context(), spec.ID); err != nil || r.Cancelled || r.Exit != 3 {
		t.Errorf("cancel = %+v, %v", r, err)
	}
	if j, err := s.c.job(t.Context(), spec.ID, 0); err != nil || j.State != "done" || s.logText(spec.ID) != "result\n" {
		t.Errorf("job = %+v, %v", j, err)
	}
}

// Whoever cancels or stops a job may be the last to ask about it, so its end is recorded then even if
// its log can't be read: nobody else would, and it would go on being billed.
func TestSandboxHostRecordsAnEndedJobWithNoLog(t *testing.T) {
	needSandboxShell(t)
	for name, end := range map[string]func(*sandboxTest, string) error{
		"cancel": func(s *sandboxTest, id string) error {
			r, err := s.c.cancel(t.Context(), id)
			if err == nil && (r.Cancelled || r.Exit != 3) {
				err = fmt.Errorf("cancel = %+v", r)
			}
			return err
		},
		"stop": func(s *sandboxTest, _ string) error {
			_, err := s.c.stop(t.Context())
			if err == nil && len(s.p.live) != 0 {
				err = fmt.Errorf("left %v", s.p.live)
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSandboxTest(t)
			spec := s.spec("echo result; exit 3")
			s.mustSubmit(spec)
			s.ended()
			s.p.readErr = errors.New("reset")
			if err := end(s, spec.ID); err != nil {
				t.Error(err)
			}
			st, err := s.h.load(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if j := st.job(spec.ID); j.State != "done" || j.Exit == nil || *j.Exit != 3 || j.BilledTo == nil || !j.BilledTo.Before(j.Deadline) {
				t.Errorf("recorded %+v", j)
			}
			if log := s.logText(spec.ID); !strings.Contains(log, "couldn't be copied") || !strings.HasSuffix(log, "result\n") {
				t.Errorf("log = %q", log)
			}
		})
	}
}

func TestSandboxHostCancelsALostJob(t *testing.T) {
	s := newSandboxTest(t)
	s.record("gone."+s.ref, func(j *sandboxJob) { delete(s.p.live, j.Sandbox.ID) })
	for range 2 { // as it is found lost, and once it is known to be
		if r, err := s.c.cancel(t.Context(), "gone."+s.ref); err == nil || !strings.Contains(err.Error(), "was lost") {
			t.Errorf("cancel = %+v, %v", r, err)
		}
	}
}

// A job whose sandbox its record doesn't name yet, since it is still starting.
func TestSandboxHostStopsAStartingJob(t *testing.T) {
	s := newSandboxTest(t)
	s.record("starting."+s.ref, func(j *sandboxJob) { j.State, j.Sandbox, j.StartedAt = "queued", sandboxRef{}, nil })
	if n, err := s.c.stop(t.Context()); err != nil || n != 1 || len(s.p.live) != 0 {
		t.Errorf("stop = %d, %v, left %v", n, err, s.p.live)
	}
}

func TestSandboxHostStopsAnEndedJob(t *testing.T) {
	needSandboxShell(t)
	s := newSandboxTest(t)
	spec := s.spec("exit 3")
	s.mustSubmit(spec)
	s.ended()
	if n, err := s.c.stop(t.Context()); err != nil || n != 0 || len(s.p.live) != 0 {
		t.Errorf("stop = %d, %v, left %v", n, err, s.p.live)
	}
	if j, err := s.c.job(t.Context(), spec.ID, 0); err != nil || j.State != "done" || j.Cost.USD > 0.1 {
		t.Errorf("job = %+v, %v; want its result, and no keep billed", j, err)
	}
}

func TestSandboxHostStop(t *testing.T) {
	s := newSandboxTest(t)
	s.record("running."+s.ref, nil)
	s.record("kept."+s.ref, func(j *sandboxJob) {
		until := j.CreatedAt.Add(time.Hour)
		j.State, j.EndedAt, j.KeepUntil, j.BilledTo = "done", &j.CreatedAt, &until, &until
	})
	s.p.live["sbx-elsewhere"] = "elsewhere." + s.ref
	n, err := s.c.stop(t.Context())
	if err != nil || n != 2 || len(s.p.live) != 0 {
		t.Fatalf("stop = %d, %v, left %v", n, err, s.p.live)
	}
	j, err := s.c.job(t.Context(), "kept."+s.ref, 0)
	if err != nil || j.State != "done" || j.Cost.USD > 0.1 {
		t.Errorf("kept job = %+v, %v; its hour of keep is still billed", j, err)
	}
}

func TestSandboxHostConfig(t *testing.T) {
	s := newSandboxTest(t)
	var c sandboxConfig
	if err := s.c.doJSON(t.Context(), http.MethodPut, "/v1/config", map[string]any{"capUSD": 7.5}, &c); err != nil {
		t.Fatal(err)
	}
	if want := (sandboxConfig{CapUSD: 7.5, MaxConcurrent: 4, MaxTimeoutSec: 3600, KeepSec: 300, Mode: "sandbox"}); c != want {
		t.Errorf("config = %+v, want %+v", c, want)
	}
	for _, bad := range []map[string]any{
		{"capUSD": -1}, {"maxConcurrent": 0}, {"maxConcurrent": 101}, {"maxTimeoutSec": 86400},
		{"keepSec": 86000}, {"mode": "function"}, {"surprise": 1},
	} {
		var se *cloudHTTPStatusError
		if err := s.c.doJSON(t.Context(), http.MethodPut, "/v1/config", bad, nil); !errors.As(err, &se) || se.status != 400 {
			t.Errorf("%v: %v", bad, err)
		}
	}
	p, err := s.h.probe(t.Context())
	if err != nil || p.Budget.CapUSD != 7.5 || p.MaxConcurrent != 4 || p.Running != 0 {
		t.Errorf("probe = %+v, %v", p, err)
	}
	s.p.checkErr = &cloudHTTPStatusError{status: 401, msg: "bad key"}
	if cand, _ := s.c.probeStatus(t.Context()); cand.Reachable || cand.Error != "bad key" {
		t.Errorf("probe with a bad key = %+v", cand)
	}
}

// The defaults are settings the host itself takes, however short a sandbox's life is.
func TestSandboxHostShortLife(t *testing.T) {
	s := newSandboxTest(t)
	s.p.maxLife = 55 * time.Minute
	var c sandboxConfig
	if err := s.c.doJSON(t.Context(), http.MethodPut, "/v1/config", map[string]any{"capUSD": 1}, &c); err != nil || c.MaxTimeoutSec != 45*60 {
		t.Errorf("config = %+v, %v", c, err)
	}
}

func TestSandboxHostMonthAndForgetting(t *testing.T) {
	s := newSandboxTest(t)
	ended := func(ago time.Duration) func(*sandboxJob) {
		return func(j *sandboxJob) {
			j.CreatedAt = j.CreatedAt.Add(-ago)
			end := j.CreatedAt.Add(time.Minute)
			j.State, j.EndedAt, j.BilledTo = "done", &end, &end
		}
	}
	s.record("old."+s.ref, ended(40*24*time.Hour))
	s.record("new."+s.ref, ended(0))
	st, err := s.h.load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if st.job("old."+s.ref) != nil || st.job("new."+s.ref) == nil {
		t.Errorf("jobs kept: %+v", st.Jobs)
	}
	if b := st.budget(s.h.now()); b.SpentUSD < 0.1199 || b.SpentUSD > 0.1201 {
		t.Errorf("spent = %v", b.SpentUSD)
	}
	// A correction (#838) counts in its own month.
	month := s.h.now().UTC().Format("2006-01")
	for _, tc := range []struct {
		month string
		usd   float64
		want  float64
	}{{month, 2, 2.12}, {month, -5, 0}, {"2020-01", 2, 0.12}} {
		if err := s.c.doJSON(t.Context(), http.MethodPut, "/v1/config", map[string]any{"spentAdjust": dash.SpentAdjust{Month: tc.month, USD: tc.usd}}, nil); err != nil {
			t.Fatal(err)
		}
		p, err := s.h.probe(t.Context())
		if err != nil || math.Abs(p.Budget.SpentUSD-tc.want) > 1e-4 || p.SpentAdjust.USD != tc.usd {
			t.Errorf("%+v: probe %+v, %v; %+v", tc, p, err, p.Budget)
		}
	}
	// A total below what running jobs have run up holds, and typing another replaces it.
	now := time.Date(2026, 11, 24, 17, 0, 0, 0, time.UTC)
	from, end := now.Add(-100*time.Second), now.Add(-50*time.Second)
	run := &sandboxState{Config: &sandboxConfig{}, Jobs: []*sandboxJob{
		{ID: "done", State: "done", RateUSD: 0.02, CreatedAt: from, EndedAt: &end, BilledTo: &end},
		{ID: "running", State: "running", Sandbox: sandboxRef{ID: "s"}, RateUSD: 0.04, CreatedAt: from, Deadline: now.Add(time.Hour)},
	}}
	if b := run.budget(now); math.Abs(b.SpentUSD-1) > 1e-9 || math.Abs(b.RunningUSD-4) > 1e-9 {
		t.Fatalf("budget = %+v", b)
	}
	for _, total := range []float64{2, 2, 0, 9} {
		adj, err := spentAdjust(cloudProbeResponse{Budget: run.budget(now), SpentAdjust: &run.Config.SpentAdjust}, total)
		if err != nil {
			t.Fatal(err)
		}
		run.Config.SpentAdjust = adj
		if b := run.budget(now); math.Abs(b.SpentUSD+b.RunningUSD-total) > 1e-4 || b.SpentUSD < 0 || b.RunningUSD < 0 {
			t.Errorf("total %v: %+v with %+v", total, b, adj)
		}
	}
}
