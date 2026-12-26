package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/a-Fig/agent-box/internal/mode"
)

// turnAwayInfo reports a pre-start refusal from runOnHost so runFleet can fall
// back to another eligible host or queue destination before printing a final
// refusal.
type turnAwayInfo struct {
	why   string
	msg   string
	queue queueRun
	// draining: the host began an idle shutdown under the run (#439). It is probed again,
	// which finds it asleep, and woken.
	draining bool
}

type fleetRun struct {
	repo repo
	info jobMeta
	snap worktreeSnapshot
	ref  string
}

// runDispatch routes a validated RunOpts either directly to the default host
// (preserving single-host behavior when no registry is configured or when --box
// is passed without --host) or through fleet probing and target selection.
func (a *App) runDispatch(ctx context.Context, o RunOpts, sz mode.Size) (JobResult, error) {
	configured, err := a.configuredHosts()
	if err != nil {
		return JobResult{Code: 1}, err
	}
	targets, bypassFleet, err := a.runTargets(o, configured)
	if err != nil {
		return JobResult{Code: 2}, err
	}
	if bypassFleet {
		if why := a.defaultHostOff(ctx, configured); why != "" {
			fmt.Fprintf(a.Err, "box: refused: %s is %s; nothing started\n", a.defaultFleetHost(configured).Name, why)
			return JobResult{State: statePaused, Code: exitPaused}, nil
		}
		// --box goes straight to the default host; if hosts.json makes that an overflow host,
		// it still takes no queued run (#439), and keeps its boxes as short a time (#561).
		if slices.ContainsFunc(configured, func(h fleetHost) bool {
			return h.overflow() && h.Kind == "" && h.Remote == a.Remote && h.Project == a.Project
		}) {
			o.Queue, o.overflow = false, true
			lent := *a
			lent.overflowHost = true
			a = &lent
		}
		r, away, err := a.runOnHost(ctx, o, sz, nil, nil)
		if away != nil && away.draining {
			// This path goes straight to the host and never wakes one; the router does.
			fmt.Fprintf(a.Err, "box: refused: %s. A run without --box, or with --host, wakes it\n", away.msg)
		}
		return r, err
	}
	// A pinned run goes to its host whatever the order, but not to one the owner turned off. It
	// is read while the repo is opened and snapshotted, and waited for just before the probe.
	return a.runFleet(ctx, o, sz, targets, a.startFleetOrder(ctx))
}

// runTargets is the hosts a run may go to, and whether it goes straight to the default one.
func (a *App) runTargets(o RunOpts, configured []fleetHost) (targets []fleetHost, bypassFleet bool, err error) {
	defaultHost := fleetHost{Name: a.Remote, Remote: a.Remote, Project: a.Project}
	targets, bypassFleet, err = resolveFleetTargets(defaultHost, configured, o.Host, o.Box)
	if err != nil {
		return nil, false, err
	}
	if o.User {
		// Cloud hosts run the command as root whatever the run asks (#317).
		targets = slices.DeleteFunc(targets, func(h fleetHost) bool { return h.Kind != "" })
		if len(targets) == 0 {
			return nil, false, errors.New("user runs need an Incus host (the PC or another box host); cloud hosts run commands as root")
		}
	}
	if len(o.Keep) > 0 {
		// A cloud host's jobs don't run jobrun's wrapper, so nothing would be kept (#258).
		targets = slices.DeleteFunc(targets, func(h fleetHost) bool { return h.Kind != "" })
		if len(targets) == 0 {
			return nil, false, errors.New("keep needs an Incus host (the PC or another box host)")
		}
	}
	if o.Box != "" && len(targets) == 1 && targets[0].Kind != "" {
		return nil, false, errors.New("--box needs an Incus host")
	}
	return targets, bypassFleet, nil
}

func (a *App) runFleet(ctx context.Context, o RunOpts, sz mode.Size, targets []fleetHost, order func() (fleetOrder, bool)) (JobResult, error) {
	if order != nil {
		// An early return waits for the read too, so it never writes its cache after the run (at
		// most 2 s, and only on the error paths before the list is applied).
		defer order()
	}
	if o.Box != "" && len(targets) == 1 && targets[0].Kind != "" {
		return JobResult{Code: 2}, errors.New("--box needs an Incus host")
	}
	movable := len(targets) > 1 && o.Box == "" && o.moving == nil // before the order's switched-off hosts matter
	var prepared fleetRun
	if o.moving != nil {
		prepared = *o.moving
	} else {
		rp, err := openRepo(ctx, a.R, o.Dir)
		if err != nil {
			return JobResult{Code: 1}, err
		}
		a.warnSubmodules(ctx, rp.Top)
		prepared = fleetRun{repo: rp, info: a.runInfo(ctx, rp, o, sz)}
	}
	defer func() {
		if prepared.snap.bundle != "" {
			os.RemoveAll(filepath.Dir(prepared.snap.bundle))
		}
	}()
	rp, info := prepared.repo, prepared.info
	box := o.Box
	if box == "" {
		box = rp.Name
	}
	if !validBox.MatchString(box) {
		return JobResult{Code: 2}, fmt.Errorf("bad box name %q", box)
	}
	pickReq := fleetPickRequest(o, sz, rp)
	if order != nil {
		if list, ok := order(); ok {
			targets = list.apply(targets)
		}
	}
	candidates, rest := a.probeFleetTiers(ctx, nil, targets, pickReq, info.Repo)

	var failedSetup JobResult
	var setupErr error
	var lastCapacityHost *App
	var lastLimits []string
	redrained := map[string]bool{} // hosts that began an idle shutdown under this run
	for {
		pick := pickFleetHost(candidates, pickReq)
		if needsLowerTierProbe(pick, candidates, rest) && ctx.Err() == nil {
			candidates, rest = a.probeFleetTiers(ctx, candidates, rest, pickReq, info.Repo)
			continue
		}
		if pick.Action == pickRefuse {
			if pick.Invalid {
				return JobResult{Code: 2}, fmt.Errorf("%s", pick.Reason)
			}
			if setupErr != nil {
				if o.moving != nil {
					failedSetup = JobResult{Code: failedSetup.Code} // no job to follow
				}
				return failedSetup, setupErr
			}
			reporter := a
			var detail *capacityDetail
			switch {
			case len(candidates) == 1:
				reporter = a.jobHostApp(candidates[0].Host)
				if candidates[0].Host.Kind == "" {
					detail = reporter.capacityHint(ctx, sz, o.Box, pick.Limits)
				} else if len(pick.Limits) != 0 {
					detail = &capacityDetail{Limits: pick.Limits}
				}
			case lastCapacityHost != nil:
				reporter = lastCapacityHost
				detail = reporter.capacityHint(ctx, sz, o.Box, lastLimits)
			case len(pick.Limits) != 0:
				detail = &capacityDetail{Limits: pick.Limits}
			}
			msg := pick.Reason + "; nothing started"
			r := JobResult{State: statePaused, Code: exitPaused, Capacity: detail}
			if detail != nil {
				msg = "refused: " + msg
				r.Host = reporter.jobHostName
			}
			if len(candidates) == 1 && pick.Why != "" && candidates[0].BoxdAvailable {
				reporter.refuse(ctx, msg, info, func(context.Context) string { return pick.Why })
			} else {
				fmt.Fprintln(a.Err, "box:", msg)
			}
			reporter.printCapacity(detail)
			return r, nil
		}

		// An asleep overflow host is woken, then probed and routed like any host (#439).
		if c := findCandidate(candidates, pick.Host); pick.Action == pickStart && c.Asleep != nil {
			*c = a.wakeCandidate(ctx, *c, pickReq, info.Repo)
			continue
		}

		if prepared.snap.bundle == "" {
			prepared.ref = a.Now().UTC().Format("20060102-150405") + "-" + a.Rand()
			snap, err := snapshot(ctx, a.R, rp.Top, prepared.ref)
			if err != nil {
				return JobResult{Code: 1}, err
			}
			prepared.snap = snap
		}
		selected := pick.Host
		candidate := findCandidate(candidates, selected)
		hostApp := a.jobHostApp(selected)
		if pick.Action == pickStart {
			var r JobResult
			var away *turnAwayInfo
			var err error
			if selected.Kind != "" {
				if o.Box != "" {
					return JobResult{Code: 2}, errors.New("--box needs an Incus host")
				}
				var ch *cloudHost
				ch, err = hostApp.newCloudHost(selected)
				if err != nil {
					return JobResult{Code: 1}, err
				}
				r, away, err = ch.start(ctx, o, sz, &prepared)
			} else {
				r, away, err = hostApp.runOnHost(ctx, o, sz, &selected, &prepared)
			}
			if away == nil || ctx.Err() != nil {
				return r, err
			}
			if selected.overflow() && !redrained[selected.Name] && (away.draining || a.wentDown(ctx, selected)) {
				// The host began its idle shutdown under the run: nothing started, so it
				// is probed again, found asleep and woken. Once a host: one that turns
				// the run away twice is left out like any other.
				redrained[selected.Name] = true
				if !away.draining {
					away.msg = selected.Name + " shut down after idling as the run was set up; nothing started"
				}
				fmt.Fprintf(a.Err, "box: %s\n", away.msg)
				*candidate = a.probeFleetCandidates(ctx, []fleetHost{selected}, pickReq, info.Repo)[0]
				continue
			}
			if err != nil {
				failedSetup, setupErr = r, fmt.Errorf("%s: %w", selected.Name, err)
			}
			if len(away.queue.limits) > 0 {
				lastCapacityHost, lastLimits = hostApp, away.queue.limits
			}
			candidate.startRefusal = away
			continue
		}

		var q queueRun
		if candidate.startRefusal != nil {
			q = candidate.startRefusal.queue
		} else {
			if !o.New && !sz.GPU && candidate.RepoBoxOtherOrigin {
				hostApp.warn(fmt.Sprintf("box: %s belongs to another repo, so this run uses a throwaway %s box", box, mode.SizeText(sz.Label())))
			} else if !o.New && !sz.GPU && queueSizeMismatch(o, box, sz, *candidate) {
				hostApp.warn(fmt.Sprintf("box: %s is %s, so this run uses a throwaway %s box", box, mode.SizeText(candidate.RepoBox.Size), mode.SizeText(sz.Label())))
			}
			q = fleetQueueRun(o, prepared, box, sz, &selected, *candidate, pick.Why)
		}
		q.limits = pick.Limits
		r, msg, failure := hostApp.enqueue(ctx, q)
		if msg == "" {
			if movable {
				a.savePlan(r.Job, o, prepared)
			}
			return r, nil
		}
		// Only try another queue when boxd explicitly rejected the request.
		// A lost reply can mean the job was accepted and may already be running.
		switch failure {
		case queueRejected:
			if len(q.limits) > 0 {
				lastCapacityHost, lastLimits = hostApp, q.limits
			}
			candidate.BoxdAvailable = false
			candidate.queueError = msg
		case queueInvalid:
			return JobResult{Host: selected.Name, Code: 1}, fmt.Errorf("%s: %s", selected.Name, msg)
		default:
			return JobResult{Host: selected.Name, Code: 1}, fmt.Errorf("%s: queue submission could not be confirmed: %s. Check box jobs for the job before retrying", selected.Name, msg)
		}
	}
}

func fleetPickRequest(o RunOpts, sz mode.Size, rp repo) pickRequest {
	req := pickRequest{
		Size:          sz,
		ExplicitSize:  o.Size != "",
		New:           o.New,
		Fresh:         o.Fresh,
		Box:           o.Box,
		Repo:          rp.Name,
		RepoOriginKey: rp.OriginKey,
		Queue:         o.Queue,
		Wake:          o.Wake,
		User:          o.User,
		Moving:        o.moving != nil,
	}
	if len(pinnedHosts(o.Host)) != 1 { // a run pinned to one host goes nowhere else, so the runner's own refusal says it best
		req.Timeout = o.Timeout
	}
	return req
}

func fleetQueueRun(o RunOpts, prepared fleetRun, box string, sz mode.Size, host *fleetHost, cand fleetCandidate, why string) queueRun {
	rp := prepared.repo
	sizeMismatch := queueSizeMismatch(o, box, sz, cand)
	q := queueRun{o: o, rp: rp, box: box, new: o.New, sz: sz, info: prepared.info, snap: prepared.snap, ref: prepared.ref, host: host}
	if o.New || sz.GPU || why == refusedMyPC || sizeMismatch || cand.RepoBoxOtherOrigin {
		q.box, q.new = rp.Name, true
	}
	return q
}

// queueSizeMismatch: the host's repo box is another size than the run asked
// for, so a queued run takes a throwaway.
func queueSizeMismatch(o RunOpts, box string, sz mode.Size, cand fleetCandidate) bool {
	return o.Size != "" && cand.RepoBox != nil && !cand.RepoBoxThrowaway && boxMatches(cand.RepoBox, box) && cand.RepoBox.Size != sz.Name
}

// The picker returns a host from candidates for both start and queue.
func findCandidate(candidates []fleetCandidate, host fleetHost) *fleetCandidate {
	for i := range candidates {
		if candidates[i].Host == host {
			return &candidates[i]
		}
	}
	panic("fleet picker returned an unknown host")
}

// followQueuedResult follows a queued JobResult through its destination host's
// queue and then into its box, preserving the public qualified ID and host name.
func (a *App) followQueuedResult(ctx context.Context, r JobResult) (JobResult, error) {
	if r.fleetHost == nil {
		return a.followQueued(ctx, r.Job)
	}
	id, err := parseJobID(r.Job)
	if err != nil {
		return JobResult{Code: 2}, err
	}
	target := a.jobHostApp(*r.fleetHost)
	res, err := target.followQueuedJob(ctx, id, true)
	if res.Job == r.Job { // else it moved to another host
		res.Host = r.Host
		res.fleetHost = r.fleetHost
	}
	return res, err
}

// cancelQueuedResult removes a queued job from the destination host's queue,
// sending the bare job ID to boxd when fleet-dispatched.
func (a *App) cancelQueuedResult(ctx context.Context, r JobResult) error {
	a.dropPlan(r.Job)
	if r.fleetHost == nil {
		return a.cancelQueued(ctx, r.Job)
	}
	id, err := parseJobID(r.Job)
	if err != nil {
		return err
	}
	return a.jobHostApp(*r.fleetHost).cancelQueued(ctx, id.Bare)
}

func runJobID(targetHost *fleetHost, bare, box string) (jobID, error) {
	if targetHost == nil {
		return jobID{ID: bare, Bare: bare, Box: box}, nil
	}
	return qualifyJobID(*targetHost, bare)
}

func onHost(name string) string {
	if name != "" {
		return " on " + name
	}
	return ""
}
