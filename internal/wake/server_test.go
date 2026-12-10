package wake

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/mode"
)

type fakeReader struct {
	duringUp func() // runs inside Up, as the reading is under way
	mu       sync.Mutex
	up       bool
	upErr    error
	machErr  error
	upCalls  int
	machines int
	machine  *Machine // what Machine reads; nil is a machine with room
	limits   []string // the caps Limit was asked to set
	limitErr error

	notReady bool   // up, and its services don't answer
	startErr error  // what Start fails with
	stopErr  error  // what Stop fails with
	stopDown bool   // a Stop that fails takes the runtime down all the same
	onStart  func() // runs inside Start, with the lock held
	starts   int
	stops    int
	readies  int // times Ready was asked: each could start a runtime that is off

	holds    string // what the runtime holds; "" is nothing
	idleErr  error  // what Idle and Drain fail with
	idles    int    // times Idle was asked
	drains   int    // times Drain was asked
	drained  bool   // a drain succeeded: the runtime refuses runs
	onDrain  func() // runs inside Drain, before it answers, without the lock
	stopWait chan struct{}
}

func (f *fakeReader) Idle(context.Context) (bool, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.idles++
	if !f.up {
		panic("Idle asked of a runtime that is off: on a real host that starts it")
	}
	return f.holds == "", f.holds, f.idleErr
}

func (f *fakeReader) Drain(context.Context) (bool, string, error) {
	if f.onDrain != nil {
		f.onDrain()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drains++
	if !f.up {
		panic("Drain asked of a runtime that is off: on a real host that starts it")
	}
	if f.idleErr != nil {
		return false, "", f.idleErr
	}
	f.drained = f.holds == ""
	return f.drained, f.holds, nil
}

func (f *fakeReader) Ready(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readies++
	return !f.notReady, nil
}

func (f *fakeReader) Start(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts++
	if f.onStart != nil {
		f.onStart()
	}
	return f.startErr
}

func (f *fakeReader) Stop(context.Context) error {
	if f.stopWait != nil {
		<-f.stopWait
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops++
	if f.stopErr != nil {
		if f.stopDown {
			f.up = false
		}
		return f.stopErr // and, without stopDown, the runtime stays as it was
	}
	f.up = false
	return nil
}

func (f *fakeReader) counts() (starts, stops int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts, f.stops
}

func (f *fakeReader) Up(ctx context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.upCalls++
	if f.duringUp != nil {
		f.duringUp()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return f.up, f.upErr
}

func (f *fakeReader) Machine(context.Context) (Machine, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.machines++
	if f.machine != nil {
		return *f.machine, f.machErr
	}
	return Machine{CPUPct: 4, CPUs: 8, MemTotal: 16 << 30, MemFree: 8 << 30, DiskFree: 50 << 30}, f.machErr
}

func (f *fakeReader) Limit(_ context.Context, cpus int, memory int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.limits = append(f.limits, fmt.Sprintf("%d CPUs, %s", cpus, mode.FormatBytes(memory)))
	return f.limitErr
}

func (f *fakeReader) limited() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.limits...)
}

func (f *fakeReader) setMachine(m Machine) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.machine = &m
}

func (f *fakeReader) set(up bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.up = up
}

// ownerClient asks as the owner, the way `tailscale serve` passes a request on.
type ownerClient struct{ login string }

func (o ownerClient) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if o.login != "" {
		r.Header.Set(LoginHeader, o.login)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// fromServe vouches for every connection, as if tailscale serve had made them all.
func fromServe(netip.AddrPort, netip.AddrPort) (bool, error) { return true, nil }

func testWaker(t *testing.T, read *fakeReader, now *time.Time) Client {
	t.Helper()
	srv := &Server{Owners: []string{" Owner@Example.com "}, ViaServe: fromServe, Read: read, Now: func() time.Time { return *now }}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return Client{URL: ts.URL, HTTP: &http.Client{Transport: ownerClient{"owner@example.com"}}}
}

func TestServerStateFollowsTheRuntime(t *testing.T) {
	now := time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC)
	read := &fakeReader{}
	c := testWaker(t, read, &now)

	off, err := c.State(context.Background())
	if err != nil || off.Runtime != Off || !off.Since.Equal(now) || off.Machine == nil || off.Machine.MemFree != 8<<30 {
		t.Fatalf("off: %+v, %v", off, err)
	}
	// Still off an hour later: since doesn't move.
	started := now
	now = now.Add(time.Hour)
	if st, err := c.State(context.Background()); err != nil || st.Runtime != Off || !st.Since.Equal(started) {
		t.Fatalf("still off: %+v, %v", st, err)
	}
	read.set(true)
	now = now.Add(time.Minute)
	if st, err := c.State(context.Background()); err != nil || st.Runtime != Ready || !st.Since.Equal(now) || st.Asleep() {
		t.Fatalf("ready: %+v, %v", st, err)
	}
}

// A burst of callers costs the machine one reading.
func TestServerReadsOnceForABurst(t *testing.T) {
	now := time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC)
	read := &fakeReader{}
	c := testWaker(t, read, &now)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := c.State(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if read.upCalls != 1 || read.machines != 1 {
		t.Fatalf("%d runtime and %d machine readings for one burst, want 1 and 1", read.upCalls, read.machines)
	}
	now = now.Add(stateFor)
	if _, err := c.State(context.Background()); err != nil || read.upCalls != 2 {
		t.Fatalf("after %s: %d readings, %v", stateFor, read.upCalls, err)
	}
}

func TestServerWhenTheMachineCannotBeRead(t *testing.T) {
	now := time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC)
	// The load is extra: the state still answers without it.
	c := testWaker(t, &fakeReader{machErr: errors.New("no counters")}, &now)
	if st, err := c.State(context.Background()); err != nil || st.Runtime != Off || st.Machine != nil {
		t.Fatalf("no machine reading: %+v, %v", st, err)
	}
	// A runtime that can't be read is no answer at all. The failure answers a burst like any
	// reading, is logged, and is read again after stateFor.
	read := &fakeReader{upErr: errors.New("wsl.exe: not found")}
	var logged []string
	srv := &Server{Owners: []string{"owner@example.com"}, ViaServe: fromServe, Read: read, Now: func() time.Time { return now },
		Logf: func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	c = Client{URL: ts.URL, HTTP: &http.Client{Transport: ownerClient{"owner@example.com"}}}
	for range 2 {
		if _, err := c.State(context.Background()); err == nil || !strings.Contains(err.Error(), "503") || !strings.Contains(err.Error(), "wsl.exe: not found") {
			t.Fatalf("err = %v", err)
		}
	}
	if read.upCalls != 1 || len(logged) != 1 || !strings.Contains(logged[0], "wsl.exe: not found") {
		t.Fatalf("%d readings, log %q: want one reading, logged once", read.upCalls, logged)
	}
	now = now.Add(stateFor)
	if _, err := c.State(context.Background()); err == nil || read.upCalls != 2 {
		t.Fatalf("after %s: %d readings, %v", stateFor, read.upCalls, err)
	}
}

// A caller that gives up doesn't stop the reading it started: the next caller gets it.
func TestServerReadingOutlivesItsCaller(t *testing.T) {
	now := time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC)
	gone, cancel := context.WithCancel(context.Background())
	read := &fakeReader{duringUp: cancel}
	srv := &Server{Read: read, Now: func() time.Time { return now }}
	if st, err := srv.state(gone); err != nil || st.Runtime != Off {
		t.Fatalf("a caller that gave up during the reading: %+v, %v", st, err)
	}
	if _, err := srv.state(context.Background()); err != nil || read.upCalls != 1 {
		t.Fatalf("the next caller: %d readings, %v", read.upCalls, err)
	}
	// One who had already gone when its turn came starts no reading.
	now = now.Add(stateFor)
	if _, err := srv.state(gone); err == nil || read.upCalls != 1 {
		t.Fatalf("a caller already gone: %d readings, %v", read.upCalls, err)
	}
}

// A slow reading answers for stateFor from when it ended, not from when it began.
func TestServerCountsFromTheEndOfAReading(t *testing.T) {
	now := time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC)
	read := &fakeReader{}
	read.duringUp = func() { now = now.Add(8 * time.Second) }
	srv := &Server{Read: read, Now: func() time.Time { return now }}
	if _, err := srv.state(context.Background()); err != nil {
		t.Fatal(err)
	}
	read.duringUp = nil
	now = now.Add(stateFor - time.Second)
	if _, err := srv.state(context.Background()); err != nil || read.upCalls != 1 {
		t.Fatalf("%d readings %s after a slow one ended, want 1", read.upCalls, stateFor-time.Second)
	}
}

func TestServerLetsOnlyOwnersIn(t *testing.T) {
	read := &fakeReader{}
	h := (&Server{Owners: []string{"owner@example.com"}, ViaServe: fromServe, Read: read}).Handler()
	for name, c := range map[string]struct {
		remote, login, method, path string
		want                        int
	}{
		"the owner":            {"127.0.0.1:5000", "OWNER@example.com", "GET", "/v1/state", 200},
		"another login":        {"127.0.0.1:5000", "guest@example.com", "GET", "/v1/state", 403},
		"no login":             {"127.0.0.1:5000", "", "GET", "/v1/state", 403},
		"not through loopback": {"100.64.0.9:5000", "owner@example.com", "GET", "/v1/state", 403},
		"another path":         {"127.0.0.1:5000", "owner@example.com", "GET", "/v1/stop", 404},
		"another method":       {"127.0.0.1:5000", "owner@example.com", "POST", "/v1/state", 405},
	} {
		r := httptest.NewRequest(c.method, c.path, nil)
		r.RemoteAddr = c.remote
		if c.login != "" {
			r.Header.Set(LoginHeader, c.login)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%s: %d, want %d", name, w.Code, c.want)
		}
	}
	if read.upCalls != 1 {
		t.Errorf("%d readings: only the owner's request may read the machine", read.upCalls)
	}
	// No owners lets nobody in.
	r := httptest.NewRequest("GET", "/v1/state", nil)
	r.RemoteAddr = "127.0.0.1:5000"
	r.Header.Set(LoginHeader, "owner@example.com")
	w := httptest.NewRecorder()
	(&Server{ViaServe: fromServe, Read: read}).Handler().ServeHTTP(w, r)
	if w.Code != 403 {
		t.Errorf("no owners: %d, want 403", w.Code)
	}
}

// The login header is believed only on a connection tailscale serve made. Any program on
// the machine reaches the waker's loopback port and can send the header itself: with the
// owner's login it used to get a 200.
func TestServerBelievesTheLoginOnlyFromServe(t *testing.T) {
	read := &fakeReader{}
	var logged []string
	for name, c := range map[string]struct {
		via  func(peer, local netip.AddrPort) (bool, error)
		want int
		logs bool
	}{
		"serve made the connection": {fromServe, 200, false},
		"a local program made it":   {func(netip.AddrPort, netip.AddrPort) (bool, error) { return false, nil }, 403, false},
		"it can't be told":          {func(netip.AddrPort, netip.AddrPort) (bool, error) { return false, errors.New("no table") }, 403, true},
		"yes, but with an error":    {func(netip.AddrPort, netip.AddrPort) (bool, error) { return true, errors.New("half read") }, 403, true},
		"nothing to ask":            {nil, 403, false},
	} {
		logged = nil
		srv := &Server{Owners: []string{"owner@example.com"}, ViaServe: c.via, Read: read,
			Logf: func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }}
		ts := httptest.NewServer(srv.Handler())
		// A real connection, with the owner's login forged the way a local program would.
		req, _ := http.NewRequest("GET", ts.URL+"/v1/state", nil)
		req.Header.Set(LoginHeader, "owner@example.com")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		ts.Close()
		if resp.StatusCode != c.want || (len(logged) > 0) != c.logs {
			t.Errorf("%s: %d, want %d; logged %q", name, resp.StatusCode, c.want, logged)
		}
	}
	if read.upCalls != 1 {
		t.Errorf("%d readings: only serve's request may read the machine", read.upCalls)
	}
	// ViaServe is asked about the caller's end and the waker's own.
	var peer, local netip.AddrPort
	srv := &Server{Owners: []string{"owner@example.com"}, Read: read, ViaServe: func(p, l netip.AddrPort) (bool, error) {
		peer, local = p, l
		return true, nil
	}}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/v1/state")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if want := strings.TrimPrefix(ts.URL, "http://"); local.String() != want || !peer.Addr().IsLoopback() || peer.Port() == 0 || peer == local {
		t.Errorf("asked about %s -> %s, want a loopback caller -> %s", peer, local, want)
	}
}

// A program on the machine can make ViaServe fail as often as it likes, so the log hears
// of it once a minute at most.
func TestServerLogsUnjudgedRequestsOnceAMinute(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	logged := 0
	h := (&Server{Owners: []string{"owner@example.com"}, Read: &fakeReader{}, Now: func() time.Time { return now },
		ViaServe: func(netip.AddrPort, netip.AddrPort) (bool, error) { return false, errors.New("no table") },
		Logf:     func(string, ...any) { logged++ }}).Handler()
	ask := func() {
		r := httptest.NewRequest("GET", "/v1/state", nil)
		r.RemoteAddr = "127.0.0.1:5000"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatalf("%d, want 403", w.Code)
		}
	}
	for range 50 {
		ask()
	}
	now = now.Add(refusedLogEvery - time.Second)
	ask()
	if logged != 1 {
		t.Fatalf("%d log lines for 51 refusals inside a minute, want 1", logged)
	}
	now = now.Add(time.Second)
	ask()
	if logged != 2 {
		t.Fatalf("%d log lines once the minute had passed, want 2", logged)
	}
}

// startWaker is a waker whose start waits on release between its looks at the runtime, so
// a test decides when the runtime comes up.
func startWaker(t *testing.T, read *fakeReader) (c Client, release chan struct{}) {
	t.Helper()
	release = make(chan struct{})
	// No Logf: a start a test leaves under way ends, within StartTimeout, after the test has.
	srv := &Server{Owners: []string{"owner@example.com"}, ViaServe: fromServe, Read: read, StartTimeout: 2 * time.Second,
		Sleep: func(ctx context.Context, _ time.Duration) error {
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return Client{URL: ts.URL, HTTP: &http.Client{Transport: ownerClient{"owner@example.com"}}}, release
}

// settled asks until the start under way has ended.
func settled(t *testing.T, c Client) State {
	t.Helper()
	for range 400 {
		st, err := c.State(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if st.Runtime != Starting {
			return st
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the start never ended")
	return State{}
}

func TestStartIsOneStartForEveryCaller(t *testing.T) {
	read := &fakeReader{}
	c, release := startWaker(t, read)
	ctx := context.Background()
	// Six callers at once, then one more after them.
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if st, err := c.Start(ctx); err != nil || st.Runtime != Starting || st.Since.IsZero() {
				t.Errorf("start = %+v, %v; want starting", st, err)
			}
		})
	}
	wg.Wait()
	if st, err := c.Start(ctx); err != nil || st.Runtime != Starting {
		t.Fatalf("a later start = %+v, %v; want the same start", st, err)
	}
	// While it is under way the state is the start itself.
	if st, err := c.State(ctx); err != nil || st.Runtime != Starting {
		t.Fatalf("state during the start = %+v, %v", st, err)
	}
	read.set(true)
	close(release)
	if st := settled(t, c); st.Runtime != Ready || st.Reason != "" {
		t.Fatalf("after the start: %+v, want ready", st)
	}
	if starts, stops := read.counts(); starts != 1 || stops != 0 {
		t.Fatalf("%d starts and %d stops for seven callers, want 1 and 0", starts, stops)
	}
	// Ready already: a start does nothing more.
	if st, err := c.Start(ctx); err != nil || st.Runtime != Ready {
		t.Fatalf("start of a ready runtime = %+v, %v", st, err)
	}
	if starts, _ := read.counts(); starts != 1 {
		t.Fatalf("a ready runtime was started again: %d starts", starts)
	}
}

func TestStartThatFailsSaysWhyAndLeavesNothingRunning(t *testing.T) {
	read := &fakeReader{startErr: errors.New("wsl.exe: no such distro")}
	c, _ := startWaker(t, read)
	ctx := context.Background()
	if st, err := c.Start(ctx); err != nil || st.Runtime != Starting {
		t.Fatalf("start = %+v, %v", st, err)
	}
	st := settled(t, c)
	if st.Runtime != Failed || st.Reason != "wsl.exe: no such distro" {
		t.Fatalf("after a failed start: %+v", st)
	}
	if starts, stops := read.counts(); starts != 1 || stops != 1 {
		t.Fatalf("%d starts and %d stops, want the failed runtime shut down once", starts, stops)
	}
	// A second failure is a new one: its time is its own, which is what box counts its
	// pause from.
	time.Sleep(40 * time.Millisecond) // past a coarse clock's tick (Windows: 15.6 ms)
	if st, err := c.Start(ctx); err != nil || st.Runtime != Starting {
		t.Fatalf("second start = %+v, %v", st, err)
	}
	again := settled(t, c)
	if again.Runtime != Failed || !again.Since.After(st.Since) {
		t.Fatalf("second failure %+v, want one later than the first's %s", again, st.Since)
	}
	if starts, stops := read.counts(); starts != 2 || stops != 2 {
		t.Fatalf("%d starts and %d stops after two failures", starts, stops)
	}
	// Failed is not the end: the next start tries again, and a good one clears it.
	read.mu.Lock()
	read.startErr, read.onStart = nil, func() { read.up = true }
	read.mu.Unlock()
	if st, err := c.Start(ctx); err != nil || st.Runtime != Starting {
		t.Fatalf("third start = %+v, %v", st, err)
	}
	if st := settled(t, c); st.Runtime != Ready || st.Reason != "" {
		t.Fatalf("after the third start: %+v", st)
	}
}

func TestStartThatTimesOutFailsAndStopsTheRuntime(t *testing.T) {
	// The distro comes up and its services never answer.
	read := &fakeReader{notReady: true, onStart: nil}
	read.onStart = func() { read.up = true }
	srv := &Server{Owners: []string{"owner@example.com"}, ViaServe: fromServe, Read: read, Logf: t.Logf,
		StartTimeout: 40 * time.Millisecond}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	c := Client{URL: ts.URL, HTTP: &http.Client{Transport: ownerClient{"owner@example.com"}}}
	if st, err := c.Start(context.Background()); err != nil || st.Runtime != Starting {
		t.Fatalf("start = %+v, %v", st, err)
	}
	st := settled(t, c)
	if st.Runtime != Failed || !strings.Contains(st.Reason, "not ready after 40ms") || !strings.Contains(st.Reason, "its services aren't all active") {
		t.Fatalf("after a start that timed out: %+v", st)
	}
	if _, stops := read.counts(); stops != 1 {
		t.Fatalf("%d stops: a runtime that never got ready must be shut down", stops)
	}
}

// Whether a runtime's services answer can only be asked inside it, and asking a runtime
// that has just stopped starts it. So no look asks, and neither does a start of a runtime
// that is already up: that one is left exactly as it was found, even if the start is the
// owner's own distro with boxd down.
func TestLookingNeverAsksInsideTheRuntime(t *testing.T) {
	for _, up := range []bool{false, true} {
		read := &fakeReader{up: up, notReady: true}
		now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
		c := testWaker(t, read, &now)
		want := Off
		if up {
			want = Ready
		}
		for range 3 {
			if st, err := c.State(context.Background()); err != nil || st.Runtime != want {
				t.Fatalf("up %v: state = %+v, %v; want %s", up, st, err, want)
			}
			now = now.Add(stateFor)
		}
		if up {
			if st, err := c.Start(context.Background()); err != nil || st.Runtime != Ready {
				t.Fatalf("start of a runtime that is up = %+v, %v", st, err)
			}
		}
		read.mu.Lock()
		readies, starts, stops := read.readies, read.starts, read.stops
		read.mu.Unlock()
		if readies != 0 || starts != 0 || stops != 0 {
			t.Fatalf("up %v: %d questions inside the runtime, %d starts, %d stops; want none", up, readies, starts, stops)
		}
	}
}

// A caller who gave up before the waker had read the machine gets no start.
func TestStartForACallerWhoHasGoneStartsNothing(t *testing.T) {
	read := &fakeReader{}
	srv := &Server{Owners: []string{"owner@example.com"}, ViaServe: fromServe, Read: read}
	ctx, cancel := context.WithCancel(context.Background())
	read.duringUp = cancel // the caller goes while the machine is being read
	if st, err := srv.start(ctx, mode.Size{Name: "small", SharedCPUs: 1, Memory: "2GiB"}); err == nil {
		t.Fatalf("start for a caller who had gone = %+v", st)
	}
	if starts, _ := read.counts(); starts != 0 || srv.starting {
		t.Fatalf("%d starts (starting %v) for a caller who had gone", starts, srv.starting)
	}
}

// A page in the owner's browser reaches the waker through serve with the owner's login. It
// can't send the start header, so it starts nothing.
func TestStartNeedsItsHeader(t *testing.T) {
	read := &fakeReader{}
	h := (&Server{Owners: []string{"owner@example.com"}, ViaServe: fromServe, Read: read, StartTimeout: 20 * time.Millisecond}).Handler()
	for value, want := range map[string]int{"": 403, "0": 403, "true": 403, "1": 202} {
		r := httptest.NewRequest("POST", "/v1/start", nil)
		r.RemoteAddr = "127.0.0.1:5000"
		r.Header.Set(LoginHeader, "owner@example.com")
		if value != "" {
			r.Header.Set(StartHeader, value)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("%s: %q: %d, want %d", StartHeader, value, w.Code, want)
		}
	}
	// And like every request, a start is the owners' only.
	r := httptest.NewRequest("POST", "/v1/start", nil)
	r.RemoteAddr = "127.0.0.1:5000"
	r.Header.Set(LoginHeader, "guest@example.com")
	r.Header.Set(StartHeader, "1")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	// The owner's one start runs beside its request, so it is given a moment to show.
	starts := 0
	for range 200 {
		if starts, _ = read.counts(); starts != 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // and its 20ms limit to pass, so any second start has shown too
	if starts, _ = read.counts(); w.Code != 403 || starts != 1 {
		t.Errorf("a guest's start: %d, and %d starts in all; want 403 and the owner's 1", w.Code, starts)
	}
}

func TestClientWakeWaitsForReadyOrSaysWhyNot(t *testing.T) {
	nap := func(ctx context.Context, _ time.Duration) error { time.Sleep(time.Millisecond); return ctx.Err() }
	read := &fakeReader{}
	read.onStart = func() { read.up = true }
	c, release := startWaker(t, read)
	close(release)
	if st, err := c.Wake(context.Background(), time.Millisecond, nap); err != nil || st.Runtime != Ready {
		t.Fatalf("wake = %+v, %v; want ready", st, err)
	}

	bad := &fakeReader{startErr: errors.New("the distro is gone")}
	c, _ = startWaker(t, bad)
	if st, err := c.Wake(context.Background(), time.Millisecond, nap); err == nil || !strings.Contains(err.Error(), "the distro is gone") || st.Runtime != Failed {
		t.Fatalf("wake of a runtime that can't start = %+v, %v", st, err)
	}

	// A start that never ends is waited on only as long as the caller allows.
	stuck := &fakeReader{}
	c, _ = startWaker(t, stuck)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if st, err := c.Wake(ctx, time.Millisecond, nap); err == nil || st.Runtime != Starting {
		t.Fatalf("wake past its deadline = %+v, %v", st, err)
	}
}

// A failed start whose runtime can't be shut down either leaves that runtime up. It reads
// as failed, not ready: nothing may be sent to a runtime that just failed to start.
func TestFailedStartThatCannotBeShutDownStaysFailed(t *testing.T) {
	read := &fakeReader{notReady: true, stopErr: errors.New("wsl.exe --terminate: access denied")}
	read.onStart = func() { read.up = true }
	srv := &Server{Owners: []string{"owner@example.com"}, ViaServe: fromServe, Read: read, StartTimeout: 30 * time.Millisecond}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	c := Client{URL: ts.URL, HTTP: &http.Client{Transport: ownerClient{"owner@example.com"}}}
	if st, err := c.Start(context.Background()); err != nil || st.Runtime != Starting {
		t.Fatalf("start = %+v, %v", st, err)
	}
	st := settled(t, c)
	if st.Runtime != Failed || !strings.Contains(st.Reason, "couldn't be shut down") || !strings.Contains(st.Reason, "access denied") {
		t.Fatalf("a failed start left up: %+v, want failed with both reasons", st)
	}
	// Once it is seen off, that is over: off with the failure's reason kept as failed.
	read.mu.Lock()
	read.up = false
	read.mu.Unlock()
	srv.mu.Lock()
	srv.at = time.Time{}
	srv.mu.Unlock()
	if st, err := c.State(context.Background()); err != nil || st.Runtime != Failed || srv.unstopped {
		t.Fatalf("after it went off: %+v, %v (unstopped %v)", st, err, srv.unstopped)
	}
}
