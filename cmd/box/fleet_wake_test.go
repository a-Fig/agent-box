package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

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
	a.R = fleetTestRunner(func(context.Context, Cmd) (Result, error) {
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

// An asleep overflow host is known from its waker alone, and takes no run until box can wake it.
func TestAsleepHostIsAskedNothingAndTakesNoRun(t *testing.T) {
	req := pickRequest{Size: pickTestSize(t, "medium"), Queue: true}
	for runtime, want := range map[string]string{
		wake.Off:      "asleep (runtime off)",
		wake.Starting: "asleep (runtime starting)",
		wake.Stopping: "asleep (runtime stopping)",
		wake.Failed:   "asleep (runtime failed: wsl: no such distro)",
	} {
		st := wake.State{Runtime: runtime, Since: wakeTestNow}
		if runtime == wake.Failed {
			st.Reason = "wsl: no such distro"
		}
		a, incus := wakeTestApp(t, st, nil)
		cands := a.probeFleetCandidates(context.Background(), []fleetHost{overflowLaptop()}, req, "")
		if c := cands[0]; !c.Reachable || c.Error != "" || c.Unavailable != want || c.Priority != overflowPriority || *incus != 0 {
			t.Errorf("%s: candidate %+v after %d Incus calls, want %q and none", runtime, c, *incus, want)
		}
		if p := pickFleetHost(cands, req); p.Action != pickRefuse || !strings.Contains(p.Reason, want) {
			t.Errorf("%s: pick = %+v", runtime, p)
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
		At: wakeTestNow.Add(-10 * time.Second), CPUPct: 12.4, MemTotal: 16 << 30, MemFree: 9<<30 + 1<<29, DiskFree: 80 << 30,
	}}
	a, incus := wakeTestApp(t, st, nil)
	s := a.probeFleet(context.Background(), "", []fleetHost{overflowLaptop()}, -1, 1)
	row := s.Hosts[0]
	if !row.Asleep || !row.Reachable || row.Available || row.Runtime != wake.Off || row.Machine == nil || row.Role != roleOverflow || *incus != 0 {
		t.Fatalf("row = %+v after %d Incus calls", row, *incus)
	}
	var out strings.Builder
	writeFleet(&out, s.Hosts)
	want := "hosts: 0 available, 1 of 1 reachable\n" +
		"  laptop (laptop/agents, overflow): priority -1, asleep, runtime off for 2h10m; machine 12% CPU, 9.5GiB of 16GiB RAM free, 80GiB disk free\n"
	if out.String() != want {
		t.Fatalf("writeFleet:\n%s\nwant:\n%s", out.String(), want)
	}

	// As the default host it is asked nothing either, and the report's advice says why.
	a, incus = wakeTestApp(t, st, nil)
	s = a.probeFleet(context.Background(), "", []fleetHost{overflowLaptop()}, 0, 1)
	if !s.Hosts[0].Asleep || s.Available || s.Advice != "unavailable: laptop is asleep (runtime off)" || *incus != 0 {
		t.Fatalf("selected: row %+v, report %+v, %d Incus calls", s.Hosts[0], s, *incus)
	}
	out.Reset()
	writeStatus(&out, s)
	if got := out.String(); !strings.HasSuffix(got, "selected host laptop: unavailable: laptop is asleep (runtime off)\n") {
		t.Fatalf("writeStatus prints capacity nobody read:\n%s", got)
	}
}

func TestAsleepLine(t *testing.T) {
	since := wakeTestNow.Add(-40 * time.Second)
	for want, row := range map[string]fleetHostStatus{
		"asleep, runtime starting for 40s":                     {Runtime: wake.Starting, RuntimeSince: &since},
		"asleep, runtime failed (incus didn't answer in 3m0s)": {Runtime: wake.Failed, RuntimeReason: "incus didn't answer in 3m0s"},
		"asleep, runtime off; machine 3% CPU, 1GiB of 8GiB RAM free, 20GiB disk free (read 7m ago)": {
			Runtime: wake.Off, Machine: &wake.Machine{At: wakeTestNow.Add(-7 * time.Minute), CPUPct: 3, MemTotal: 8 << 30, MemFree: 1 << 30, DiskFree: 20 << 30},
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
