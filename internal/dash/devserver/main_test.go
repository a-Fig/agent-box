package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/dash/fixture"
)

var t0 = time.Date(2026, 11, 24, 17, 30, 0, 0, time.UTC)

func start(t *testing.T, scenario string) (*server, *httptest.Server) {
	t.Helper()
	sc, err := fixture.Build(scenario, t0)
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(sc, func() time.Time { return t0 })
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	return s, ts
}

func TestPageAndState(t *testing.T) {
	for _, name := range fixture.Names() {
		t.Run(name, func(t *testing.T) {
			s, ts := start(t, name)
			res, err := http.Get(ts.URL + "/")
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Content-Security-Policy"), "default-src 'self'") {
				t.Errorf("page: %d, CSP %q", res.StatusCode, res.Header.Get("Content-Security-Policy"))
			}
			res, err = http.Get(ts.URL + "/api/state")
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			var st dash.State
			if err := json.NewDecoder(res.Body).Decode(&st); err != nil || res.StatusCode != 200 || len(st.Boxes) != len(s.sc.State.Boxes) {
				t.Errorf("state: %d, %d boxes, %v", res.StatusCode, len(st.Boxes), err)
			}
		})
	}
}

// Ten minutes of each scenario played forward. The browser tests all run with -still, so only this
// and TestEvents play one.
func TestPlay(t *testing.T) {
	for _, name := range fixture.Names() {
		t.Run(name, func(t *testing.T) {
			s, _ := start(t, name)
			at := t0
			s.now = func() time.Time { return at }
			waiting := len(s.queue())
			for range 300 {
				at = at.Add(2 * time.Second)
				s.step()
			}
			if left := len(s.queue()); name == "full" && left >= waiting {
				t.Errorf("%d of %d queued jobs still wait", left, waiting)
			}
		})
	}
}

// The stream starts with the state, then sends what changes.
func TestEvents(t *testing.T) {
	s, ts := start(t, "busy")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/events", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	r := bufio.NewReader(res.Body)
	next := func() string {
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(line, "event: ") {
				return strings.TrimSpace(strings.TrimPrefix(line, "event: "))
			}
		}
	}
	if e := next(); e != dash.EventState {
		t.Fatalf("first event %q", e)
	}
	s.mu.Lock()
	s.step()
	s.mu.Unlock()
	if e := next(); e != dash.EventJob && e != dash.EventMachine && e != dash.EventBox {
		t.Errorf("then %q", e)
	}
}
