package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

// Moving a queued job (#165). A job waits in one host's queue, but it may run on any host its run
// allows. So whoever follows it, the watcher or a waiting box run, looks every moveCheck for
// another of those hosts that can start it now. Finding one, it takes the job off the queue, which
// boxd allows only while the job hasn't started, and then submits the same snapshot again. The new
// job has its own ID, since an ID names its host; the old job's record points to it (Moved), so
// box_job, box_cancel and box_pull take either.
//
// A job moves once: one that a host turned away after all waits in a queue again, at its back, and
// stays there.

// moveCheck is how long a queued job waits between looks for another host.
const moveCheck = time.Minute

// moveLease covers a move, which uploads the snapshot. One left by a process that died ends then.
const moveLease = 10 * time.Minute

// queuePlan is <job>.plan: the run as box was asked for it, to submit it again elsewhere. The
// snapshot stays in the worktree's repo as a commit that no ref names.
type queuePlan struct {
	Opts   RunOpts              `json:"opts"`
	Repo   repo                 `json:"repo"`
	Info   jobMeta              `json:"info"`
	Commit string               `json:"commit"`
	Base   string               `json:"base,omitempty"`
	Source *dash.SourceRevision `json:"source,omitempty"`
}

// savePlan keeps what a move of job needs. Without it the job waits where it is.
func (a *App) savePlan(job string, o RunOpts, run fleetRun) {
	if a.StateDir == "" || os.MkdirAll(a.StateDir, 0o755) != nil {
		return
	}
	plan := queuePlan{Opts: o, Repo: run.repo, Info: run.info, Commit: run.snap.commit, Base: run.snap.base, Source: run.snap.source}
	if err := writeJSON(a.statePath(job, ".plan"), plan); err != nil {
		a.warn("box: warning: " + job + " stays in this queue even if another host frees up: " + err.Error())
	}
}

func (a *App) dropPlan(job string) {
	if a.StateDir != "" {
		os.Remove(a.statePath(job, ".plan"))
	}
}

// movedTo is the job that job became when it moved to another host, or "".
func (a *App) movedTo(job string) string {
	if a.StateDir == "" {
		return ""
	}
	rec, err := a.readWatchRecord(job)
	if err != nil {
		return ""
	}
	return rec.Moved
}

// awaitMove waits while another process moves job: until then it is in no queue and no box.
func (a *App) awaitMove(ctx context.Context, job string) {
	for a.StateDir != "" && a.leaseHeld(job, ".moving") && a.sleep(ctx, time.Second) {
	}
}

// attached says whether the box_run call that started job is still open to give its end. The call
// of a job that moved holds the lease of the ID it started with.
func (a *App) attached(job string) bool {
	if a.leaseHeld(job, ".attached") {
		return true
	}
	rec, err := a.readWatchRecord(job)
	return err == nil && rec.MovedFrom != "" && a.leaseHeld(rec.MovedFrom, ".attached")
}

// moveQueued moves rec's job to another host that can start it now. tried is false when another
// move on this laptop is under way: the next look tries again, and sees the room that one took.
// moved is the job's new ID. end is set when the job left its queue and no host took it.
func (a *App) moveQueued(ctx context.Context, rec jobRecord, id jobID) (moved string, end *jobEnd, tried bool) {
	home := a
	if a.home != nil {
		home = a.home
	}
	h := *home
	h.Out, h.Err = io.Discard, io.Discard
	h.Warn = func(string) {}
	h.Notify = nil
	h.KeepEnded = endedKeep // the agent reads the job's log and files after it ends
	h.NoReattach = true
	home = &h

	var plan queuePlan
	if home.StateDir == "" || rec.Host == nil || readJSON(home.statePath(rec.Job, ".plan"), &plan) != nil {
		return "", nil, true
	}
	// One move at a time, or every waiting job would leave its place for the same room.
	token, err := home.acquireLease(ctx, "queue", ".move", moveLease)
	if err != nil {
		return "", nil, false
	}
	defer home.releaseLease("queue", ".move", token)

	o := plan.Opts
	sz, err := lookupSize(o.Size)
	if err != nil {
		return "", nil, true
	}
	configured, err := home.configuredHosts()
	if err != nil {
		return "", nil, true
	}
	targets, bypass, err := home.runTargets(o, configured)
	if err != nil || bypass {
		return "", nil, true
	}
	if list, ok := home.startFleetOrder(ctx)(); ok {
		targets = list.apply(targets)
	}
	others := slices.DeleteFunc(slices.Clone(targets), func(t fleetHost) bool {
		tag, err := jobHostTag(t)
		return err != nil || tag == id.hostTag
	})
	req := fleetPickRequest(o, sz, plan.Repo)
	req.Queue, req.Moving = false, true
	run := fleetRun{repo: plan.Repo, info: plan.Info}
	if len(others) == 0 || !home.canStartOn(ctx, others, req, plan.Info.Repo, &run.cloudPaused) {
		return "", nil, true
	}

	run.info.envKey = envKey(o.Env)
	run.ref = home.Now().UTC().Format("20060102-150405") + "-" + home.Rand()
	if run.snap, err = plan.bundle(ctx, home.R, run.ref); err != nil {
		return "", nil, true // the commit is gone: the job stays, and boxd has its snapshot
	}
	defer os.RemoveAll(filepath.Dir(run.snap.bundle))

	// From here a follower that finds the job gone from the queue waits for the move.
	moving, err := home.acquireLease(ctx, rec.Job, ".moving", moveLease)
	if err != nil {
		return "", nil, false
	}
	defer home.releaseLease(rec.Job, ".moving", moving)
	// Once the job is in no queue, the move goes on whatever stops the follower.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), moveLease)
	defer cancel()
	if a.cancelQueued(ctx, id.Bare) != nil {
		return "", nil, true // it started, or its host can't be asked
	}
	home.dropPlan(rec.Job)
	o.Queue, o.Wait, o.moving = true, time.Second, &run
	r, err := home.runFleet(ctx, o, sz, targets, nil)
	if r.Job == "" || r.fleetHost == nil {
		if err == nil {
			err = errors.New("every host turned it away")
		}
		return "", &jobEnd{Code: exitPaused, Lost: true, Dropped: true, Source: rec.Source,
			Tail: "it was taken off the queue to move to another host, and couldn't start there: " + err.Error()}, true
	}
	if err := home.recordMove(rec.Job, r, o); err != nil {
		return "", &jobEnd{Code: exitPaused, Lost: true, Dropped: true, Source: rec.Source,
			Tail: "it moved to another host as job " + r.Job + ", and following it failed: " + err.Error()}, true
	}
	return r.Job, nil, true
}

// canStartOn says whether one of targets can start the run now. paused is probeFleetTiers's.
func (a *App) canStartOn(ctx context.Context, targets []fleetHost, req pickRequest, origin string, paused *string) bool {
	cands, rest := a.probeFleetTiers(ctx, nil, targets, req, origin, paused)
	for {
		pick := pickFleetHost(cands, req)
		if !needsLowerTierProbe(pick, cands, rest) || ctx.Err() != nil {
			return pick.Action == pickStart && ctx.Err() == nil
		}
		cands, rest = a.probeFleetTiers(ctx, cands, rest, req, origin, paused)
	}
}

// recordMove writes the new job's record, for the same thread, and points the old one's at it.
func (a *App) recordMove(old string, r JobResult, o RunOpts) error {
	rec, err := a.readWatchRecord(old)
	if err != nil {
		return err
	}
	next := rec
	next.Job, next.MovedFrom, next.Host = r.Job, old, locateJobHost(*r.fleetHost)
	next.Queued, next.New = r.State == stateQueued, r.throwaway || o.New
	if r.Source != nil {
		next.Source = r.Source
	}
	if err := writeJSON(a.statePath(r.Job, ".json"), next); err != nil {
		return err
	}
	if b, err := os.ReadFile(a.statePath(old, ".superseded")); err == nil { // a later run of the command tells its end
		writeFile(a.statePath(r.Job, ".superseded"), b)
	}
	rec.Moved = r.Job
	if err := writeJSON(a.statePath(old, ".json"), rec); err != nil {
		return err
	}
	a.markNotified(old, "moved")
	return nil
}

// bundle is the plan's snapshot again, bundled as ref.
func (plan queuePlan) bundle(ctx context.Context, r Runner, ref string) (worktreeSnapshot, error) {
	tmp, err := os.MkdirTemp("", "box-")
	if err != nil {
		return worktreeSnapshot{}, err
	}
	bundle, err := bundleCommit(ctx, r, plan.Repo.Top, tmp, ref, plan.Commit)
	if err != nil {
		os.RemoveAll(tmp)
		return worktreeSnapshot{}, err
	}
	return worktreeSnapshot{bundle: bundle, top: plan.Repo.Top, id: ref, commit: plan.Commit, base: plan.Base, source: plan.Source}, nil
}

// follows says whether this follower is the one that moves job: its watcher, or without one the
// box run that waits for it.
func (a *App) follows(job string, watching bool) bool {
	if watching {
		return true
	}
	if a.StateDir == "" {
		return false
	}
	rec, err := a.readWatchRecord(job)
	return err == nil && rec.Thread == ""
}
