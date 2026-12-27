package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

// The Worker runs the same steps in controller/test/queue.test.mjs.
func TestQueueScenario(t *testing.T) {
	var scenario struct {
		Now   time.Time `json:"now"`
		Steps []struct {
			Name   string          `json:"name"`
			After  int             `json:"after"`
			Token  string          `json:"token"`
			Method string          `json:"method"`
			Path   string          `json:"path"`
			Body   json.RawMessage `json:"body"`
			Status int             `json:"status"`
			Expect any             `json:"expect"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(readFixture(t, "queue-scenario.json"), &scenario); err != nil {
		t.Fatal(err)
	}
	now := scenario.Now
	s := &MemServer{HostToken: "host-tok", ClientToken: "client-tok", Now: func() time.Time { return now }}
	tokens := map[string]string{"host": s.HostToken, "client": s.ClientToken}
	for _, step := range scenario.Steps {
		now = now.Add(time.Duration(step.After) * time.Second)
		req := httptest.NewRequest(step.Method, step.Path, bytes.NewReader(step.Body))
		if tok := tokens[step.Token]; tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != step.Status {
			t.Fatalf("%s: status %d, want %d: %s", step.Name, rec.Code, step.Status, rec.Body)
		}
		if step.Expect == nil {
			continue
		}
		var got any
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("%s: body %q: %v", step.Name, rec.Body, err)
		}
		assertSubset(t, got, step.Expect, step.Name)
	}
}

// boxd's manager keeps the line across a restart, and box's client reads and changes it.
func TestQueueClientAndRestart(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	file := filepath.Join(t.TempDir(), "queue.json")
	start := func() (*Client, *Client) {
		s := &MemServer{HostToken: "host-tok", ClientToken: "client-tok", Now: func() time.Time { return now }, QueueFile: file}
		srv := httptest.NewServer(s)
		t.Cleanup(srv.Close)
		return &Client{URL: srv.URL, Token: "client-tok"}, &Client{URL: srv.URL, Token: "host-tok"}
	}
	ctx := context.Background()
	box, owner := start()
	if _, err := owner.SetHostOff(ctx, "pc", true, "owner"); err != nil {
		t.Fatal(err)
	}
	for _, job := range []string{"api.1", "web.1"} {
		got, err := box.AddTicket(ctx, TicketRequest{Job: job, Size: "medium", Agent: dash.Agent{Session: "one", Worktree: "/home/me/secret"}, Hosts: []TicketHost{{ID: "pc"}}})
		if err != nil || got.State != TicketWaiting || got.Why != WhyOff {
			t.Fatalf("AddTicket(%s) = %+v, %v", job, got, err)
		}
	}
	if _, err := owner.FrontTicket(ctx, "web.1", "owner"); err != nil {
		t.Fatal(err)
	}

	box, _ = start() // this one has no off list, so the PC takes runs
	f, err := box.Fleet(ctx)
	if err != nil || len(f.Queue) != 2 || f.Queue[0].Job != "web.1" || !f.Queue[0].Front || f.Queue[0].Agent.Worktree != "" {
		t.Fatalf("after a restart the line is %+v, %v", f.Queue, err)
	}
	got, err := box.CheckTickets(ctx, []string{"web.1", "api.1"})
	if err != nil || len(got) != 2 || got[0].State != TicketReserved || got[0].Host != "pc" {
		t.Fatalf("CheckTickets = %+v, %v", got, err)
	}
	if a, err := box.StartTicket(ctx, "web.1", "pc"); err != nil || a.State != TicketStarted {
		t.Fatalf("StartTicket = %+v, %v", a, err)
	}
	if a, err := box.ReleaseTicket(ctx, "api.1", TicketRelease{Host: "pc", Why: WhyUnfit, Unfit: true}); err != nil || a.State != TicketGone || a.Why != WhyUnfit {
		t.Fatalf("ReleaseTicket = %+v, %v", a, err)
	}
	if a, err := box.DropTicket(ctx, "web.1"); err != nil || a.State != TicketStarted {
		t.Fatalf("DropTicket = %+v, %v", a, err)
	}
	if _, err := box.StartTicket(ctx, "web.1", "pc"); err == nil || err.(*APIError).Status != http.StatusConflict {
		t.Fatalf("a start with no ticket: %v", err)
	}
}
