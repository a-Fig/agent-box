package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

// cloudUsageTimeout bounds a usage report to boxd, the probe before one at a job's end included.
const cloudUsageTimeout = 2 * time.Second

// reportCloudUsage tells the default host's boxd what a cloud runner's probe said, for the
// dashboard's cloud host page (dash/cloud.go). It is a best effort: errors are dropped, and it
// gives up after cloudUsageTimeout.
func (a *App) reportCloudUsage(ctx context.Context, host fleetHost, p cloudProbeResponse) {
	if a.Post == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cloudUsageTimeout)
	defer cancel()
	a.postCloudUsage(ctx, host, p)
}

func (a *App) postCloudUsage(ctx context.Context, host fleetHost, p cloudProbeResponse) {
	mode := host.Mode
	if mode == "" {
		mode = cloudModeFunction
	}
	body := dash.CloudUsageBody{Host: &dash.CloudHost{ID: notesID(host.Name, host.ControllerID), Name: host.Name, Kind: host.Kind, Mode: mode, Paused: p.Paused, Running: p.Running, MaxConcurrent: p.MaxConcurrent,
		MaxTimeoutSec: p.MaxTimeoutSec, KeepSec: p.KeepSec, SpentAdjust: p.SpentAdjust, LimitsError: p.LimitsError}}
	if b := p.Budget; b != nil {
		body.Host.Budget = &dash.CloudBudget{Month: b.Month, SpentUSD: b.SpentUSD, RunningUSD: b.RunningUSD, CapUSD: b.CapUSD, CreditUSD: b.CreditUSD, WarnAt: b.WarnAt}
	}
	a.postCloud(ctx, body)
}

// postCloud posts to the default host's boxd, dropping errors.
func (a *App) postCloud(ctx context.Context, b dash.CloudUsageBody) {
	if a.home != nil {
		a = a.home
	}
	if a.Post == nil {
		return
	}
	address := a.boxdURL(ctx, "/api/cloud/usage")
	if address == "" {
		return
	}
	if body, err := json.Marshal(b); err == nil {
		_ = a.Post(ctx, address, body)
	}
}

// reportJob tells the default host's boxd of a job on this cloud host, so the dashboard lists it
// (#753): a best effort within cloudUsageTimeout, as the usage is.
func (c *cloudHost) reportJob(ctx context.Context, id jobID, j dash.Job) {
	_, ref, _ := strings.Cut(id.Bare, ".")
	j.ID, j.Box, j.Machine, j.StartedAt = ref, id.Box, dash.CloudMachine+c.host.Name, jobStart(id.Bare)
	j.Key = dash.JobKey(j.Box, j.ID, j.StartedAt)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cloudUsageTimeout)
	defer cancel()
	c.app.postCloud(ctx, dash.CloudUsageBody{Job: &j})
}

// reportJobStart reports a job the runner took, with what the run recorded of itself.
func (c *cloudHost) reportJobStart(ctx context.Context, id jobID, m jobMeta, size string, gpu bool, source *dash.SourceRevision) {
	m.setSource(source)
	c.reportJob(ctx, id, dash.Job{State: dash.JobRunning, Reason: m.Reason, Command: m.Command, Repo: m.Repo, Branch: m.Branch,
		Commit: m.Commit, Source: m.Source, Size: size, GPU: gpu,
		Agent: dash.Agent{Client: m.Agent.Client, Session: m.Agent.Display, Host: m.Agent.Host, Worktree: m.Agent.Worktree}})
}

// reportJobEnd reports a job's end as the runner has it: done, cancelled or lost. The run itself,
// its watcher and a cancel call it; a job none of those sees end shows as lost. boxd has the rest
// from the start's report, unless that never reached it: then the watch record gives what it can.
func (c *cloudHost) reportJobEnd(ctx context.Context, id jobID, j cloudJob) {
	c.app.endTicket(id.ID)
	_, ended := j.times(id.Bare, c.app.Now().UTC())
	code := 0
	if j.Exit != nil {
		code = *j.Exit
	}
	d := dash.Job{State: dash.JobDone, Exit: &code, EndedAt: &ended, Tail: j.Tail}
	switch j.State {
	case "cancelled":
		code = exitDetached // the runner says 137, which the page would show as a failure
	case "lost":
		d.State, d.Exit = dash.JobLost, nil
	}
	if rec, err := c.app.readWatchRecord(id.ID); err == nil {
		d.Reason, d.Command, d.GPU, d.Source = rec.Reason, rec.Command, rec.GPU, rec.Source
		d.Agent.Worktree = rec.Worktree
		if rec.Worktree != "" {
			d.Agent.Session = filepath.Base(rec.Worktree)
		}
	}
	c.reportJob(ctx, id, d)
}

// reportEnd is reportJobEnd, and then reportUsage.
func (c *cloudHost) reportEnd(ctx context.Context, id jobID, j cloudJob) *cloudBudget {
	ticket := "" // read before it is dropped
	if c.app.StateDir != "" {
		ticket = c.app.ticketOf(id.ID)
	}
	c.reportJobEnd(ctx, id, j)
	return c.reportUsage(ctx, ticket)
}

// reportUsage probes the runner again once a job ends, so that the fleet controller's count and the
// page's have it, and reports that; both within cloudUsageTimeout. ticket is the ended job's. It
// returns the host's month where the controller counts it, else nil.
func (c *cloudHost) reportUsage(ctx context.Context, ticket string) *cloudBudget {
	a := c.app
	if client, _ := a.configuredControllerClient(); client == nil && a.Post == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cloudUsageTimeout)
	defer cancel()
	limited := *c
	limited.host = a.withLimits(ctx, c.host)
	cand, p := limited.probeCounted(ctx, ticket)
	if cand.Reachable && cand.Error == "" {
		a.postCloudUsage(ctx, c.host, p)
	}
	if cand.count == nil {
		return nil
	}
	return p.Budget
}
