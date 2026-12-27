package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
)

// Two laptops on one account share its month, cap and jobs at once, and a job whose laptop went away
// still counts.
func TestLaptopsShareOneCount(t *testing.T) {
	ctx := context.Background()
	path := hostsTestPath(t)
	skew := time.Until(time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC))
	laptop := func(spent float64) *sandboxTest {
		s := newSandboxTest(t)
		s.skew = skew
		s.c.sandbox, s.c.app.HTTP = s.h, http.DefaultClient.Do
		start := s.h.now().Add(-time.Hour)
		end := start.Add(1000 * time.Second)
		if err := s.h.update(ctx, func(st *sandboxState) error {
			st.Jobs = append(st.Jobs, &sandboxJob{ID: "repo.old", State: "done", RateUSD: spent / 1000, CreatedAt: start, EndedAt: &end, BilledTo: &end})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	a, b := laptop(3), laptop(4)
	var later time.Duration
	srv := httptest.NewServer(&controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret", Now: func() time.Time { return a.h.now().Add(later) }})
	t.Cleanup(srv.Close)
	writeControllerConfigInDir(t, filepath.Dir(path), srv.URL, "client-secret")
	owner := &controller.Client{URL: srv.URL, Token: "host-secret"}
	client := &controller.Client{URL: srv.URL, Token: "client-secret"}
	probe := func(s *sandboxTest, spent float64, running int, why string) fleetCandidate {
		t.Helper()
		cand, p := s.c.probeWithLimits(ctx)
		if cand.Error != "" || !strings.HasPrefix(cand.Unavailable, why) || (why == "") != (cand.Unavailable == "") || p.Running != running || math.Abs(p.Budget.SpentUSD-spent) > 0.01 {
			t.Fatalf("probe: %q %q, running %d, budget %+v; want $%.2f, %d running, %q", cand.Error, cand.Unavailable, p.Running, p.Budget, spent, running, why)
		}
		return cand
	}
	probe(a, 3, 0, "")
	probe(b, 7, 0, "")
	probe(b, 7, 0, "") // a second report of the same month adds nothing
	cand := probe(a, 7, 0, "")

	limit := func(l controller.HostLimits) {
		t.Helper()
		if _, err := owner.SetHostLimits(ctx, "rented", l); err != nil {
			t.Fatal(err)
		}
	}
	limit(controller.HostLimits{MaxConcurrent: ptrTo(1)})
	ticket := controller.TicketRequest{Job: "repo.one", Size: "small", Hosts: []controller.TicketHost{{ID: "rented", Cloud: true}}}
	if ans, err := client.AddTicket(ctx, ticket); err != nil || ans.State != controller.TicketReserved {
		t.Fatalf("AddTicket = %+v, %v", ans, err)
	}
	a.c.counted = cand.count
	spend := a.c.starting("small", 600, time.Hour)
	if spend.RateUSD != 0.002 || spend.MaxSec != 600+300+1800 {
		t.Fatalf("a start says %+v", spend)
	}
	run := &ticketRun{client: client, job: "repo.one", host: "rented", stop: func() {}}
	if no := a.c.app.confirmStart(ctx, run, jobID{ID: "repo.one~j"}, &a.c.host, true, spend); no != nil {
		t.Fatalf("the start was refused: %+v", no)
	}
	probe(b, 7, 1, "cloud busy (1/1 running)")

	// a is never heard from again, and its job is counted to the end of its time.
	later = time.Hour
	probe(b, 7+0.002*2700, 0, "")
	limit(controller.HostLimits{CapUSD: ptrTo(12.0)})
	probe(b, 7+0.002*2700, 0, "monthly cap reached")
	probe(a, 7, 0, "") // it is back, and never ran the job
}

// The runner in box leaves the cap and the jobs at once to the controller that checked them, but
// never its pause, or a cap of nothing.
func TestCountedJobSkipsThisMachinesCount(t *testing.T) {
	s := newSandboxTest(t)
	st := &sandboxState{Config: &sandboxConfig{CapUSD: 1, MaxConcurrent: 1}, Jobs: []*sandboxJob{{State: "running"}}}
	if err := s.h.admit(st, false); err == nil {
		t.Error("its own count took a second job")
	}
	if err := s.h.admit(st, true); err != nil {
		t.Error(err)
	}
	st.Config.CapUSD = 0
	if err := s.h.admit(st, true); err == nil {
		t.Error("a cap of 0 took a job")
	}
	st.Config.CapUSD, st.Paused = 1, true
	if err := s.h.admit(st, true); err == nil {
		t.Error("a paused host took a job")
	}
}

func answer(status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// A cloud run starts only once the controller has counted it. One from before this leaves the count
// to the runner, as before.
func TestCloudRunNeedsTheControllersYes(t *testing.T) {
	const down = -1
	for _, tc := range []struct {
		name, path string
		status     int
		starts     bool
	}{
		{"it counts", "", 0, true},
		{"a controller from before this", "/spend", 404, true},
		{"it can't say the spend", "/spend", 500, false},
		{"no answer on the spend", "/spend", down, false},
		{"it can't count the start", "/start", 500, false},
		{"no answer to the start", "/start", down, false},
		{"its queue doesn't answer", "/v1/queue", down, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, dir, runner, mgr, _, _ := limitsApp(t, false)
			inner := a.HTTP
			var release controller.TicketRelease
			a.HTTP = func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/release") {
					body, _ := io.ReadAll(r.Body)
					json.Unmarshal(body, &release)
					r.Body = io.NopCloser(bytes.NewReader(body))
				}
				if tc.path != "" && strings.HasSuffix(r.URL.Path, tc.path) {
					if tc.status == down {
						return nil, errors.New("connection refused")
					}
					return answer(tc.status, `{"error":"internal","message":"broken"}`)
				}
				return inner(r)
			}
			r, err := a.Run(context.Background(), RunOpts{Dir: dir, Cmd: []string{"true"}, Reason: "Only a counted job may start."})
			if err != nil || (r.Code == 0) != tc.starts || (runner.startHits == 1) != tc.starts {
				t.Fatalf("Run = %+v, %v; %d starts\n%s", r, err, runner.startHits, a.Err)
			}
			// "busy" would have runs wait for it instead of going elsewhere (#886).
			if !tc.starts && tc.path != "/v1/queue" && release.Why != controller.WhyOffline {
				t.Errorf("the manager is told %+v", release)
			}
			f, err := mgr.Fleet(context.Background())
			if err != nil || len(f.Queue) != 0 {
				t.Fatalf("the queue has %+v, %v", f.Queue, err)
			}
			if s := f.Spend["my-modal"]; tc.name == "it counts" && (s.SpentUSD != 3.12 || s.Running != 0) {
				t.Errorf("counted %+v", s)
			}
		})
	}
}

// Another laptop took the last place after this one's probe: the run waits or goes elsewhere.
func TestCloudRunLosesTheLastPlace(t *testing.T) {
	ctx := context.Background()
	a, dir, runner, mgr, _, _ := limitsApp(t, false)
	inner := a.HTTP
	a.HTTP = func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/start") {
			if _, err := mgr.SetHostLimits(ctx, "my-modal", controller.HostLimits{CapUSD: ptrTo(3.0)}); err != nil {
				t.Error(err)
			}
		}
		return inner(r)
	}
	r, err := a.Run(ctx, RunOpts{Dir: dir, Cmd: []string{"true"}, Reason: "The cap is reached as it starts."})
	if err != nil || r.Code != exitPaused || runner.startHits != 0 {
		t.Fatalf("Run = %+v, %v; %d starts", r, err, runner.startHits)
	}
	if !strings.Contains(a.Err.(interface{ String() string }).String(), "monthly cap") {
		t.Errorf("it said %s", a.Err)
	}
}

// What a runner of its own reports: its month without the correction it adds, and an ended job's
// sandbox that isn't billed yet as still running.
func TestReportOfARunnersMonth(t *testing.T) {
	ctx := context.Background()
	a, _, _, mgr, _, _ := limitsApp(t, false)
	hosts, err := a.configuredHosts()
	if err != nil {
		t.Fatal(err)
	}
	c, err := a.newCloudHost(hosts[0])
	if err != nil {
		t.Fatal(err)
	}
	p := cloudProbeResponse{Budget: &cloudBudget{Month: "2026-11", SpentUSD: 9, RunningUSD: 0.5, CapUSD: 25}, SpentAdjust: &dash.SpentAdjust{Month: "2026-11", USD: 5}}
	n, v, err := c.reportSpend(ctx, p, "repo.one")
	if err != nil || n.report.SpentUSD != 4 || n.report.AdjustUSD != 5 || n.report.Running != 1 || !n.report.Whole || v.SpentUSD != 9 {
		t.Fatalf("reported %+v, %+v, %v", n, v, err)
	}
	c.counted = n
	gpu, _ := mode.LookupSize(mode.GPUSize)
	if r := c.starting(mode.GPUSize, 0, time.Hour); r.MaxSec != 4200 || r.RateUSD < 0.000164 || r.RateUSD != runnerRate(gpu, "sandbox") {
		t.Errorf("a start says %+v", r)
	}
	if f, err := mgr.Fleet(ctx); err != nil || f.Spend["my-modal"].SpentUSD != 9 {
		t.Errorf("the fleet has %+v, %v", f.Spend, err)
	}
}
