package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a-Fig/agent-box/internal/controller"
)

// limitsApp is a laptop with one cloud host, "My Modal" (my-modal on the manager), and a manager.
func limitsApp(t *testing.T, hostToken bool) (a *App, dir string, runner *fakeRunnerV1, mgr *controller.Client, posts *usagePosts, managerSrv *httptest.Server) {
	t.Helper()
	runner = newFakeRunnerV1(t)
	host := fleetHost{Name: "My Modal", Kind: "modal", Endpoint: runner.endpoint(), TokenFile: runner.writeTokenFile(t, t.TempDir(), "modal.json"), Mode: "sandbox"}
	a, _, _, dir = cloudDispatchTestApp(t, newFakeFleet(t), []fleetHost{host}, runner.doHTTP)
	posts = &usagePosts{}
	a.Post, a.dashboardURL = posts.post, "https://pc.example.com"
	managerSrv = httptest.NewServer(&controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret"})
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

func (f *fakeRunnerV1) puts() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.configPuts...)
}

// A run gives the runner the limits set on the dashboard before it starts there, once, and from the
// cached copy when the manager doesn't answer.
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
	runner.mu.Lock()
	runner.budget.CapUSD = 99
	runner.mu.Unlock()
	if r, err := a.Run(ctx, opts); err != nil || r.Code != 0 {
		t.Fatalf("Run with the manager down = %+v, %v", r, err)
	}
	if puts := runner.puts(); len(puts) != 2 || puts[1]["capUSD"] != 40.0 {
		t.Errorf("config puts = %v, want the cap from the cached copy", puts)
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
	a.HTTP = func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPut && r.URL.Path == "/v1/config" {
			return &http.Response{StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":"invalid","message":"no such cap"}`))}, nil
		}
		return inner(r)
	}
	r, err := a.Run(ctx, RunOpts{Dir: dir, Cmd: []string{"true"}, Reason: "A runner without its limits takes nothing."})
	if err != nil || r.Code != exitPaused {
		t.Fatalf("Run = %+v, %v; want it refused", r, err)
	}
	runner.mu.Lock()
	defer runner.mu.Unlock()
	if runner.startHits != 0 {
		t.Error("a job started")
	}
	got := posts.got()
	if len(got) == 0 || !strings.Contains(got[0].Host.LimitsError, "no such cap") || got[0].Host.Budget.CapUSD != 25 || got[0].Validate() != nil {
		t.Errorf("reported %+v", got)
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
			if o, ok := a.readFleetOrderCache(); !ok || *o.Limits["my-modal"].CapUSD != 12 {
				t.Errorf("cache %+v", o)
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

// box app's limits op saves them and gives them to the runner at once; one for a host this laptop
// doesn't have is saved too.
func TestConnectionsLimits(t *testing.T) {
	a, _, runner, mgr, posts, _ := limitsApp(t, true)
	ctx := context.Background()
	call := a.connectionsCall(ctx)
	got, err := call("limits", `{"id":"my-modal","limits":{"capUSD":40}}`)
	if l, ok := got.(controller.HostLimits); err != nil || !ok || *l.CapUSD != 40 || l.At == nil {
		t.Fatalf("limits = %+v, %v", got, err)
	}
	if puts := runner.puts(); len(puts) != 1 || puts[0]["capUSD"] != 40.0 {
		t.Errorf("config puts = %v", puts)
	}
	if p := posts.got(); len(p) != 1 || p[0].Host.Budget.CapUSD != 40 {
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
