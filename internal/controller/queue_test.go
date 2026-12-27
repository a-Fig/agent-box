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
func TestQueueScenario(t *testing.T) { runScenario(t, "queue-scenario.json") }

// runScenario runs a shared scenario's steps against a fresh manager.
func runScenario(t *testing.T, name string) {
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
	if err := json.Unmarshal(readFixture(t, name), &scenario); err != nil {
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
	if a, err := box.StartTicket(ctx, "web.1", "pc", nil); err != nil || a.State != TicketStarted {
		t.Fatalf("StartTicket = %+v, %v", a, err)
	}
	if a, err := box.ReleaseTicket(ctx, "api.1", TicketRelease{Host: "pc", Why: WhyUnfit, Unfit: true}); err != nil || a.State != TicketGone || a.Why != WhyUnfit {
		t.Fatalf("ReleaseTicket = %+v, %v", a, err)
	}
	if a, err := box.DropTicket(ctx, "web.1"); err != nil || a.State != TicketStarted {
		t.Fatalf("DropTicket = %+v, %v", a, err)
	}
	if _, err := box.StartTicket(ctx, "web.1", "pc", nil); err == nil || err.(*APIError).Status != http.StatusConflict {
		t.Fatalf("a start with no ticket: %v", err)
	}
}

// Passed and PassedJobs survive a manager restart, and reverting a reservation after restart
// still undoes the pass credit (#847).
func TestQueuePassedSurvivesRestart(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	file := filepath.Join(t.TempDir(), "queue.json")
	pcState := func(freeCPU int) dash.State {
		return dash.State{
			Machines: []dash.Machine{{
				ID: "pc", Name: "pc", Mode: dash.ModeShared,
				Free:     &dash.Space{CPU: freeCPU, Memory: -1, Instances: -1, Disk: -1, GPU: 2},
				MostFree: &dash.Space{CPU: 8, Memory: -1, Instances: -1, Disk: -1, GPU: 2},
				Config: dash.Config{Sizes: []dash.SizeSpec{
					{Name: "small", CPUs: 2, Memory: 2 << 30, Disk: 18 << 30},
					{Name: "medium", CPUs: 4, Memory: 4 << 30, Disk: 30 << 30},
				}},
			}},
		}
	}
	start := func(freeCPU int) (*Client, *MemServer) {
		s := &MemServer{HostToken: "host-tok", ClientToken: "client-tok", Now: func() time.Time { return now }, QueueFile: file}
		s.sawHostLocked("pc", pcState(freeCPU), now)
		srv := httptest.NewServer(s)
		t.Cleanup(srv.Close)
		return &Client{URL: srv.URL, Token: "client-tok"}, s
	}
	ctx := context.Background()
	box, _ := start(2)
	// med waits for 4 CPUs; s1 starts (2 passed), then s2 reserves (4 passed, pending).
	if a, err := box.AddTicket(ctx, TicketRequest{Job: "med.1", Size: "medium", Agent: dash.Agent{Session: "a"}, Hosts: []TicketHost{{ID: "pc"}}}); err != nil || a.State != TicketWaiting {
		t.Fatalf("med.1 = %+v, %v", a, err)
	}
	if a, err := box.AddTicket(ctx, TicketRequest{Job: "s1.1", Size: "small", Agent: dash.Agent{Session: "b"}, Hosts: []TicketHost{{ID: "pc"}}}); err != nil || a.State != TicketReserved {
		t.Fatalf("s1.1 = %+v, %v", a, err)
	}
	if _, err := box.StartTicket(ctx, "s1.1", "pc", nil); err != nil {
		t.Fatal(err)
	}
	// Restart past bootSettle with 2 free CPUs; s1's committed +2 credit persists, s2 reserves (+2 pending -> 4).
	now = now.Add(15 * time.Second)
	box, _ = start(2)
	if a, err := box.AddTicket(ctx, TicketRequest{Job: "s2.1", Size: "small", Agent: dash.Agent{Session: "c"}, Hosts: []TicketHost{{ID: "pc"}}}); err != nil || a.State != TicketReserved {
		t.Fatalf("s2.1 = %+v, %v", a, err)
	}
	// Restart again while s2 is still reserved: s3 is blocked by med's hold (2+2=4).
	box, _ = start(2)
	if a, err := box.AddTicket(ctx, TicketRequest{Job: "s3.1", Size: "small", Agent: dash.Agent{Session: "d"}, Hosts: []TicketHost{{ID: "pc"}}}); err != nil || a.State != TicketWaiting {
		t.Fatalf("s3.1 while s2 reserved = %+v, %v", a, err)
	}
	// Cancelling s2 after the restart reverts its +2 credit (leaving med at 2 < 4), so s3 gets pc!
	if _, err := box.DropTicket(ctx, "s2.1"); err != nil {
		t.Fatal(err)
	}
	if got, err := box.CheckTickets(ctx, []string{"s3.1"}); err != nil || len(got) != 1 || got[0].State != TicketReserved || got[0].Host != "pc" {
		t.Fatalf("s3.1 after s2 cancelled = %+v, %v", got, err)
	}
}
