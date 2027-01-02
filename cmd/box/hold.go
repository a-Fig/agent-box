package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Holding (#650): Claude Code moves an MCP call that runs long to a background
// task and gives the agent the call's result when it ends, as it does for a
// background command. So where that is on, box_run keeps its call open until
// the job ends, and Claude Code, which knows whether the agent is busy, does
// the telling. The watcher still follows the job and records its end, and
// pushes it if the call goes first: the session closed, or the agent stopped
// the task. <job>.attached, a lease, says the call is still there.

// The two variables box join sets, and the third that turns the feature off.
// Claude Code gives its MCP servers its settings' env. In T3 (non-interactive)
// long calls move only with autoBackground on; a client without them, Codex
// say, would only block.
const (
	autoBackground     = "CLAUDE_AUTO_BACKGROUND_TASKS"
	autoBackgroundMS   = "CLAUDE_CODE_MCP_AUTO_BACKGROUND_MS"
	noBackgroundAtAll  = "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS"
	autoBackgroundWait = "60000" // the default is two minutes
)

// holdPoll is how often a held call looks for its job's end. holdBeat is how
// often it renews its lease and reports progress, which also keeps Claude Code
// from ending a silent call (after 30 minutes, 2026-12-22).
const (
	holdPoll = time.Second
	holdBeat = 30 * time.Second
)

// noticeHolding is the notice of a call that only waits for its job. serveMCP
// sends it on as the call's progress.
const noticeHolding = "holding"

// noticePulling is the notice of how far a box_pull is, which serveMCP shows as progress too.
const noticePulling = "pulling"

// holdsRuns says whether this session's client gives the agent a long call's
// result by itself.
func (a *App) holdsRuns() bool {
	on := func(k string) bool {
		v := strings.ToLower(a.getenv(k))
		return v == "1" || v == "true" || v == "yes" || v == "on"
	}
	return a.Client.Name == "claude-code" && on(autoBackground) && !on(noBackgroundAtAll) && a.getenv(autoBackgroundMS) != "0"
}

// holdJob takes job's attached lease and keeps it, reporting progress, until
// detach. ok is false when the lease can't be had: then the push has the job.
func (a *App) holdJob(ctx context.Context, job, host string) (detach func(), ok bool) {
	if a.StateDir == "" {
		return nil, false
	}
	token, err := a.acquireLease(ctx, job, ".attached", watchLease)
	if err != nil {
		return nil, false
	}
	ctx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	began := a.Now()
	go func() {
		defer close(stopped)
		for {
			a.notify(jobNotice{Event: noticeHolding, Job: job, Host: host,
				Message: fmt.Sprintf("job %s%s, %s", job, onHost(host), elapsed(a.Now().Sub(began)))})
			if !a.sleep(ctx, holdBeat) {
				return
			}
			a.renewLease(job, ".attached", token, watchLease)
		}
	}()
	return func() {
		cancel()
		<-stopped // a renewal in flight would write the lease back
		a.releaseLease(job, ".attached", token)
	}, true
}

// awaitEnd waits for the watcher to record job's end, on the host it moved to
// if it did. ok is false when ctx ended first.
func (a *App) awaitEnd(ctx context.Context, job string) (end jobEnd, ok bool) {
	for {
		if ctx.Err() != nil {
			return jobEnd{}, false // nobody reads this call's result
		}
		ended := readJSON(a.statePath(job, ".ended"), &end) == nil
		// .notified before .ended: cancelled, which records no .ended, or
		// box_job read the end before the watcher did.
		if ended || a.exists(job, ".notified") {
			if next := a.movedTo(job); next != "" {
				job = next
				continue
			}
			// .result, when there is one, has more of the output.
			if full, ok := a.recordedEnd(job); ok && !end.Lost && !end.Dropped {
				full.Paused = end.Paused
				if full.EndedAt == nil {
					full.EndedAt = end.EndedAt
				}
				if full.AttemptID == "" {
					full.AttemptID = end.AttemptID
				}
				return full, true
			}
			if !ended {
				end = jobEnd{Code: exitDetached, Tail: "box: cancelled\n", Completion: completionCancelled}
			}
			return end, true
		}
		if !a.sleep(ctx, holdPoll) {
			return jobEnd{}, false
		}
	}
}

// heldResult is box_run's result for the end of the job it started as r.
func heldResult(r JobResult, end jobEnd) (JobResult, error) {
	r.State, r.Code, r.Push, r.Position, r.Why = stateDone, end.Code, nil, 0, ""
	r.Digest, r.Timing, r.Used, r.Cost = end.Digest, end.Timing, end.Used, end.Cost
	r.paused = strings.Join(end.Paused, " ")
	if end.Source != nil {
		r.Source = end.Source
	}
	switch {
	case end.Dropped:
		r.State = stateRefused
		return r, errors.New("the job left the queue without running: " + droppedWhy(end))
	case end.Lost:
		r.State = ""
		return r, errors.New("the job is lost: it stopped before it finished")
	}
	return r, nil
}

// boxRunHeld is what a client that takes a held call reads in place of
// boxRunPushed.
const (
	boxRunPushed = "Runs finishing within 30 seconds of the command starting return inline. Otherwise state is running: if push is true, don't poll; do other work or end your turn, and the result arrives as a turn starting \"box: job\" (call box_job for details). If push is false (no T3 thread or push: false), call box_job to wait. With push enabled, a run that can't start immediately"
	boxRunHeld   = "This call stays open until the job ends. Long runs move to a background task whose notification delivers the result: don't wait or poll; do other work or end your turn. Subagent calls wait inline. Stopping the background task does not stop the job; use box_cancel (call box_job without id to list IDs). In a T3 thread, a run that can't start immediately"
	pushHeld     = "Default true: if this call disconnects before the job ends (for example, the session closes), the result is pushed to your T3 thread instead."
)

// toolsFor is the tool list of a client that holds runs, or of one that doesn't, without box_tell
// where notes are turned off.
func toolsFor(holds, noTell bool) []tool {
	out := slices.Clone(tools)
	if noTell {
		out = slices.DeleteFunc(out, func(t tool) bool { return t.Name == "box_tell" })
	}
	if !holds {
		return out
	}
	for i, t := range out {
		if t.Name != "box_run" {
			continue
		}
		out[i].Description = strings.Replace(t.Description, boxRunPushed, boxRunHeld, 1)
		schema, props := map[string]any{}, map[string]any{}
		for k, v := range t.InputSchema {
			schema[k] = v
		}
		for k, v := range t.InputSchema["properties"].(map[string]any) {
			props[k] = v
		}
		props["push"] = map[string]any{"type": "boolean", "description": pushHeld}
		schema["properties"] = props
		out[i].InputSchema = schema
	}
	return out
}
