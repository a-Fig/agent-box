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
)

type fakeReader struct {
	duringUp func() // runs inside Up, as the reading is under way
	mu       sync.Mutex
	up       bool
	upErr    error
	machErr  error
	upCalls  int
	machines int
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
	return Machine{CPUPct: 4, MemTotal: 16 << 30, MemFree: 8 << 30, DiskFree: 50 << 30}, f.machErr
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
		"another path":         {"127.0.0.1:5000", "owner@example.com", "GET", "/v1/start", 404},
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
