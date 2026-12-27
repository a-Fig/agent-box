package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
	"github.com/a-Fig/agent-box/internal/wake"
)

const testWakeURL = "https://laptop.example.ts.net"

var wakeTestNow = time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)

// wakeTestApp is an App whose waker answers st (or fails with err), and which counts what it
// asks of Incus: an asleep host's runtime must be asked nothing.
func wakeTestApp(t *testing.T, st wake.State, err error) (a *App, incus *int) {
	t.Helper()
	setupConfigDir(t) // no controller.json of the machine's own
	incus = new(int)
	a = newApp()
	a.Now = func() time.Time { return wakeTestNow }
	a.Post = nil // a report to boxd asks the default host's Incus for its address
	var mu sync.Mutex
	a.R = fleetTestRunner(func(context.Context, Cmd) (Result, error) {
		mu.Lock()
		defer mu.Unlock()
		*incus++
		return Result{}, errors.New("remote unreachable")
	})
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.String() != testWakeURL+"/v1/state" {
			t.Errorf("asked %s %s, want only the waker's state", req.Method, req.URL)
		}
		if err != nil {
			return nil, err
		}
		body, _ := json.Marshal(st)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	}
	return a, incus
}

func overflowLaptop() fleetHost {
	return fleetHost{Name: "laptop", Remote: "laptop", Project: mode.Project, Role: roleOverflow, Wake: testWakeURL, Priority: overflowPriority}
}

// An asleep overflow host is known from its waker alone: probing it asks its runtime
// nothing. A run that may wait can start on it, by waking it; one that may not, or a GPU
// run, passes it over. A host whose start just failed takes none.
func TestAsleepHostIsAskedNothingAndCanBeWoken(t *testing.T) {
	queue := pickRequest{Size: pickTestSize(t, "medium"), Queue: true, Wake: true}
	for name, c := range map[string]struct {
		st          wake.State
		unavailable string // why no run may wake it, or "" when one may
	}{
		"off":         {wake.State{Runtime: wake.Off, Since: wakeTestNow.Add(-time.Hour)}, ""},
		"starting":    {wake.State{Runtime: wake.Starting, Since: wakeTestNow}, ""},
		"failed long": {wake.State{Runtime: wake.Failed, Reason: "wsl: no such distro", Since: wakeTestNow.Add(-wakeRetryAfter)}, ""},
		"failed just": {wake.State{Runtime: wake.Failed, Reason: "wsl: no such distro", Since: wakeTestNow.Add(-wakeRetryAfter + time.Second)},
			"asleep (runtime failed: wsl: no such distro): box tries it again 10m after a failed start"},
		"stopping": {wake.State{Runtime: wake.Stopping, Since: wakeTestNow}, ""}, // box asks for the start again until the shutdown is done
	} {
		a, incus := wakeTestApp(t, c.st, nil)
		cands := a.probeFleetCandidates(context.Background(), []fleetHost{overflowLaptop()}, queue, "")
		got := cands[0]
		if !got.Reachable || got.Error != "" || got.Priority != overflowPriority || *incus != 0 ||
			got.Unavailable != c.unavailable || (got.Asleep != nil) != (c.unavailable == "") {
			t.Errorf("%s: candidate %+v after %d Incus calls", name, got, *incus)
			continue
		}
		p := pickFleetHost(cands, queue)
		if c.unavailable != "" {
			if r := (&fleetRefusal{pick: p, candidates: cands}).release("laptop"); r.Why != controller.WhyOffline {
				t.Errorf("%s: the manager is told %+v, so runs wait for a host that can't start", name, r)
			}
			if p.Action != pickRefuse || !strings.Contains(p.Reason, c.unavailable) {
				t.Errorf("%s: pick = %+v, want a refusal", name, p)
			}
			continue
		}
		if p.Action != pickStart || p.Host.Name != "laptop" {
			t.Errorf("%s: pick = %+v, want a start by waking the laptop", name, p)
		}
		noWait := queue
		noWait.Queue, noWait.Wake = false, false
		if p := pickFleetHost(cands, noWait); p.Action != pickRefuse || !strings.Contains(p.Reason, "a run that may not wait doesn't wake a host") {
			t.Errorf("%s: pick for a run that may not wait = %+v", name, p)
		}
		// box_run without push can't queue, and still waits out a wake inside the call.
		noPush := queue
		noPush.Queue = false
		if p := pickFleetHost(cands, noPush); p.Action != pickStart || p.Host.Name != "laptop" {
			t.Errorf("%s: pick for a run that may wake and not queue = %+v", name, p)
		}
		gpu := queue
		gpu.Size = pickTestSize(t, "gpu")
		if p := pickFleetHost(cands, gpu); p.Action != pickRefuse || !strings.Contains(p.Reason, "a GPU run doesn't wake a host") {
			t.Errorf("%s: pick for a GPU run = %+v", name, p)
		}
	}
}

// Priority orders hosts whether they are up or not. At the same priority a host that is up
// comes before one that would have to be woken, wherever each is in the list.
func TestAwakeHostComesBeforeAnAsleepOneAtItsPriority(t *testing.T) {
	req := pickRequest{Size: pickTestSize(t, "medium"), Queue: true, Wake: true}
	off := wake.State{Runtime: wake.Off, Since: wakeTestNow}
	asleep := fleetCandidate{Host: overflowLaptop(), Priority: 0, Reachable: true, Asleep: &off}
	awake := fleetCandidate{Host: fleetHost{Name: "pc", Remote: "pc", Project: mode.Project}, Reachable: true,
		Mode: string(mode.Full), Sizes: testSizes(4, 2, 1, 0)}
	for _, cands := range [][]fleetCandidate{{asleep, awake}, {awake, asleep}} {
		if p := pickFleetHost(cands, req); p.Action != pickStart || p.Host.Name != "pc" {
			t.Errorf("pick = %+v, want the host that is up", p)
		}
	}
	// A higher priority wins even asleep: the list is the owner's, and it is absolute.
	asleep.Priority = 5
	if p := pickFleetHost([]fleetCandidate{awake, asleep}, req); p.Action != pickStart || p.Host.Name != "laptop" {
		t.Errorf("pick = %+v, want the higher-priority host, woken", p)
	}
	// With the always-on host full, the asleep overflow host takes the run, not the queue.
	asleep.Priority = overflowPriority
	awake.Sizes = testSizes(4, 0, 0, 0)
	awake.BoxdAvailable = true
	if p := pickFleetHost([]fleetCandidate{awake, asleep}, req); p.Action != pickStart || p.Host.Name != "laptop" {
		t.Errorf("pick with the PC full = %+v, want the laptop woken", p)
	}
}

// wakingApp is an App whose waker answers a start, then each state in turn (the last one
// from then on), and whose Incus is unreachable. posts counts the starts it was asked for.
func wakingApp(t *testing.T, states ...wake.State) (a *App, incus, posts *int) {
	t.Helper()
	a, incus = wakeTestApp(t, wake.State{}, nil)
	posts = new(int)
	next := 0
	a.Err = io.Discard
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		st := states[min(next, len(states)-1)]
		code := 200
		switch {
		case req.Method == http.MethodPost && strings.HasPrefix(req.URL.String(), testWakeURL+"/v1/start"):
			if req.Header.Get(wake.StartHeader) != "1" {
				t.Errorf("a start without the %s header", wake.StartHeader)
			}
			*posts++
			st, code = wake.State{Runtime: wake.Starting, Since: wakeTestNow}, 202
		case req.Method == http.MethodGet && req.URL.String() == testWakeURL+"/v1/state":
			next++
		default:
			t.Errorf("asked %s %s", req.Method, req.URL)
		}
		body, _ := json.Marshal(st)
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	}
	return a, incus, posts
}

func shortWakes(t *testing.T) {
	t.Helper()
	poll, settle := wakePoll, wakeSettle
	wakePoll, wakeSettle = time.Millisecond, time.Millisecond
	t.Cleanup(func() { wakePoll, wakeSettle = poll, settle })
}

func TestWakeCandidateStartsOnceWaitsAndProbesTheHost(t *testing.T) {
	shortWakes(t)
	req := pickRequest{Size: pickTestSize(t, "medium"), Queue: true, Wake: true}
	off := wake.State{Runtime: wake.Off, Since: wakeTestNow}
	starting := wake.State{Runtime: wake.Starting, Since: wakeTestNow}
	ready := wake.State{Runtime: wake.Ready, Since: wakeTestNow}
	a, incus, posts := wakingApp(t, starting, starting, ready)
	var said strings.Builder
	a.Err = &said
	asleep := fleetCandidate{Host: overflowLaptop(), Priority: overflowPriority, Reachable: true, Asleep: &off}
	got := a.wakeCandidate(context.Background(), asleep, req, "")
	// Its waker said ready, so it is probed like any host. This one's Incus never answers,
	// and box takes that as its answer after wakeProbes tries.
	if got.Asleep != nil || got.Unavailable != "" || got.Reachable || *posts != 1 || *incus < wakeProbes {
		t.Fatalf("after the wake: %+v, %d starts, %d Incus calls", got, *posts, *incus)
	}
	if !strings.Contains(said.String(), "box: waking laptop, about 20-30 s") {
		t.Fatalf("the agent wasn't told of the wake: %q", said.String())
	}
	if p := pickFleetHost([]fleetCandidate{got}, req); p.Action != pickRefuse {
		t.Fatalf("pick after a wake that left the host unreachable = %+v", p)
	}
}

func TestWakeCandidateThatFailsLeavesTheHostOut(t *testing.T) {
	shortWakes(t)
	req := pickRequest{Size: pickTestSize(t, "medium"), Queue: true, Wake: true}
	off := wake.State{Runtime: wake.Off, Since: wakeTestNow}
	asleep := fleetCandidate{Host: overflowLaptop(), Priority: overflowPriority, Reachable: true, Asleep: &off}
	for name, c := range map[string]struct {
		states []wake.State
		want   string
	}{
		"the start failed":    {[]wake.State{{Runtime: wake.Failed, Reason: "not ready after 3m0s: the runtime isn't running", Since: wakeTestNow}}, "couldn't wake it: the start failed: not ready after 3m0s"},
		"the waker forgot it": {[]wake.State{{Runtime: wake.Off, Since: wakeTestNow}}, "couldn't wake it: the runtime is off again"},
		"asleep again":        {[]wake.State{{Runtime: wake.Ready, Since: wakeTestNow}, {Runtime: wake.Off, Since: wakeTestNow}}, "its waker called it ready, and it is asleep again"},
	} {
		a, incus, posts := wakingApp(t, c.states...)
		got := a.wakeCandidate(context.Background(), asleep, req, "")
		if got.Asleep != nil || !got.Reachable || !strings.Contains(got.Unavailable, c.want) || *posts != 1 || *incus != 0 {
			t.Errorf("%s: %+v after %d starts and %d Incus calls", name, got, *posts, *incus)
		}
		// The router goes on without it, and doesn't try to wake it again.
		if p := pickFleetHost([]fleetCandidate{got}, req); p.Action != pickRefuse || !strings.Contains(p.Reason, c.want) {
			t.Errorf("%s: pick = %+v", name, p)
		} else if r := (&fleetRefusal{pick: p, candidates: []fleetCandidate{got}}).release("laptop"); r.Why != controller.WhyOffline {
			t.Errorf("%s: the manager is told %+v, so runs wait for a host that can't start", name, r)
		}
	}
}

// A ready runtime, or a waker that doesn't answer, leaves the host probed as any other.
func TestAwakeOrSilentWakerProbesTheHost(t *testing.T) {
	req := pickRequest{Size: pickTestSize(t, "medium")}
	for name, c := range map[string]struct {
		st  wake.State
		err error
	}{
		"ready":  {st: wake.State{Runtime: wake.Ready, Since: wakeTestNow}},
		"silent": {err: errors.New("dial tcp: no route to host")},
	} {
		a, incus := wakeTestApp(t, c.st, c.err)
		asked, do := 0, a.HTTP
		a.HTTP = func(req *http.Request) (*http.Response, error) { asked++; return do(req) }
		cands := a.probeFleetCandidates(context.Background(), []fleetHost{overflowLaptop()}, req, "")
		if got := cands[0]; got.Reachable || got.Unavailable != "" || *incus == 0 || asked != 1 {
			t.Errorf("%s: candidate %+v after %d waker and %d Incus calls, want the waker asked once and an ordinary unreachable host", name, got, asked, *incus)
		}
	}
}

func TestStatusShowsAnAsleepHost(t *testing.T) {
	since := wakeTestNow.Add(-130 * time.Minute)
	st := wake.State{Runtime: wake.Off, Since: since, Machine: &wake.Machine{
		At: wakeTestNow.Add(-10 * time.Second), CPUs: 16, CPUPct: 12.4, MemTotal: 16 << 30, MemFree: 9<<30 + 1<<29, DiskFree: 80 << 30,
	}}
	a, incus := wakeTestApp(t, st, nil)
	s := a.probeFleet(context.Background(), "", []fleetHost{overflowLaptop()}, -1, 1, false)
	row := s.Hosts[0]
	if !row.Asleep || !row.Reachable || row.Available || row.Runtime != wake.Off || row.Machine == nil || row.Role != roleOverflow || *incus != 0 {
		t.Fatalf("row = %+v after %d Incus calls", row, *incus)
	}
	var out strings.Builder
	writeFleet(&out, s.Hosts)
	want := "hosts: 0 available, 1 of 1 reachable\n" +
		"  laptop (laptop/agents, overflow): priority -1, asleep, runtime off for 2h10m; machine 12% CPU, 9.5GiB of 16GiB RAM free, 80GiB disk free; room for a medium box\n"
	if out.String() != want {
		t.Fatalf("writeFleet:\n%s\nwant:\n%s", out.String(), want)
	}

	// As the default host it is asked nothing either, and the report's advice says why.
	a, incus = wakeTestApp(t, st, nil)
	s = a.probeFleet(context.Background(), "", []fleetHost{overflowLaptop()}, 0, 1, false)
	if !s.Hosts[0].Asleep || s.Available || s.Advice != "laptop is asleep (runtime off): a run that may wait wakes it, about 20-30 s" || *incus != 0 {
		t.Fatalf("selected: row %+v, report %+v, %d Incus calls", s.Hosts[0], s, *incus)
	}
	out.Reset()
	writeStatus(&out, s)
	if got := out.String(); !strings.HasSuffix(got, "selected host laptop: laptop is asleep (runtime off): a run that may wait wakes it, about 20-30 s\n") {
		t.Fatalf("writeStatus prints capacity nobody read:\n%s", got)
	}
}

// The dashboard learns of an overflow host from box, whichever way box asked its waker (#910).
func TestOverflowHostIsReportedToBoxd(t *testing.T) {
	machine := wake.Machine{CPUs: 16, CPUPct: 12, MemTotal: 16 << 30, MemFree: 26 << 30 / 10, DiskFree: 80 << 30}
	roomy := machine
	roomy.MemFree = 9 << 30
	for name, c := range map[string]struct {
		st   wake.State
		want dash.OverflowHost
	}{
		"full":            {wake.State{Runtime: wake.Off, Since: wakeTestNow, Machine: &machine}, dash.OverflowHost{Asleep: true, NoRoom: "2.6GiB RAM free, and a mini box needs 1GiB with 3.0GiB kept back"}},
		"roomy":           {wake.State{Runtime: wake.Off, Since: wakeTestNow, Machine: &roomy}, dash.OverflowHost{Asleep: true, Size: "medium"}},
		"failed":          {wake.State{Runtime: wake.Failed, Reason: "no such distro", Since: wakeTestNow}, dash.OverflowHost{Asleep: true, Failed: "no such distro"}},
		"failed long ago": {wake.State{Runtime: wake.Failed, Reason: "no such distro", Since: wakeTestNow.Add(-wakeRetryAfter), Machine: &roomy}, dash.OverflowHost{Asleep: true, Size: "medium"}},
		"awake":           {wake.State{Runtime: wake.Ready, Since: wakeTestNow, Machine: &machine}, dash.OverflowHost{}},
	} {
		c.want.ID, c.want.Name = "laptop", "laptop"
		if m := c.st.Machine; m != nil {
			c.want.CPUPct, c.want.MemFree, c.want.MemTotal, c.want.DiskFree = m.CPUPct, m.MemFree, m.MemTotal, m.DiskFree
		}
		a, _ := wakeTestApp(t, c.st, nil)
		posts := &usagePosts{err: errors.New("boxd is down")}
		a.Post, a.dashboardURL = posts.post, "https://pc.example.com"
		a.probeFleetCandidates(context.Background(), []fleetHost{overflowLaptop()}, pickRequest{Size: pickTestSize(t, "medium")}, "")
		a.probeFleet(context.Background(), "", []fleetHost{overflowLaptop()}, -1, 1, false)
		got := posts.got()
		// The default host's own boxd is off while it sleeps, so there is nobody to tell.
		a.Remote, a.Project = "laptop", mode.Project
		a.probeFleetCandidates(context.Background(), []fleetHost{overflowLaptop()}, pickRequest{Size: pickTestSize(t, "medium")}, "")
		if n := len(posts.got()); c.st.Asleep() && n != 2 {
			t.Errorf("%s: %d reports, want none to the asleep host itself", name, n)
		}
		if len(got) != 2 {
			t.Fatalf("%s: %d reports, want one a probe", name, len(got))
		}
		for _, b := range got {
			if b.Overflow == nil || *b.Overflow != c.want || b.Validate() != nil {
				t.Errorf("%s: reported %+v (%v), want %+v", name, b.Overflow, b.Validate(), c.want)
			}
		}
	}
}

func TestAsleepLine(t *testing.T) {
	since := wakeTestNow.Add(-40 * time.Second)
	for want, row := range map[string]fleetHostStatus{
		"asleep, runtime starting for 40s":                     {Runtime: wake.Starting, RuntimeSince: &since},
		"asleep, runtime failed (incus didn't answer in 3m0s)": {Runtime: wake.Failed, RuntimeReason: "incus didn't answer in 3m0s"},
		"asleep, runtime off; machine 3% CPU, 1GiB of 8GiB RAM free, 20GiB disk free (read 7m ago); no room for a box now": {
			Runtime: wake.Off, Machine: &wake.Machine{At: wakeTestNow.Add(-7 * time.Minute), CPUs: 8, CPUPct: 3, MemTotal: 8 << 30, MemFree: 1 << 30, DiskFree: 20 << 30},
		},
	} {
		row.now = wakeTestNow
		if got := asleepLine(row); got != want {
			t.Errorf("asleepLine = %q, want %q", got, want)
		}
	}
}

func TestResolveFleetTargetsKeepsWake(t *testing.T) {
	def := fleetHost{Name: "pc", Remote: "pc", Project: mode.Project}
	configured := []fleetHost{def, overflowLaptop()}
	targets, _, err := resolveFleetTargets(def, configured, "", "")
	if err != nil || len(targets) != 2 || targets[1].Wake != testWakeURL {
		t.Fatalf("targets = %+v, %v", targets, err)
	}
	pinned, _, err := resolveFleetTargets(def, configured, "laptop", "")
	if err != nil || len(pinned) != 1 || pinned[0].Wake != testWakeURL {
		t.Fatalf("pinned = %+v, %v", pinned, err)
	}
}

func TestHostsSetWake(t *testing.T) {
	a, dir, _, errb := connTestApp(t, twoPCs, nil)
	set := func(args ...string) int {
		errb.Reset()
		return run(context.Background(), a, append([]string{"hosts", "set", "den"}, args...), nil)
	}
	if c := set("--wake", testWakeURL); c != 1 || !strings.Contains(errb.String(), "applies to an overflow host") {
		t.Fatalf("a waker on an always-on host: exit %d: %s", c, errb)
	}
	if c := set("--role", "overflow", "--wake", "http://laptop.example.ts.net"); c != 1 || !strings.Contains(errb.String(), "--wake must be") {
		t.Fatalf("a plain-http waker: exit %d: %s", c, errb)
	}
	if c := set("--role", "overflow", "--wake", testWakeURL); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	top, hosts := readHostsJSON(t, dir)
	if hosts[1]["wake"] != testWakeURL || hosts[1]["role"] != "overflow" || hosts[0]["note"] != "kept" || top["comment"] != "stays" {
		t.Fatalf("hosts.json: %v", top)
	}
	if got, err := a.configuredHosts(); err != nil || got[1].Wake != testWakeURL {
		t.Fatalf("configured: %+v, %v", got, err)
	}
	if c := set("--wake", ""); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	if _, hosts := readHostsJSON(t, dir); hosts[1]["wake"] != nil || hosts[1]["role"] != "overflow" {
		t.Fatalf("--wake \"\" left: %v", hosts[1])
	}
	if c := set("--wake", testWakeURL); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	if c := set("--role", "always-on"); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	if _, hosts := readHostsJSON(t, dir); hosts[1]["wake"] != nil || hosts[1]["role"] != nil {
		t.Fatalf("always-on kept a waker: %v", hosts[1])
	}
}

func TestHostsJSONRefusesAWakerOnAnAlwaysOnHost(t *testing.T) {
	a, _, _, _ := connTestApp(t, `{"hosts":[{"name":"pc","remote":"pc","project":"agents","wake":"`+testWakeURL+`"}]}`, nil)
	if _, err := a.configuredHosts(); err == nil || !strings.Contains(err.Error(), "wake must be") {
		t.Fatalf("err = %v", err)
	}
}

func TestConnectionsShowAnAsleepHost(t *testing.T) {
	a, _, _, _ := connTestApp(t, `{"hosts":[{"name":"laptop","remote":"laptop","project":"agents","role":"overflow","wake":"`+testWakeURL+`"}]}`, nil)
	a.HTTP = func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"runtime":"off","since":"2026-12-10T03:00:00Z"}`))}, nil
	}
	list := a.connections(context.Background())
	if list.Error != "" || len(list.Connections) == 0 {
		t.Fatalf("connections = %+v", list)
	}
	// The page takes a waker out by sending its field empty.
	if _, err := a.connectionsCall(context.Background())("set", `{"kind":"pc","name":"laptop","values":{"wake":""}}`); err != nil {
		t.Fatal(err)
	}
	if got, err := a.configuredHosts(); err != nil || got[0].Wake != "" || !got[0].overflow() {
		t.Fatalf("after the page emptied the waker: %+v, %v", got, err)
	}
	if c := list.Connections[0]; c.Name != "laptop" || c.State != "asleep" || c.Line != "Asleep · runtime off" || c.Values["wake"] != testWakeURL || c.Values["role"] != roleOverflow {
		t.Fatalf("laptop = %+v", c)
	}
}

// An overflow host can begin its idle shutdown after box probed it and before the run's job
// starts (#439). The run isn't started there and isn't lost: box sees the shutdown on the
// project, finds the host asleep, wakes it and runs.
func TestRunOnAHostThatBeginsItsIdleShutdownWakesItAgain(t *testing.T) {
	shortWakes(t)
	laptop := &fakeFleetHost{
		remote: "laptop", project: mode.Project, mode: "full", execStdout: "ok\n", keys: map[string]string{}, queueCapable: true,
		insts: []instance{{Name: "widget", Status: "Running", Config: map[string]string{mode.SizeKey: "medium", expiresKey: "2026-11-26T14:00:00Z"}}},
	}
	// boxd agrees to the shutdown while the run uploads, once.
	laptop.onBundle = func() {
		if len(laptop.pushedFiles) == 0 {
			laptop.keys[mode.DrainingKey] = "true"
		}
	}
	ff := newFakeFleet(t, laptop)
	ff.dashHosts["https://laptop.example.com"] = laptop
	host := fleetHost{Name: "laptop", Remote: "laptop", Project: mode.Project, Role: roleOverflow, Wake: testWakeURL, DashboardURL: "https://laptop.example.com"}
	a, out, repoDir := fleetDispatchTestApp(t, ff, []fleetHost{host})
	a.Remote = "laptop"
	starts, down := 0, false // down: the runtime is going down, with no key for box to read
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		if !strings.HasPrefix(req.URL.String(), testWakeURL) {
			return ff.httpDo(req)
		}
		laptop.mu.Lock()
		defer laptop.mu.Unlock()
		st, code := wake.State{Runtime: wake.Ready, Since: wakeTestNow}, 200
		if req.Method == http.MethodPost {
			if down || laptop.keys[mode.DrainingKey] == "true" {
				// The shutdown ends after this answer, and the next start brings up a
				// new boxd, which isn't draining.
				down, laptop.preStartError = false, ""
				delete(laptop.keys, mode.DrainingKey)
				st, code = wake.State{Runtime: wake.Stopping, Since: wakeTestNow, Reason: "an idle shutdown is under way"}, 202
			} else {
				starts++
			}
		} else if down || laptop.keys[mode.DrainingKey] == "true" {
			st.Runtime = wake.Stopping
		}
		body, _ := json.Marshal(st)
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	}
	r, err := a.Run(context.Background(), RunOpts{Dir: repoDir, Cmd: []string{"echo ok"}, Queue: true, Wake: true, Reason: "A run that meets an idle shutdown is woken for again."})
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	if r.State != stateDone || r.Code != 0 || r.Host != "laptop" || starts != 1 || len(laptop.startJobs) != 1 {
		t.Fatalf("result %+v after %d wakes and %d job starts\n%s", r, starts, len(laptop.startJobs), out.String())
	}
	for _, want := range []string{"box: laptop began shutting down after idling; nothing started", "box: waking laptop"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}

	// The shutdown can also take the runtime away before box reads the key: the upload
	// fails. The waker says why, and the run wakes the host again all the same.
	laptop.mu.Lock()
	laptop.pushedFiles, laptop.startJobs = nil, nil
	laptop.preStartError = "bundle"
	laptop.onBundle = func() { down = true }
	laptop.mu.Unlock()
	out.Reset()
	r, err = a.Run(context.Background(), RunOpts{Dir: repoDir, Cmd: []string{"echo ok"}, Queue: true, Wake: true, Reason: "A run whose setup the shutdown broke is woken for again."})
	if err != nil || r.State != stateDone || r.Code != 0 || starts != 2 || len(laptop.startJobs) != 1 ||
		!strings.Contains(out.String(), "box: laptop shut down after idling as the run was set up; nothing started") {
		t.Fatalf("result %+v, %v after %d wakes and %d job starts\n%s", r, err, starts, len(laptop.startJobs), out.String())
	}

	// A host that is still shutting down the second time is left out, not asked for ever.
	laptop.mu.Lock()
	laptop.pushedFiles, laptop.startJobs = nil, nil
	laptop.onBundle = func() { laptop.keys[mode.DrainingKey] = "true" }
	laptop.mu.Unlock()
	out.Reset()
	r, err = a.Run(context.Background(), RunOpts{Dir: repoDir, Cmd: []string{"echo ok"}, Queue: true, Wake: true, Reason: "A host that keeps shutting down is left out."})
	if r.Code != exitPaused || len(laptop.startJobs) != 0 || !strings.Contains(out.String(), "began shutting down after idling") {
		t.Fatalf("result %+v, %v after %d job starts\n%s", r, err, len(laptop.startJobs), out.String())
	}
}

// A waker's idle shutdown counts the boxes of the agents project only, so a host with a
// waker can't keep its boxes in another one.
func TestHostsJSONRefusesAWakerOutsideTheAgentsProject(t *testing.T) {
	a, _, _, _ := connTestApp(t, `{"hosts":[{"name":"laptop","remote":"laptop","project":"work","role":"overflow","wake":"`+testWakeURL+`"}]}`, nil)
	if _, err := a.configuredHosts(); err == nil || !strings.Contains(err.Error(), `its project must be "agents"`) {
		t.Fatalf("err = %v", err)
	}
}

// keyReads counts how often a run asks a host's project for the drain key.
type keyReads struct {
	Runner
	n int
}

func (k *keyReads) Run(ctx context.Context, c Cmd) (Result, error) {
	if slices.Contains(c.Args, mode.DrainingKey) {
		k.n++
	}
	return k.Runner.Run(ctx, c)
}

// The idle shutdown changes nothing on an always-on host like the PC: a run there never
// reads the drain key, and one that is set there by mistake stops nothing. The same run on
// an overflow host reads it once.
func TestAlwaysOnHostNeverReadsTheDrainKey(t *testing.T) {
	for role, want := range map[string]int{"": 0, roleOverflow: 1} {
		pc := &fakeFleetHost{
			remote: "pc", project: mode.Project, mode: "full", execStdout: "ok\n", queueCapable: true, keys: map[string]string{},
			insts: []instance{{Name: "widget", Status: "Running", Config: map[string]string{mode.SizeKey: "medium", expiresKey: "2026-11-26T14:00:00Z"}}},
		}
		if role == "" {
			pc.keys[mode.DrainingKey] = "true"
		}
		ff := newFakeFleet(t, pc)
		ff.dashHosts["https://pc.example.com"] = pc
		a, out, repoDir := fleetDispatchTestApp(t, ff, []fleetHost{{Name: "pc", Remote: "pc", Project: mode.Project, Role: role, DashboardURL: "https://pc.example.com"}})
		reads := &keyReads{Runner: ff}
		a.R = reads
		r, err := a.Run(context.Background(), RunOpts{Dir: repoDir, Cmd: []string{"echo ok"}, Queue: true, Wake: true, Reason: "The drain key is read on overflow hosts only."})
		if err != nil || r.State != stateDone || r.Code != 0 || reads.n != want || len(pc.startJobs) != 1 {
			t.Errorf("role %q: result %+v, %v, %d key reads (want %d), %d job starts\n%s", role, r, err, reads.n, want, len(pc.startJobs), out.String())
		}
	}
}

// --box goes straight to the default host. On one hosts.json calls overflow it reads the
// drain key too, and a run that meets a shutdown starts nothing and says how to wake it.
func TestBoxBypassReadsTheDrainKeyOnAnOverflowDefaultHost(t *testing.T) {
	pc := &fakeFleetHost{
		remote: "pc", project: mode.Project, mode: "full", execStdout: "ok\n", queueCapable: true, keys: map[string]string{mode.DrainingKey: "true"},
		insts: []instance{{Name: "widget", Status: "Running", Config: map[string]string{mode.SizeKey: "medium", expiresKey: "2026-11-26T14:00:00Z"}}},
	}
	ff := newFakeFleet(t, pc)
	ff.dashHosts["https://pc.example.com"] = pc
	a, out, repoDir := fleetDispatchTestApp(t, ff, []fleetHost{{Name: "pc", Remote: "pc", Project: mode.Project, Role: roleOverflow, DashboardURL: "https://pc.example.com"}})
	r, err := a.Run(context.Background(), RunOpts{Dir: repoDir, Box: "widget", Cmd: []string{"echo ok"}, Queue: true, Wake: true, Reason: "A --box run reads the drain key on an overflow default host."})
	if err != nil || r.Code != exitPaused || len(pc.startJobs) != 0 ||
		!strings.Contains(out.String(), "box: refused: pc began shutting down after idling; nothing started. A run without --box, or with --host, wakes it") {
		t.Fatalf("result %+v, %v after %d job starts\n%s", r, err, len(pc.startJobs), out.String())
	}
}

// An asleep host whose machine hasn't room for the run now is full for it: nothing wakes it,
// and a smaller run that fits still may. A reading with no machine is left to the waker.
func TestAsleepHostOnABusyMachineIsFullForTheRun(t *testing.T) {
	busy := wake.State{Runtime: wake.Off, Since: wakeTestNow,
		Machine: &wake.Machine{At: wakeTestNow, CPUs: 16, CPUPct: 20, MemTotal: 16 << 30, MemFree: 5 << 30, DiskFree: 40 << 30}}
	a, incus := wakeTestApp(t, busy, nil)
	medium := pickRequest{Size: pickTestSize(t, "medium"), Queue: true, Wake: true}
	cands := a.probeFleetCandidates(context.Background(), []fleetHost{overflowLaptop()}, medium, "")
	want := "asleep, and its machine is in use: 5.0GiB RAM free, and a medium box needs 4GiB with 3.0GiB kept back"
	if got := cands[0]; got.Asleep != nil || got.Unavailable != want || *incus != 0 {
		t.Fatalf("candidate for a medium run = %+v after %d Incus calls", got, *incus)
	}
	if p := pickFleetHost(cands, medium); p.Action != pickRefuse || !strings.Contains(p.Reason, want) {
		t.Fatalf("pick = %+v, want a refusal that says why", p)
	} else if r := (&fleetRefusal{pick: p, candidates: cands}).release("laptop"); r.Why != controller.WhyBusy {
		t.Errorf("the manager is told %+v", r) // the machine may be free in a minute, so runs can wait for it
	}
	small := medium
	small.Size = pickTestSize(t, "small")
	cands = a.probeFleetCandidates(context.Background(), []fleetHost{overflowLaptop()}, small, "")
	if p := pickFleetHost(cands, small); cands[0].Asleep == nil || p.Action != pickStart {
		t.Fatalf("a small run: candidate %+v, pick %+v; want it to wake the laptop", cands[0], p)
	}
}

// The waker reads the machine afresh and may refuse a start box thought would fit. The run
// then goes on without the host, and the agent is told why.
func TestWakeRefusedByABusyMachineLeavesTheHostOut(t *testing.T) {
	shortWakes(t)
	a, incus := wakeTestApp(t, wake.State{}, nil)
	var asked []string
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		asked = append(asked, req.Method+" "+req.URL.RequestURI())
		return &http.Response{StatusCode: http.StatusConflict, Body: io.NopCloser(strings.NewReader("2.0GiB RAM free, and a large box needs 8GiB with 3.0GiB kept back\n"))}, nil
	}
	var said strings.Builder
	a.Err = &said
	req := pickRequest{Size: pickTestSize(t, "large"), Queue: true, Wake: true}
	off := wake.State{Runtime: wake.Off, Since: wakeTestNow}
	got := a.wakeCandidate(context.Background(), fleetCandidate{Host: overflowLaptop(), Priority: overflowPriority, Reachable: true, Asleep: &off}, req, "")
	want := "its machine is in use: 2.0GiB RAM free, and a large box needs 8GiB with 3.0GiB kept back"
	if got.Asleep != nil || !got.Reachable || got.Unavailable != want || *incus != 0 {
		t.Fatalf("after the refusal: %+v, %d Incus calls", got, *incus)
	}
	if !slices.Equal(asked, []string{"POST /v1/start?size=large"}) {
		t.Fatalf("asked the waker %v, want one start that names the size", asked)
	}
	if !strings.Contains(said.String(), "box: laptop: "+want) {
		t.Fatalf("the agent was told %q", said.String())
	}
}
