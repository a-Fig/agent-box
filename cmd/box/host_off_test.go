package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/mode"
)

var offAt = time.Date(2026, 12, 10, 18, 10, 0, 0, time.UTC)

const offWhy = "turned off by owner on 2026-12-10 18:10 UTC"

// offRunApp is a laptop with hosts alpha (off on the manager, and first in line) and beta. down
// makes the manager stop answering.
func offRunApp(t *testing.T) (a *App, out *bytes.Buffer, dir string, alpha, beta *fakeFleetHost, down *bool) {
	t.Helper()
	alpha = &fakeFleetHost{remote: "r1", project: mode.Project, mode: "full", queueCapable: true, priority: intPtr(20), execStdout: "alpha\n"}
	beta = &fakeFleetHost{remote: "r2", project: mode.Project, mode: "full", queueCapable: true, priority: intPtr(5), execStdout: "beta\n"}
	ff := newFakeFleet(t, alpha, beta)
	ff.dashHosts["https://alpha.example.com"] = alpha
	ff.dashHosts["https://beta.example.com"] = beta
	a, out, dir, _ = fleetOrderRunApp(t, ff, []fleetHost{
		{Name: "alpha", Remote: "r1", Project: mode.Project, DashboardURL: "https://alpha.example.com", ControllerID: "main-pc"},
		{Name: "beta", Remote: "r2", Project: mode.Project, DashboardURL: "https://beta.example.com"},
	}, nil)
	down = new(bool)
	inner := a.HTTP
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "ctrl.test" && req.URL.Path == "/v1/fleet" {
			if *down {
				return nil, errors.New("no route to host")
			}
			b, _ := json.Marshal(controller.Fleet{Off: map[string]controller.HostOff{"main-pc": {By: "owner", At: &offAt}}})
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b))}, nil
		}
		return inner(req)
	}
	return a, out, dir, alpha, beta, down
}

// box starts nothing on a host the owner turned off, whatever its priority: a routed run goes to
// the next host, also from the cached copy while the manager is down, and a run that names the
// host is refused with who turned it off.
func TestNoRunOnAHostThatIsOff(t *testing.T) {
	a, out, dir, alpha, beta, down := offRunApp(t)
	ctx := context.Background()
	opts := RunOpts{Dir: dir, Cmd: []string{"echo ok"}, New: true, Queue: true, Reason: "A host that is off takes no run."}
	for _, *down = range []bool{false, true} {
		r, err := a.Run(ctx, opts)
		if err != nil || r.Host != "beta" {
			t.Fatalf("manager down %v: run = %+v, %v\n%s", *down, r, err, out)
		}
		pinned := opts
		pinned.Host = "alpha"
		out.Reset()
		r, err = a.Run(ctx, pinned)
		if err != nil || r.Code != exitPaused || !strings.Contains(out.String(), "alpha: "+offWhy+"; nothing started") {
			t.Fatalf("manager down %v: pinned run = %+v, %v\n%s", *down, r, err, out)
		}
		// --box goes straight to the default host.
		a.Remote = "r1"
		out.Reset()
		r, err = a.Run(ctx, RunOpts{Dir: dir, Box: "mine", Cmd: []string{"echo ok"}, Reason: "A named box on a host that is off."})
		if err != nil || r.Code != exitPaused || !strings.Contains(out.String(), "refused: alpha is "+offWhy) {
			t.Fatalf("manager down %v: --box run = %+v, %v\n%s", *down, r, err, out)
		}
		a.Remote = "pc"
	}
	if len(alpha.startJobs) != 0 || len(beta.startJobs) != 2 {
		t.Errorf("%d jobs started on alpha and %d on beta, want 0 and 2", len(alpha.startJobs), len(beta.startJobs))
	}
}

// box hosts and box status say a host is off, who turned it off and when; the default host's own
// report does too.
func TestStatusShowsAHostThatIsOff(t *testing.T) {
	a, _, _, _, _, _ := offRunApp(t)
	a.Remote = "r1"
	s, err := a.fleetStatus(context.Background(), "", false)
	if err != nil || len(s.Hosts) != 2 {
		t.Fatalf("status = %+v, %v", s, err)
	}
	if s.Hosts[0].Off != offWhy || s.Hosts[0].Available || s.Hosts[1].Off != "" || !s.Hosts[1].Available {
		t.Errorf("rows = %+v", s.Hosts)
	}
	if s.Available || s.Advice != "unavailable: alpha is "+offWhy+": box starts no run there" {
		t.Errorf("available %v, advice %q", s.Available, s.Advice)
	}
	var b bytes.Buffer
	writeStatus(&b, s)
	if !strings.Contains(b.String(), "    off: "+offWhy+"; box starts no run there\n") || strings.Count(b.String(), "off: ") != 1 {
		t.Errorf("printed\n%s", &b)
	}
}

// A default host that hosts.json doesn't list has no row, and its report still says it is off.
func TestStatusOfAnUnlistedDefaultHostThatIsOff(t *testing.T) {
	a, _, _, _, _, _ := offRunApp(t)
	a.Remote = "main-pc"
	s, err := a.fleetStatus(context.Background(), "", false)
	if err != nil || s.Available || s.Advice != "unavailable: main-pc is "+offWhy+": box starts no run there" {
		t.Errorf("available %v, advice %q, %v", s.Available, s.Advice, err)
	}
}

// box hosts set --off tells the manager by the host's ID there, and keeps the tier list and the
// cached copy as they were otherwise.
func TestHostsSetOff(t *testing.T) {
	a, _, out, errb, _, url := orderEditApp(t, map[string]int{"main-pc": 1}, true)
	ctx := context.Background()
	client := &controller.Client{URL: url, Token: "client-secret"}
	if c := run(ctx, a, []string{"hosts", "set", "Den 2", "--off"}, nil); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	if !strings.Contains(out.String(), `Den 2 is off: no laptop's box starts or queues a run there`) || !strings.Contains(out.String(), `box hosts set "Den 2" --off=false`) {
		t.Errorf("printed %s", out)
	}
	f, err := client.Fleet(ctx)
	if err != nil || len(f.Off) != 1 || f.Off["den-2"].By != notesBy || f.Priorities.Hosts["main-pc"] != 1 {
		t.Fatalf("fleet = %+v, %v", f, err)
	}
	if c, ok := a.readFleetOrderCache(); !ok || len(c.Off) != 1 || c.Hosts["main-pc"] != 1 {
		t.Errorf("cache = %+v, %v", c, ok)
	}
	// Saving the order keeps which hosts are off in the cached copy.
	if _, err := a.saveOrder(ctx, map[string]int{"main-pc": 2}); err != nil {
		t.Fatal(err)
	}
	if c, _ := a.readFleetOrderCache(); len(c.Off) != 1 || c.Hosts["main-pc"] != 2 {
		t.Errorf("cache after an order = %+v", c)
	}
	if c := run(ctx, a, []string{"hosts", "set", "Den 2", "--off=false"}, nil); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	if f, err := client.Fleet(ctx); err != nil || len(f.Off) != 0 {
		t.Errorf("fleet = %+v, %v; want no host off", f, err)
	}
	if c, _ := a.readFleetOrderCache(); len(c.Off) != 0 {
		t.Errorf("cache = %+v", c)
	}
}

// A laptop that can't change it says why and changes nothing, the flags beside --off included.
func TestHostsSetOffRefused(t *testing.T) {
	ctx := context.Background()
	old := httptest.NewServer(answering(&controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret"}, "/v1/hosts/", 404))
	defer old.Close()
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) (*App, string, interface{ String() string })
		want  string
	}{
		{"no host token", func(t *testing.T) (*App, string, interface{ String() string }) {
			a, dir, _, errb, _, _ := orderEditApp(t, nil, false)
			return a, dir, errb
		}, "pc can't be turned on or off from here: this laptop has no host token"},
		{"no manager", func(t *testing.T) (*App, string, interface{ String() string }) {
			a, dir, _, errb, _, _ := orderEditApp(t, nil, true)
			if err := os.Remove(dir + "/controller.json"); err != nil {
				t.Fatal(err)
			}
			return a, dir, errb
		}, "--off needs a fleet controller"},
		{"an older manager", func(t *testing.T) (*App, string, interface{ String() string }) {
			a, dir, _, errb, _, _ := orderEditApp(t, nil, true)
			writeControllerConfigInDir(t, dir, old.URL, "client-secret")
			return a, dir, errb
		}, "from before --off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, dir, errb := tc.setup(t)
			args := []string{"hosts", "set", "pc", "--off"}
			if tc.name != "an older manager" { // found out only by asking, which comes last
				args = append(args, "--role", "overflow")
			}
			if c := run(ctx, a, args, nil); c != 1 || !strings.Contains(errb.String(), tc.want) {
				t.Errorf("exit %d: %s; want %q", c, errb, tc.want)
			}
			if b, _ := os.ReadFile(dir + "/hosts.json"); strings.Contains(string(b), "overflow") {
				t.Errorf("hosts.json changed: %s", b)
			}
		})
	}
}

// Moving the manager carries which hosts are off, and never turns one on.
func TestCarryHostsOff(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		have    []string
		tooOld  bool
		noFleet bool
		dryRun  bool
		done    bool
		want    []string
		printed string
	}{
		"to an empty one":         {done: true, want: []string{"pc"}, printed: "pc turned off: carried."},
		"a dry run":               {done: true, dryRun: true, printed: "pc turned off: would be carried."},
		"already off there":       {have: []string{"pc", "srv"}, done: true, want: []string{"pc", "srv"}, printed: "pc turned off: already so on the new manager."},
		"the new one is old":      {tooOld: true, printed: "pc turned off: NOT carried (the new manager's version is too old to keep it"},
		"a dry run to an old one": {noFleet: true, dryRun: true, printed: "pc turned off: NOT carried (the new manager's version is too old to keep it"},
	} {
		t.Run(name, func(t *testing.T) {
			_, old, a, out := carryFixture(t)
			ms := &controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret"}
			var to http.Handler = ms
			if tc.tooOld {
				to = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/off") {
						http.Error(w, `{"error":"not_found","message":"Unknown route."}`, 404)
						return
					}
					ms.ServeHTTP(w, r)
				})
			}
			if tc.noFleet {
				to = answering(ms, "/v1/fleet", 404)
			}
			a.HTTP = managers(map[string]http.Handler{oldManager: old, newManager: to})
			if _, err := a.managerClient(oldManager, "host-secret").SetHostOff(ctx, "pc", true, "owner"); err != nil {
				t.Fatal(err)
			}
			for _, id := range tc.have {
				if _, err := a.managerClient(newManager, "host-secret").SetHostOff(ctx, id, true, "someone"); err != nil {
					t.Fatal(err)
				}
			}
			done := a.carryManager(ctx, out, managerEnd{oldManager, "client-secret", "host-secret"}, managerEnd{newManager, "client-secret", "host-secret"}, tc.dryRun)
			if done != tc.done || !strings.Contains(out.String(), tc.printed) {
				t.Errorf("done %v, want %v and %q in\n%s", done, tc.done, tc.printed, out)
			}
			if tc.noFleet {
				return
			}
			f, err := a.managerClient(newManager, "client-secret").Fleet(ctx)
			if err != nil || len(f.Off) != len(tc.want) {
				t.Fatalf("off on the new manager = %+v, %v; want %v", f.Off, err, tc.want)
			}
			if tc.have == nil && len(tc.want) == 1 && f.Off["pc"].By != "owner" {
				t.Errorf("carried as %+v, want by owner", f.Off["pc"])
			}
		})
	}
}

// Connections in box app lists the hosts that are off, and its off op changes one by its ID, one
// this laptop doesn't have too.
func TestConnectionsOff(t *testing.T) {
	a, _, out, _, _, url := orderEditApp(t, map[string]int{"main-pc": 1}, true)
	ctx := context.Background()
	call := a.connectionsCall(ctx)
	for _, id := range []string{"main-pc", "attic"} {
		got, err := call("off", `{"id":"`+id+`","off":true}`)
		if c, ok := got.(controller.HostOffChange); err != nil || !ok || !*c.Off || c.By != notesBy || c.At == nil {
			t.Fatalf("off %s = %+v, %v", id, got, err)
		}
	}
	l, err := call("list", "")
	if err != nil || len(l.(connList).Off) != 2 || l.(connList).Off["main-pc"].By != notesBy {
		t.Fatalf("list = %+v, %v", l, err)
	}
	if _, err := call("off", `{"id":"attic","off":false}`); err != nil {
		t.Fatal(err)
	}
	f, err := (&controller.Client{URL: url, Token: "client-secret"}).Fleet(ctx)
	if err != nil || len(f.Off) != 1 || f.Priorities.Hosts["main-pc"] != 1 {
		t.Fatalf("fleet = %+v, %v", f, err)
	}
	for _, arg := range []string{`{}`, `{"id":"pc"}`, `{"off":true}`} {
		if _, err := call("off", arg); err == nil {
			t.Errorf("off %s was taken", arg)
		}
	}
	if s := out.String(); s != "" {
		t.Errorf("printed %q", s)
	}
	b, _, _, _, _, _ := orderEditApp(t, nil, false)
	if _, err := b.connectionsCall(ctx)("off", `{"id":"pc","off":true}`); err == nil || !strings.Contains(err.Error(), "no host token") {
		t.Errorf("without the host token: %v", err)
	}
}
