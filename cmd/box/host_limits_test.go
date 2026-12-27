package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
)

// limitsApp is a laptop with one cloud host, "My Modal" (my-modal on the manager), and a manager.
func limitsApp(t *testing.T, hostToken bool) (a *App, dir string, runner *fakeRunnerV1, mgr *controller.Client, posts *usagePosts, managerSrv *httptest.Server) {
	t.Helper()
	runner = newFakeRunnerV1(t)
	host := fleetHost{Name: "My Modal", Kind: "modal", Endpoint: runner.endpoint(), TokenFile: runner.writeTokenFile(t, t.TempDir(), "modal.json"), Mode: "sandbox"}
	a, _, _, dir = cloudDispatchTestApp(t, newFakeFleet(t), []fleetHost{host}, runner.doHTTP)
	posts = &usagePosts{}
	a.Post, a.dashboardURL = posts.post, "https://pc.example.com"
	// The month the fake runner counts.
	november := func() time.Time { return time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC) }
	managerSrv = httptest.NewServer(&controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret", Now: november})
	t.Cleanup(managerSrv.Close)
	conf, err := agentBoxConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	writeControllerConfigInDir(t, conf, managerSrv.URL, "client-secret")
	if hostToken {
		if err := os.WriteFile(filepath.Join(conf, "controller-host-token"), []byte("host-secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return a, dir, runner, &controller.Client{URL: managerSrv.URL, Token: "host-secret"}, posts, managerSrv
}

// addPC puts a PC, "pc", in limitsApp's hosts.json too.
func addPC(t *testing.T) {
	t.Helper()
	conf, err := agentBoxConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(conf, "hosts.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, strings.Replace(string(raw), `"hosts":[`, `"hosts":[{"name":"pc","remote":"pc"},`, 1))
}

func (f *fakeRunnerV1) puts() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.configPuts...)
}

// A run gives the runner the limits set on the dashboard before it starts there, once. With the
// manager down no cloud run starts, so none can miss its limits.
func TestRunAppliesTheDashboardsLimits(t *testing.T) {
	a, dir, runner, mgr, posts, srv := limitsApp(t, false)
	ctx := context.Background()
	if _, err := mgr.SetHostLimits(ctx, "my-modal", controller.HostLimits{CapUSD: ptrTo(40.0), MaxConcurrent: ptrTo(4), KeepSec: ptrTo(600)}); err != nil {
		t.Fatal(err)
	}
	opts := RunOpts{Dir: dir, Cmd: []string{"go", "test"}, Reason: "The runner gets its limits first."}
	for range 2 {
		if r, err := a.Run(ctx, opts); err != nil || r.State != stateDone || r.Code != 0 {
			t.Fatalf("Run = %+v, %v", r, err)
		}
	}
	// Only what differs is sent: it runs 4 at once already.
	if puts := runner.puts(); len(puts) != 1 || len(puts[0]) != 2 || puts[0]["capUSD"] != 40.0 || puts[0]["keepSec"] != 600.0 {
		t.Fatalf("config puts = %v, want the cap and keep once", puts)
	}
	if h := posts.got()[0].Host; h == nil || h.Budget.CapUSD != 40 || *h.KeepSec != 600 || h.MaxTimeoutSec != 3600 || h.LimitsError != "" {
		t.Errorf("reported %+v", h)
	}

	srv.Close()
	if r, err := a.Run(ctx, opts); err != nil || r.Code != exitPaused {
		t.Fatalf("Run with the manager down = %+v, %v; want it refused", r, err)
	}
}

// No cloud run starts when the manager says launches aren't paused but can't give the limits, with
// an old copy of its list or none. One from before the list has no limits to miss.
func TestNoRunWhereTheLimitsAreUnknown(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ status, code int }{{500, exitPaused}, {404, 0}} {
		for _, cached := range []bool{true, false} {
			a, dir, runner, _, _, _ := limitsApp(t, false)
			if cached {
				a.managerFleetOrder(ctx)
			}
			inner := a.HTTP
			a.HTTP = func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v1/fleet" {
					return &http.Response{StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":"internal","message":"no list"}`))}, nil
				}
				return inner(r)
			}
			r, err := a.Run(ctx, RunOpts{Dir: dir, Cmd: []string{"true"}, Reason: "The limits can't be read for this run."})
			if err != nil || r.Code != tc.code || (runner.startHits == 0) != (tc.code != 0) {
				t.Errorf("fleet %d, cached %v: Run = %+v, %v; %d starts", tc.status, cached, r, err, runner.startHits)
			}
		}
	}
}

// A runner that doesn't take the limits gets no run, and the page is told why.
func TestNoRunWhereTheLimitsWereRefused(t *testing.T) {
	a, dir, runner, mgr, posts, _ := limitsApp(t, false)
	ctx := context.Background()
	if _, err := mgr.SetHostLimits(ctx, "my-modal", controller.HostLimits{CapUSD: ptrTo(5.0)}); err != nil {
		t.Fatal(err)
	}
	inner := a.HTTP
	var release controller.TicketRelease
	a.HTTP = func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/release") {
			body, _ := io.ReadAll(r.Body)
			json.Unmarshal(body, &release)
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		if r.Method == http.MethodPut && r.URL.Path == "/v1/config" {
			return &http.Response{StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":"invalid","message":"no such cap"}`))}, nil
		}
		return inner(r)
	}
	r, err := a.Run(ctx, RunOpts{Dir: dir, Cmd: []string{"true"}, Reason: "A runner without its limits takes nothing."})
	if err != nil || r.Code != exitPaused {
		t.Fatalf("Run = %+v, %v; want it refused", r, err)
	}
	if runner.startHits != 0 {
		t.Error("a job started")
	}
	if release.Why != controller.WhyOffline { // "busy" would have runs wait for it (#886)
		t.Errorf("the manager is told %+v", release)
	}
	// box status and a probe for the page say so too: a report without it would clear it there.
	s, err := a.fleetStatus(ctx, "", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range s.Hosts {
		if h.Kind != "" && (h.Available || !strings.Contains(h.Unavailable, "no such cap")) {
			t.Errorf("status %+v", h)
		}
	}
	a.reprobeCloud(ctx, "My Modal")
	got := posts.got()
	if len(got) < 3 {
		t.Fatalf("reported %+v", got)
	}
	for _, b := range got {
		if h := b.Host; h == nil || h.ID != "my-modal" || !strings.Contains(h.LimitsError, "no such cap") || h.Budget.CapUSD != 25 || b.Validate() != nil {
			t.Errorf("reported %+v", h)
		}
	}
}

// box hosts set changes the manager's limits too where it holds some, and refuses before it changes
// anything where it can't. Where the manager holds none it stays between box and the runner.
func TestHostsSetLimits(t *testing.T) {
	ctx := context.Background()
	set := []string{"hosts", "set", "My Modal", "--cap", "12"}
	t.Run("the manager holds none", func(t *testing.T) {
		a, _, runner, mgr, _, _ := limitsApp(t, false)
		if c := run(ctx, a, set, nil); c != 0 {
			t.Fatalf("exit %d: %s", c, a.Err)
		}
		if f, err := mgr.Fleet(ctx); err != nil || len(f.Limits) != 0 || len(runner.puts()) != 1 {
			t.Errorf("fleet %+v, %v; puts %v", f, err, runner.puts())
		}
	})
	t.Run("the manager holds only a queue wait", func(t *testing.T) {
		a, _, runner, mgr, _, _ := limitsApp(t, false)
		if _, err := mgr.SetHostLimits(ctx, "my-modal", controller.HostLimits{QueueWaitSec: ptrTo(300), By: "owner@example.com"}); err != nil {
			t.Fatal(err)
		}
		if c := run(ctx, a, set, nil); c != 0 || len(runner.puts()) != 1 {
			t.Errorf("exit %d (%s), puts %v", c, a.Err, runner.puts())
		}
	})
	for _, token := range []bool{true, false} {
		a, _, runner, mgr, _, srv := limitsApp(t, token)
		if _, err := mgr.SetHostLimits(ctx, "my-modal", controller.HostLimits{CapUSD: ptrTo(40.0), MaxConcurrent: ptrTo(2)}); err != nil {
			t.Fatal(err)
		}
		a.managerFleetOrder(ctx)
		c := run(ctx, a, set, nil)
		f, err := mgr.Fleet(ctx)
		if err != nil {
			t.Fatal(err)
		}
		l := f.Limits["my-modal"]
		if token {
			if c != 0 || *l.CapUSD != 12 || *l.MaxConcurrent != 2 || l.By != notesBy || len(runner.puts()) != 1 {
				t.Errorf("exit %d (%s), limits %+v, puts %v", c, a.Err, l, runner.puts())
			}
			srv.Close()
			if c := run(ctx, a, set, nil); c != 1 || len(runner.puts()) != 1 {
				t.Errorf("with the manager down: exit %d, puts %v", c, runner.puts())
			}
		} else if c != 1 || *l.CapUSD != 40 || len(runner.puts()) != 0 {
			t.Errorf("without the host token: exit %d, limits %+v, puts %v", c, l, runner.puts())
		}
	}
}

// The queue wait (#886) is the manager's alone, so no runner hears of it, and a PC can have one.
func TestHostsSetQueueWait(t *testing.T) {
	ctx := context.Background()
	a, _, runner, mgr, _, _ := limitsApp(t, true)
	addPC(t)
	for _, tc := range []struct {
		host, id, wait string
		code, sec      int
	}{
		{"My Modal", "my-modal", "5m", 0, 300},
		{"pc", "pc", "90s", 0, 90},
		{"pc", "pc", "0", 0, 0},
		{"My Modal", "my-modal", "1.5s", 1, 300},
		{"My Modal", "my-modal", "25h", 1, 300},
	} {
		c := run(ctx, a, []string{"hosts", "set", tc.host, "--queue-wait", tc.wait}, nil)
		f, err := mgr.Fleet(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got := f.Limits[tc.id].QueueWaitSec; c != tc.code || got == nil || *got != tc.sec {
			t.Errorf("%s --queue-wait %s: exit %d (%s), want %d; limits %+v", tc.host, tc.wait, c, a.Err, tc.code, f.Limits)
		}
	}
	if puts := runner.puts(); len(puts) != 0 {
		t.Errorf("config puts = %v", puts)
	}
	inner := a.HTTP
	for msg, want := range map[string]string{
		"The body needs at least one of capUSD and maxConcurrent.": "from before --queue-wait",
		"The fleet has 64 hosts already.":                          "64 hosts already",
	} {
		a.HTTP = func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPut {
				return &http.Response{StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":"invalid","message":"` + msg + `"}`))}, nil
			}
			return inner(r)
		}
		a.Err = &bytes.Buffer{}
		if c := run(ctx, a, []string{"hosts", "set", "pc", "--queue-wait", "5m"}, nil); c != 1 || !strings.Contains(fmt.Sprint(a.Err), want) {
			t.Errorf("controller says %q: exit %d: %s", msg, c, a.Err)
		}
	}
	b, _, _, _, _, _ := limitsApp(t, false)
	addPC(t)
	if c := run(ctx, b, []string{"hosts", "set", "pc", "--queue-wait", "5m"}, nil); c != 1 || !strings.Contains(fmt.Sprint(b.Err), hostTokenMissing) {
		t.Errorf("without the host token: exit %d: %s", c, b.Err)
	}
}

// The owner's figure for the month (#838) reaches the runner once, from the page or box hosts set. A
// month that is over, and a runner from before it, get none.
func TestSpentCorrection(t *testing.T) {
	ctx := context.Background()
	a, dir, runner, mgr, posts, _ := limitsApp(t, true)
	set := func(month string, usd float64) {
		t.Helper()
		if _, err := mgr.SetHostLimits(ctx, "my-modal", controller.HostLimits{SpentAdjust: &dash.SpentAdjust{Month: month, USD: usd}}); err != nil {
			t.Fatal(err)
		}
	}
	opts := RunOpts{Dir: dir, Cmd: []string{"true"}, Reason: "The runner gets the corrected spend first."}
	runs := func(code, puts int) {
		t.Helper()
		if r, err := a.Run(ctx, opts); err != nil || r.Code != code || len(runner.puts()) != puts {
			t.Fatalf("Run = %+v, %v; puts %v, want %d", r, err, runner.puts(), puts)
		}
	}
	hosts := func(arg string, code int) {
		t.Helper()
		if c := run(ctx, a, []string{"hosts", "set", "My Modal", "--spent", arg}, nil); c != code {
			t.Fatalf("--spent %s: exit %d: %s", arg, c, a.Err)
		}
	}
	set("2026-11", 5)
	runs(0, 0) // the runner reports no spentAdjust
	hosts("9", 1)

	runner.mu.Lock()
	runner.spentAdjust = &dash.SpentAdjust{}
	runner.mu.Unlock()
	set("2026-10", 5)
	runs(0, 0)
	set("2026-11", 5)
	runs(0, 1)
	runs(0, 1)
	if h := posts.got()[len(posts.got())-1].Host; h == nil || h.SpentAdjust == nil || h.SpentAdjust.USD != 5 || math.Abs(h.Budget.SpentUSD-8.12) > 1e-9 {
		t.Errorf("reported %+v", h)
	}
	// The manager has 3.12, the runner's ended jobs, and none running.
	hosts("9", 0)
	f, err := mgr.Fleet(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.Limits["my-modal"].SpentAdjust; got == nil || *got != (dash.SpentAdjust{Month: "2026-11", USD: 5.88}) || len(runner.puts()) != 2 {
		t.Errorf("after --spent 9: %+v, puts %v", got, runner.puts())
	}
	hosts("-1", 1)
	hosts("NaN", 1)
	// At the cap by the owner's figure, no run starts.
	hosts("26", 0)
	runs(exitPaused, 3)
}

// box app's limits op answers once they are saved, without waiting for the runner, which then gets
// the newest; one for a host this laptop doesn't have is saved too.
func TestConnectionsLimits(t *testing.T) {
	a, _, runner, mgr, posts, _ := limitsApp(t, true)
	ctx := context.Background()
	awake := make(chan struct{})
	inner := a.HTTP
	a.HTTP = func(r *http.Request) (*http.Response, error) {
		if "http://"+r.URL.Host == runner.endpoint() {
			<-awake
		}
		return inner(r)
	}
	call := a.connectionsCall(ctx)
	for _, usd := range []float64{30, 40} { // the runner sleeps through both
		got, err := call("limits", fmt.Sprintf(`{"id":"my-modal","limits":{"capUSD":%v}}`, usd))
		if l, ok := got.(controller.HostLimits); err != nil || !ok || *l.CapUSD != usd || l.At == nil {
			t.Fatalf("limits = %+v, %v", got, err)
		}
	}
	if puts := runner.puts(); len(puts) != 0 {
		t.Errorf("config puts before the runner woke = %v", puts)
	}
	close(awake)
	for end := time.Now().Add(10 * time.Second); len(posts.got()) < 2 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	if puts := runner.puts(); len(puts) == 0 || puts[len(puts)-1]["capUSD"] != 40.0 {
		t.Errorf("config puts = %v", puts)
	}
	if p := posts.got(); len(p) != 2 || p[1].Host.Budget.CapUSD != 40 {
		t.Errorf("reported %+v", p)
	}
	if _, err := call("limits", `{"id":"attic","limits":{"capUSD":3}}`); err != nil {
		t.Fatal(err)
	}
	if f, err := mgr.Fleet(ctx); err != nil || len(f.Limits) != 2 {
		t.Errorf("fleet = %+v, %v", f, err)
	}
	for _, arg := range []string{`{"limits":{"capUSD":3}}`, `{"id":"my-modal","limits":{}}`} {
		if _, err := call("limits", arg); err == nil {
			t.Errorf("limits %s was taken", arg)
		}
	}
	b, _, _, _, _, _ := limitsApp(t, false)
	if _, err := b.connectionsCall(ctx)("limits", `{"id":"my-modal","limits":{"capUSD":3}}`); err == nil || !strings.Contains(err.Error(), "no host token") {
		t.Errorf("without the host token: %v", err)
	}
}

// Moving the manager carries the limits, and leaves the new one's own.
func TestCarryLimits(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		have, tooOld, dryRun, done bool
		cap                        float64
		printed                    string
	}{
		"to an empty one": {done: true, cap: 40, printed: "limits for modal: carried."},
		"a dry run":       {done: true, dryRun: true, printed: "limits for modal: would be carried."},
		"some there":      {done: true, have: true, cap: 7, printed: "limits for modal: the new manager already has some"},
		"the new is old":  {tooOld: true, printed: "limits for modal: NOT carried (the new manager's version is too old"},
	} {
		t.Run(name, func(t *testing.T) {
			_, old, a, out := carryFixture(t)
			ms := &controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret"}
			var to http.Handler = ms
			if tc.tooOld {
				to = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/limits") {
						http.Error(w, `{"error":"not_found","message":"Unknown route."}`, 404)
						return
					}
					ms.ServeHTTP(w, r)
				})
			}
			a.HTTP = managers(map[string]http.Handler{oldManager: old, newManager: to})
			if _, err := a.managerClient(oldManager, "host-secret").SetHostLimits(ctx, "modal", controller.HostLimits{CapUSD: ptrTo(40.0), By: "owner"}); err != nil {
				t.Fatal(err)
			}
			if tc.have {
				if _, err := a.managerClient(newManager, "host-secret").SetHostLimits(ctx, "modal", controller.HostLimits{CapUSD: ptrTo(7.0)}); err != nil {
					t.Fatal(err)
				}
			}
			done := a.carryManager(ctx, out, managerEnd{oldManager, "client-secret", "host-secret"}, managerEnd{newManager, "client-secret", "host-secret"}, tc.dryRun)
			if done != tc.done || !strings.Contains(out.String(), tc.printed) {
				t.Errorf("done %v, want %v and %q in\n%s", done, tc.done, tc.printed, out)
			}
			f, err := a.managerClient(newManager, "client-secret").Fleet(ctx)
			if err != nil || (len(f.Limits) == 1) != (tc.cap > 0) || tc.cap > 0 && *f.Limits["modal"].CapUSD != tc.cap {
				t.Errorf("the new manager has %+v, %v", f.Limits, err)
			}
		})
	}
}

func ptrTo[T any](v T) *T { return &v }
