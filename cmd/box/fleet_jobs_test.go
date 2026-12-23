package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/wake"
)

func TestFleetJobsListUniqueDestinationsWithPartialResults(t *testing.T) {
	a, out, west, east := lookupTestApp(t, "work")
	a.HTTP = func(*http.Request) (*http.Response, error) { return nil, fmt.Errorf("dashboard offline") }
	alias := west
	alias.Name = "West alias"
	westAgents := fleetHost{Name: "West agents", Remote: west.Remote, Project: "agents"}
	offline := fleetHost{Name: "Offline", Remote: "offline", Project: "agents"}
	writeLookupTestHosts(t, west, alias, offline, east, westAgents)
	a.Remote, a.Project = "unregistered", "agents"
	errs := new(bytes.Buffer)
	a.Err = errs
	var mu sync.Mutex
	reads := map[[2]string]int{}
	const newerID = "repo.20261126-224000-1234"
	a.R = lookupRunner(func(_ context.Context, cmd Cmd) (Result, error) {
		if len(cmd.Args) < 4 || cmd.Args[0] != "--project" {
			return Result{}, fmt.Errorf("unexpected Incus args %q", cmd.Args)
		}
		remote, _, _ := strings.Cut(cmd.Args[3], ":")
		key := [2]string{remote, cmd.Args[1]}
		switch cmd.Args[2] {
		case "list":
			mu.Lock()
			reads[key]++
			mu.Unlock()
			if key == [2]string{"offline", "agents"} {
				return Result{}, fmt.Errorf("host offline")
			}
			switch key {
			case [2]string{"west", "work"}, [2]string{"east", "agents"}, [2]string{"west", "agents"}, [2]string{"unregistered", "agents"}:
				return Result{Stdout: `[{"name":"repo","status":"Running"}]`}, nil
			}
		case "exec":
			if len(cmd.Args) == 8 && cmd.Args[3] == remote+":repo" && cmd.Args[7] == jobsScript() {
				if key == [2]string{"east", "agents"} {
					return Result{Stdout: testBareJobID + " running - 8\n" + newerID + " done 0 9\n"}, nil
				}
				return Result{Stdout: testBareJobID + " running - 8\n"}, nil
			}
		}
		return Result{}, fmt.Errorf("unexpected Incus args %q", cmd.Args)
	})
	wantIDs := []string{
		requireQualifiedJobID(t, east, newerID).ID,
		requireQualifiedJobID(t, west, testBareJobID).ID,
		requireQualifiedJobID(t, east, testBareJobID).ID,
		requireQualifiedJobID(t, westAgents, testBareJobID).ID,
		testBareJobID,
	}
	if c := run(context.Background(), a, []string{"jobs"}, nil); c != 0 {
		t.Fatalf("box jobs exited %d: %s", c, errs)
	}
	cli := out.String()
	if !strings.HasPrefix(cli, "HOST") || !strings.Contains(cli, westAgents.Name) || strings.Contains(cli, alias.Name) || !strings.Contains(errs.String(), "Offline (offline/agents): host offline") {
		t.Fatalf("fleet CLI output = %q, stderr = %q", cli, errs)
	}
	fields := strings.Fields(cli)
	for _, id := range wantIDs {
		if first := slices.Index(fields, id); first < 0 || slices.Contains(fields[first+1:], id) {
			t.Fatalf("fleet CLI omitted or repeated %s: %q", id, cli)
		}
	}
	res := callTool(context.Background(), a, json.RawMessage(`{"name":"box_job"}`), nil)
	structured, _ := res["structuredContent"].(map[string]any)
	jobs, _ := structured["jobs"].([]JobInfo)
	if res["isError"] != false || len(jobs) != len(wantIDs) || !strings.Contains(fmt.Sprint(res["content"]), "5 job(s), 4 running") || !strings.Contains(fmt.Sprint(res["content"]), "on West agents") || !strings.Contains(fmt.Sprint(structured["warnings"]), "Offline (offline/agents)") {
		t.Fatalf("fleet MCP result = %v", res)
	}
	wantHosts := []string{east.Name, west.Name, east.Name, westAgents.Name, "unregistered"}
	for i, job := range jobs {
		if job.Job != wantIDs[i] || job.Host != wantHosts[i] {
			t.Fatalf("job %d = %+v, want %s on %s", i, job, wantIDs[i], wantHosts[i])
		}
	}
	wantReads := map[[2]string]int{{"west", "work"}: 2, {"east", "agents"}: 2, {"west", "agents"}: 2, {"offline", "agents"}: 2, {"unregistered", "agents"}: 2}
	if !maps.Equal(reads, wantReads) {
		t.Fatalf("destination reads = %v, want %v", reads, wantReads)
	}
}

// box_job lists the newest 20 jobs and any older one that hasn't ended, and says how many it left
// out; box jobs lists them all (#716).
func TestBoxJobListsRecentAndUnfinishedJobs(t *testing.T) {
	hostsTestPath(t)
	a := newApp()
	a.Remote, a.Project, a.StateDir = "default", "work", t.TempDir()
	var out bytes.Buffer
	a.Out, a.Err = &out, &out
	var log strings.Builder
	for i := range 30 {
		state := "done 0"
		switch i {
		case 3:
			state = "running -"
		case 4:
			state = "died -"
		}
		fmt.Fprintf(&log, "repo.20261126-2240%02d-1234 %s 8\n", i, state)
	}
	a.R = lookupRunner(func(_ context.Context, cmd Cmd) (Result, error) {
		if cmd.Args[2] == "list" {
			return Result{Stdout: `[{"name":"repo","status":"Running"}]`}, nil
		}
		return Result{Stdout: log.String()}, nil
	})
	res := callTool(context.Background(), a, json.RawMessage(`{"name":"box_job"}`), nil)
	structured, _ := res["structuredContent"].(map[string]any)
	jobs, _ := structured["jobs"].([]JobInfo)
	if len(jobs) != 21 || jobs[0].Job != "repo.20261126-224029-1234" || jobs[20].Job != "repo.20261126-224003-1234" {
		t.Errorf("listed %d: %+v", len(jobs), jobs)
	}
	text := fmt.Sprint(res["content"])
	if !strings.Contains(text, "30 job(s), 1 running") || !strings.Contains(text, "left out 9 older finished jobs") || !strings.Contains(fmt.Sprint(structured["warnings"]), "left out 9") {
		t.Errorf("said %s, warnings %v", text, structured["warnings"])
	}
	if c := run(context.Background(), a, []string{"jobs"}, nil); c != 0 || strings.Count(out.String(), "repo.") != 30 {
		t.Errorf("box jobs = %d, %s", c, &out)
	}
	// boxd's own state for a queued job that went away.
	if got := recentJobs(append(make([]JobInfo, 20), JobInfo{State: dash.JobLost})); len(got) != 20 {
		t.Errorf("an old lost job is listed: %+v", got)
	}
}

func TestFleetJobsPreserveDefaultListings(t *testing.T) {
	for _, filter := range []bool{false, true} {
		name := "missing registry"
		if filter {
			name = "explicit box with a registry"
		}
		t.Run(name, func(t *testing.T) {
			if filter {
				writeLookupTestHosts(t, fleetHost{Name: "Other", Remote: "elsewhere", Project: "agents"})
			} else {
				hostsTestPath(t)
			}
			a := newApp()
			a.Remote, a.Project, a.StateDir = "default", "work", t.TempDir()
			var out bytes.Buffer
			a.Out, a.Err = &out, &out
			a.R = lookupRunner(func(_ context.Context, cmd Cmd) (Result, error) {
				if cmd.Args[1] != "work" {
					t.Fatalf("legacy scan changed project: %q", cmd.Args)
				}
				switch {
				case cmd.Args[2] == "list" && cmd.Args[3] == "default:":
					return Result{Stdout: `[{"name":"repo","status":"Running"}]`}, nil
				case cmd.Args[2] == "exec" && cmd.Args[3] == "default:repo":
					return Result{Stdout: testBareJobID + " running - 8\n"}, nil
				default:
					t.Fatalf("legacy scan used wrong remote: %q", cmd.Args)
					return Result{}, nil
				}
			})
			args := []string{"jobs"}
			if filter {
				args = append(args, "--box", "repo")
			}
			if c := run(context.Background(), a, args, nil); c != 0 || !strings.HasPrefix(out.String(), "JOB ") || !strings.Contains(out.String(), testBareJobID) || strings.Contains(out.String(), "h1-") {
				t.Fatalf("legacy CLI = %d, %q", c, &out)
			}
			if !filter {
				res := callTool(context.Background(), a, json.RawMessage(`{"name":"box_job"}`), nil)
				data, err := json.Marshal(res)
				if err != nil || res["isError"] != false || !strings.Contains(string(data), testBareJobID) || strings.Contains(string(data), `"host"`) {
					t.Fatalf("legacy MCP result = %s, %v", data, err)
				}
			}
		})
	}
}

func TestFleetJobsReportUnavailableAndConflictingHosts(t *testing.T) {
	a, _, west, east := lookupTestApp(t, "work")
	a.HTTP = func(*http.Request) (*http.Response, error) { return nil, fmt.Errorf("dashboard offline") }
	alias := west
	alias.Name, alias.DashboardURL = "Conflicting alias", "https://example.com/conflict"
	writeLookupTestHosts(t, west, alias, east)
	a.R = lookupRunner(func(_ context.Context, cmd Cmd) (Result, error) {
		if cmd.Args[2] != "list" || cmd.Args[3] != "east:" {
			return Result{}, fmt.Errorf("unexpected Incus args %q", cmd.Args)
		}
		return Result{}, fmt.Errorf("host offline")
	})
	jobs, err := a.listJobs(context.Background(), "")
	if len(jobs) != 0 || err == nil || !strings.Contains(err.Error(), "conflicting dashboard URLs") || !strings.Contains(err.Error(), "East (east/agents): host offline") {
		t.Fatalf("listing with no reachable destination = %v, %v", jobs, err)
	}
}

// An asleep host is asked nothing but its waker's state, and the listing says it was left out.
func TestFleetJobsSkipAnAsleepHost(t *testing.T) {
	a, incus := wakeTestApp(t, wake.State{Runtime: wake.Off, Since: wakeTestNow}, nil)
	writeLookupTestHosts(t, fleetHost{Name: "pc", Remote: "pc", Project: "work"}, overflowLaptop())
	a.Remote, a.Project = "pc", "work"
	var errs bytes.Buffer
	a.Err = &errs
	onLaptop := a.R
	a.R = lookupRunner(func(ctx context.Context, cmd Cmd) (Result, error) {
		switch {
		case !strings.HasPrefix(cmd.Args[3], "pc:"):
			return onLaptop.Run(ctx, cmd)
		case cmd.Args[2] == "list":
			return Result{Stdout: `[{"name":"repo","status":"Running"}]`}, nil
		default:
			return Result{Stdout: testBareJobID + " running - 8\n"}, nil
		}
	})
	jobs, err := a.listJobs(context.Background(), "")
	if err != nil || len(jobs) != 1 || jobs[0].Host != "pc" || *incus != 0 {
		t.Fatalf("jobs = %+v, %v after %d Incus calls to the asleep host", jobs, err, *incus)
	}
	if want := "box: listing jobs on laptop (laptop/agents): asleep (runtime off)"; !strings.Contains(errs.String(), want) {
		t.Fatalf("stderr = %q, want %q", errs.String(), want)
	}
}

// Every box's read is under way before any returns, and a box that fails costs only its own jobs.
func TestJobsReadBoxesTogether(t *testing.T) {
	a := newApp()
	a.Remote, a.Project = "pc", "work"
	var errs bytes.Buffer
	a.Err = &errs
	var started sync.WaitGroup
	started.Add(3)
	a.R = lookupRunner(func(ctx context.Context, cmd Cmd) (Result, error) {
		if cmd.Args[2] == "list" {
			return Result{Stdout: `[{"name":"one","status":"Running"},{"name":"two","status":"Running"},{"name":"off","status":"Stopped"},{"name":"bad","status":"Running"}]`}, nil
		}
		started.Done()
		all := make(chan struct{})
		go func() { started.Wait(); close(all) }()
		select {
		case <-all:
		case <-time.After(5 * time.Second):
			return Result{}, fmt.Errorf("read alone")
		}
		_, name, _ := strings.Cut(cmd.Args[3], ":")
		if name == "bad" {
			return Result{}, fmt.Errorf("no shell")
		}
		return Result{Stdout: name + ".20261126-224000-1234 running - 8\n"}, nil
	})
	jobs, err := a.Jobs(context.Background(), "")
	if err != nil || len(jobs) != 2 || jobs[0].Box != "one" || jobs[1].Box != "two" {
		t.Fatalf("jobs = %+v, %v", jobs, err)
	}
	if want := "box: off is Stopped; its jobs aren't listed\nbox: listing jobs in bad: no shell\n"; errs.String() != want {
		t.Fatalf("stderr = %q, want %q", errs.String(), want)
	}
}
