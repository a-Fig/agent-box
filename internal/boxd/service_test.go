package boxd

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
)

func TestStoppedServiceBoxIsStartedWhileBoxesMayRun(t *testing.T) {
	service := func(name, status string) Instance {
		in := inst(name, status, "small", t0)
		in.Config[jobrun.ServiceKey] = "true"
		delete(in.Config, jobrun.ExpiresKey)
		return in
	}
	c := &clock{t: t0}
	f := &fakeIncus{cfg: map[string]string{"user.agent-box.mode": "mypc"}, ins: []Instance{
		service("search", "Stopped"),
		service("up", "Running"),
		inst("repo", "Stopped", "small", t0), // not a service: idle cooling stopped it
	}}
	w := newWatcher(t, t.TempDir(), f, c)
	starts := func() string {
		f.mu.Lock()
		defer f.mu.Unlock()
		var s []string
		for _, call := range f.cli {
			if strings.HasPrefix(call, "start ") {
				s = append(s, call)
			}
		}
		return strings.Join(s, ", ")
	}

	// My PC: the tray stopped it there, and it stays stopped.
	w.Poll(context.Background())
	w.keepServices(context.Background())
	if got := starts(); got != "" {
		t.Fatalf("started in My PC: %s", got)
	}

	f.mu.Lock()
	f.cfg["user.agent-box.mode"] = "shared"
	f.cliErr = func(args []string) error {
		if args[0] == "start" {
			return context.DeadlineExceeded
		}
		return nil
	}
	f.mu.Unlock()
	w.Poll(context.Background())
	w.keepServices(context.Background())
	w.keepServices(context.Background()) // the failed start isn't tried again at once
	if got := starts(); got != "start search" {
		t.Fatalf("starts: %q, want one of search", got)
	}

	c.t = c.t.Add(serviceStartEvery)
	w.keepServices(context.Background())
	if got := starts(); got != "start search, start search" {
		t.Fatalf("starts a minute later: %q", got)
	}

	// A job run on the service box, or Extend, gave it an expiry: it goes
	// within a poll, in any mode, and the other box keeps its own.
	f.mu.Lock()
	f.cfg["user.agent-box.mode"] = "mypc"
	f.ins[1].Config = map[string]string{jobrun.ServiceKey: "true", "user.box.size": "small", jobrun.ExpiresKey: "2026-11-24T20:00:00Z"}
	f.mu.Unlock()
	w.Poll(context.Background())
	w.keepServices(context.Background())
	f.mu.Lock()
	if f.ins[1].Config[jobrun.ExpiresKey] != "" || f.ins[2].Config[jobrun.ExpiresKey] == "" {
		t.Fatalf("expiries: service %q, repo box %q", f.ins[1].Config[jobrun.ExpiresKey], f.ins[2].Config[jobrun.ExpiresKey])
	}
	f.mu.Unlock()
	w.Poll(context.Background())

	// The state says which boxes are services, and they have no expiry.
	for _, b := range w.State().Boxes {
		if b.Service != (b.Name != "repo") || (b.Service && b.ExpiresAt != nil) {
			t.Errorf("box %s: service %v, expires %v", b.Name, b.Service, b.ExpiresAt)
		}
	}
}

func TestServiceMarkerProtectsBoxWithAnExpiry(t *testing.T) {
	ctx := context.Background()
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	in := idleFinished(t, r, "search", r.c.now().Add(-idleStopAfter-time.Second), false)
	r.f.set(func() { delete(in.Config, jobrun.ThrowawayKey) })
	r.poll()
	if _, ok := r.w.idleStopJob(in, r.c.now()); !ok || !r.w.stillIdle(ctx, in) {
		t.Fatal("unmarked fixture should be eligible for cooling and eviction")
	}
	r.f.set(func() {
		r.f.ins[0].Config = maps.Clone(in.Config)
		r.f.ins[0].Config[jobrun.ServiceKey] = "true"
	})
	if r.w.stillIdle(ctx, in) {
		t.Fatal("live eviction check accepted a box newly marked as a service")
	}
	r.poll()
	if got := r.w.idleRepoBoxes(r.w.lastIns, r.c.now()); len(got) != 0 {
		t.Fatalf("service eligible for queued eviction: %v", got)
	}
	r.w.coolIdleBoxes(ctx)
	if got, ok := r.f.instance(in.Name); !ok || got.Status != "Running" || len(r.f.cli) != 0 {
		t.Fatalf("service with an idle expiry was cooled: %+v, calls %v", got, r.f.cli)
	}
}
