package mode

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ExpiresKey is the instance config key `box` sets to an RFC3339 UTC time after
// which the instance is deleted.
const ExpiresKey = "user.expires"

// ProtectedExpiry keeps managed jobs safe with timestamp-only reapers.
const ProtectedExpiry = "9999-01-01T00:00:00Z"

// ProtectedDeadline also recognizes a deadline an older dashboard extended
// from ProtectedExpiry. Year 9999 is reserved for job protection.
func ProtectedDeadline(raw string) bool {
	t, err := time.Parse(time.RFC3339, raw)
	return err == nil && t.Year() == 9999
}

// HoldKey is the RFC3339 UTC time a person asked a box to live until: an
// extend from the dashboard, or box new --ttl. Only those write it. Whatever
// sets ExpiresKey writes Held of its own deadline, the reaper deletes a box
// only once both times have passed, and nothing takes a held box for room.
// Kept apart from ExpiresKey so a job's end can't mistake an extend for the
// job's own deadline (#198), as Kubernetes keeps a finalizer apart from the
// scheduler's state.
const HoldKey = "user.box.hold-until"

// Holds use RFC3339 in UTC, as in the timestamp-only reaper.
var holdFormat = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?Z$`)

// Held is the later of t and the hold in an instance's config. A box is held
// at now when Held(cfg, now).After(now).
func Held(cfg map[string]string, t time.Time) time.Time {
	// UTC only, so older reapers interpret the hold the same way.
	v := cfg[HoldKey]
	if h, err := time.Parse(time.RFC3339, v); err == nil && h.Year() != 9999 && holdFormat.MatchString(v) && h.After(t) {
		return h
	}
	return t
}

const (
	// FrozenStop is how long an instance may stay frozen in My PC before it is
	// stopped to free its RAM.
	FrozenStop = 15 * time.Minute
	// FrozenSwappedStop replaces FrozenStop for a CPU box whose reclaim ran
	// and left it holding ReclaimLeft or less: frozen and in swap, it costs
	// Windows next to no RAM, so its job may wait for Tyler much longer.
	FrozenSwappedStop = 4 * time.Hour
	// ProjectRecheck is how often the mode label is read back (and
	// rewritten if it differs) even though nothing changed here. Two enforcers
	// can overlap for a tick when Tyler logs in or out (the headless one
	// and the tray); whichever ran last may have left its own values.
	ProjectRecheck = time.Minute
	// GPUStoppedTTL is how long a GPU box the tray stopped is kept (by
	// shortening its user.expires), so `box job` can still say what happened
	// and `box pull` can fetch partial output. Its job is gone either way.
	GPUStoppedTTL = 30 * time.Minute
)

// Status is what one Tick found and did.
type Status struct {
	Chosen  Mode // the mode picked and applied
	Running int  // instances running after this tick
	Down    bool // the Incus host was not reachable and nothing was applied, or Release memory kept the tick out or cut it short
	// The mode loop sets these two for the tray, not Tick.
	Off      bool  // the host is down and stays down: My PC, with the WSL shutdown on
	Starting bool  // the host was started within the last minute and isn't ready yet
	Err      error // joined errors from this tick; the failed parts retry next tick
	// Reclaimed lists the reclaims that ended since the last tick, with
	// what each box still holds, for the log. Nothing acts on it.
	Reclaimed []Reclaimed
	// Reclaiming is how many reclaims were still in flight after this tick.
	// The tray's My PC cache drop waits for them.
	Reclaiming int
}

// Manager drives instances toward the chosen mode. Call Tick regularly;
// every step is idempotent, so a failed call is retried on the next tick.
type Manager struct {
	Incus Incus
	// Reclaim, if set, lets every box swap up to its memory limit and pushes
	// each box frozen in My PC out to swap, in the background (reclaim.go).
	Reclaim Reclaimer

	// Handshake turns on the mode handshake (request.go): the manager adopts
	// the project's chosen mode, publishes its own picks there, and applies
	// the dashboard's requests. Both enforcers set it.
	Handshake bool
	// SeedChosen makes a manager that finds no chosen mode in the project
	// publish its own, so the tray's saved pick becomes the project's. The
	// headless enforcer leaves it off: its Full is a default, not a choice.
	SeedChosen bool
	// Persist, if set, is called with a mode adopted from the project or a
	// request and its time, or a seeded one and no time, so the enforcer can
	// save it on Windows like a menu click.
	Persist func(Mode, time.Time)
	// HostOff, if set, says the host is down and meant to stay down, with the
	// pick saved on Windows. Storing a pick in Incus would start it, so
	// BeginRelease and StorePending leave that to the first tick after a start.
	HostOff func(context.Context) bool
	// Logf, if set, records adopted and dropped requests.
	Logf func(format string, args ...any)

	mu          sync.Mutex // guards chosen, choiceAt, chosenDirty
	chosen      Mode
	choiceAt    time.Time // when chosen was picked: a click, or a request's time
	chosenDirty bool      // chosen is not yet stored in ProjectChosenKey
	seedAt      time.Time // the time a seeded pick is stored under (choiceAt stays zero)

	chosenSynced bool // ProjectChosenKey was read once (guarded by tickMu)

	tickMu      sync.Mutex // serialises Tick (it calls Incus)
	applied     Mode       // mode the fields below belong to
	projectDone bool       // mode label set for applied
	projectAt   time.Time  // when the label was last written or read back
	frozenSince map[string]frozenAt
	rc          reclaims
	swapSet     map[string]int64  // box -> init PID whose memory.swap.max was confirmed last tick
	ended       map[string]string // box -> state it ended the last applyInstances in
	last        Status

	// Release memory (BeginRelease) holds this while `wsl --terminate`
	// runs; no tick, reclaim, swap call or Guard call starts then. cancelMu
	// guards tickCancel, which cancels the tick or Guard call in progress.
	releasing  atomic.Bool
	cancelMu   sync.Mutex
	tickCancel context.CancelFunc
	workCtx    context.Context // the caller's context, for reclaims (guarded by tickMu)
}

// New returns a Manager that starts in the chosen mode.
func New(inc Incus, chosen Mode) *Manager {
	return &Manager{Incus: inc, chosen: chosen}
}

// Chosen returns the user's pick.
func (m *Manager) Chosen() Mode { m.mu.Lock(); defer m.mu.Unlock(); return m.chosen }

// SetChosen records a new pick; the next Tick applies it.
func (m *Manager) SetChosen(c Mode) { m.SetChosenAt(c, time.Now()) }

// Tick brings Incus in line with the chosen mode.
func (m *Manager) Tick(ctx context.Context, now time.Time) Status {
	m.tickMu.Lock()
	defer m.tickMu.Unlock()

	// A tick that starts while Release memory runs calls nothing: any
	// wsl.exe -d agents would start the distro again. One already running is
	// cancelled by BeginRelease, so it stops calling out.
	m.workCtx = ctx // reclaims outlive the tick
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m.cancelMu.Lock()
	m.tickCancel = cancel
	m.cancelMu.Unlock()
	defer func() { m.cancelMu.Lock(); m.tickCancel = nil; m.cancelMu.Unlock() }()
	if m.releasing.Load() {
		return Status{Chosen: m.Chosen(), Down: true}
	}
	st := m.tick(ctx, now)
	if m.releasing.Load() {
		// Cut short by Release memory: its cancelled calls aren't errors, so
		// it reads like a tick that starts during the release (#394).
		return Status{Chosen: m.Chosen(), Down: true, Reclaimed: st.Reclaimed}
	}
	return st
}

// tick is Tick's work, with tickMu held and ctx cancelled by BeginRelease.
func (m *Manager) tick(ctx context.Context, now time.Time) Status {
	// One read of the project's config serves the handshake, the label
	// recheck and the caps (see Incus.ProjectConfigs).
	proj, perr := m.Incus.ProjectConfigs(ctx)
	var hsErrs []error
	if m.Handshake {
		hsErrs = m.handshake(ctx, now, proj, perr)
		if !m.Synced() {
			// Not read yet: applying the default could undo an earlier pick.
			m.last = Status{Chosen: m.Chosen(), Down: true, Running: m.last.Running, Err: errors.Join(hsErrs...)}
			return m.last
		}
	}
	st := Status{Chosen: m.Chosen()}
	eff := st.Chosen
	if eff != m.applied {
		m.applied, m.projectDone = eff, false
		m.frozenSince = map[string]frozenAt{}
		m.rc.forgetAll()
	}
	m.rc.init()

	errs := hsErrs
	if m.projectDone && now.Sub(m.projectAt) >= ProjectRecheck {
		// Read the label back once a minute; write only if it differs, so a
		// quiet minute costs one read and no write.
		m.projectAt = now
		if perr == nil && proj[ProjectModeKey] != string(eff) {
			m.projectDone = false
		}
	}
	if !m.projectDone {
		if err := m.applyProject(ctx, eff); err != nil {
			errs = append(errs, err)
		} else {
			m.projectDone, m.projectAt = true, now
		}
	}
	ins, err := m.Incus.List(ctx)
	if err != nil {
		errs = append(errs, err)
		st.Running = m.last.Running
	} else {
		if m.Reclaim != nil {
			var rerrs []error
			st.Reclaimed, rerrs = m.rc.harvest(now)
			errs = append(errs, rerrs...)
		}
		// Pausing, GPU stops and thawing come first; upkeep that the owner
		// doesn't wait for (the project caps, swap limits) runs after.
		st.Running, errs = m.applyInstances(ctx, now, eff, ins, errs)
		if ctx.Err() == nil {
			if err := m.applyCaps(ctx, eff, ins, proj, perr); err != nil {
				errs = append(errs, err)
			}
		}
		if m.Reclaim != nil && ctx.Err() == nil {
			errs = append(errs, m.ensureSwap(ctx, ins, m.ended)...)
		}
	}
	st.Reclaiming = m.rc.inFlight()
	st.Err = errors.Join(errs...)
	m.last = st
	return st
}

// applyProject records the mode for box. It leaves project limits to applyCaps.
func (m *Manager) applyProject(ctx context.Context, eff Mode) error {
	return m.Incus.SetProjectConfig(ctx, ProjectModeKey, string(eff))
}

// applyCaps sets the project's limits.memory and limits.cpu to the mode's
// budgets (MemoryBudgets, CPUBudgets), or to what existing instances already
// hold if that is more, since Incus refuses a cap below it. So a cap tightens
// as boxes go away, and a switch to a smaller budget never touches a running
// box. It writes only a value that differs from proj, the project's config
// as the tick read it (perr if that read failed).
func (m *Manager) applyCaps(ctx context.Context, eff Mode, ins []Instance, proj map[string]string, perr error) error {
	mem, ok := ParseBytes(MemoryBudgets[eff])
	cpu, cok := CPUBudgets[eff]
	if !ok || !cok {
		return fmt.Errorf("no budget for mode %q", eff)
	}
	if perr != nil {
		return perr
	}
	set := func(key string, want int64, format func(int64) string) error {
		if have, ok := ParseBytes(proj[key]); ok && have == want {
			return nil
		}
		return m.Incus.SetProjectConfig(ctx, key, format(want))
	}
	return errors.Join(
		set(MemoryCapKey, max(mem, AllocatedMemory(ins)), FormatBytes),
		set(CPUCapKey, max(int64(cpu), AllocatedCPUs(ins)), func(n int64) string { return strconv.FormatInt(n, 10) }))
}

// AllocatedCPUs is the limits.cpu of every instance added up, stopped ones
// too, as Incus counts it against the project cap: the expanded config, then
// the instance's own, then its size. A box counts at least its size's CPUs,
// which the tray gives it when it next thaws.
func AllocatedCPUs(ins []Instance) int64 {
	var sum int64
	for _, in := range ins {
		v, ok := in.ExpandedConfig[CPUCapKey]
		if !ok {
			v = in.Config[CPUCapKey]
		}
		n, _ := strconv.ParseInt(v, 10, 64)
		sum += max(n, int64(SizeOf(in.Config).CPUs))
	}
	return sum
}

// AllocatedMemory is the limits.memory of every instance added up, stopped
// ones too, the way Incus counts it against the project cap: the expanded
// config (profiles included), then the instance's own, then its size.
func AllocatedMemory(ins []Instance) int64 {
	var sum int64
	for _, in := range ins {
		v, ok := in.ExpandedConfig[MemoryCapKey]
		if !ok {
			v = in.Config[MemoryCapKey]
		}
		n, ok := ParseBytes(v)
		if !ok {
			n, _ = ParseBytes(SizeOf(in.Config).Memory)
		}
		sum += n
	}
	return sum
}

// applyInstances brings each instance in line with eff.
func (m *Manager) applyInstances(ctx context.Context, now time.Time, eff Mode, ins []Instance, errs []error) (running int, _ []error) {
	m.ended = map[string]string{}
	seen := map[string]bool{}
	for _, in := range ins {
		seen[in.Name] = true
		if ctx.Err() != nil { // Release memory: call out no more
			continue
		}
		state := strings.ToLower(in.Status)
		var err error
		switch {
		case eff == MyPC && IsGPU(in.Config):
			state, err = m.stopGPU(ctx, now, in, state)
		case eff == MyPC:
			prev := state
			state, err = m.freeze(ctx, now, in.Name, pidOf(in), state)
			if m.Reclaim != nil && err == nil {
				m.reclaimFrozen(now, in, prev, state)
			}
		case IsGPU(in.Config) && state == "stopped" && in.Config[StoppedKey] != "":
			// Stays stopped; stopGPU retries a failed expiry write.
			state, err = m.stopGPU(ctx, now, in, state)
		default:
			state, err = m.thaw(ctx, eff, in, state)
		}
		if err != nil {
			errs = append(errs, err)
		}
		if state == "running" {
			running++
		}
		m.ended[in.Name] = state
	}
	for name := range m.frozenSince {
		if !seen[name] {
			delete(m.frozenSince, name)
		}
	}
	m.rc.prune(seen)
	return running, errs
}

// frozenAt is when an instance was first seen frozen, for one identity: a
// box recreated under the same name (a new init PID) starts a new timer.
type frozenAt struct {
	at  time.Time
	pid int64
}

// frozenLimit is how long box name (init PID pid) may stay frozen: 4 hours
// once a reclaim of this freeze ran and left ReclaimLeft or less, else 15
// minutes (no reclaim yet, one that left more, or no swap to go to).
func (m *Manager) frozenLimit(name string, pid int64) time.Duration {
	if j := m.rc.jobs[name]; m.Reclaim != nil && j != nil && pid > 0 && j.pid == pid && j.done && j.left <= ReclaimLeft {
		return FrozenSwappedStop
	}
	return FrozenStop
}

// freeze is the My PC step for one instance; it returns the state it ends in.
func (m *Manager) freeze(ctx context.Context, now time.Time, name string, pid int64, state string) (string, error) {
	switch state {
	case "running":
		if err := m.Incus.Pause(ctx, name); err != nil {
			return state, err
		}
		m.frozenSince[name] = frozenAt{now, pid}
		return "frozen", nil
	case "frozen":
		since, ok := m.frozenSince[name]
		if !ok || since.pid != pid {
			m.frozenSince[name] = frozenAt{now, pid}
		} else if now.Sub(since.at) >= m.frozenLimit(name, pid) {
			if err := m.Incus.Stop(ctx, name); err != nil {
				return state, err
			}
			delete(m.frozenSince, name)
			return "stopped", nil
		}
	default:
		delete(m.frozenSince, name)
	}
	return state, nil
}

// stopGPU is the My PC step for a GPU box: stop, not pause, because a frozen
// CUDA process keeps its VRAM and the owner needs it back. Before stopping it
// marks the box (StoppedKey); once the stop worked it shortens the box's expiry
// to GPUStoppedTTL, since its job died with it. Shortening it earlier would
// let the reaper delete a box whose stop failed and that later resumed. If
// the stop fails the box is paused, so it at least stops computing, and the
// stop is retried next tick; so is a failed expiry write, for a stopped box
// that carries the mark.
func (m *Manager) stopGPU(ctx context.Context, now time.Time, in Instance, state string) (string, error) {
	var errs []error
	shorten := func() {
		// Held: a hold keeps the box past GPUStoppedTTL, and the expiry that
		// says so is already right, so it isn't rewritten every tick.
		soon := Held(in.Config, now.Add(GPUStoppedTTL))
		if exp, err := time.Parse(time.RFC3339, in.Config[ExpiresKey]); err != nil || exp.After(soon) {
			if err := m.Incus.SetInstanceConfig(ctx, in.Name, ExpiresKey, soon.UTC().Format(time.RFC3339)); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if state != "running" && state != "frozen" {
		delete(m.frozenSince, in.Name)
		if state == "stopped" && in.Config[StoppedKey] != "" {
			shorten()
		}
		return state, errors.Join(errs...)
	}
	why := string(MyPC)
	mark := func() error { return m.Incus.SetInstanceConfig(ctx, in.Name, StoppedKey, why) }
	markErr := error(nil)
	if in.Config[StoppedKey] != why {
		markErr = mark()
	}
	if err := m.Incus.Stop(ctx, in.Name); err != nil {
		errs = append(errs, err)
		if state == "running" {
			if perr := m.Incus.Pause(ctx, in.Name); perr != nil {
				errs = append(errs, perr)
			} else {
				state = "frozen"
			}
		}
		return state, errors.Join(errs...)
	}
	delete(m.frozenSince, in.Name)
	if markErr != nil { // once more: unmarked, box can't reclaim the stopped box
		if err := mark(); err != nil {
			errs = append(errs, err)
		}
	}
	shorten()
	return "stopped", errors.Join(errs...)
}

// thaw is the Shared/Full step for one instance. Every tick it compares the
// instance's own config with its size's CPUs (user.box.size, medium if unset;
// the same in every mode) and the mode's priority and fixes only the keys
// that differ, so a limit an agent
// changed is put back, and nothing is called when nothing changed. Limits go on before the resume so a thawed box is never
// briefly uncapped.
func (m *Manager) thaw(ctx context.Context, eff Mode, in Instance, state string) (string, error) {
	// Leave a stopped, never-started instance alone: on Incus 7.6 (2026-11-24,
	// btrfs + GHSA-5pgx-q9xx-j3qv), CreateInternal inserts the row as Stopped
	// with last_used_at=1970-01-01T00:00:00Z before EnsureImage unpacks the
	// image. Writing instance config in that window creates
	// containers/<project>_<name> as an empty plain directory before `btrfs
	// subvolume snapshot` runs, failing the launch. Once a box has started
	// (including one later stopped by FrozenStop or FrozenSwappedStop),
	// last_used_at is set and thaw updates its limits as usual.
	if state == "stopped" && in.LastUsedAt.Unix() <= 0 {
		return state, nil
	}
	cpus := strconv.Itoa(SizeOf(in.Config).CPUs)
	want := [...][2]string{{"limits.cpu", cpus}, {"limits.cpu.priority", eff.priority()}}
	var errs []error
	for _, kv := range want {
		if cur, ok := in.Config[kv[0]]; !ok || cur != kv[1] {
			if err := m.Incus.SetInstanceConfig(ctx, in.Name, kv[0], kv[1]); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return state, err // stay frozen until the limits are right
	}
	if state == "frozen" {
		if err := m.Incus.Resume(ctx, in.Name); err != nil {
			return state, err
		}
		return "running", nil
	}
	return state, nil
}

// BeginRelease is called before the tray's "Release memory" stops the distro,
// and before either enforcer shuts WSL down (#367). It returns false, doing
// nothing, if a release is already running: one termination at a time.
// Otherwise it cancels the tick or Guard call in progress and waits for it,
// drops queued and running reclaims and waits for their wsl.exe calls to end,
// and keeps any new tick or Guard call from calling out until EndRelease.
//
// With Handshake set it then stores the latest pick that no tick has stored
// yet (a click the cancelled tick never wrote, or one made during that
// write), bounded by ctx: once the distro is
// down, an enforcer that takes over (the headless one, after Quit) reads the
// pick from the project, and would otherwise apply an older one (#204).
func (m *Manager) BeginRelease(ctx context.Context) bool {
	if !m.releasing.CompareAndSwap(false, true) {
		return false
	}
	m.cancelMu.Lock()
	if m.tickCancel != nil {
		m.tickCancel()
	}
	m.cancelMu.Unlock()
	m.tickMu.Lock()
	m.rc.forgetAll()
	if m.Handshake && !m.hostOff(ctx) {
		if err := m.storeChosen(ctx); err != nil {
			m.logf("release memory: %v", err)
		}
	}
	m.tickMu.Unlock()
	m.rc.wait()
	return true
}

// EndRelease lets ticks and reclaims call out again.
func (m *Manager) EndRelease() { m.releasing.Store(false) }

// Releasing lets the tray's background cache drop avoid calling
// wsl.exe during Release memory.
func (m *Manager) Releasing() bool { return m.releasing.Load() }

// Guard runs call, the mode loop's own calls to the host outside a tick (a
// start, a heartbeat, the shutdown's checks), unless a release is running. It
// holds the tick lock, so a release that begins meanwhile cancels call's
// context and waits for it to return before it terminates anything. It
// reports whether call ran to the end with no release in the way; one that
// didn't doesn't count, so the caller can try again soon.
func (m *Manager) Guard(ctx context.Context, call func(context.Context) error) (bool, error) {
	m.tickMu.Lock()
	defer m.tickMu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m.cancelMu.Lock()
	m.tickCancel = cancel
	m.cancelMu.Unlock()
	defer func() { m.cancelMu.Lock(); m.tickCancel = nil; m.cancelMu.Unlock() }()
	if m.releasing.Load() {
		return false, nil
	}
	err := call(ctx)
	if m.releasing.Load() {
		return false, err
	}
	return true, err
}
