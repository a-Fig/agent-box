package boxd

import (
	"context"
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
	w.startServices(context.Background())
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
	w.startServices(context.Background())
	w.startServices(context.Background()) // the failed start isn't tried again at once
	if got := starts(); got != "start search" {
		t.Fatalf("starts: %q, want one of search", got)
	}

	c.t = c.t.Add(serviceStartEvery)
	w.startServices(context.Background())
	if got := starts(); got != "start search, start search" {
		t.Fatalf("starts a minute later: %q", got)
	}

	// The state says which boxes are services, and they have no expiry.
	for _, b := range w.State().Boxes {
		if b.Service != (b.Name != "repo") || (b.Service && b.ExpiresAt != nil) {
			t.Errorf("box %s: service %v, expires %v", b.Name, b.Service, b.ExpiresAt)
		}
	}
}

// A service box has no user.expires, and that alone keeps the reaper and idle
// cooling off it.
func TestServiceBoxIsNeitherReapedNorCooled(t *testing.T) {
	c := &clock{t: t0.Add(30 * 24 * time.Hour)}
	in := inst("search", "Running", "small", t0)
	in.Config[jobrun.ServiceKey] = "true"
	delete(in.Config, jobrun.ExpiresKey)
	f := &fakeIncus{cfg: map[string]string{"user.agent-box.mode": "shared"}, ins: []Instance{in}}
	w := newWatcher(t, t.TempDir(), f, c)
	w.Poll(context.Background())
	if err := w.ReapExpired(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	w.coolIdleBoxes(context.Background())
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.ins) != 1 || f.ins[0].Status != "Running" || len(f.cli) != 0 {
		t.Fatalf("a month on: %d boxes, status %s, incus calls %v", len(f.ins), f.ins[0].Status, f.cli)
	}
}
