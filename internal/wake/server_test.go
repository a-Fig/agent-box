package wake

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeReader struct {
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

func testWaker(t *testing.T, read *fakeReader, now *time.Time) Client {
	t.Helper()
	srv := &Server{Owners: []string{" Owner@Example.com "}, Read: read, Now: func() time.Time { return *now }}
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
	// A runtime that can't be read is no answer at all, and isn't kept for the next caller.
	read := &fakeReader{upErr: errors.New("wsl.exe: not found")}
	c = testWaker(t, read, &now)
	for range 2 {
		if _, err := c.State(context.Background()); err == nil || !strings.Contains(err.Error(), "503") || !strings.Contains(err.Error(), "wsl.exe: not found") {
			t.Fatalf("err = %v", err)
		}
	}
	if read.upCalls != 2 {
		t.Fatalf("%d readings, want one per failed call", read.upCalls)
	}
}

// A caller that gives up doesn't stop the reading it started: the next caller gets it.
func TestServerReadingOutlivesItsCaller(t *testing.T) {
	now := time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC)
	read := &fakeReader{}
	srv := &Server{Read: read, Now: func() time.Time { return now }}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if st, err := srv.state(gone); err != nil || st.Runtime != Off {
		t.Fatalf("a caller that gave up: %+v, %v", st, err)
	}
	if _, err := srv.state(context.Background()); err != nil || read.upCalls != 1 {
		t.Fatalf("the next caller: %d readings, %v", read.upCalls, err)
	}
}

func TestServerLetsOnlyOwnersIn(t *testing.T) {
	read := &fakeReader{}
	h := (&Server{Owners: []string{"owner@example.com"}, Read: read}).Handler()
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
	(&Server{Read: read}).Handler().ServeHTTP(w, r)
	if w.Code != 403 {
		t.Errorf("no owners: %d, want 403", w.Code)
	}
}
