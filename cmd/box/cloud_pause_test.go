package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/a-Fig/agent-box/internal/controller"
)

// The controller's pause on cloud launches (docs/dashboard-cloud.md) makes
// cloud hosts unavailable, and fails closed when it can't be read.
func TestCloudPauseFromController(t *testing.T) {
	runner := newFakeRunnerV1(t)
	cloud := fleetHost{Name: "cloud", Kind: "modal", Endpoint: runner.endpoint(), TokenFile: runner.writeTokenFile(t, t.TempDir(), "modal.json"), Mode: "function", Priority: -1}
	probe := func(t *testing.T) fleetCandidate {
		t.Helper()
		a := newApp()
		a.HTTP = runner.doHTTP
		cands, _ := a.probeFleetTiers(context.Background(), nil, []fleetHost{cloud}, pickRequest{}, "", new(string))
		if len(cands) != 1 || !cands[0].Reachable {
			t.Fatalf("candidates = %+v", cands)
		}
		return cands[0]
	}

	t.Run("no controller", func(t *testing.T) {
		setTestConfigDir(t)
		if c := probe(t); c.Unavailable != "" {
			t.Fatalf("Unavailable = %q", c.Unavailable)
		}
	})

	ms := &controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret"}
	srv := httptest.NewServer(ms)
	t.Cleanup(srv.Close)
	host := &controller.Client{URL: srv.URL, Token: "host-secret"}

	t.Run("not paused", func(t *testing.T) {
		writeControllerConfig(t, srv.URL, "client-secret")
		if c := probe(t); c.Unavailable != "" {
			t.Fatalf("Unavailable = %q", c.Unavailable)
		}
	})

	t.Run("paused", func(t *testing.T) {
		writeControllerConfig(t, srv.URL, "client-secret")
		if _, err := host.SetCloudPause(context.Background(), true, "owner@example.com"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { host.SetCloudPause(context.Background(), false, "owner@example.com") })
		c := probe(t)
		if c.Unavailable != "cloud paused from the dashboard" {
			t.Fatalf("Unavailable = %q", c.Unavailable)
		}
		pick := pickFleetHost([]fleetCandidate{c}, pickRequest{})
		if pick.Action != pickRefuse || !strings.Contains(pick.Reason, "cloud paused from the dashboard") {
			t.Fatalf("pick = %+v", pick)
		}
		if r := (&fleetRefusal{pick: pick, candidates: []fleetCandidate{c}}).release("cloud"); r.Why != controller.WhyPaused {
			t.Errorf("the manager is told %+v", r)
		}
	})

	t.Run("unreadable", func(t *testing.T) {
		writeControllerConfig(t, srv.URL, "wrong-token")
		c := probe(t)
		if c.Unavailable != "can't confirm cloud launches aren't paused" {
			t.Fatalf("Unavailable = %q", c.Unavailable)
		}
		// "busy" would have runs wait for it (#886).
		cands := []fleetCandidate{c}
		if r := (&fleetRefusal{pick: pickFleetHost(cands, pickRequest{}), candidates: cands}).release("cloud"); r.Why != controller.WhyOffline {
			t.Errorf("the manager is told %+v", r)
		}
	})

	t.Run("broken config", func(t *testing.T) {
		dir := writeControllerConfig(t, srv.URL, "client-secret")
		if err := os.Remove(filepath.Join(dir, "controller.token")); err != nil {
			t.Fatal(err)
		}
		if c := probe(t); c.Unavailable != "can't confirm cloud launches aren't paused" {
			t.Fatalf("Unavailable = %q", c.Unavailable)
		}
	})

	t.Run("runner's own reason wins", func(t *testing.T) {
		writeControllerConfig(t, srv.URL, "client-secret")
		if _, err := host.SetCloudPause(context.Background(), true, "owner@example.com"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { host.SetCloudPause(context.Background(), false, "owner@example.com") })
		runner.mu.Lock()
		runner.paused = true
		runner.mu.Unlock()
		t.Cleanup(func() { runner.mu.Lock(); runner.paused = false; runner.mu.Unlock() })
		if c := probe(t); c.Unavailable != "cloud paused" {
			t.Fatalf("Unavailable = %q", c.Unavailable)
		}
	})
}

// box status shows the controller's pause on the cloud rows, as routing applies it, and a cloud
// host that doesn't answer makes no controller request.
func TestCloudPauseFromControllerInStatus(t *testing.T) {
	runner := newFakeRunnerV1(t)
	cloud := fleetHost{Name: "cloud", Kind: "modal", Endpoint: runner.endpoint(), TokenFile: runner.writeTokenFile(t, t.TempDir(), "modal.json"), Mode: "function", Priority: -1}
	ms := &controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret"}
	srv := httptest.NewServer(ms)
	t.Cleanup(srv.Close)
	writeControllerConfig(t, srv.URL, "client-secret")
	host := &controller.Client{URL: srv.URL, Token: "host-secret"}
	if _, err := host.SetCloudPause(context.Background(), true, "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	a := newApp()
	a.HTTP = runner.doHTTP
	rep := a.probeFleet(context.Background(), "", []fleetHost{cloud}, -1, 1, false)
	if len(rep.Hosts) != 1 || rep.Hosts[0].Available || rep.Hosts[0].Unavailable != cloudPausedWhy {
		t.Fatalf("hosts = %+v", rep.Hosts)
	}
	var out strings.Builder
	writeFleet(&out, rep.Hosts)
	if !strings.Contains(out.String(), "this month · cloud paused from the dashboard") || !strings.HasPrefix(out.String(), "hosts: 0 available") {
		t.Fatalf("writeFleet:\n%s", out.String())
	}

	// A cloud host that doesn't answer: nothing to look up in the controller.
	down := fleetHost{Name: "down", Kind: "modal", Endpoint: "http://127.0.0.1:1", TokenFile: cloud.TokenFile}
	counted := &countedController{handler: ms}
	cs := httptest.NewServer(counted)
	t.Cleanup(cs.Close)
	writeControllerConfig(t, cs.URL, "client-secret")
	rows := []fleetHostStatus{{Name: "down", Kind: "modal"}}
	newApp().enrichControllerStatus(context.Background(), []fleetHost{down}, rows, nil, -1, true)
	if h, u := counted.counts(); h != 0 || u != 0 {
		t.Fatalf("controller requests: hosts %d, usage %d", h, u)
	}
}

func TestCloudPauseTimesOutClosed(t *testing.T) {
	writeControllerConfig(t, "https://ctrl.test", "client-secret")
	synctest.Test(t, func(t *testing.T) {
		a := newApp()
		var seen []string
		a.HTTP = func(r *http.Request) (*http.Response, error) {
			seen = append(seen, r.URL.Path)
			<-r.Context().Done() // the controller never answers
			return nil, r.Context().Err()
		}
		if why := a.cloudPauseReason(context.Background()); why != "can't confirm cloud launches aren't paused" {
			t.Fatalf("cloudPauseReason = %q", why)
		}
		if len(seen) != 1 || seen[0] != "/v1/cloud/pause" {
			t.Fatalf("requests = %v", seen)
		}
	})
}
