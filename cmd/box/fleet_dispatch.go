package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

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
	// lost: the fleet manager gave the run's turn to another (fleet_ticket.go).
	lost bool
	// unfit: the host could never take the run. capped: it reached its monthly cap.
	unfit, capped bool
	// broken: a fault there, which other runs ending won't clear (fleetCandidate.broken).
	broken bool
}

type fleetRun struct {
	repo repo
	info jobMeta
	snap worktreeSnapshot
	ref  string

	cloudPaused string // why this run may not start on a cloud host, once it has read a pause

	ticket *ticketRun // its place in the fleet's queue; nil when no manager has one
}

// fleetRefusal is why routeRun started and queued nothing.
type fleetRefusal struct {
	pick       fleetPick
	candidates []fleetCandidate
	// setupErr is what went wrong on the last host that failed to set the run up, and
	// failedSetup that attempt's result.
	setupErr    error
	failedSetup JobResult
	// capacityHost is the last host that ran out of something, and limits what.
	capacityHost *App
	limits       []string
	lost         bool // its turn passed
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
	if o.Box != "" && len(targets) == 1 && targets[0].Kind != "" {
		return nil, false, errors.New("--box needs an Incus host")
	}
	return targets, bypassFleet, nil
}

// applyList puts the manager's list on a run's targets. A run that keeps files loses its cloud
// hosts unless the manager keeps their files (#855).
func (o RunOpts) applyList(list fleetOrder, targets []fleetHost) ([]fleetHost, error) {
	targets = list.apply(targets)
	if len(o.Keep) == 0 || list.KeptFiles {
		return targets, nil
	}
	targets = slices.DeleteFunc(targets, func(h fleetHost) bool { return h.Kind != "" })
	switch {
	case len(targets) != 0:
		return targets, nil
	case list.unread:
		return nil, fmt.Errorf("the fleet controller keeps a cloud job's files, and it can't be read, so nothing started: %w. Try again, or run without keep", list.unreadWhy)
	}
	return nil, errors.New("only the fleet controller on Cloudflare can keep a cloud job's files, and this fleet has none that does. Its owner can set that up with box setup cloudflare (--redeploy for one from before it could)")
}

func (a *App) runFleet(ctx context.Context, o RunOpts, sz mode.Size, targets []fleetHost, order func() (fleetOrder, bool)) (JobResult, error) {
	if order != nil {
		// An early return waits for the read too, so it never writes its cache after the run (at
		// most 2 s, and only on the error paths before the list is applied).
		defer order()
	}
	rp, err := openRepo(ctx, a.R, o.Dir)
	if err != nil {
		if o.trace != nil {
			o.trace.setup.FailPhase = "repo"
		}
		return JobResult{Code: 1}, err
	}
	if o.trace != nil {
		o.trace.setup.Repo = rp.Name
	}
	a.warnSubmodules(ctx, rp.Top)
	prepared := fleetRun{repo: rp, info: a.runInfo(ctx, rp, o, sz), ref: a.Now().UTC().Format("20060102-150405") + "-" + a.Rand()}
	defer func() {
		if prepared.snap.bundle != "" {
			os.RemoveAll(filepath.Dir(prepared.snap.bundle))
		}
	}()
	if box := cmp.Or(o.Box, rp.Name); !validBox.MatchString(box) {
		return JobResult{Code: 2}, fmt.Errorf("bad box name %q", box)
	}
	var list fleetOrder
	if order != nil {
		list, _ = order()
	}
	if targets, err = o.applyList(list, targets); err != nil {
		if list.unread {
			return JobResult{Code: exitPaused}, err
		}
		return JobResult{Code: 2}, err
	}
	if o.Box == "" { // a named box has its room already, so its runs wait for nobody
		if r, asked, err := a.askFleet(ctx, o, sz, targets, &prepared); asked {
			return r, err
		}
	}
	r, refused, err := a.routeRun(ctx, o, sz, targets, &prepared)
	if refused == nil {
		return r, err
	}
	return a.refuseRun(ctx, o, sz, prepared.info, refused)
}

// snapshotRun takes the worktree's snapshot, once.
func (a *App) snapshotRun(ctx context.Context, prepared *fleetRun) (err error) {
	if prepared.snap.bundle == "" {
		prepared.snap, err = snapshot(ctx, a.R, prepared.repo.Top, prepared.ref)
	}
	return err
}

// refuseRun says why nothing started, and what would fit.
func (a *App) refuseRun(ctx context.Context, o RunOpts, sz mode.Size, info jobMeta, refused *fleetRefusal) (JobResult, error) {
	pick, candidates := refused.pick, refused.candidates
	if pick.Invalid {
		return JobResult{Code: 2}, fmt.Errorf("%s", pick.Reason)
	}
	if refused.setupErr != nil {
		return refused.failedSetup, refused.setupErr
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
	case refused.capacityHost != nil:
		reporter = refused.capacityHost
		detail = reporter.capacityHint(ctx, sz, o.Box, refused.limits)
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
		reporter.refuse(ctx, msg, info, pick.Why)
	} else {
		fmt.Fprintln(a.Err, "box:", msg)
	}
	reporter.printCapacity(detail)
	return r, nil
}

// routeRun starts the run on the best of targets that takes it, or puts it in the best queue. A
// refusal means that none did.
func (a *App) routeRun(ctx context.Context, o RunOpts, sz mode.Size, targets []fleetHost, prepared *fleetRun) (JobResult, *fleetRefusal, error) {
	rp, info := prepared.repo, prepared.info
	box := cmp.Or(o.Box, rp.Name)
	pickReq := fleetPickRequest(o, sz, rp)
	probeStart := time.Now()
	candidates, rest := a.probeFleetTiers(ctx, nil, targets, pickReq, info.Repo, &prepared.cloudPaused)
	if o.trace != nil {
		o.trace.setup.RouteMs += time.Since(probeStart).Milliseconds()
	}

	refused := &fleetRefusal{}
	redrained := map[string]bool{} // hosts that began an idle shutdown under this run
	for {
		a.holdCloudPause(candidates, &prepared.cloudPaused) // a host woken below can have a pause to report
		pick := pickFleetHost(candidates, pickReq)
		if needsLowerTierProbe(pick, candidates, rest) && ctx.Err() == nil {
			t0 := time.Now()
			candidates, rest = a.probeFleetTiers(ctx, candidates, rest, pickReq, info.Repo, &prepared.cloudPaused)
			if o.trace != nil {
				o.trace.setup.RouteMs += time.Since(t0).Milliseconds()
			}
			continue
		}
		if pick.Action == pickRefuse {
			if o.trace != nil {
				o.trace.setup.Outcome = "refused"
				o.trace.setup.FailPhase = "route"
				o.trace.setup.Why = pick.Why
			}
			refused.pick, refused.candidates = pick, candidates
			return JobResult{}, refused, nil
		}

		// An asleep overflow host is woken, then probed and routed like any host (#439).
		if c := findCandidate(candidates, pick.Host); pick.Action == pickStart && c.Asleep != nil {
			w0 := time.Now()
			*c = a.wakeCandidate(ctx, *c, pickReq, info.Repo)
			if o.trace != nil {
				o.trace.setup.WakeMs += time.Since(w0).Milliseconds()
			}
			continue
		}

		if err := a.snapshotRun(ctx, prepared); err != nil {
			if o.trace != nil {
				o.trace.setup.FailPhase = "snapshot"
			}
			return JobResult{Code: 1}, nil, err
		}
		if o.trace != nil {
			o.trace.setup.SnapshotMs = prepared.snap.took.Milliseconds()
		}
		selected := pick.Host
		candidate := findCandidate(candidates, selected)
		hostApp := a.jobHostApp(selected)
		if pick.Action == pickStart {
			var r JobResult
			var away *turnAwayInfo
			var err error
			if selected.Kind != "" {
				var ch *cloudHost
				ch, err = hostApp.newCloudHost(selected)
				if err != nil {
					return JobResult{Code: 1}, nil, err
				}
				ch.counted = candidate.count
				r, away, err = ch.start(ctx, o, sz, prepared, candidate.MaxTimeout)
			} else {
				r, away, err = hostApp.runOnHost(ctx, o, sz, &selected, prepared)
			}
			if away == nil || ctx.Err() != nil {
				return r, nil, err
			}
			if away.lost {
				return r, &fleetRefusal{lost: true}, nil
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
				refused.failedSetup, refused.setupErr = r, fmt.Errorf("%s: %w", selected.Name, err)
			}
			if len(away.queue.limits) > 0 {
				refused.capacityHost, refused.limits = hostApp, away.queue.limits
			}
			if o.trace != nil {
				o.trace.setup.Fallbacks++
			}
			candidate.startRefusal, candidate.broken = away, away.broken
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
			q = fleetQueueRun(o, *prepared, box, sz, &selected, *candidate, pick.Why)
		}
		q.limits = pick.Limits
		r, msg, failure := hostApp.enqueue(ctx, q)
		if msg == "" {
			return r, nil, nil
		}
		// Only try another queue when boxd explicitly rejected the request.
		// A lost reply can mean the job was accepted and may already be running.
		switch failure {
		case queueRejected:
			if len(q.limits) > 0 {
				refused.capacityHost, refused.limits = hostApp, q.limits
			}
			candidate.BoxdAvailable = false
			candidate.queueError = msg
		case queueInvalid:
			return JobResult{Host: selected.Name, Code: 1}, nil, fmt.Errorf("%s: %s", selected.Name, msg)
		default:
			return JobResult{Host: selected.Name, Code: 1}, nil, fmt.Errorf("%s: queue submission could not be confirmed: %s. Check box jobs for the job before retrying", selected.Name, msg)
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
	res.Host, res.fleetHost = r.Host, r.fleetHost
	return res, err
}

// cancelQueuedResult removes a queued job from the destination host's queue,
// sending the bare job ID to boxd when fleet-dispatched.
func (a *App) cancelQueuedResult(ctx context.Context, r JobResult) error {
	if a.isTicket(r.Job) {
		if a.cancelTicket(ctx, r.Job) != "" {
			return errNotQueued
		}
		return nil
	}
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
