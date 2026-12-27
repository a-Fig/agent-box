package main

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

// probeFleetTiers probes hosts in tiers and stops right after the first tier
// where pickFleetHost returns pickStart and no unprobed lower tier could
// outrank or tie-break the selected candidate (nextTierPriority < winner.Priority).
// Any unprobed lower-priority hosts are returned in rest.
//
// All boxd-capable hosts (Project == mode.Project) are always probed together in
// the initial tier (alongside any non-boxd hosts with Priority >= 0) so a
// client's hosts.json hint never hides a host-reported boxd priority. Only
// non-boxd hosts are deferred into lower tiers ordered by Priority descending,
// and every host the fleet manager's tier list names: its number is final, known
// before the probe, so a listed host below the winner is never probed (or woken).
//
// paused is why this run may not start on a cloud host, or "". It is read when a tier with one is
// probed, and kept for the run's later probes: the host that said so may be off by then.
func (a *App) probeFleetTiers(ctx context.Context, existing []fleetCandidate, targets []fleetHost, req pickRequest, repoOrigin string, paused *string) (cands []fleetCandidate, rest []fleetHost) {
	cands = slices.Clone(existing)
	tiers := fleetPriorityTiers(targets)
	a.holdCloudPause(cands, paused)
	for i, tier := range tiers {
		var wg sync.WaitGroup
		if *paused == "" && slices.ContainsFunc(tier, func(h fleetHost) bool { return h.Kind != "" }) {
			// A host this run found off or asleep has been asked, and asking it again would take
			// the whole probe limit.
			var silent []string
			for _, c := range cands {
				if !c.Reachable || c.Asleep != nil || c.asleep {
					silent = append(silent, c.Host.Name)
				}
			}
			wg.Go(func() { *paused = a.cloudPauseReason(ctx, silent...) })
		}
		probed := a.probeFleetCandidates(ctx, tier, req, repoOrigin)
		wg.Wait()
		cands = append(cands, probed...)
		a.holdCloudPause(cands, paused)
		if pick := pickFleetHost(cands, req); pick.Action == pickStart {
			var remHosts []fleetHost
			for _, rem := range tiers[i+1:] {
				remHosts = append(remHosts, rem...)
			}
			if !needsLowerTierProbe(pick, cands, remHosts) {
				return cands, remHosts
			}
		}
	}
	return cands, nil
}

// holdCloudPause marks the cloud hosts unavailable once this run has read a pause. Without a
// controller, a boxd host's own probe can be what read it.
func (a *App) holdCloudPause(cands []fleetCandidate, paused *string) {
	if *paused == "" && slices.ContainsFunc(cands, func(c fleetCandidate) bool { return c.CloudPaused }) {
		// boxd's copy of a controller's pause can lag it by a minute, so it isn't used.
		if ctl, err := a.configuredControllerClient(); ctl == nil && err == nil {
			*paused = cloudPausedWhy
		}
	}
	for i := range cands {
		if *paused != "" && cands[i].Host.Kind != "" && (cands[i].Unavailable == "" || cands[i].Unavailable == spendUnknown) {
			cands[i].Unavailable, cands[i].broken = *paused, *paused != cloudPausedWhy // else it couldn't be read
		}
	}
}

func needsLowerTierProbe(pick fleetPick, cands []fleetCandidate, rest []fleetHost) bool {
	if len(rest) == 0 {
		return false
	}
	if pick.Action != pickStart {
		return true
	}
	return rest[0].Priority >= findCandidate(cands, pick.Host).Priority
}

func isBoxdHost(host fleetHost) bool {
	return host.Kind == "" && host.Project == mode.Project
}

func fleetPriorityTiers(targets []fleetHost) [][]fleetHost {
	if len(targets) == 0 {
		return nil
	}
	hasBoxd := false
	for _, host := range targets {
		if isBoxdHost(host) {
			hasBoxd = true
			break
		}
	}

	var tier0, deferred []fleetHost
	if hasBoxd {
		for _, host := range targets {
			if !host.managerPriority && (isBoxdHost(host) || host.Priority >= 0) {
				tier0 = append(tier0, host)
			} else {
				deferred = append(deferred, host)
			}
		}
	} else {
		deferred = targets
	}

	var tiers [][]fleetHost
	if len(tier0) > 0 {
		tiers = append(tiers, tier0)
	}
	if len(deferred) > 0 {
		ordered := slices.Clone(deferred)
		slices.SortStableFunc(ordered, func(a, b fleetHost) int {
			return cmp.Compare(b.Priority, a.Priority)
		})
		start := 0
		for i := 1; i < len(ordered); i++ {
			if ordered[i].Priority != ordered[start].Priority {
				tiers = append(tiers, ordered[start:i])
				start = i
			}
		}
		tiers = append(tiers, ordered[start:])
	}
	return tiers
}

// probeFleetCandidates inspects each resolved target host concurrently within
// fleetProbeTimeout and returns typed fleetCandidate facts in targets order.
//
// Each host runs independently: an unreachable or slow host never blocks or
// invalidates other hosts. A timeout on the instance list or the caps marks capacity
// unknown so pickFleetHost fails closed on that host. Once Incus capacity
// succeeds, a failure or timeout in the optional boxd probes leaves the Incus
// start capacity usable and only omits boxd queue or throwaway-pool capability.
func (a *App) probeFleetCandidates(ctx context.Context, targets []fleetHost, req pickRequest, repoOrigin string) []fleetCandidate {
	sz := req.Size
	if sz.Name == "" {
		sz, _ = lookupSize("")
	}
	targetBox := req.Box
	if targetBox == "" {
		targetBox = req.Repo
	}
	repoKey := ""
	if !req.Fresh && !sz.GPU && req.Repo != "" {
		repoKey = throwawayRepoKey(repoOrigin, sz)
	}

	originKey := ""
	if req.Box == "" && req.Repo != "" {
		originKey = req.RepoOriginKey
		if originKey == "" && repoOrigin != "" {
			originKey = repoOriginKey("", repoOrigin)
		}
	}

	candidates := make([]fleetCandidate, len(targets))
	var wg sync.WaitGroup
	for i, host := range targets {
		wg.Go(func() {
			candidates[i] = a.probeFleetCandidate(ctx, host, req, sz, targetBox, repoKey, originKey)
		})
	}
	wg.Wait()
	return candidates
}

func (a *App) probeFleetCandidate(ctx context.Context, host fleetHost, req pickRequest, sz mode.Size, targetBox, repoKey, originKey string) fleetCandidate {
	if host.off != "" {
		return fleetCandidate{Host: host, Priority: host.Priority, Reachable: true, Unavailable: host.off}
	}
	if host.Kind != "" {
		c, err := a.newCloudHost(host)
		if err != nil {
			return fleetCandidate{Host: host, Priority: host.Priority, Error: err.Error()}
		}
		cand, p := c.probeWithLimits(ctx)
		if cand.Reachable && cand.Error == "" {
			a.reportCloudUsage(ctx, host, p)
		}
		return cand
	}
	hostCtx, cancel := context.WithTimeout(ctx, fleetProbeTimeout)
	defer cancel()

	// An overflow host's waker answers for it while its runtime is off, and nothing is asked
	// of the runtime (#439).
	st, ok := a.wakeState(hostCtx, host)
	if ok {
		defer a.reportOverflow(ctx, host, st)
	}
	if ok && st.Asleep() {
		c := fleetCandidate{Host: host, Priority: host.Priority, Reachable: true}
		if why := noWake(st, a.clock()); why != "" {
			c.Unavailable, c.asleep, c.broken = why, true, true
		} else if why := busyWhy(st, sz); why != "" {
			// The machine is someone's own, and in use: the host is full for this run.
			c.Unavailable, c.asleep = why, true
		} else {
			c.Asleep = &st
		}
		return c
	}

	hostApp := a.jobHostApp(host)
	hostApp.Warn = func(string) {}

	// boxd is asked beside Incus, not after it, so a pause on cloud launches counts even when Incus
	// doesn't answer.
	var queued, hostPrio *int
	var queueCapable, queueUser, cloudPaused, held bool
	var boxd sync.WaitGroup
	if !hostApp.boxdDisabled {
		boxd.Go(func() {
			queued, queueCapable, queueUser, hostPrio, cloudPaused, held = a.jobHostApp(host).fleetBoxdState(hostCtx, host.DashboardURL)
		})
	}
	p := hostApp.probeHostStatus(hostCtx, hostProbeOpts{
		repoName:      targetBox,
		checkOrigin:   req.Box == "" && req.Repo != "",
		repoOriginKey: originKey,
		gpuRequest:    sz.GPU,
		exceptGPU:     req.Box,
		strictCaps:    true,
	})
	boxd.Wait()
	// strictCaps fails closed: a cap that couldn't be read in time is report.Error, not "no
	// limit". With the caps read, a timeout elsewhere doesn't lose them (#535).
	c := fleetCandidate{
		Host:               host,
		Priority:           host.Priority,
		Reachable:          p.report.Reachable,
		Error:              p.report.Error,
		Mode:               p.report.Mode,
		Sizes:              p.report.Sizes,
		HasGPU:             p.hasGPU,
		GPUHolders:         p.gpuHolders,
		RepoBox:            p.report.RepoBox,
		RepoBoxThrowaway:   p.repoBoxThrowaway,
		RepoBoxOtherOrigin: p.repoBoxOtherOrigin,
		CloudPaused:        cloudPaused,
	}
	if !c.Reachable || c.Error != "" || hostApp.boxdDisabled {
		return c
	}

	// Optional boxd probes (mode.Project "agents" only). A failure or timeout
	// here leaves the already-verified Incus start capacity usable.
	c.RoomHeld = held
	// A user run queues only where boxd carries user; an older boxd would run it as root (#521).
	if queueCapable && (!req.User || queueUser) {
		c.BoxdAvailable = true
		c.Queued = queued
	}
	if hostPrio != nil && !host.managerPriority {
		c.Priority = *hostPrio
	}
	if wantsPooledThrowaway(req, sz, p.report.RepoBox, p.repoBoxThrowaway, p.repoBoxOtherOrigin, targetBox) &&
		repoKey != "" &&
		hasClaimableThrowaway(p.keptThrowaways, repoKey, sz.Name, hostApp.Now()) &&
		hostApp.poolEnabled(hostCtx) {
		c.WarmThrowaway = true
	}
	return c
}

func wantsPooledThrowaway(req pickRequest, sz mode.Size, repoBox *RepoBox, repoBoxThrowaway, repoBoxOtherOrigin bool, targetBox string) bool {
	if req.Fresh || sz.GPU {
		return false
	}
	if req.New || repoBoxOtherOrigin {
		return true
	}
	return req.ExplicitSize && repoBox != nil && !repoBoxThrowaway && boxMatches(repoBox, targetBox) && repoBox.Size != sz.Name
}

// hasClaimableThrowaway checks the already-verified idle throwaways (which
// passed keptThrowawayConfig and hasEndedJob in probeHostStatus) for a concrete
// candidate matching repoKey, size, and unexpired TTL. The eventual boxd claim
// in Run remains authoritative.
func hasClaimableThrowaway(kept []instance, repoKey, sizeName string, now time.Time) bool {
	if repoKey == "" {
		return false
	}
	for _, in := range kept {
		if !validBox.MatchString(in.Name) || in.Config[jobrun.ThrowawayRepoKey] != repoKey ||
			mode.SizeOf(in.Config).Label() != sizeName || !keptThrowawayConfig(in, now) {
			continue
		}
		expires, err := time.Parse(time.RFC3339, in.Config[expiresKey])
		if err == nil && expires.After(now) {
			return true
		}
	}
	return false
}
