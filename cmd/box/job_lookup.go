package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
)

// A saved tail is already a usable answer. Give the optional full-page
// lookup a short budget, including name resolution and both boxd requests.
const stoppedPageWithTailBudget = time.Second

type jobLookup struct {
	app   *App
	id    jobID
	host  string
	cloud *cloudHost
	// ticket: a run of the fleet's queue that has no job yet (fleet_ticket.go).
	ticket bool
}

func (a *App) lookupJob(raw string) (jobLookup, error) {
	id, err := parseJobID(raw)
	if err != nil {
		return jobLookup{}, err
	}
	if next, _ := a.startedAs(id.ID); next != "" {
		l, err := a.lookupJob(next)
		if err == nil {
			a.warn("box: job " + id.ID + " started on " + l.host + " as job " + next)
		}
		return l, err
	}
	if id.hostTag == "" {
		return jobLookup{app: a, id: id, ticket: a.isTicket(id.ID)}, nil
	}
	hosts, err := a.configuredHosts()
	if err != nil {
		return jobLookup{}, err
	}
	host, err := id.resolveHost(fleetHost{Name: a.Remote, Remote: a.Remote, Project: a.Project}, hosts)
	if err != nil {
		return jobLookup{}, err
	}
	scoped := a.jobHostApp(host)
	var ch *cloudHost
	if host.Kind != "" {
		ch, err = scoped.newCloudHost(host)
		if err != nil {
			return jobLookup{}, err
		}
	}
	return jobLookup{app: scoped, id: id, host: host.Name, cloud: ch}, nil
}

func (a *App) jobHostApp(host fleetHost) *App {
	scoped := *a
	scoped.Remote, scoped.Project, scoped.dashboardURL = host.Remote, host.Project, host.DashboardURL
	scoped.jobHostName = host.Name
	scoped.overflowHost = host.overflow()
	scoped.boxdDisabled = host.Kind != "" || host.Project != mode.Project
	if scoped.home == nil {
		scoped.home = a
	}
	return &scoped
}

// A job from another client can be queued without a local marker.
func (l jobLookup) queued(ctx context.Context) (dash.Job, bool, error) {
	if l.ticket {
		if l.app.exists(l.id.ID, ".notified") || l.app.exists(l.id.ID, ".ended") {
			return dash.Job{}, false, nil
		}
		t, found, err := l.app.ticketPlace(ctx, l.id.ID)
		if t.Asleep {
			t.Why = "nothing here follows it, so it can't start; box job " + l.id.ID + " in a shell does"
		}
		return dash.Job{Box: l.id.Box, State: dash.JobQueued, Position: t.Position, Why: t.Why}, found || err != nil, err
	}
	if l.cloud != nil || l.app.Project != mode.Project || l.app.boxdDisabled {
		return dash.Job{}, false, nil
	}
	local := l.app.wasQueued(l.id.ID)
	if l.id.hostTag == "" && !local && l.app.jobInBox(ctx, l.id.Bare) {
		return dash.Job{}, false, nil
	}
	j, found, err := l.app.queuedJob(ctx, l.id.Bare)
	if err != nil {
		return j, local, err // the CLI rides out a queue outage for a recorded job
	}
	return j, found && j.State == dash.JobQueued, err
}

func (l jobLookup) job(ctx context.Context, wait time.Duration) (JobResult, error) {
	if l.ticket {
		return JobResult{Job: l.id.ID, Box: l.id.Box, Code: exitPaused}, l.app.ticketEnd(ctx, l.id.ID)
	}
	if l.cloud != nil {
		r, err := l.cloud.follow(ctx, l.id, wait, l.app.savedJobSource(l.id))
		r.Host = l.host
		return r, err
	}
	r, err := l.app.job(ctx, l.id, wait, nil)
	r.Host = l.host
	return r, err
}

func (l jobLookup) page(ctx context.Context, offset, limit int64) (Page, *jobEnd, error) {
	if l.ticket {
		return Page{}, nil, l.app.ticketEnd(ctx, l.id.ID)
	}
	if l.cloud != nil {
		p, err := l.cloud.page(ctx, l.id.Bare, offset, limit)
		if err == nil {
			p.Job, p.Host = l.id.ID, l.host
			if p.Source == nil {
				p.Source = l.app.savedJobSource(l.id)
			}
			return p, nil, nil
		}
		if offset < 0 || limit < 0 || offset > math.MaxInt64-maxPage {
			return Page{}, nil, err
		}
		if end, ok := l.app.endedElsewhere(ctx, l.id); ok {
			return Page{}, &end, err
		}
		return Page{}, nil, err
	}
	p, err := l.app.LogPage(ctx, l.id.Bare, offset, limit)
	if err == nil {
		p.Job, p.Host = l.id.ID, l.host
		if p.Source == nil {
			p.Source = l.app.savedJobSource(l.id)
		}
		return p, nil, nil
	}
	if offset < 0 || limit < 0 || offset > math.MaxInt64-maxPage {
		return Page{}, nil, err
	}
	if l.app.Project != mode.Project || l.app.boxdDisabled {
		// Boxd reads the agents project. Use the locally retained tail.
		if end, ok := l.app.endedElsewhere(ctx, l.id); ok {
			return Page{}, &end, err
		}
		return Page{}, nil, err
	}
	end, recorded := l.app.recordedEnd(l.id.ID)
	budget := queueTimeout
	if recorded {
		budget = stoppedPageWithTailBudget
	}
	look, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	j, found, lookupErr := l.app.queuedJob(look, l.id.Bare)
	ended := lookupErr == nil && found && j.State == dash.JobDone && j.Exit != nil
	// boxd also stops a box whose job died, and that job's log is still there.
	// An exit saved here outranks lost, which boxd also records when a box
	// stopped before it read its job's exit.
	if ended || (lookupErr == nil && found && j.State == dash.JobLost) {
		if p, ok := l.stoppedPage(look, j, offset, limit); ok {
			if recorded && p.State == jobDied {
				p.State, p.Code = jobDone, &end.Code
			}
			return p, nil, nil
		}
	}
	if recorded {
		end.Source = l.app.savedJobSource(l.id)
		return Page{}, &end, err
	}
	if ended {
		return Page{}, &jobEnd{Code: *j.Exit, Tail: j.Tail, Source: j.Source, Used: usedLine(j.Usage)}, err
	}
	return Page{}, nil, err
}

// stoppedPage reads a recorded job's file through the same host's boxd.
// A server without stopped paging leaves the caller's existing tail fallback.
func (l jobLookup) stoppedPage(ctx context.Context, j dash.Job, offset, limit int64) (Page, bool) {
	if j.Box != l.id.Box || j.Box+"."+j.ID != l.id.Bare || j.BoxUID == "" || j.StartedAt.IsZero() ||
		j.Key != dash.JobKey(j.Box, j.ID, j.StartedAt) {
		return Page{}, false
	}
	if limit == 0 {
		limit = defaultPage
	}
	limit = min(limit, dash.MaxLogChunk)
	path := fmt.Sprintf("/api/jobs/%s/log?stopped=1&offset=%d&limit=%d", url.PathEscape(j.Key), offset, limit)
	code, body, err := l.app.boxdDo(ctx, http.MethodGet, path, "", nil)
	var chunk dash.LogChunk
	if err != nil || code != http.StatusOK || json.Unmarshal(body, &chunk) != nil || !chunk.Stopped || chunk.Paused || chunk.LogBytes < 0 {
		return Page{}, false
	}
	data := chunk.Data
	if chunk.DataBase64 != "" {
		b, err := base64.StdEncoding.DecodeString(chunk.DataBase64)
		if err != nil {
			return Page{}, false
		}
		data = string(b)
	}
	// A copy boxd kept of a long log starts at its last 16MiB, so a page asked for before that
	// starts where the copy does (#258).
	from := chunk.Offset - int64(len(data))
	want := min(limit, max(0, chunk.LogBytes-from))
	if from < offset || int64(len(data)) != want || chunk.EOF != (chunk.Offset >= chunk.LogBytes) {
		return Page{}, false
	}
	info := JobInfo{Job: l.id.ID, Box: j.Box, Host: l.host, State: jobDone, Code: j.Exit, Started: j.StartedAt, LogBytes: chunk.LogBytes}
	if j.State == dash.JobLost {
		// boxd also records a job as lost when its box stopped before it
		// read the exit: the .exit on the stopped box's disk is its end.
		info.State, info.Code = jobDied, nil
		if exit, ok := l.app.onDisk(ctx, l.id, ".exit"); ok {
			if code, err := strconv.Atoi(strings.TrimSpace(exit)); err == nil {
				info.State, info.Code = jobDone, &code
			}
		}
	}
	source := j.Source
	if source == nil {
		source = l.app.savedJobSource(l.id)
	}
	return Page{JobInfo: info, Source: source, Offset: from, NextOffset: chunk.Offset, More: !chunk.EOF, Text: data}, true
}
