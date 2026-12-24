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
	body := dash.CloudUsageBody{Host: &dash.CloudHost{Name: host.Name, Kind: host.Kind, Mode: mode, Paused: p.Paused, Running: p.Running, MaxConcurrent: p.MaxConcurrent}}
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
	if c.app == nil {
		return
	}
	_, ref, _ := strings.Cut(id.Bare, ".")
	j.ID, j.Box, j.Machine, j.StartedAt = ref, id.Box, dash.CloudMachine+c.host.Name, jobStart(id.Bare)
	j.Key = dash.JobKey(j.Box, j.ID, j.StartedAt)
	if len(j.Command) > maxCloudCommand {
		j.Command = strings.ToValidUTF8(j.Command[:maxCloudCommand], "") + "…"
	}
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

// maxCloudCommand is how much of a command a report carries, so that it fits boxd's 16 KiB body.
const maxCloudCommand = 4 << 10

// reportJobEnd reports a job's end as the runner has it: done, cancelled or lost. Whoever sees a
// job end calls it: the run itself, its watcher or a cancel. boxd has the rest from the start's
// report, unless it restarted since: then the watch record gives what it can.
func (c *cloudHost) reportJobEnd(ctx context.Context, id jobID, j cloudJob) {
	if c.app == nil {
		return
	}
	ended := c.app.Now().UTC()
	if j.EndedAt != nil && !j.EndedAt.IsZero() {
		ended = *j.EndedAt
	}
	tail := j.Tail
	if len(tail) > dash.TailBytes {
		tail = strings.ToValidUTF8(tail[len(tail)-dash.TailBytes:], "")
	}
	code := 0
	if j.Exit != nil {
		code = *j.Exit
	}
	d := dash.Job{State: dash.JobDone, Exit: &code, EndedAt: &ended, Tail: tail}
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

// reportUsage probes the runner again once a job ends, so the page's spend and running count
// include it, and reports that; both within cloudUsageTimeout.
func (c *cloudHost) reportUsage(ctx context.Context) {
	a := c.app
	if a == nil || a.Post == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cloudUsageTimeout)
	defer cancel()
	if cand, p := c.probeStatus(ctx); cand.Reachable && cand.Error == "" {
		a.postCloudUsage(ctx, c.host, p)
	}
}
