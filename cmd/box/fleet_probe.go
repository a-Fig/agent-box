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
// non-boxd hosts are deferred into lower tiers ordered by Priority descending.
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

func needsLowerTierProbe(pick fleetPick, cands []fleetCandidate, rest []fleetHost) bool {
	if len(rest) == 0 {
		return false
	}
	if pick.Action != pickStart {
		return true
	}
	if rest[0].overflow() && !pick.Host.overflow() {
		return false // an always-on host can start it: overflow hosts aren't asked (#439)
	}
	return rest[0].Priority >= findCandidate(cands, pick.Host).Priority
}

func isBoxdHost(host fleetHost) bool {
	return host.Kind == "" && host.Project == mode.Project
}

func fleetPriorityTiers(targets []fleetHost) [][]fleetHost {
	// Overflow hosts come after every always-on tier, in their own priority
	// tiers, so a run an always-on host can start never asks them (#439).
	var always, overflow []fleetHost
	for _, host := range targets {
		if host.overflow() {
			overflow = append(overflow, host)
		} else {
			always = append(always, host)
		}
	}
	if len(overflow) > 0 {
		tiers := alwaysOnTiers(always)
		ordered := slices.Clone(overflow)
		slices.SortStableFunc(ordered, func(a, b fleetHost) int { return cmp.Compare(b.Priority, a.Priority) })
		start := 0
		for i := 1; i < len(ordered); i++ {
			if ordered[i].Priority != ordered[start].Priority {
				tiers = append(tiers, ordered[start:i])
				start = i
			}
		}
		return append(tiers, ordered[start:])
	}
	return alwaysOnTiers(targets)
}

func alwaysOnTiers(targets []fleetHost) [][]fleetHost {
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
			if isBoxdHost(host) || host.Priority >= 0 {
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
// fleetProbeTimeout (5s) and returns typed fleetCandidate facts in targets order.
//
// Each host runs independently: an unreachable or slow host never blocks or
// invalidates other hosts. A timeout during the Incus probe marks capacity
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
		wg.Go(func() { paused = a.cloudPauseReason(ctx) })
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

	hostApp := a.jobHostApp(host)
	hostApp.Warn = func(string) {}

	p := hostApp.probeHostStatus(hostCtx, hostProbeOpts{
		repoName:      targetBox,
		checkOrigin:   req.Box == "" && req.Repo != "",
		repoOriginKey: originKey,
		gpuRequest:    sz.GPU,
		exceptGPU:     req.Box,
		strictCaps:    true,
	})
	// If the Incus probe timed out after connecting, capacity is incomplete:
	// fail closed rather than treating partial caps as unlimited.
	if p.report.Reachable && hostCtx.Err() != nil {
		return fleetCandidate{
			Host:      host,
			Priority:  host.Priority,
			Reachable: true,
			Error:     hostCtx.Err().Error(),
			Mode:      p.report.Mode,
		}
	}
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
	queued, queueCapable, hostPrio, cloudPaused := hostApp.fleetBoxdState(hostCtx, host.DashboardURL)
	c.CloudPaused = cloudPaused
	if queueCapable {
		c.BoxdAvailable = true
		c.Queued = queued
	}
	if hostPrio != nil {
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
