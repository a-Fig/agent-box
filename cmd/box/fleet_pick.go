package main

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
	"github.com/a-Fig/agent-box/internal/wake"
)

// Fleet target selection (#163, #171).
//
// Following Borg and Kubernetes (docs/prior-art.md), picking runs in two steps:
// filter hosts that can start the run now (reachability, mode, room for new
// allocations, and GPU capability/occupancy), then rank by configured host
// priority (higher wins), prefer hosts without checkout contention, and use
// repo affinity and stable configuration order to break ties.
//
// Target filtering (--host pinning, single-host no-registry bypass, and keeping
// explicit --box on defaultHost unless --host pins elsewhere) lives in
// resolveFleetTargets; pickFleetHost consumes the resolved candidate list.
//
// Queueing and throwaway pool claims go through boxd, which serves only
// mode.Project ("agents"), so both require Host.Project == mode.Project and
// positively established boxd capability (BoxdAvailable).

type pickAction string

const (
	pickStart  pickAction = "start"
	pickQueue  pickAction = "queue"
	pickRefuse pickAction = "refuse"
)

// pickAffinity orders repo-specific affinity among eligible hosts.
// Higher values are preferred; equal values break ties by configuration order.
type pickAffinity int

const (
	affinityCold pickAffinity = iota
	affinityWarmHost
	affinityRepoBusy
	affinityRepoStopped
	affinityDirectWarm
)

func (a pickAffinity) String() string {
	switch a {
	case affinityDirectWarm:
		return "direct-warm"
	case affinityRepoStopped:
		return "repo-stopped"
	case affinityRepoBusy:
		return "repo-busy"
	case affinityWarmHost:
		return "warm-host"
	default:
		return "cold"
	}
}

// pickRequest carries an already-normalized run request for target selection.
// CLI/MCP flag validation and --host filtering happen before pickFleetHost.
type pickRequest struct {
	// Size is the normalized requested box size. Zero defaults to DefaultSize.
	Size mode.Size
	// ExplicitSize is true when the caller explicitly requested Size, so an
	// existing repo box of another size falls back to a throwaway.
	ExplicitSize bool
	// New requests a throwaway box instead of reusing the repo box (includes Fresh).
	New bool
	// Fresh requests a fresh throwaway box, bypassing pooled throwaway reuse.
	Fresh bool
	// Box names an explicit box (--box). resolveFleetTargets keeps it on a
	// single target host (defaultHost unless --host pinned elsewhere).
	Box string
	// Repo is the repo's box name (openRepo().Name), used for repo affinity.
	Repo string
	// RepoOriginKey is the repo's origin hash (openRepo().OriginKey), used to
	// exclude same-name repo boxes owned by another origin (#380).
	RepoOriginKey string
	// Queue allows choosing a queue destination when no host can start now.
	Queue bool
	// Wake allows starting on an asleep overflow host, by waking it and waiting.
	Wake bool
	// Moving is a queued job's move: a busy repo box, where it would only wait again, is no start.
	Moving bool
	// Timeout is the run's own limit (--timeout), 0 for none. A cloud host with a lower one can't
	// take it, and an owned host's queue can.
	Timeout time.Duration
	// User is a run as the box's ubuntu user: it queues only on a boxd that carries that (#521).
	User bool
}

// fleetCandidate holds typed probe facts for one host. Callers populate these
// directly from Incus/boxd probes rather than parsing human status text.
type fleetCandidate struct {
	Host               fleetHost
	Priority           int // effective priority: boxd-reported when present, else Host.Priority
	Reachable          bool
	Error              string // non-empty when the probe failed or timed out mid-probe
	Mode               string // "full", "shared", "mypc", or "" (no tray)
	Sizes              []SizeRoom
	HasGPU             bool     // typed host GPU capability from project config
	GPUHolders         []string // names of GPU boxes currently holding the GPU (running, frozen, or starting)
	RepoBox            *RepoBox // this repo's (or explicit --box's) box on this host, if present
	RepoBoxThrowaway   bool     // true when RepoBox is a throwaway (not reusable)
	RepoBoxOtherOrigin bool     // true when the host's same-name repo box belongs to another Git origin (#380)
	WarmThrowaway      bool     // positive probe evidence of an idle claimable throwaway + enabled pool for this repo and size
	BoxdAvailable      bool     // positively established boxd queue capability on this host
	Queued             *int     // optional boxd queue depth when BoxdAvailable is true; nil if depth unknown
	RoomHeld           bool     // a job queued there for dash.QueueHold gets the next room, so no new box starts before it (#631)
	Unavailable        string   // non-empty when a reachable host refuses new starts (e.g. cloud paused/budget/busy)
	CloudPaused        bool     // a boxd host's page has cloud launches paused (applyDashboardCloudPause)
	// Asleep is what an overflow host's waker said when its runtime isn't up and a run may
	// wake it (#439). Nothing else is known of the host until it is woken and probed.
	Asleep *wake.State
	asleep bool // asleep, and no run may wake it: Unavailable says why

	MaxTimeout time.Duration // a cloud runner's longest run; 0 when the host sets none

	startRefusal *turnAwayInfo // pre-start refusal from a live attempt
	queueError   string        // queue rejection after probing
}

// fleetPick is the pure picker's decision. Host is populated for pickStart and
// pickQueue, and empty for pickRefuse.
type fleetPick struct {
	Action   pickAction
	Host     fleetHost
	Affinity pickAffinity
	Invalid  bool
	Why      string // refusedFull, refusedGPUBusy, refusedMyPC, or ""
	Reason   string
	Limits   []string
}

// resolveFleetTargets determines which hosts to probe and whether fleet probing
// should be bypassed entirely.
//
// bypassFleet is true when:
//   - No host registry is configured and no --host pin was given (preserves
//     single-host defaults with zero fleet probes).
//   - An explicit --box was given without --host (keeps the named box on
//     defaultHost so it cannot silently select a same-name box on another host).
//
// Compatible aliases sharing the same (Remote, Project) tuple collapse to one
// destination in registry order with the tuple's consistent DashboardURL. An
// explicit --host pin selects that alias with the same tuple-resolved
// DashboardURL. Conflicting tuples are rejected before launch, including when
// pinned.
//
// A pin can name several hosts, separated by commas: the run goes to any of
// them, and to no other.
func resolveFleetTargets(defaultHost fleetHost, configured []fleetHost, pinnedHost, explicitBox string) (targets []fleetHost, bypassFleet bool, err error) {
	pins := pinnedHosts(pinnedHost)
	if pinnedHost != "" && len(pins) == 0 {
		return nil, false, fmt.Errorf("host name cannot be empty")
	}
	if explicitBox != "" && len(pins) > 1 {
		return nil, false, fmt.Errorf("--box needs a single --host, not %s", strings.Join(pins, ", "))
	}
	if len(configured) == 0 {
		name := defaultHost.Name
		if name == "" {
			name = defaultHost.Remote
		}
		for _, pin := range pins {
			if pin != name {
				return nil, false, fmt.Errorf("host %q is not configured (available: %s)", pin, name)
			}
		}
		return []fleetHost{defaultHost}, true, nil
	}
	if len(pins) == 0 && explicitBox != "" {
		return []fleetHost{defaultHost}, true, nil
	}
	picked := configured
	if len(pins) > 0 {
		picked = nil
		for _, pin := range pins {
			i := slices.IndexFunc(configured, func(h fleetHost) bool { return h.Name == pin })
			if i < 0 {
				names := make([]string, len(configured))
				for i, host := range configured {
					names[i] = host.Name
				}
				return nil, false, fmt.Errorf("host %q is not configured (available: %s)", pin, strings.Join(names, ", "))
			}
			picked = append(picked, configured[i])
		}
	}
	seen := make(map[string]bool, len(picked))
	out := make([]fleetHost, 0, len(picked))
	for _, host := range picked {
		resolved, err := resolveConfiguredTuple(host, configured)
		if err != nil {
			return nil, false, err
		}
		tag, err := jobHostTag(host)
		if err != nil {
			return nil, false, err
		}
		if seen[tag] {
			continue
		}
		seen[tag] = true
		out = append(out, fleetHost{
			Name:         host.Name,
			Remote:       host.Remote,
			Project:      host.Project,
			DashboardURL: resolved.DashboardURL,
			Priority:     resolved.Priority,
			Kind:         host.Kind,
			Endpoint:     host.Endpoint,
			TokenFile:    resolved.TokenFile,
			Mode:         resolved.Mode,
			Role:         host.Role,
			Wake:         host.Wake,
			ControllerID: host.ControllerID, // the manager's tier list and On/Off are keyed by it
		})
	}
	return out, false, nil
}

// pinnedHosts is the hosts a --host names: "pc" or "pc,modal". None means any.
func pinnedHosts(list string) []string {
	var names []string
	for _, name := range strings.Split(list, ",") {
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

func resolveConfiguredTuple(host fleetHost, configured []fleetHost) (fleetHost, error) {
	tag, err := jobHostTag(host)
	if err != nil {
		return fleetHost{}, err
	}
	return resolveJobHost(tag, fleetHost{}, configured)
}

// pickFleetHost selects a target host from candidates (already filtered by
// resolveFleetTargets) to start or queue a run on, or refuses when no host is
// eligible. It does no I/O and never mutates candidates.
func pickFleetHost(candidates []fleetCandidate, req pickRequest) fleetPick {
	sz := req.Size
	if sz.Name == "" {
		sz, _ = lookupSize("")
	}
	if len(candidates) == 0 {
		return fleetPick{Action: pickRefuse, Reason: "no configured hosts"}
	}
	if req.Box != "" && len(candidates) > 1 {
		return fleetPick{Action: pickRefuse, Reason: fmt.Sprintf("--box %q requires a single target host", req.Box)}
	}

	evals := make([]hostEval, len(candidates))
	bestStart := -1
	for i, c := range candidates {
		ev := evaluateCandidate(i, c, req, sz)
		evals[i] = ev
		if ev.canStart && (bestStart < 0 || betterStart(ev, evals[bestStart])) {
			bestStart = i
		}
	}
	if bestStart >= 0 {
		ev := evals[bestStart]
		return fleetPick{
			Action:   pickStart,
			Host:     ev.candidate.Host,
			Affinity: ev.startAff,
			Reason:   ev.startReason,
		}
	}

	if req.Queue {
		bestQueue := -1
		for i, ev := range evals {
			if ev.canQueue && (bestQueue < 0 || betterQueue(ev, evals[bestQueue])) {
				bestQueue = i
			}
		}
		if bestQueue >= 0 {
			ev := evals[bestQueue]
			return fleetPick{
				Action:   pickQueue,
				Host:     ev.candidate.Host,
				Affinity: ev.queueAff,
				Why:      ev.queueWhy,
				Reason:   fmt.Sprintf("queue on %s: %s", hostLabel(ev.candidate.Host), waitText(ev.queueWhy)),
				Limits:   ev.refuseLimits,
			}
		}
	}

	return buildRefusal(evals)
}

type hostEval struct {
	index        int
	candidate    fleetCandidate
	canStart     bool
	invalid      bool
	startAff     pickAffinity
	startReason  string
	canQueue     bool
	queueWhy     string
	queueAff     pickAffinity
	refuseWhy    string
	refuseReason string
	refuseLimits []string
}

// markUnavailable records why a host cannot start now and centralizes queue
// eligibility and refusal wording for queueable causes.
func (ev *hostEval) markUnavailable(why, reason string, req pickRequest, sz mode.Size) {
	ev.refuseWhy = why
	switch {
	case ev.candidate.startRefusal != nil:
		ev.refuseLimits = ev.candidate.startRefusal.queue.limits
	case why == refusedGPUBusy:
		ev.refuseLimits = []string{"gpu"}
	case why == refusedFull:
		for _, room := range ev.candidate.Sizes {
			if room.Name == sz.Name {
				ev.refuseLimits = room.limits
				break
			}
		}
		if len(ev.refuseLimits) == 0 {
			ev.refuseLimits = []string{"unknown"}
		}
	}
	if why == "" {
		ev.refuseReason = reason
		return
	}
	if ev.candidate.Host.overflow() {
		// Its owner lent it for runs that can start now; a queued run waits on an always-on host (#439).
		ev.refuseReason = reason + " (an overflow host takes no queued runs)"
		return
	}
	if ok, block := canQueueOnHost(ev.candidate, why, sz); ok {
		ev.refuseReason = reason
		ev.canQueue = true
		ev.queueWhy = why
		ev.queueAff = candidateQueueAffinity(ev.candidate, req, sz)
		return
	} else {
		ev.refuseReason = fmt.Sprintf("%s (%s)", reason, block)
	}
}

// markRoomHeld turns down a run that needs a new box on a host whose next room is a waiting job's.
// It is no room as any other: the run goes to another host, or queues behind that job.
func (ev *hostEval) markRoomHeld(req pickRequest, sz mode.Size) {
	ev.markUnavailable(refusedFull, fmt.Sprintf("the next room goes to a job queued over %d minutes", int(dash.QueueHold.Minutes())), req, sz)
	ev.refuseLimits = []string{"queue"}
}

func evaluateCandidate(index int, c fleetCandidate, req pickRequest, sz mode.Size) hostEval {
	ev := hostEval{index: index, candidate: c}
	if !c.Reachable {
		reason := "unreachable"
		if c.Error != "" {
			reason += ": " + c.Error
		}
		ev.markUnavailable("", reason, req, sz)
		return ev
	}
	if c.Error != "" {
		ev.markUnavailable("", "capacity unknown: "+c.Error, req, sz)
		return ev
	}
	if c.startRefusal != nil {
		ev.markUnavailable(c.startRefusal.why, c.startRefusal.msg, req, sz)
		return ev
	}
	if req.Box != "" && c.Host.Kind != "" {
		ev.invalid = true
		ev.markUnavailable("", "--box needs an Incus host", req, sz)
		return ev
	}
	if c.Asleep != nil {
		// An asleep host is empty, so it can start the run, at the price of a cold start.
		// What it has room for is known only once it is up: the run is routed again then.
		why := asleepWhy(*c.Asleep)
		switch {
		case !req.Wake:
			ev.markUnavailable("", why+": a run that may not wait doesn't wake a host", req, sz)
		case sz.GPU:
			ev.markUnavailable("", why+": a GPU run doesn't wake a host", req, sz)
		default:
			ev.canStart, ev.startAff, ev.startReason = true, affinityCold, "waking "+hostLabel(c.Host)
		}
		return ev
	}
	if c.Unavailable != "" {
		ev.markUnavailable("", c.Unavailable, req, sz)
		return ev
	}
	if c.MaxTimeout > 0 && req.Timeout > c.MaxTimeout {
		ev.markUnavailable("", fmt.Sprintf("its longest run is %s, less than this run's timeout", shortDuration(c.MaxTimeout)), req, sz)
		return ev
	}
	if c.Mode == string(mode.MyPC) {
		ev.markUnavailable(refusedMyPC, "in My PC mode", req, sz)
		return ev
	}
	if !startableMode(c.Mode) {
		ev.markUnavailable("", fmt.Sprintf("unrecognized mode %q", c.Mode), req, sz)
		return ev
	}
	if sz.GPU {
		return evaluateGPUCandidate(ev, req, sz)
	}
	return evaluateCPUCandidate(ev, req, sz)
}

func evaluateGPUCandidate(ev hostEval, req pickRequest, sz mode.Size) hostEval {
	c := ev.candidate
	if req.Box != "" && (c.RepoBox == nil && c.HasGPU || c.RepoBox != nil && !isGPUSize(c.RepoBox.Size)) {
		ev.invalid = true
		ev.markUnavailable("", invalidGPUBox(req.Box).Error(), req, sz)
		return ev
	}
	if !c.HasGPU {
		ev.markUnavailable("", "no GPU on this host", req, sz)
		ev.refuseLimits = []string{"gpu"}
		return ev
	}
	if req.Box != "" {
		if c.RepoBox == nil || !boxMatches(c.RepoBox, req.Box) || !isGPUSize(c.RepoBox.Size) || c.RepoBoxThrowaway {
			ev.markUnavailable("", fmt.Sprintf("box %s is not a reusable GPU box on this host", req.Box), req, sz)
			return ev
		}
		if req.ExplicitSize && otherSize(sz.Label(), c.RepoBox.Size) {
			req.Box = "" // the run falls back to a throwaway of the size it asked for (reusableBox)
		}
	}
	if req.Box != "" {
		switch c.RepoBox.Status {
		case "Running", "Stopped":
		case "Frozen":
			ev.markUnavailable("", fmt.Sprintf("box %s is paused", boxLabel(c.RepoBox, req.Box)), req, sz)
			return ev
		default:
			ev.markUnavailable("", fmt.Sprintf("box %s has unrecognized status %q", boxLabel(c.RepoBox, req.Box), c.RepoBox.Status), req, sz)
			return ev
		}
	}
	// Matches claimGPU(ctx, insts, except): a named reusable GPU box does not
	// block itself from running; only mode.GPUBoxes others make the GPU busy.
	if gpuBusyFor(c.GPUHolders, req.Box) {
		ev.markUnavailable(refusedGPUBusy, "GPU is in use", req, sz)
		return ev
	}
	if req.Box != "" {
		// An existing running or stopped GPU box is already counted in Incus
		// project caps, so ensureBox starts/reuses it without needing new-box Fits.
		ev.canStart = true
		ev.startAff = repoBoxAffinity(c.RepoBox)
		if c.RepoBox.Status == "Stopped" {
			ev.startReason = "starting stopped GPU box"
		} else {
			ev.startReason = "reusing running GPU box"
		}
		return ev
	}
	if c.RoomHeld {
		ev.markRoomHeld(req, sz)
		return ev
	}
	room := sz.Name
	if c.Host.Kind != "" {
		room = mode.GPUSize // a cloud runner has one GPU size, whatever the run asks
	}
	if sizeFits(c.Sizes, room) {
		ev.canStart = true
		ev.startAff = repoHostAffinity(c, req)
		ev.startReason = "GPU free with room"
		return ev
	}
	ev.markUnavailable(refusedFull, "no room for a "+mode.SizeText(sz.Label())+" box", req, sz)
	return ev
}

func evaluateCPUCandidate(ev hostEval, req pickRequest, sz mode.Size) hostEval {
	c := ev.candidate
	isNew := req.New || req.Fresh
	targetBox := req.Box
	if targetBox == "" {
		targetBox = req.Repo
	}
	hasMatchingBox := targetBox != "" && c.RepoBox != nil && boxMatches(c.RepoBox, targetBox)
	usesThrowaway := isNew || c.RepoBoxOtherOrigin

	if !isNew && hasMatchingBox {
		if c.RepoBoxThrowaway {
			ev.markUnavailable("", fmt.Sprintf("box %s is a throwaway and cannot be reused", boxLabel(c.RepoBox, targetBox)), req, sz)
			return ev
		}
		if req.ExplicitSize && c.RepoBox.Size != sz.Name {
			// Run falls back to a throwaway of the requested size when the
			// existing repo box has a different size (box.go:reusableBox).
			usesThrowaway = true
		} else {
			switch c.RepoBox.Status {
			case "Running":
				if req.Moving && len(c.RepoBox.Running) > 0 {
					ev.markUnavailable(refusedFull, fmt.Sprintf("box %s is running another job", boxLabel(c.RepoBox, targetBox)), req, sz)
					return ev
				}
				ev.canStart = true
				ev.startAff = repoBoxAffinity(c.RepoBox)
				if len(c.RepoBox.Running) == 0 {
					ev.startReason = "reusing idle repo box"
				} else {
					ev.startReason = "reusing busy repo box"
				}
				return ev
			case "Stopped":
				// SizeRoom.Fits measures room for an additional allocation and
				// already counts stopped boxes; ensureBox starts an existing
				// stopped box without allocating a new one, and Run revalidates.
				ev.canStart = true
				ev.startAff = affinityRepoStopped
				ev.startReason = "starting stopped repo box"
				return ev
			case "Frozen":
				ev.markUnavailable("", fmt.Sprintf("box %s is paused", boxLabel(c.RepoBox, targetBox)), req, sz)
				return ev
			default:
				ev.markUnavailable("", fmt.Sprintf("box %s has unrecognized status %q", boxLabel(c.RepoBox, targetBox), c.RepoBox.Status), req, sz)
				return ev
			}
		}
	}

	// A kept throwaway's room is the waiting job's too: boxd deletes it for that job.
	if c.RoomHeld {
		ev.markRoomHeld(req, sz)
		return ev
	}

	// Claiming an idle pooled throwaway requires positive evidence for this repo
	// and goes through boxd (/api/boxes/.../claim), which handles mode.Project only.
	if usesThrowaway && !req.Fresh && hasRepoWarmThrowaway(c, req) {
		ev.canStart = true
		ev.startAff = affinityDirectWarm
		ev.startReason = "reusing warm throwaway"
		return ev
	}

	if sizeFits(c.Sizes, sz.Name) {
		ev.canStart = true
		ev.startAff = repoHostAffinity(c, req)
		ev.startReason = "room for " + sz.Name
		return ev
	}

	ev.markUnavailable(refusedFull, fmt.Sprintf("no room for a %s box", sz.Name), req, sz)
	return ev
}

// canQueueOnHost enforces that queueing happens only where the cause is
// queueable, the host targets mode.Project ("agents"), and boxd capability was
// positively established.
func canQueueOnHost(c fleetCandidate, why string, sz mode.Size) (bool, string) {
	if !queueable(why, sz) {
		if why == refusedMyPC && sz.GPU {
			return false, "a GPU run doesn't wait"
		}
		return false, "not queueable"
	}
	if c.Host.Project != mode.Project {
		return false, fmt.Sprintf("project %q has no boxd queue; boxd handles project %q only", c.Host.Project, mode.Project)
	}
	if c.queueError != "" {
		return false, c.queueError
	}
	if !c.BoxdAvailable {
		return false, "boxd queue capability not established"
	}
	return true, ""
}

func betterStart(a, b hostEval) bool {
	if a.candidate.Priority != b.candidate.Priority {
		return a.candidate.Priority > b.candidate.Priority
	}
	// At equal priority a free overflow host comes before metered cloud: an older Modal entry
	// keeps the -1 box setup wrote, which an overflow host's default now equals (#439).
	if ao, bo := a.candidate.Host.overflow(), b.candidate.Host.overflow(); ao != bo {
		if ac, bc := a.candidate.Host.Kind != "", b.candidate.Host.Kind != ""; ac != bc {
			return ao
		}
	}
	// At equal priority a host that is up comes before one that has to be woken.
	if aw, bw := a.candidate.Asleep != nil, b.candidate.Asleep != nil; aw != bw {
		return bw
	}
	// A running job holds the checkout lock on an otherwise reusable box.
	aBusy, bBusy := a.startAff == affinityRepoBusy, b.startAff == affinityRepoBusy
	if aBusy != bBusy {
		return !aBusy
	}
	if a.startAff != b.startAff {
		return a.startAff > b.startAff
	}
	return a.index < b.index
}

// betterQueue orders queue-eligible hosts (all verified as BoxdAvailable on
// mode.Project):
//  1. higher effective host priority
//  2. active wait (room or GPU) before My PC (owner-paused wait)
//  3. known queue depth before unknown depth
//  4. shorter queue depth when both hosts reported one
//  5. higher repo affinity
//  6. stable configuration order
func betterQueue(a, b hostEval) bool {
	if a.candidate.Priority != b.candidate.Priority {
		return a.candidate.Priority > b.candidate.Priority
	}
	aActive := a.queueWhy != refusedMyPC
	bActive := b.queueWhy != refusedMyPC
	if aActive != bActive {
		return aActive
	}
	aKnown, aLen := queueDepth(a.candidate.Queued)
	bKnown, bLen := queueDepth(b.candidate.Queued)
	if aKnown != bKnown {
		return aKnown
	}
	if aKnown && bKnown && aLen != bLen {
		return aLen < bLen
	}
	if a.queueAff != b.queueAff {
		return a.queueAff > b.queueAff
	}
	return a.index < b.index
}

func queueDepth(q *int) (bool, int) {
	if q == nil || *q < 0 {
		return false, 0
	}
	return true, *q
}

func buildRefusal(evals []hostEval) fleetPick {
	if len(evals) == 1 {
		ev := evals[0]
		return fleetPick{
			Action:  pickRefuse,
			Invalid: ev.invalid,
			Why:     ev.refuseWhy,
			Reason:  fmt.Sprintf("%s: %s", hostLabel(ev.candidate.Host), ev.refuseReason),
			Limits:  ev.refuseLimits,
		}
	}
	parts := make([]string, len(evals))
	sharedWhy := evals[0].refuseWhy
	var limits []string
	for i, ev := range evals {
		parts[i] = fmt.Sprintf("%s: %s", hostLabel(ev.candidate.Host), ev.refuseReason)
		for _, resource := range ev.refuseLimits {
			if !slices.Contains(limits, resource) {
				limits = append(limits, resource)
			}
		}
		if ev.refuseWhy != sharedWhy {
			sharedWhy = ""
		}
	}
	return fleetPick{
		Action: pickRefuse,
		Why:    sharedWhy,
		Reason: "no eligible host (" + strings.Join(parts, "; ") + ")",
		Limits: limits,
	}
}

func startableMode(m string) bool {
	return m == "" || m == string(mode.Shared) || m == string(mode.Full)
}

// gpuBusyFor reports whether mode.GPUBoxes boxes other than except hold the
// host's GPU, matching claimGPU(ctx, insts, except).
func gpuBusyFor(holders []string, except string) bool {
	n := 0
	for _, name := range holders {
		if except == "" || name != except {
			n++
		}
	}
	return n >= mode.GPUBoxes
}

// sizeFits reports whether sizes indicates room for at least one additional box
// of name. Fits < 0 means no cap limits the size; missing size entries fail closed.
func sizeFits(sizes []SizeRoom, name string) bool {
	for _, sz := range sizes {
		if sz.Name == name {
			return sz.Fits != 0
		}
	}
	return false
}

func boxMatches(rb *RepoBox, want string) bool {
	return rb != nil && want != "" && rb.Name == want
}

func boxLabel(rb *RepoBox, fallback string) string {
	if rb != nil && rb.Name != "" {
		return rb.Name
	}
	if fallback != "" {
		return fallback
	}
	return "repo"
}

func repoBoxAffinity(rb *RepoBox) pickAffinity {
	if rb == nil {
		return affinityCold
	}
	switch rb.Status {
	case "Running":
		if len(rb.Running) == 0 {
			return affinityDirectWarm
		}
		return affinityRepoBusy
	case "Stopped":
		return affinityRepoStopped
	default:
		return affinityWarmHost
	}
}

func hasRepoWarmThrowaway(c fleetCandidate, req pickRequest) bool {
	return req.Repo != "" && c.WarmThrowaway && c.Host.Project == mode.Project
}

// repoHostAffinity returns affinityWarmHost only when there is concrete
// repo-scoped evidence on the host (an existing repo box or a warm pooled
// throwaway for this repo).
func repoHostAffinity(c fleetCandidate, req pickRequest) pickAffinity {
	if hasRepoWarmThrowaway(c, req) {
		return affinityWarmHost
	}
	if req.Repo != "" && c.RepoBox != nil && !c.RepoBoxThrowaway && boxMatches(c.RepoBox, req.Repo) {
		return affinityWarmHost
	}
	return affinityCold
}

func candidateQueueAffinity(c fleetCandidate, req pickRequest, sz mode.Size) pickAffinity {
	isNew := req.New || req.Fresh
	targetBox := req.Box
	if targetBox == "" {
		targetBox = req.Repo
	}
	if !isNew && !sz.GPU && targetBox != "" && c.RepoBox != nil && !c.RepoBoxThrowaway &&
		boxMatches(c.RepoBox, targetBox) && (!req.ExplicitSize || c.RepoBox.Size == sz.Name) {
		return repoBoxAffinity(c.RepoBox)
	}
	if (isNew || (req.ExplicitSize && targetBox != "" && c.RepoBox != nil && boxMatches(c.RepoBox, targetBox) && c.RepoBox.Size != sz.Name)) &&
		!req.Fresh && !sz.GPU && hasRepoWarmThrowaway(c, req) {
		return affinityDirectWarm
	}
	return repoHostAffinity(c, req)
}

func hostLabel(h fleetHost) string {
	if h.Name != "" {
		return h.Name
	}
	if h.Remote != "" {
		return h.Remote
	}
	if h.Endpoint != "" {
		return h.Endpoint
	}
	return "unknown"
}
