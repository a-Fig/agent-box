package main

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
	"github.com/a-Fig/agent-box/internal/wake"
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
func (a *App) probeFleetTiers(ctx context.Context, existing []fleetCandidate, targets []fleetHost, req pickRequest, repoOrigin string) (cands []fleetCandidate, rest []fleetHost) {
	cands = slices.Clone(existing)
	tiers := fleetPriorityTiers(targets)
	// With a controller (or a broken controller config, which fails closed),
	// probeFleetCandidates applies the controller's pause, and boxd's copy of it, which can lag
	// by a minute, is left to boxd's page.
	ctl, ctlErr := a.configuredControllerClient()
	boxdPause := ctl == nil && ctlErr == nil
	for i, tier := range tiers {
		cands = append(cands, a.probeFleetCandidates(ctx, tier, req, repoOrigin)...)
		if boxdPause {
			applyDashboardCloudPause(cands)
			a.applyPinnedCloudPause(ctx, cands)
		}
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

// applyDashboardCloudPause marks every cloud candidate unavailable when a probed boxd host reports
// its page's cloud pause, which it read in the same /api/state as its queue. It applies only
// without a controller (docs/dashboard-cloud.md, "The cloud-launch pause").
func applyDashboardCloudPause(cands []fleetCandidate) {
	if !slices.ContainsFunc(cands, func(c fleetCandidate) bool { return c.CloudPaused }) {
		return
	}
	for i := range cands {
		if cands[i].Host.Kind != "" && cands[i].Error == "" {
			cands[i].Unavailable = cloudPausedWhy
		}
	}
}

// applyPinnedCloudPause covers a run pinned to a cloud host (#536): no boxd
// host was probed alongside it to report the page's pause, so it asks the
// configured boxd hosts. One that reports the pause pauses the run; one that
// can't be reached says nothing, as in an unpinned run.
func (a *App) applyPinnedCloudPause(ctx context.Context, cands []fleetCandidate) {
	if !slices.ContainsFunc(cands, func(c fleetCandidate) bool { return c.Host.Kind != "" }) ||
		slices.ContainsFunc(cands, func(c fleetCandidate) bool { return isBoxdHost(c.Host) }) {
		return
	}
	configured, err := a.configuredHosts()
	if err != nil {
		return
	}
	hostCtx, cancel := context.WithTimeout(ctx, 5*time.Second) // all at once, as a probe is
	defer cancel()
	var paused atomic.Bool
	var wg sync.WaitGroup
	for _, h := range configured {
		if !isBoxdHost(h) || h.DashboardURL == "" {
			continue
		}
		wg.Go(func() {
			if _, _, _, _, p := a.jobHostApp(h).fleetBoxdState(hostCtx, h.DashboardURL); p {
				paused.Store(true)
			}
		})
	}
	wg.Wait()
	if paused.Load() {
		for i := range cands {
			if cands[i].Host.Kind != "" && cands[i].Error == "" {
				cands[i].Unavailable = cloudPausedWhy
			}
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
	// The controller's pause on cloud launches covers every cloud host.
	var paused string
	if slices.ContainsFunc(targets, func(h fleetHost) bool { return h.Kind != "" }) {
		if req.cloudPause != nil {
			paused = *req.cloudPause
		} else {
			wg.Go(func() { paused = a.cloudPauseReason(ctx) })
		}
	}
	wg.Wait()
	if paused != "" {
		for i := range candidates {
			if candidates[i].Host.Kind != "" && candidates[i].Unavailable == "" {
				candidates[i].Unavailable = paused
			}
		}
	}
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
		cand, p := c.probeStatus(ctx)
		if cand.Reachable && cand.Error == "" {
			a.reportCloudUsage(ctx, host, p)
		}
		return cand
	}
	hostCtx, cancel := context.WithTimeout(ctx, fleetProbeTimeout)
	defer cancel()

	// An overflow host's waker answers for it while its runtime is off, and nothing is asked
	// of the runtime (#439).
	if st, ok := a.wakeState(hostCtx, host); ok && st.Asleep() {
		return a.asleepCandidate(host, st, sz)
	}

	hostApp := a.jobHostApp(host)
	hostApp.Warn = func(string) {}

	p := hostApp.probeHostStatus(hostCtx, hostProbeOpts{
		repoName:      targetBox,
		checkOrigin:   req.Box == "" && req.Repo != "",
		repoOriginKey: originKey,
		gpuRequest:    sz.GPU,
		exceptGPU:     req.Box,
		strictCaps:    true,
		skipRepoJobs:  req.New || req.Fresh || (sz.GPU && req.Box == ""),
	})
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
	}
	if !c.Reachable || c.Error != "" || hostApp.boxdDisabled {
		return c
	}

	// Optional boxd probes (mode.Project "agents" only). A failure or timeout
	// here leaves the already-verified Incus start capacity usable.
	queued, queueCapable, queueUser, hostPrio, cloudPaused := hostApp.fleetBoxdState(hostCtx, host.DashboardURL)
	c.CloudPaused = cloudPaused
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

func (a *App) asleepCandidate(host fleetHost, st wake.State, sz mode.Size) fleetCandidate {
	c := fleetCandidate{Host: host, Priority: host.Priority, Reachable: true}
	if why := noWake(st, a.clock()); why != "" {
		c.Unavailable, c.asleep = why, true
	} else if why := busyWhy(st, sz); why != "" {
		// The machine is someone's own, and in use: the host is full for this run.
		c.Unavailable, c.asleep = why, true
	} else {
		c.Asleep = &st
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
			mode.SizeOf(in.Config).Name != sizeName || !keptThrowawayConfig(in, now) {
			continue
		}
		expires, err := time.Parse(time.RFC3339, in.Config[expiresKey])
		if err == nil && expires.After(now) {
			return true
		}
	}
	return false
}
