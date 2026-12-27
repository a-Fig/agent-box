package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/mode"
)

var orderNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// orderApp is an App whose fake manager at https://ctrl.test answers GET /v1/fleet with
// *list, and whose boxd hosts (<name>.example.com) report the priorities in boxdPrio.
// Requests to the cloud runner go to it. It records which remotes were probed, and every
// HTTP request as host+path.
func orderApp(t *testing.T, list *map[string]int, boxdPrio map[string]int, runner *fakeRunnerV1) (*App, *[]string, func() []string) {
	t.Helper()
	writeControllerConfig(t, "https://ctrl.test", "client-secret")
	open := map[string]string{mode.ProjectModeKey: "full", "limits.instances": "4", gpuKey: "block"}
	var mu sync.Mutex
	var probed, seen []string
	a := newApp()
	a.Post = nil
	a.StateDir = t.TempDir()
	a.Now = func() time.Time { return orderNow }
	a.R = fleetTestRunner(func(_ context.Context, cmd Cmd) (Result, error) {
		if len(cmd.Args) >= 4 && cmd.Args[2] == "list" {
			remote, _, _ := strings.Cut(cmd.Args[3], ":")
			mu.Lock()
			if !slices.Contains(probed, remote) {
				probed = append(probed, remote)
			}
			mu.Unlock()
			return Result{Stdout: "[]"}, nil
		}
		if res, ok := respondHealthyProject(cmd, open, "{}"); ok {
			return res, nil
		}
		return Result{Code: 1}, nil
	})
	reply := func(body string) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		seen = append(seen, req.URL.Host+req.URL.Path)
		mu.Unlock()
		switch {
		case req.URL.Host == "ctrl.test" && req.URL.Path == "/v1/fleet":
			b, _ := json.Marshal(controller.Fleet{Priorities: controller.Priorities{Hosts: *list}})
			return reply(string(b))
		case req.URL.Host == "ctrl.test" && req.URL.Path == "/v1/cloud/pause":
			return reply(`{"paused":false}`)
		case runner != nil && strings.HasPrefix(runner.endpoint(), "http://"+req.URL.Host):
			return runner.doHTTP(req)
		case strings.HasSuffix(req.URL.Host, ".example.com"):
			name := strings.TrimSuffix(req.URL.Host, ".example.com")
			if p, ok := boxdPrio[name]; ok {
				b, _ := json.Marshal(map[string]any{"queue": true, "priority": p, "jobs": []any{}})
				return reply(string(b))
			}
			return reply(`{"queue":true,"jobs":[]}`)
		}
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
	return a, &probed, func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(seen) }
}

// ordered is targets with the manager's list applied, as runFleet applies it.
func ordered(a *App, targets []fleetHost) []fleetHost {
	targets = slices.Clone(targets)
	if list, ok := a.managerFleetOrder(context.Background()); ok {
		targets = list.apply(targets)
	}
	return targets
}

// route applies the manager's list to targets, then probes and picks.
func route(t *testing.T, a *App, targets []fleetHost) (fleetPick, []fleetCandidate) {
	t.Helper()
	ordered := ordered(a, targets)
	cands, _ := a.probeFleetTiers(context.Background(), nil, ordered, pickRequest{}, "", new(string))
	return pickFleetHost(cands, pickRequest{}), cands
}

// The manager's tier list orders the fleet over hosts.json and over boxd's own priority, and
// hosts it doesn't name keep today's order (#538).
func TestFleetOrderRouting(t *testing.T) {
	t.Run("over hosts.json, keyed by controller_id", func(t *testing.T) {
		list := map[string]int{"main-pc": 7, "laptop": 5}
		a, probed, _ := orderApp(t, &list, nil, nil)
		configured := []fleetHost{
			{Name: "pc", Remote: "r-pc", Project: "work", Priority: 0, ControllerID: "main-pc"},
			{Name: "laptop", Remote: "r-laptop", Project: "work", Priority: 10},
		}
		targets, _, err := resolveFleetTargets(fleetHost{}, configured, "", "")
		if err != nil || targets[0].ControllerID != "main-pc" {
			t.Fatalf("targets = %+v, %v", targets, err)
		}
		pick, _ := route(t, a, targets)
		if pick.Action != pickStart || pick.Host.Name != "pc" || !slices.Equal(*probed, []string{"r-pc"}) {
			t.Fatalf("pick = %+v probed = %v, want pc (7 over 5), alone", pick, *probed)
		}
	})

	t.Run("over a boxd-reported priority", func(t *testing.T) {
		list := map[string]int{"laptop": -1, "pc": -2}
		a, probed, _ := orderApp(t, &list, map[string]int{"pc": 25, "laptop": 0}, nil)
		targets := []fleetHost{
			{Name: "pc", Remote: "r-pc", Project: mode.Project, DashboardURL: "https://pc.example.com"},
			{Name: "laptop", Remote: "r-laptop", Project: mode.Project, DashboardURL: "https://laptop.example.com"},
		}
		pick, cands := route(t, a, targets)
		if pick.Action != pickStart || pick.Host.Name != "laptop" || cands[0].Priority != -1 {
			t.Fatalf("pick = %+v cands = %+v, want laptop at -1", pick, cands)
		}
		// Named boxd hosts are tiered by the list's number, so the pc's lower tier isn't probed.
		if !slices.Equal(*probed, []string{"r-laptop"}) {
			t.Fatalf("probed = %v, want [r-laptop]", *probed)
		}
		// Without a list, boxd's 25 wins as before.
		list = map[string]int{}
		if pick, _ := route(t, a, targets); pick.Host.Name != "pc" {
			t.Fatalf("no list: pick = %+v, want pc", pick)
		}
	})

	t.Run("a cloud host listed above the PC goes first", func(t *testing.T) {
		runner := newFakeRunnerV1(t)
		list := map[string]int{"modal": 5, "pc": 1}
		a, _, _ := orderApp(t, &list, map[string]int{"pc": 0}, runner)
		targets := []fleetHost{
			{Name: "pc", Remote: "r-pc", Project: mode.Project, DashboardURL: "https://pc.example.com"},
			{Name: "modal", Kind: "modal", Endpoint: runner.endpoint(), TokenFile: runner.writeTokenFile(t, t.TempDir(), "modal.json"), Mode: "function", Priority: cloudPriority},
		}
		if pick, _ := route(t, a, targets); pick.Action != pickStart || pick.Host.Name != "modal" {
			t.Fatalf("pick = %+v, want modal", pick)
		}
		list = map[string]int{}
		if pick, _ := route(t, a, targets); pick.Action != pickStart || pick.Host.Name != "pc" {
			t.Fatalf("no list: pick = %+v, want pc", pick)
		}
	})

	t.Run("an overflow host moved to the top goes first", func(t *testing.T) {
		list := map[string]int{"laptop": 9}
		a, _, _ := orderApp(t, &list, map[string]int{"pc": 0}, nil)
		targets := []fleetHost{
			{Name: "pc", Remote: "r-pc", Project: mode.Project, DashboardURL: "https://pc.example.com"},
			{Name: "laptop", Remote: "r-laptop", Project: mode.Project, DashboardURL: "https://laptop.example.com", Role: roleOverflow, Priority: overflowPriority},
		}
		if pick, _ := route(t, a, targets); pick.Action != pickStart || pick.Host.Name != "laptop" {
			t.Fatalf("pick = %+v, want laptop", pick)
		}
		list = map[string]int{}
		if pick, _ := route(t, a, targets); pick.Action != pickStart || pick.Host.Name != "pc" {
			t.Fatalf("no list: pick = %+v, want pc", pick)
		}
	})

	t.Run("hosts the list doesn't name are untouched", func(t *testing.T) {
		list := map[string]int{"elsewhere": 50}
		a, _, _ := orderApp(t, &list, map[string]int{"pc": 25}, nil)
		targets := []fleetHost{
			{Name: "pc", Remote: "r-pc", Project: mode.Project, DashboardURL: "https://pc.example.com", Priority: -3},
			{Name: "laptop", Remote: "r-laptop", Project: "work", Priority: -1},
		}
		if got := ordered(a, targets); !reflect.DeepEqual(got, targets) {
			t.Fatalf("ordered = %+v, want %+v", got, targets)
		}
		if tiers := fleetPriorityTiers(targets); len(tiers) != 2 || tiers[0][0].Name != "pc" {
			t.Fatalf("tiers = %+v, want the boxd pc first", tiers)
		}
		if pick, _ := route(t, a, targets); pick.Host.Name != "pc" {
			t.Fatalf("pick = %+v, want pc (boxd 25)", pick)
		}
	})
}

// The list comes from the manager, else the last copy fetched; an old manager has none.
func TestManagerFleetOrder(t *testing.T) {
	ms := &controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret"}
	srv := httptest.NewServer(ms)
	t.Cleanup(srv.Close)
	if _, err := (&controller.Client{URL: srv.URL, Token: "host-secret"}).PutPriorities(context.Background(), map[string]int{"pc": 4}, "owner"); err != nil {
		t.Fatal(err)
	}
	app := func(stateDir string) *App {
		a := newApp()
		a.StateDir = stateDir
		a.Now = func() time.Time { return orderNow }
		return a
	}

	t.Run("no manager: no request", func(t *testing.T) {
		setTestConfigDir(t)
		a := app(t.TempDir())
		a.HTTP = func(r *http.Request) (*http.Response, error) {
			t.Fatalf("request %s", r.URL)
			return nil, nil
		}
		if o, ok := a.managerFleetOrder(context.Background()); ok {
			t.Fatalf("order = %+v", o)
		}
	})

	state := t.TempDir()
	t.Run("the manager answers, and the list is kept", func(t *testing.T) {
		writeControllerConfig(t, srv.URL, "client-secret")
		o, ok := app(state).managerFleetOrder(context.Background())
		if !ok || o.Hosts["pc"] != 4 || !o.FetchedAt.IsZero() {
			t.Fatalf("order = %+v, %v", o, ok)
		}
		if c, ok := app(state).readFleetOrderCache(); !ok || c.Hosts["pc"] != 4 || !c.FetchedAt.Equal(orderNow) {
			t.Fatalf("cache = %+v, %v", c, ok)
		}
	})

	t.Run("unreachable: the cached copy", func(t *testing.T) {
		writeControllerConfig(t, "http://127.0.0.1:1", "client-secret")
		o, ok := app(state).managerFleetOrder(context.Background())
		if !ok || o.Hosts["pc"] != 4 || !o.FetchedAt.Equal(orderNow) {
			t.Fatalf("order = %+v, %v", o, ok)
		}
		if o, ok := app(t.TempDir()).managerFleetOrder(context.Background()); ok {
			t.Fatalf("no cache: order = %+v", o)
		}
	})

	t.Run("timing out: the cached copy", func(t *testing.T) {
		writeControllerConfig(t, "https://ctrl.test", "client-secret")
		synctest.Test(t, func(t *testing.T) {
			a := app(state)
			a.HTTP = func(r *http.Request) (*http.Response, error) {
				<-r.Context().Done() // the manager never answers
				return nil, r.Context().Err()
			}
			o, ok := a.managerFleetOrder(context.Background())
			if !ok || o.Hosts["pc"] != 4 || !o.FetchedAt.Equal(orderNow) {
				t.Fatalf("order = %+v, %v", o, ok)
			}
		})
	})

	t.Run("a manager from before #537: no list, nothing cached", func(t *testing.T) {
		old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"error":"not_found","message":"no such route"}`, http.StatusNotFound)
		}))
		t.Cleanup(old.Close)
		writeControllerConfig(t, old.URL, "client-secret")
		if o, ok := app(state).managerFleetOrder(context.Background()); ok {
			t.Fatalf("with a cached copy: order = %+v", o)
		}
		fresh := t.TempDir()
		if o, ok := app(fresh).managerFleetOrder(context.Background()); ok {
			t.Fatalf("order = %+v", o)
		}
		if _, err := os.Stat(filepath.Join(fresh, fleetOrderFile)); !os.IsNotExist(err) {
			t.Fatalf("cache written: %v", err)
		}
	})
}

// box status shows the list's numbers on the rows it names and says where the order came from.
func TestFleetOrderInStatus(t *testing.T) {
	ms := &controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret", Now: func() time.Time { return orderNow }}
	srv := httptest.NewServer(ms)
	t.Cleanup(srv.Close)
	if _, err := (&controller.Client{URL: srv.URL, Token: "host-secret"}).PutPriorities(context.Background(), map[string]int{"main-pc": 2, "laptop": 8}, "owner"); err != nil {
		t.Fatal(err)
	}
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"not_found","message":"no such route"}`, http.StatusNotFound)
	}))
	t.Cleanup(old.Close)
	state := t.TempDir()
	status := func(t *testing.T, url, stateDir string) (StatusReport, string) {
		t.Helper()
		dir := writeControllerConfig(t, url, "client-secret")
		hostsJSON := `{"hosts":[{"name":"pc","remote":"pc","priority":5,"controller_id":"main-pc"},{"name":"laptop","remote":"laptop-remote"},{"name":"spare","remote":"spare-remote","priority":1}]}`
		if err := os.WriteFile(filepath.Join(dir, "hosts.json"), []byte(hostsJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		a := newApp()
		a.StateDir = stateDir
		a.Now = func() time.Time { return orderNow }
		a.R = fleetTestRunner(func(context.Context, Cmd) (Result, error) { return Result{Code: 1, Stderr: "timeout"}, nil })
		s, err := a.fleetStatus(context.Background(), "", false)
		if err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		writeStatus(&out, s)
		t.Logf("box status:\n%s", out.String())
		return s, out.String()
	}
	prios := func(s StatusReport) []int {
		var p []int
		for _, h := range s.Hosts {
			p = append(p, h.Priority)
		}
		return p
	}

	t.Run("from the manager", func(t *testing.T) {
		s, out := status(t, srv.URL, state)
		if !slices.Equal(prios(s), []int{2, 8, 1}) || s.Order == nil || s.Order.From != "manager" || s.Order.AsOf != nil {
			t.Fatalf("priorities %v, order %+v", prios(s), s.Order)
		}
		if !strings.Contains(out, "\norder: the fleet manager's tier list\nselected host pc: ") {
			t.Fatalf("box status:\n%s", out)
		}
		b, _ := json.Marshal(s)
		if !strings.Contains(string(b), `"order":{"from":"manager"}`) {
			t.Fatalf("json: %s", b)
		}
	})

	t.Run("from the cache", func(t *testing.T) {
		s, out := status(t, "http://127.0.0.1:1", state)
		if !slices.Equal(prios(s), []int{2, 8, 1}) || s.Order == nil || s.Order.From != "cache" {
			t.Fatalf("priorities %v, order %+v", prios(s), s.Order)
		}
		if !strings.Contains(out, "\norder: the fleet manager's tier list as of 2026-12-10 12:00 UTC; the manager didn't answer\n") {
			t.Fatalf("box status:\n%s", out)
		}
	})

	t.Run("no cache: hosts.json", func(t *testing.T) {
		s, out := status(t, "http://127.0.0.1:1", t.TempDir())
		if !slices.Equal(prios(s), []int{5, 0, 1}) || s.Order != nil || strings.Contains(out, "order:") {
			t.Fatalf("priorities %v, order %+v:\n%s", prios(s), s.Order, out)
		}
	})

	t.Run("a manager from before #537", func(t *testing.T) {
		s, out := status(t, old.URL, state)
		if !slices.Equal(prios(s), []int{5, 0, 1}) || s.Order != nil || strings.Contains(out, "order:") {
			t.Fatalf("priorities %v, order %+v:\n%s", prios(s), s.Order, out)
		}
	})
}

// A listed host's number is final: with the PC listed on top and able to start, a cloud runner
// and an overflow host listed below it are never asked anything, so a run costs no cloud probe
// and wakes no laptop.
func TestFleetOrderLowerListedHostsNotProbed(t *testing.T) {
	runner := newFakeRunnerV1(t)
	list := map[string]int{"pc": 10, "laptop": 5, "modal": 1}
	a, probed, seen := orderApp(t, &list, map[string]int{"pc": 0}, runner)
	targets := []fleetHost{
		{Name: "pc", Remote: "r-pc", Project: mode.Project, DashboardURL: "https://pc.example.com"},
		{Name: "laptop", Remote: "r-laptop", Project: mode.Project, DashboardURL: "https://laptop.example.com", Role: roleOverflow, Priority: overflowPriority, Wake: "https://laptop-wake.example.com"},
		{Name: "modal", Kind: "modal", Endpoint: runner.endpoint(), TokenFile: runner.writeTokenFile(t, t.TempDir(), "modal.json"), Mode: "function", Priority: cloudPriority},
	}
	if pick, _ := route(t, a, targets); pick.Action != pickStart || pick.Host.Name != "pc" {
		t.Fatalf("pick = %+v, want pc", pick)
	}
	runnerHost := strings.TrimPrefix(runner.endpoint(), "http://")
	for _, r := range seen() {
		if strings.HasPrefix(r, runnerHost) || strings.HasPrefix(r, "laptop") {
			t.Errorf("request %s: a lower listed host was asked", r)
		}
	}
	if !slices.Equal(*probed, []string{"r-pc"}) {
		t.Fatalf("probed = %v, want [r-pc]", *probed)
	}
}

// fleetOrderRunApp is fleetDispatchTestApp with a manager at https://ctrl.test whose
// GET /v1/fleet answers list; it counts those requests. It has no queue.
func fleetOrderRunApp(t *testing.T, ff *fakeFleet, hosts []fleetHost, list map[string]int) (*App, *bytes.Buffer, string, *atomic.Int32) {
	t.Helper()
	a, out, dir := fleetDispatchTestApp(t, ff, hosts)
	cfg, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	writeControllerConfigInDir(t, filepath.Join(cfg, "agent-box"), "https://ctrl.test", "client-secret")
	var reads atomic.Int32
	inner := a.HTTP
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "ctrl.test" {
			return inner(req)
		}
		if strings.HasPrefix(req.URL.Path, "/v1/queue") { // a manager from before #844
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		}
		body := `{"paused":false}`
		if req.URL.Path == "/v1/fleet" {
			reads.Add(1)
			b, _ := json.Marshal(controller.Fleet{Priorities: controller.Priorities{Hosts: list}})
			body = string(b)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	return a, out, dir, &reads
}

// Through box run: an unpinned run reads the list once and follows it over boxd's own
// priority; a pinned run reads it only for whether its host is off (#567).
func TestFleetOrderRunWiring(t *testing.T) {
	newHosts := func() (*fakeFleet, []fleetHost) {
		alpha := &fakeFleetHost{remote: "r1", project: mode.Project, mode: "full", queueCapable: true, priority: intPtr(20), execStdout: "alpha\n"}
		beta := &fakeFleetHost{remote: "r2", project: mode.Project, mode: "full", queueCapable: true, priority: intPtr(5), execStdout: "beta\n"}
		ff := newFakeFleet(t, alpha, beta)
		ff.dashHosts["https://alpha.example.com"] = alpha
		ff.dashHosts["https://beta.example.com"] = beta
		return ff, []fleetHost{
			{Name: "alpha", Remote: "r1", Project: mode.Project, DashboardURL: "https://alpha.example.com"},
			{Name: "beta", Remote: "r2", Project: mode.Project, DashboardURL: "https://beta.example.com"},
		}
	}

	t.Run("unpinned", func(t *testing.T) {
		ff, hosts := newHosts()
		a, out, dir, reads := fleetOrderRunApp(t, ff, hosts, map[string]int{"beta": 30})
		r, err := a.Run(context.Background(), RunOpts{Dir: dir, Cmd: []string{"echo ok"}, New: true, Reason: "The manager's list orders an unpinned run."})
		if err != nil || r.Host != "beta" || reads.Load() != 1 {
			t.Fatalf("run = %+v, %v, fleet reads %d\n%s", r, err, reads.Load(), out.String())
		}
	})

	t.Run("pinned", func(t *testing.T) {
		ff, hosts := newHosts()
		a, out, dir, reads := fleetOrderRunApp(t, ff, hosts, map[string]int{"beta": 30})
		r, err := a.Run(context.Background(), RunOpts{Dir: dir, Host: "alpha", Cmd: []string{"echo ok"}, New: true, Reason: "A pinned run goes to its host whatever the list says."})
		if err != nil || r.Host != "alpha" || reads.Load() != 1 {
			t.Fatalf("run = %+v, %v, fleet reads %d\n%s", r, err, reads.Load(), out.String())
		}
	})
}

// An unlisted boxd host is probed first, as before, but a listed host deferred behind it is
// still probed when its number is at or above the unlisted host's reported priority.
func TestFleetOrderDeferredListedHostStillProbed(t *testing.T) {
	for _, tc := range []struct {
		name string
		beta int
		want string // the host that must win, or "" for a tie either may win
	}{
		{"listed above", 5, "beta"},
		{"tie", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alpha := &fakeFleetHost{remote: "r1", project: mode.Project, mode: "full", queueCapable: true, priority: intPtr(0), execStdout: "alpha\n"}
			beta := &fakeFleetHost{remote: "r2", project: mode.Project, mode: "full", queueCapable: true, priority: intPtr(-50), execStdout: "beta\n"}
			ff := newFakeFleet(t, alpha, beta)
			ff.dashHosts["https://alpha.example.com"] = alpha
			ff.dashHosts["https://beta.example.com"] = beta
			a, out, dir, _ := fleetOrderRunApp(t, ff, []fleetHost{
				{Name: "alpha", Remote: "r1", Project: mode.Project, DashboardURL: "https://alpha.example.com"},
				{Name: "beta", Remote: "r2", Project: mode.Project, DashboardURL: "https://beta.example.com"},
			}, map[string]int{"beta": tc.beta})
			r, err := a.Run(context.Background(), RunOpts{Dir: dir, Cmd: []string{"echo ok"}, New: true, Reason: "A deferred listed host is still probed."})
			if err != nil || r.Code != 0 || beta.listCalls == 0 || (tc.want != "" && r.Host != tc.want) {
				t.Fatalf("run = %+v, %v, beta probed %d times\n%s", r, err, beta.listCalls, out.String())
			}
		})
	}
}
