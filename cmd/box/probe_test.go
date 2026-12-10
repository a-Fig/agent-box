package main

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A probe's guest checks run together: each is a round trip to the host, and run one after
// another they outlast a fleet probe's timeout (#535).
func TestEndedJobsRunTogether(t *testing.T) {
	const boxes = 3
	var started atomic.Int32
	all := make(chan struct{})
	a := newApp()
	a.R = fleetTestRunner(func(ctx context.Context, cmd Cmd) (Result, error) {
		if started.Add(1) == boxes {
			close(all)
		}
		select {
		case <-all: // every check is in flight at once
			return Result{Stdout: "kept\n"}, nil
		case <-time.After(5 * time.Second):
			return Result{Code: 1}, nil
		}
	})
	insts := []instance{{Name: "a"}, {Name: "b"}, {Name: "c"}, {Name: "skipped"}}
	ended := a.endedJobs(context.Background(), insts, func(in instance) bool { return in.Name != "skipped" })
	if len(ended) != boxes || !ended["a"] || !ended["b"] || !ended["c"] {
		t.Fatalf("ended = %v, want a, b and c", ended)
	}
	if n := started.Load(); n != boxes {
		t.Fatalf("%d guest checks, want %d", n, boxes)
	}
}

// The project's config comes from one project list; the project missing from it is an error,
// not a project with no limits.
func TestProjectConfigStrict(t *testing.T) {
	a := newApp()
	list := `[{"name":"default","config":{"limits.cpu":"99"}},{"name":"agents","config":{"limits.cpu":"24"}}]`
	a.R = fleetTestRunner(func(_ context.Context, cmd Cmd) (Result, error) {
		if got := strings.Join(cmd.Args, " "); got != "--project agents project list pc: --format json" {
			t.Fatalf("command = %q", got)
		}
		return Result{Stdout: list}, nil
	})
	a.Remote, a.Project = "pc", "agents"
	cfg, err := a.projectConfigStrict(context.Background())
	if err != nil || cfg["limits.cpu"] != "24" {
		t.Fatalf("config = %v, %v; want limits.cpu 24", cfg, err)
	}
	list = `[{"name":"default"}]`
	if _, err := a.projectConfigStrict(context.Background()); err == nil {
		t.Fatal("no error for a project the host doesn't list")
	}
	list = `[{"name":"agents"}]`
	if cfg, err := a.projectConfigStrict(context.Background()); err != nil || cfg == nil || len(cfg) != 0 {
		t.Fatalf("config = %v, %v; want an empty map", cfg, err)
	}
}
