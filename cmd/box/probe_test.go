package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/mode"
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

// After the instance list, a probe's reads all run together, the repo box's jobs among them:
// any left for afterwards adds a round trip to every routed run (#535).
func TestProbeReadsRunTogether(t *testing.T) {
	const reads = 4 // project config, allocation counters, the idle check, the repo box's jobs
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	insts, _ := json.Marshal([]instance{
		{Name: "repo", Status: "Running", Config: map[string]string{expiresKey: now.Add(24 * time.Hour).Format(time.RFC3339)}},
		{Name: "kept", Status: "Running", Config: map[string]string{throwawayKey: "true", expiresKey: now.Add(20 * time.Minute).Format(time.RFC3339)}},
	})
	var started atomic.Int32
	all := make(chan struct{})
	a := newApp()
	a.Remote, a.Project = "pc", "agents"
	a.Now = func() time.Time { return now }
	a.R = fleetTestRunner(func(_ context.Context, cmd Cmd) (Result, error) {
		if cmd.Args[2] == "list" {
			return Result{Stdout: string(insts)}, nil
		}
		if started.Add(1) == reads {
			close(all)
		}
		select {
		case <-all: // every read is in flight at once
		case <-time.After(5 * time.Second):
			return Result{}, errors.New("the other reads never started")
		}
		if cmd.Args[2] == "exec" {
			return Result{}, nil
		}
		res, _ := respondHealthyProject(cmd, map[string]string{mode.ProjectModeKey: "full", gpuKey: "block"}, "")
		return res, nil
	})
	p := a.probeHostStatus(context.Background(), hostProbeOpts{repoName: "repo", strictCaps: true})
	if p.report.Error != "" || p.report.Mode != "full" || p.report.RepoBox == nil || started.Load() != reads {
		t.Fatalf("%d reads, report %+v", started.Load(), p.report)
	}
}
