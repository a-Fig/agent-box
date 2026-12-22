package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/a-Fig/agent-box/internal/dash"
)

// listJobs scans guest jobs and configured queues. An explicit box name
// limits the guest scan to the default host.
func (a *App) listJobs(ctx context.Context, box string) ([]JobInfo, error) {
	hosts, err := a.configuredHosts()
	if err != nil {
		return nil, err
	}
	if len(hosts) == 0 {
		return a.Jobs(ctx, box)
	}

	type listing struct {
		host      fleetHost
		bare      bool
		jobs      []JobInfo
		queueJobs []JobInfo
		warnings  []string
		err       error
	}
	defaultHost := fleetHost{Name: a.Remote, Remote: a.Remote, Project: a.Project}
	defaultKey := "incus:" + a.Remote + "\x00" + a.Project
	hostKey := func(h fleetHost) string {
		if h.Kind != "" {
			return "cloud:" + h.Kind + "\x00" + strings.TrimRight(h.Endpoint, "/")
		}
		return "incus:" + h.Remote + "\x00" + h.Project
	}
	seen := make(map[string]bool, len(hosts)+1)
	lists := make([]listing, 0, len(hosts)+1)
	for i, host := range append(hosts, defaultHost) {
		key := hostKey(host)
		if box != "" && (host.Kind != "" || key != defaultKey) {
			continue
		}
		if !seen[key] {
			seen[key] = true
			lists = append(lists, listing{host: host, bare: i == len(hosts)})
		}
	}

	// A filtered legacy scan keeps its original output and errors.
	if box != "" && lists[0].bare {
		return a.Jobs(ctx, box)
	}

	var wg sync.WaitGroup
	for i := range lists {
		result := &lists[i]
		host := result.host
		if !result.bare {
			tag, err := jobHostTag(host)
			if err == nil {
				// A row should only advertise IDs that the reader can resolve.
				resolved, resolveErr := resolveJobHost(tag, fleetHost{}, hosts)
				host.DashboardURL, host.TokenFile, host.Mode, err = resolved.DashboardURL, resolved.TokenFile, resolved.Mode, resolveErr
			}
			if err != nil {
				result.err = err
				continue
			}
		}
		app := a.jobHostApp(host)
		app.Warn = func(msg string) { result.warnings = append(result.warnings, msg) }
		wg.Go(func() {
			hostCtx, cancel := context.WithTimeout(ctx, fleetProbeTimeout)
			defer cancel()
			if host.Kind != "" {
				ch, err := app.newCloudHost(host)
				if err != nil {
					result.err = err
					return
				}
				result.jobs, result.err = ch.listJobs(hostCtx, 20)
				return
			}
			// An asleep host's boxes and queue can't answer: asking them only waits out the
			// limit, and listing never wakes a host.
			if st, ok := app.wakeState(hostCtx, host); ok && st.Asleep() {
				result.err = errors.New(asleepWhy(st))
				return
			}
			if box == "" && !result.bare && !app.boxdDisabled {
				deadline, _ := hostCtx.Deadline()
				wg.Go(func() { // hostCtx ends with the box reads, so only its deadline is shared
					queueCtx, cancel := context.WithDeadline(ctx, deadline)
					defer cancel()
					result.queueJobs = app.listQueueJobs(queueCtx, host.DashboardURL)
				})
			}
			result.jobs, result.err = app.Jobs(hostCtx, box)
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var stateFiles map[string]struct{}
	if a.StateDir != "" {
		if entries, err := os.ReadDir(a.StateDir); err == nil {
			stateFiles = make(map[string]struct{}, len(entries))
			for _, e := range entries {
				stateFiles[e.Name()] = struct{}{}
			}
		}
	}
	hasRecord := func(job string) bool {
		if a.StateDir == "" {
			return false
		}
		if stateFiles != nil {
			_, okJ := stateFiles[job+".json"]
			_, okR := stateFiles[job+".result"]
			return okJ || okR
		}
		return a.hasJobRecord(job)
	}

	var jobs []JobInfo
	var failures []error
	for _, result := range lists {
		host := result.host
		label := fmt.Sprintf("%s (%s/%s)", host.Name, host.Remote, host.Project)
		if host.Kind != "" {
			label = fmt.Sprintf("%s (%s)", host.Name, host.Kind)
		}
		if result.err != nil {
			failures = append(failures, fmt.Errorf("listing jobs on %s: %w", label, result.err))
		}
		for _, msg := range result.warnings {
			a.warn(fmt.Sprintf("box: %s: %s", label, strings.TrimPrefix(msg, "box: ")))
		}
		seen := make(map[string]bool, len(result.jobs)+len(result.queueJobs))
		for _, job := range append(result.jobs, result.queueJobs...) {
			if seen[job.Job] {
				continue
			}
			seen[job.Job] = true
			if !result.bare {
				id, err := qualifyJobID(host, job.Job)
				if err != nil {
					a.warn(fmt.Sprintf("box: listing jobs on %s: %v", label, err))
					continue
				}
				// Keep legacy IDs only when there is no qualified record.
				legacy := host.Kind == "" && hostKey(host) == defaultKey &&
					hasRecord(id.Bare) && !hasRecord(id.ID)
				if !legacy {
					job.Job = id.ID
				}
			}
			job.Host = host.Name
			jobs = append(jobs, job)
		}
	}
	if len(failures) == len(lists) && len(jobs) == 0 {
		return nil, errors.Join(failures...)
	}
	for _, err := range failures {
		a.warn("box: " + err.Error())
	}
	slices.SortStableFunc(jobs, func(a, b JobInfo) int { return b.Started.Compare(a.Started) })
	return jobs, nil
}

func (a *App) hasJobRecord(job string) bool {
	return a.StateDir != "" && (a.exists(job, ".json") || a.exists(job, ".result"))
}

// listQueueJobs recovers jobs whose submission reply was lost, even when
// they started or ended before Incus shows a guest log. Boxd bounds the
// finished jobs in this snapshot.
func (a *App) listQueueJobs(ctx context.Context, dashboardURL string) []JobInfo {
	state, ok := a.readFleetBoxdState(ctx, dashboardURL)
	if !ok {
		return nil
	}
	var jobs []JobInfo
	for _, j := range state.Jobs {
		if j.State == dash.JobQueued || j.QueuedAt != nil {
			jobs = append(jobs, JobInfo{Job: j.Box + "." + j.ID, Box: j.Box, State: j.State, Code: j.Exit, Started: j.StartedAt})
		}
	}
	return jobs
}
