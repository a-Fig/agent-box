package boxd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

// The scheduler and the starter. Each poll, boxd works out what every
// waiting job waits for, and starts at most one: the oldest job of the
// session with the fewest jobs running, among those that can start now
// (docs/queue.md). A start launches or reuses the box and starts the job as
// box run does (internal/jobrun), so it then looks like any other job.

const (
	workRoot  = "/work"
	idleTTL   = 2 * time.Hour  // a box launched for a job, as box new gives it
	jobTTL    = 24 * time.Hour // while a job runs, as box run sets it
	startTime = jobrun.SetupTTL
)

var errNoRoom = errors.New("no room")

// errMayHaveRun is a start that failed after its script was sent (#377). The
// script may have run, so the job stays queued at its script mark and a look
// in its box settles it (lookQueued), instead of being reported as never run.
var errMayHaveRun = errors.New("its start script may have run")

// errLeaseRanOut is a start whose setup lease on a repo box ran out before
// its script could run (#371): the job stays queued and is set up again.
var errLeaseRanOut = errors.New("setup lease ran out")

// leaseEvery is how often a start renews its setup lease on a repo box.
var leaseEvery = jobrun.LeaseRenew

// HostConfig is Machine.Config: the size table and the expiry constants, and whether this host
// has a GPU for a GPU box.
func HostConfig(gpu bool) dash.Config {
	c := dash.Config{GPU: gpu, IdleExpiry: int(idleTTL / time.Second), JobExpiry: int(jobTTL / time.Second),
		KeptAfterJob: int(jobrun.EndedKeep / time.Second)}
	for _, s := range mode.Sizes {
		mem, _ := mode.ParseBytes(s.Memory)
		disk, _ := mode.ParseBytes(s.Disk)
		c.Sizes = append(c.Sizes, dash.SizeSpec{Name: s.Name, CPUs: s.CPUs, Memory: mem, Disk: disk, GPU: s.GPU})
	}
	return c
}

// sizeOf is a waiting job's size, with the GPU if it asked for it.
func (it *queued) sizeOf() mode.Size {
	sz, ok := mode.LookupSize(it.Size)
	if !ok {
		sz, _ = mode.LookupSize(mode.DefaultSize)
	}
	sz.GPU = sz.GPU || it.GPU
	return sz
}

// waitsFor says what a job waits for now, or "" when it can start. A job
// that can start only once kept throwaways or idle repo boxes are deleted
// gets them in it.evict, taken in the order spareBoxes lists them and without
// any it doesn't need gone; the starter deletes them first.
func (w *Watcher) waitsFor(it *queued, byName map[string]Instance) string {
	it.evict = nil
	// Room is judged under the caps the enforcer is about to set, not the ones it has yet to
	// lower: a box reaped or removed after a switch to Shared would otherwise be replaced under
	// Full's cap before the tray's next tick (#597).
	room := w.machine.Room
	if w.machine.Enforcer != "" {
		_, _, room = allot(w.capsAfter(w.lastProj.Config, w.lastProj, w.lastIns), w.lastProj, w.lastIns)
	}
	why := w.roomFor(it, byName, room)
	if why != dash.RefusedFull && why != dash.RefusedGPUBusy {
		return why
	}
	fits := func(gone []Instance) bool {
		rest := slices.DeleteFunc(slices.Clone(w.lastIns), func(in Instance) bool {
			return slices.ContainsFunc(gone, func(g Instance) bool { return g.Name == in.Name })
		})
		proj := withoutDisk(w.lastProj, gone)
		_, _, room := allot(w.capsAfter(w.lastProj.Config, proj, rest), proj, rest)
		return w.roomFor(it, byName, room) == ""
	}
	spare := w.spareBoxes(w.lastIns, w.Now().UTC())
	for k := 1; k <= len(spare); k++ {
		if !fits(spare[:k]) {
			continue
		}
		// The last one made room. Of those before it, keep each the job can start without: one
		// waiting only for the GPU needs no CPU box gone (#751).
		it.evict = slices.Clone(spare[:k])
		for i := k - 2; i >= 0; i-- {
			if less := slices.Delete(slices.Clone(it.evict), i, i+1); fits(less) {
				it.evict = less
			}
		}
		return ""
	}
	return why
}

// capsAfter is cfg with the CPU and memory caps an enforcer (tray or headless) sets once only
// the boxes in rest are left: the mode's budget, or what they hold if that is more, as box
// status counts it. After a switch to Shared the caps stay at what Full's boxes hold, and
// deleting idle ones to start a queued job under them would keep Shared as heavy as Full (#597).
// A host with no enforcer keeps its caps as they are.
func (w *Watcher) capsAfter(cfg map[string]string, proj Project, rest []Instance) map[string]string {
	m := mode.Mode(w.machine.Mode)
	cpu, okCPU := mode.CPUBudgets[m]
	mem, okMem := mode.ParseBytes(mode.MemoryBudgets[m])
	if w.machine.Enforcer == "" || !okCPU || !okMem {
		return cfg
	}
	caps, held, _ := allot(cfg, proj, rest)
	out := maps.Clone(cfg)
	if caps.CPU > 0 {
		out["limits.cpu"] = strconv.Itoa(min(caps.CPU, max(cpu, held.CPU)))
	}
	if caps.Memory > 0 {
		out["limits.memory"] = strconv.FormatInt(min(caps.Memory, max(mem, held.Memory)), 10)
	}
	return out
}

// withoutDisk is proj with the disk of the gone boxes taken off its use, by
// size as box status counts it. allot takes disk from Incus's project total,
// which deleting boxes in a sum doesn't lower; without this a queued job
// short of disk never made room (#103).
func withoutDisk(proj Project, gone []Instance) Project {
	d, ok := proj.Resources["disk"]
	if !ok || d.Usage < 0 {
		return proj
	}
	for _, g := range gone {
		b, _ := mode.ParseBytes(mode.SizeOf(g.Config).Disk)
		d.Usage = max(d.Usage-b, 0)
	}
	proj.Resources = maps.Clone(proj.Resources)
	proj.Resources["disk"] = d
	return proj
}

// spareThrowaways lists the throwaway boxes kept after their job ended
// (jobrun.EndedKeep, from box or boxd's reapEnded) with nothing running in
// them, the first to expire first. A kept box is there for box pull and the full log; a queued job
// that needs its room comes first, as box's own claimGPU deletes an idle GPU
// throwaway. A box launched for a job that hasn't started yet isn't one of
// these: no job has ended there, and its launch expiry is 2h unless box run
// was given a shorter --ttl. Nor is one a person extended (mode.Held).
func (w *Watcher) spareThrowaways(ins []Instance, now time.Time) []Instance {
	var out []Instance
	for _, in := range ins {
		if in.Name != w.idleStopping && !w.boxBusy(in.Name, "") && keptThrowaway(in, now) && w.Hist != nil && w.Hist.EndedHere(in) {
			out = append(out, in)
		}
	}
	slices.SortFunc(out, func(a, b Instance) int {
		ta, _ := time.Parse(time.RFC3339, a.Config[jobrun.ExpiresKey])
		tb, _ := time.Parse(time.RFC3339, b.Config[jobrun.ExpiresKey])
		return ta.Compare(tb)
	})
	return out
}

func keptThrowaway(in Instance, now time.Time) bool {
	return keptThrowawayWindow(in, now) && !jobrun.ThrowawayClaimed(in.Config, now)
}

func keptThrowawayWindow(in Instance, now time.Time) bool {
	exp, err := time.Parse(time.RFC3339, in.Config[jobrun.ExpiresKey])
	return !jobrun.IsService(in.Config) && in.Config[jobrun.ThrowawayKey] == "true" && in.Status != "Frozen" && err == nil &&
		!exp.After(now.Add(jobrun.EndedKeep+time.Minute)) && !mode.Held(in.Config, now).After(now)
}

// claimThrowaway reserves an idle CPU throwaway for client-side job setup.
// The same conditional write that takes it out of the pool protects its
// expiry. A client that disappears leaves a claim that expires on its own.
// A client that starts what it claims (startStopped) may also take a
// throwaway boxd stopped for idling; older clients get running ones only.
func (w *Watcher) claimThrowaway(ctx context.Context, box, repoKey, size, job string, startStopped bool) (bool, error) {
	return w.reserveThrowaway(ctx, box, job, func(in Instance) bool {
		return claimable(in, w.Now(), startStopped) && in.Config[jobrun.ThrowawayRepoKey] == repoKey &&
			mode.SizeOf(in.Config).Label() == size
	})
}

func claimable(in Instance, now time.Time, startStopped bool) bool {
	expires, _ := time.Parse(time.RFC3339, in.Config[jobrun.ExpiresKey])
	cooled := startStopped && in.Status == "Stopped" && in.Config[jobrun.ThrowawayStopKey] == jobrun.ThrowawayStopped
	return (in.Status == "Running" || cooled) && in.Config[jobrun.ThrowawayRepoKey] != "" && expires.After(now.Add(controlTimeout))
}

// A run and an eviction compete for the same Incus reservation. The empty
// owner on an eviction fences expiry writes from the previous job.
func (w *Watcher) reserveThrowaway(ctx context.Context, box, job string, matches func(Instance) bool) (bool, error) {
	return w.Incus.SetConfigIf(ctx, box, func(in Instance) map[string]string {
		now := w.Now().UTC()
		if !keptThrowaway(in, now) || !matches(in) {
			return nil
		}
		switch in.Status {
		case "Running":
			out, err := w.Incus.Exec(ctx, box, jobrun.KeptScript(workRoot))
			if err != nil || strings.TrimSpace(string(out)) != "kept" {
				return nil
			}
		case "Stopped":
			if w.Hist == nil || !w.Hist.EndedHere(in) {
				return nil
			}
		default:
			return nil
		}
		expires, _ := time.Parse(time.RFC3339, in.Config[jobrun.ExpiresKey])
		until := now.Add(jobrun.ThrowawayClaimTTL)
		if job == "" {
			until = now.Add(jobrun.EvictTTL)
		}
		if expires.Before(until) && (job != "" || in.Config[jobrun.ThrowawayRepoKey] != "") {
			expires = until
		}
		changes := map[string]string{
			jobrun.ExpiresKey:        expires.Format(time.RFC3339),
			jobrun.ThrowawayClaimKey: until.Format(time.RFC3339),
			jobrun.ThrowawayOwnerKey: job,
		}
		if job != "" && in.Config[jobrun.ThrowawayStopKey] == jobrun.ThrowawayStopped {
			changes[jobrun.ThrowawayStopKey] = ""
		}
		return changes
	})
}

func (w *Watcher) evictPooled(ctx context.Context, box, uid string) (bool, error) {
	return w.evictThrowaway(ctx, box, uid, true)
}

func (w *Watcher) evictThrowaway(ctx context.Context, box, uid string, pooled bool) (bool, error) {
	w.Logs.Wait(ctx, box) // an ended job's log is being kept: let it finish first (#258)
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	reserved, err := w.reserveThrowaway(ctx, box, "", func(in Instance) bool {
		w.mu.Lock()
		busy := w.idleStopping == box || w.boxBusy(box, "")
		w.mu.Unlock()
		return !busy && boxUID(in) == uid && (in.Config[jobrun.ThrowawayRepoKey] != "") == pooled
	})
	if err != nil || !reserved {
		return false, err
	}
	err = jobrun.RetryETag(ctx, func() error {
		ins, err := w.Incus.Instances(ctx)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, in := range ins {
			if in.Name == box {
				now := w.Now()
				until, _ := time.Parse(time.RFC3339, in.Config[jobrun.ThrowawayClaimKey])
				if jobrun.IsService(in.Config) || boxUID(in) != uid || in.Status == "Frozen" || mode.Held(in.Config, now).After(now) ||
					in.Config[jobrun.ThrowawayOwnerKey] != "" || jobrun.IdleStopReserved(in.Config) || !until.After(now) {
					return errNotIdle
				}
				_, err := w.Incus.CLI(ctx, "", "delete", box, "--force")
				return err
			}
		}
		return nil
	})
	if errors.Is(err, errNotIdle) {
		return false, nil
	}
	return err == nil, err
}

// setPoolExpiry changes only the owner's deadline. A fast job may finish
// before the client confirms its start, so promotion also needs a live job.
func (w *Watcher) setPoolExpiry(ctx context.Context, box, job string, ended bool) (bool, error) {
	return w.Incus.SetConfigIf(ctx, box, func(in Instance) map[string]string {
		return w.poolExpiryConfig(ctx, in, job, ended)
	})
}

func (w *Watcher) poolExpiryConfig(ctx context.Context, in Instance, job string, ended bool) map[string]string {
	if mode.ProtectedDeadline(in.Config[jobrun.ExpiresKey]) ||
		in.Config[jobrun.ThrowawayRepoKey] == "" || in.Config[jobrun.ThrowawayOwnerKey] != job {
		return nil
	}
	if in.Status != "Running" && (in.Status != "Frozen" || ended) {
		return nil
	}
	now := w.Now().UTC()
	cur, err := time.Parse(time.RFC3339, in.Config[jobrun.ExpiresKey])
	lease := in.Config[jobrun.ThrowawayClaimKey] != ""
	ttl := jobTTL
	if ended {
		ttl = jobrun.EndedKeep
		if err == nil && !lease && !cur.After(now.Add(ttl)) {
			return nil
		}
	} else if !lease {
		return nil
	}
	if in.Status == "Frozen" {
		// StartScript writes the job's .repo before spawning its wrapper.
		// That file is readable while exec is blocked by the freeze.
		p := in.Name + workRoot + "/.box/" + job + ".repo"
		out, err := w.Incus.CLI(ctx, "", "file", "pull", p, "-")
		if err != nil || !validBoxName.MatchString(strings.TrimSpace(string(out))) {
			return nil
		}
	} else {
		out, err := w.Incus.Exec(ctx, in.Name, jobrun.RunningScript(workRoot))
		running := strings.Fields(string(out))
		if err != nil || (ended && len(running) != 0) || (!ended && !slices.Contains(running, job)) {
			return nil
		}
	}
	return map[string]string{
		jobrun.ExpiresKey:        mode.Held(in.Config, now.Add(ttl)).Format(time.RFC3339),
		jobrun.ThrowawayClaimKey: "",
	}
}

// idleRepoBoxes lists the repo boxes (not throwaways) idle since their last
// job, the longest idle first, for a queued job short of room (#187), as box's
// launch takes them. A repo box is a cache: deleting it costs the repo's next
// run a fresh checkout and a cold build cache. Idle is what spareThrowaways
// checks: running or stopped, no job running or being started there (boxBusy),
// one ended in boxd's history on this very box (its UID: EndedHere) or a mark
// that says it was stopped for idling (a cloud session's machine runs no jobs,
// #675), and an expiry still the idle one set when its last job ended
// (idleTTL), not a later job's 24h. Never a held one (mode.Held):
// a person's extend, or box new --ttl. With w.mu held.
func (w *Watcher) idleRepoBoxes(ins []Instance, now time.Time) []Instance {
	var out []Instance
	for _, in := range ins {
		if in.Name != w.idleStopping && !w.boxBusy(in.Name, "") && idleRepo(in, now) &&
			(in.Status == "Stopped" && in.Config[jobrun.ThrowawayStopKey] == jobrun.ThrowawayStopped || w.Hist != nil && w.Hist.EndedHere(in)) {
			out = append(out, in)
		}
	}
	slices.SortFunc(out, func(a, b Instance) int { // the expiry is the last end plus idleTTL
		ta, _ := time.Parse(time.RFC3339, a.Config[jobrun.ExpiresKey])
		tb, _ := time.Parse(time.RFC3339, b.Config[jobrun.ExpiresKey])
		return ta.Compare(tb)
	})
	return out
}

// idleRepo says whether in's config is an idle repo box's: running or
// stopped (boxd stops idle boxes), not a throwaway, its expiry still the idle
// one, not held, and not being stopped right now.
func idleRepo(in Instance, now time.Time) bool {
	exp, err := time.Parse(time.RFC3339, in.Config[jobrun.ExpiresKey])
	_, setup := jobrun.SetupOwner(in.Config)
	return !jobrun.IsService(in.Config) && in.Config[jobrun.ThrowawayKey] != "true" &&
		(in.Status == "Running" || in.Status == "Stopped") && err == nil &&
		!exp.After(now.Add(idleTTL+time.Minute)) && !mode.Held(in.Config, now).After(now) &&
		!setup.After(now) && !jobrun.DeleteReserved(in.Config, now) && !jobrun.IdleStopReserved(in.Config)
}

// spareBoxes is what a queued job short of room may delete, in the order it
// takes them: kept throwaways, then idle repo boxes. With w.mu held.
// A kept throwaway whose job ended under jobrun.PullGrace ago is left for its
// agent's box pull (#309), so an idle repo box can go before it, as in box's
// launch.
func (w *Watcher) spareBoxes(ins []Instance, now time.Time) []Instance {
	kept := slices.DeleteFunc(w.spareThrowaways(ins, now), func(in Instance) bool { return jobrun.JustEnded(in.Config, now) })
	return append(kept, w.idleRepoBoxes(ins, now)...)
}

// roomFor says what a job waits for with the given room, or "" when it can start.
func (w *Watcher) roomFor(it *queued, byName map[string]Instance, room dash.Room) string {
	if w.machine.Mode == dash.ModeMyPC {
		return dash.RefusedMyPC
	}
	// A box of a job whose start was cut short is the job's own, even a
	// throwaway: the next start reuses it.
	if in, ok := byName[it.Box]; ok && (!it.New || w.Queue.startMark(it) != nil) {
		if in.Name == w.idleStopping || jobrun.IdleStopReserved(in.Config) {
			return dash.RefusedFull
		}
		switch in.Status {
		case "Running":
			return ""
		case "Frozen":
			return dash.RefusedMyPC
		case "Stopped":
			// Incus already counts a stopped box against the caps, so starting
			// the repo's box takes no new room. A throwaway or GPU box waits.
			if !it.New && !mode.IsGPU(in.Config) {
				return ""
			}
		}
		return dash.RefusedFull
	}
	if _, ok := byName[it.Box]; ok {
		return dash.RefusedFull // a throwaway's name is taken; it waits for a fresh one
	}
	sz := it.sizeOf()
	switch {
	case room.Fits(sz.Name, sz.GPU) > 0:
		return ""
	case sz.GPU && gpuBoxes(w.lastIns) >= mode.GPUBoxes:
		return dash.RefusedGPUBusy // else the GPU can take one more, and a box this size has no room (#632)
	}
	return dash.RefusedFull
}

// holdsRoom says whether a job that waits because of why has waited long enough to get the next
// room (dash.QueueHold, #631). Only one that room alone can start holds it. The rest would keep
// boxes idle for nothing: a job in My PC, one waiting for the GPU while others have it, one Incus just
// refused (noRoomBackoff), one with a box already, and one too big for the caps even once every box
// that ends by itself is gone. A GPU job too big to fit beside another GPU box (two of the gpu size
// in Shared) waits for that box, which can train for hours, and holds nothing (#745). With w.mu held.
func (w *Watcher) holdsRoom(it *queued, why string, now time.Time, byName map[string]Instance) bool {
	if _, exists := byName[it.Box]; exists || now.Sub(it.QueuedAt) < dash.QueueHold || now.Before(w.noRoom[it.Job]) {
		return false
	}
	if why == "" {
		return true
	}
	if why != dash.RefusedFull {
		return false
	}
	var stay, gone []Instance
	for _, in := range w.lastIns {
		besideGPU := it.sizeOf().GPU && mode.IsGPU(in.Config) && in.Status != "Stopped"
		if besideGPU || jobrun.IsService(in.Config) || mode.Held(in.Config, now).After(now) {
			stay = append(stay, in)
		} else {
			gone = append(gone, in)
		}
	}
	proj := withoutDisk(w.lastProj, gone)
	_, _, room := allot(w.capsAfter(w.lastProj.Config, proj, stay), proj, stay)
	return w.roomFor(it, byName, room) == ""
}

// noRoomBackoff is how long a job waits after Incus refused its launch for
// room that boxd's own count said was there, or after a look in its box that
// couldn't tell whether it had run. Other jobs start meanwhile.
const noRoomBackoff = 30 * time.Second

// schedule runs at the end of each poll, with w.mu held. now is when the
// poll began: a start that finished after it ran on room this poll's data
// doesn't show yet, so nothing starts until the next poll.
func (w *Watcher) schedule(now time.Time, ins []Instance) {
	if w.Queue == nil {
		return
	}
	stale := w.startDone.After(now)
	byName := map[string]Instance{}
	for _, in := range ins {
		byName[in.Name] = in
	}
	running := map[string]int{}
	for _, j := range w.live {
		running[j.Agent.Session]++
	}
	var pick *queued
	held := false // a job nearer the front holds the room
	pos := 0
	for _, it := range w.Queue.list() {
		run := w.Queue.scriptRun(it)
		if run != nil && !stale && !w.Queue.isStarting(it) && w.settleRun(it, run, now, byName) {
			continue
		}
		if now.Sub(it.QueuedAt) > dash.QueueMaxAge && !w.Queue.isStarting(it) && run == nil {
			w.dropQueued(it, it.view, now, "waited over 24 hours")
			continue
		}
		pos++
		j := it.view
		j.Position, j.Why = pos, w.waitsFor(it, byName)
		if _, exists := byName[it.Box]; held && !exists && j.Why == "" {
			j.Why = dash.RefusedFull // its room is the holder's
		}
		j.Holding = !held && w.holdsRoom(it, j.Why, now, byName)
		held = held || j.Holding
		if w.Queue.isStarting(it) {
			j.Why = ""
		}
		if old, ok := w.qview[it.Job]; !ok || old.Position != j.Position || old.Why != j.Why || old.Holding != j.Holding {
			w.qview[it.Job] = j
			w.emit(dash.Event{Name: dash.EventJob, Data: j})
		}
		// A look needs no room and starts nothing, so it can run in My PC too.
		// Not on a frozen box: a script sent to it may still be waiting to run.
		st := byName[it.Box].Status
		look := run != nil && (st == "Running" || st == "Stopped")
		if (j.Why == "" || look) && w.starting == "" && !stale && !now.Before(w.noRoom[it.Job]) &&
			(pick == nil || running[j.Agent.Session] < running[pick.view.Agent.Session]) {
			pick = it
		}
	}
	if pick == nil || w.machine.Mode == "" && !w.machine.Reachable {
		return
	}
	w.starting = pick.Job
	w.Queue.setStarting(pick, true)
	if run := w.Queue.scriptRun(pick); run != nil {
		go w.lookQueued(pick, run)
		return
	}
	in, exists := byName[pick.Box]
	reuse := exists && (!pick.New || w.Queue.startMark(pick) != nil)
	sz := pick.sizeOf()
	if reuse {
		sz = mode.SizeOf(in.Config)
	}
	w.evicting = slices.Clone(pick.evict)
	go w.startQueued(pick, reuse, sz, w.evicting)
}

// settleRun takes a job whose script may have run off the queue when this poll
// already says enough, and says whether it did: a scan saw the job's files, or
// its box is gone or replaced, so nothing can say whether it ran and it is
// lost. Otherwise lookQueued looks in its box. With w.mu held.
func (w *Watcher) settleRun(it *queued, run *scriptRun, now time.Time, byName map[string]Instance) bool {
	if j, ok := w.jobByID(it.Box, it.ID); ok {
		w.leaveQueue(it, j)
		return true
	}
	if in, ok := byName[it.Box]; ok && run.on(in) {
		return false
	}
	// Its start is the cut-short one's, not its queued time: box tells the
	// agent of a lost job that never started that it didn't run, and the agent
	// may then run it again.
	j := it.startedView(run.at, it.sizeOf())
	j.BoxUID, j.Machine = run.uid, w.MachineID
	w.dropQueued(it, j, now, "its start was cut short and its box is gone, so it may have run")
	return true
}

// lookQueued looks in its box for a job whose script may have run. One that
// didn't run goes back to waiting, for a later poll to start.
func (w *Watcher) lookQueued(it *queued, run *scriptRun) {
	found, in, exit, err := w.startedInBox(context.Background(), it.Box, run)
	if err == nil && !found {
		err = w.Queue.markStarting(it, run.at)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.starting = ""
	w.Queue.setStarting(it, false)
	if err != nil {
		w.logf("boxd: queue: %s: can't tell yet whether it ran: %v", it.Job, err)
		w.noRoom[it.Job] = w.Now().UTC().Add(noRoomBackoff)
		return
	}
	if !found {
		return
	}
	w.logf("boxd: queue: %s had started before its start was cut short", it.Job)
	j := it.startedView(run.at, mode.SizeOf(in.Config))
	j.BoxUID, j.Machine = boxUID(in), w.MachineID
	w.leaveQueue(it, j)
	if _, ok := w.jobByID(it.Box, it.ID); ok {
		return // a scan saw it meanwhile
	}
	// From here it is like a job a scan saw: the next poll follows it, or
	// records it lost if its box is stopped.
	w.live[j.Key] = &j
	w.record(record{Type: recJobStart, At: j.StartedAt, Job: &j})
	w.emit(dash.Event{Name: dash.EventJob, Data: j})
	if exit != nil && in.Status == "Stopped" {
		// No scan reads a stopped box's exit code, so it is recorded here.
		before, now := j, w.Now().UTC()
		j.State, j.Exit, j.EndedAt = dash.JobDone, exit, &now
		w.settle(j.Key, &j, before)
	}
}

// startedInBox says whether the job's script ran: any of its files is in the
// box. It reads them through Incus's file API, which mounts a stopped box's
// disk (Exec needs a running box). An error means it can't tell. Otherwise in
// is the box, and exit the job's exit code if it ended there.
func (w *Watcher) startedInBox(ctx context.Context, box string, run *scriptRun) (found bool, in Instance, exit *int, err error) {
	ctx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	for _, ext := range []string{".log", ".pid", ".exit"} {
		b, _, err := w.Incus.FileRange(ctx, box, jobDir+"/"+run.job+ext, 0, 16)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, in, nil, fmt.Errorf("read its %s: %w", ext, err)
		}
		found = true
		if code, err := strconv.Atoi(strings.TrimSpace(string(b))); ext == ".exit" && err == nil {
			exit = &code
		}
	}
	// Incus also says not found when the box is gone, and another box may have
	// its name by now. schedule saw the script's box before these reads, so if
	// it is there after them, they read that box.
	ins, err := w.Incus.Instances(ctx)
	if err != nil {
		return false, in, nil, err
	}
	for _, in := range ins {
		if in.Name == box && run.on(in) {
			return found, in, exit, nil
		}
	}
	return false, in, nil, errors.New("its box went during the look")
}

// QueuedView is a waiting job with its place and wait, if it is waiting.
func (w *Watcher) QueuedView(job string) (dash.Job, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.Queue.get(job); !ok {
		j, ok := w.started[job]
		return j, ok
	}
	j, ok := w.qview[job]
	if !ok {
		it, _ := w.Queue.get(job)
		j = it.view
	}
	return j, true
}

// Queued lists the waiting jobs in order.
func (w *Watcher) Queued() []dash.Job {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.queuedJobs()
}

func (w *Watcher) queuedJobs() []dash.Job {
	out := []dash.Job{}
	if w.Queue == nil {
		return out
	}
	for i, it := range w.Queue.list() {
		j, ok := w.qview[it.Job]
		if !ok {
			j = it.view
			j.Position = i + 1
		}
		out = append(out, j)
	}
	return out
}

// AddQueued streams the bundle outside locks, then atomically checks queue
// capacity and repo-box origin conflicts against both w.lastIns and w.Queue
// before committing the job (#380).
func (w *Watcher) AddQueued(r dash.QueueRequest, body io.Reader, now time.Time) (*queued, error) {
	tmp, it, err := w.Queue.stageBundle(r, body, now)
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.init()
	if w.draining {
		os.Remove(tmp)
		return nil, errDraining
	}
	return w.Queue.commitStaged(it, tmp, w.lastIns, w.recentOrigin)
}

// Enqueued records a job just added and works out its place and wait.
func (w *Watcher) Enqueued(it *queued) dash.QueueReply {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.init()
	w.record(record{Type: recQueueAdd, At: it.QueuedAt, Job: &it.view})
	if _, ok := w.Queue.get(it.Job); !ok { // a poll started it already
		return dash.QueueReply{Job: it.Job, Key: it.view.Key, Position: 0}
	}
	byName := map[string]Instance{}
	for _, in := range w.lastIns {
		byName[in.Name] = in
	}
	list := w.Queue.list()
	j := it.view
	for i, o := range list {
		if o == it {
			j.Position = i + 1
		}
	}
	j.Why = w.waitsFor(it, byName)
	if _, exists := byName[it.Box]; !exists && j.Why == "" && w.roomHeld() {
		j.Why = dash.RefusedFull
	}
	w.qview[it.Job] = j
	w.emit(dash.Event{Name: dash.EventJob, Data: j})
	return dash.QueueReply{Job: it.Job, Key: j.Key, Position: j.Position, Why: j.Why}
}

// roomHeld says whether a waiting job holds the room, as of the last poll. With w.mu held.
func (w *Watcher) roomHeld() bool {
	for _, j := range w.qview {
		if j.Holding {
			return true
		}
	}
	return false
}

// CancelQueued drops a waiting job; false when it isn't waiting (or is
// being started right now, or a start cut short may have run it).
func (w *Watcher) CancelQueued(job, by string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	it, ok := w.Queue.get(job)
	if !ok || w.Queue.isStarting(it) || w.Queue.scriptRun(it) != nil {
		return false
	}
	w.Queue.Remove(job)
	delete(w.qview, job)
	w.record(record{Type: recQueueCancel, Job: &it.view, Control: &controlRec{Action: "cancel", Target: job, By: by}})
	w.emit(dash.Event{Name: dash.EventJobGone, Data: dash.JobGone{Key: it.view.Key}})
	return true
}

// FrontQueued moves a waiting job to the front.
func (w *Watcher) FrontQueued(job, by string) (dash.Job, bool) {
	if !w.Queue.Front(job) {
		return dash.Job{}, false
	}
	w.mu.Lock()
	w.record(record{Type: recControl, Control: &controlRec{Action: "front", Target: job, By: by}})
	jobs := w.queuedJobs()
	w.mu.Unlock()
	for _, j := range jobs {
		if j.Box+"."+j.ID == job {
			j.Position = 1 // the next poll announces the new order
			return j, true
		}
	}
	return dash.Job{}, false
}

// startedView is the job once a start that began at started has run it.
func (it *queued) startedView(started time.Time, sz mode.Size) dash.Job {
	j := it.view
	j.State, j.StartedAt, j.Why = dash.JobRunning, started, ""
	j.Size, j.GPU = sz.Name, sz.GPU
	j.Kind = dash.Classify(j.Command, j.GPU)
	j.Key = dash.JobKey(j.Box, j.ID, started)
	return j
}

// leaveQueue takes a job that started, as j, off the queue. With w.mu held.
func (w *Watcher) leaveQueue(it *queued, j dash.Job) {
	w.Queue.Remove(it.Job)
	delete(w.qview, it.Job)
	delete(w.noRoom, it.Job)
	w.record(record{Type: recQueueStart, At: j.StartedAt, Job: &j, Seconds: j.StartedAt.Sub(it.QueuedAt).Seconds()})
	// The job's key changes from its queued time to its start.
	w.emit(dash.Event{Name: dash.EventJobGone, Data: dash.JobGone{Key: it.view.Key}})
}

// dropQueued removes a job that boxd won't start, as j, lost: it.view for one
// that never ran, its startedView for one that may have. With w.mu held.
func (w *Watcher) dropQueued(it *queued, j dash.Job, now time.Time, why string) {
	w.Queue.Remove(it.Job)
	delete(w.qview, it.Job)
	delete(w.noRoom, it.Job)
	if j.Key != it.view.Key {
		w.emit(dash.Event{Name: dash.EventJobGone, Data: dash.JobGone{Key: it.view.Key}})
	}
	j.State, j.EndedAt, j.Why = dash.JobLost, &now, ""
	w.logf("boxd: queue: dropping %s: %s", it.Job, why)
	w.record(record{Type: recQueueDrop, At: now, Job: &j})
	w.record(record{Type: recJobEnd, At: now, Job: &j})
	w.emit(dash.Event{Name: dash.EventJob, Data: j})
}

// errNotIdle means the selected box is no longer safe to evict.
var errNotIdle = errors.New("no longer idle")

// stillIdle checks for running jobs, then reads the box again to verify its
// UID, status, expiry and hold before each delete attempt.
func (w *Watcher) stillIdle(ctx context.Context, in Instance) bool {
	noRunningJobs := false
	if in.Status == "Running" {
		out, err := w.Incus.Exec(ctx, in.Name, jobrun.RunningScript(workRoot))
		noRunningJobs = err == nil && strings.TrimSpace(string(out)) == ""
	}
	ins, err := w.Incus.Instances(ctx)
	if err != nil {
		return false
	}
	for _, current := range ins {
		if current.Name == in.Name {
			if boxUID(current) != boxUID(in) || (current.Status == "Running" && !noRunningJobs) {
				return false
			}
			if in.Config[jobrun.ThrowawayKey] == "true" {
				return keptThrowaway(current, w.Now())
			}
			if in.Config[jobrun.ThrowawayStopKey] == jobrun.ThrowawayStopped && current.Config[jobrun.ThrowawayStopKey] != jobrun.ThrowawayStopped {
				return false // being started again
			}
			return idleRepo(current, w.Now())
		}
	}
	return false
}

// startQueued starts a job and settles the queue after.
func (w *Watcher) startQueued(it *queued, reuse bool, sz mode.Size, evict []Instance) {
	ctx, cancel := context.WithTimeout(context.Background(), startTime)
	defer cancel()
	var err error
	for _, in := range evict {
		box, what := in.Name, "kept throwaway"
		if in.Config[jobrun.ThrowawayKey] != "true" {
			what = "idle box"
		}
		if in.Config[jobrun.ThrowawayKey] == "true" {
			var evicted bool
			evicted, err = w.evictThrowaway(ctx, box, boxUID(in), in.Config[jobrun.ThrowawayRepoKey] != "")
			if err == nil && !evicted {
				err = errNotIdle
			}
		} else {
			w.Logs.Wait(ctx, box) // as evictThrowaway does: its last job may have ended only now
			err = jobrun.RetryETag(ctx, func() error {
				if !w.stillIdle(ctx, in) {
					return errNotIdle
				}
				args := []string{"delete", box}
				if in.Status != "Stopped" { // one started since then is in use, and Incus refuses
					args = append(args, "--force")
				}
				_, err := w.Incus.CLI(ctx, "", args...)
				return err
			})
		}
		if errors.Is(err, errNotIdle) {
			err = fmt.Errorf("%w: %s is no longer idle", errNoRoom, box)
			break
		}
		if err != nil {
			err = fmt.Errorf("%w: deleting %s %s for room: %v", errNoRoom, what, box, err)
			break
		}
		w.logf("boxd: queue: deleted %s %s for %s's room", what, box, it.Job)
		w.record(record{Type: recControl, Control: &controlRec{Action: actionEvict, Target: box, By: it.Job}})
	}
	started := w.Now().UTC()
	if err == nil {
		err = w.Queue.markStarting(it, started)
	}
	if err == nil {
		err = w.startJob(ctx, it, reuse, sz, started)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.starting, w.evicting = "", nil
	w.startDone = w.Now().UTC()
	w.Queue.setStarting(it, false)
	switch {
	case errors.Is(err, errMayHaveRun):
		w.logf("boxd: queue: %s: %v; it waits for a look in its box", it.Job, err)
		w.noRoom[it.Job] = w.startDone.Add(noRoomBackoff)
	case errors.Is(err, errLeaseRanOut):
		w.logf("boxd: queue: %s: %v; it waits to be set up again", it.Job, err) // it waits on
		w.noRoom[it.Job] = w.startDone.Add(noRoomBackoff)
	case errors.Is(err, errNoRoom):
		w.logf("boxd: queue: %s: no room yet: %v", it.Job, err) // it waits on
		w.noRoom[it.Job] = w.startDone.Add(noRoomBackoff)
	case err != nil && w.machine.Mode == dash.ModeMyPC:
		// My PC froze the box mid-start: wait for it to end.
		w.logf("boxd: queue: %s: paused mid-start: %v", it.Job, err)
	case err != nil:
		w.dropQueued(it, it.view, w.Now().UTC(), err.Error())
	default:
		j := it.startedView(started, sz)
		if !it.New && it.OriginKey != "" {
			w.recentOrigin[it.Box] = it.OriginKey
		}
		// GET /api/queue/{job} until a scan sees it. A scan that saw it before this start returned
		// won't clear a later entry, which would keep its box busy for good (#600).
		if _, ok := w.jobByID(it.Box, it.ID); !ok {
			w.started[it.Job] = j
		}
		w.leaveQueue(it, j) // the next scan announces it running
	}
}

// startJob does what box run does once it has a box: launch one if needed,
// reserve setup, push the snapshot and metadata, and start it.
func (w *Watcher) startJob(ctx context.Context, it *queued, reuse bool, sz mode.Size, now time.Time) (err error) {
	began := time.Now() // the run's timing line (#255): box is from here to the upload
	box := it.Box
	dispatched := false
	// A repo box's reservation is a short lease, renewed while this start
	// sets up (#371), so the box can stop soon after its last job.
	setup := func(cfg map[string]string) (string, time.Time) {
		if it.New {
			return jobrun.SetupValue(it.Job, w.Now()), time.Time{}
		}
		return jobrun.Lease(cfg, it.Job, w.Now())
	}
	if !reuse {
		v, _ := setup(nil)
		extra := []string{"-c", jobrun.SetupKey + "=" + v}
		if !it.New && it.OriginKey != "" {
			extra = append(extra, "-c", jobrun.RepoOriginKey+"="+it.OriginKey)
		}
		flags, devices := jobrun.LaunchFlags(sz, now.Add(idleTTL), it.New, extra...)
		args := append([]string{"launch", "agent-base", box}, flags...)
		if _, err := w.Incus.CLI(ctx, devices, args...); err != nil {
			if jobrun.LimitRefusal.MatchString(err.Error()) {
				return fmt.Errorf("%w: %v", errNoRoom, err)
			}
			return fmt.Errorf("launch %s: %w", box, err)
		}
		if it.New {
			defer func() {
				if err != nil && !dispatched {
					w.delete(context.WithoutCancel(ctx), box)
				}
			}()
		}
	}
	// The repo's box may be stopped (idle cooling, or My PC's frozen-box
	// stop). The setup reservation fences a new stop before it is started.
	start, uid := false, ""
	originMismatch := false
	var until time.Time
	reserved, err := w.Incus.SetConfigIf(ctx, box, func(in Instance) map[string]string {
		originMismatch = false
		if it.originConflictsWith(in) {
			originMismatch = true
			return nil
		}
		start, uid = reuse && !it.New && in.Status == "Stopped" && !mode.IsGPU(in.Config), boxUID(in)
		if (in.Status != "Running" && !start) || jobrun.ThrowawayClaimed(in.Config, w.Now()) {
			return nil
		}
		var v string
		v, until = setup(in.Config)
		changes := map[string]string{
			jobrun.ExpiresKey: jobrun.ProtectedExpiry,
			jobrun.SetupKey:   v,
		}
		if in.Config[jobrun.ThrowawayStopKey] == jobrun.ThrowawayStopped {
			changes[jobrun.ThrowawayStopKey] = ""
		}
		return changes
	})
	if err != nil {
		return fmt.Errorf("reserve job setup: %w", err)
	}
	if originMismatch {
		return fmt.Errorf("box %s belongs to another repo", box)
	}
	if !reserved {
		dispatched = true // any competing reservation owns the box now
		return errNoRoom
	}
	var held *jobrun.Held
	stopLease := func() {}
	if !it.New {
		held = jobrun.NewHeld(until, 0)
		stopLease = jobrun.StartLease(ctx, held, leaseEvery, w.Now, func(ctx context.Context) (time.Time, error) {
			until, err := w.renewLease(ctx, box, uid, it.Job)
			if err != nil {
				w.logf("boxd: queue: %s: renewing its setup lease: %v", it.Job, err)
			}
			return until, err
		})
		defer stopLease()
	}
	if start {
		if _, err := w.Incus.CLI(ctx, "", "start", box); err != nil && !strings.Contains(strings.ToLower(err.Error()), "already running") {
			return fmt.Errorf("start %s: %w", box, err)
		}
	}
	remote := workRoot + "/.box/" + it.Job
	pushStart := time.Now()
	if _, err := w.Incus.CLI(ctx, "", "file", "push", "--create-dirs", w.Queue.BundlePath(it.Job), box+remote+".bundle"); err != nil {
		return fmt.Errorf("push the snapshot: %w", err)
	}
	how := "ready"
	switch {
	case !reuse:
		how = "new"
	case start:
		how = "started"
	case it.New:
		how = "reused"
	}
	setupTiming := dash.RunSetup{BoxMs: pushStart.Sub(began).Milliseconds(), Box: how, SyncMs: time.Since(pushStart).Milliseconds()}
	m := map[string]any{}
	if json.Unmarshal(it.Meta, &m) != nil || m == nil {
		m = map[string]any{} // check accepts objects only; a file from before may hold null
	}
	m["v"], m["queuedAt"], m["startedAt"] = 1, it.QueuedAt.Format(time.RFC3339), now.Format(time.RFC3339)
	m["size"], m["gpu"], m["setup"] = sz.Name, sz.GPU, setupTiming
	b, _ := json.Marshal(m)
	tmp := filepath.Join(w.Queue.dir, it.Job+".meta.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	defer os.Remove(tmp)
	if _, err := w.Incus.CLI(ctx, "", "file", "push", "--create-dirs", tmp, box+remote+".meta"); err != nil {
		return fmt.Errorf("push the .meta: %w", err)
	}
	payload := jobrun.Payload(it.Env, it.Command, time.Duration(it.Timeout)*time.Second)
	stopLease()
	if held != nil {
		// One last renewal also checks that the box is the one reserved,
		// for an upload too short for the renewals to have checked it.
		until, err := w.renewLease(ctx, box, uid, it.Job)
		switch {
		case errors.Is(err, jobrun.ErrLeaseLost):
			held.Lose()
		case err == nil:
			held.Renewed(until, w.Now())
		}
		if !held.Valid(w.Now()) {
			// The reaper may have stopped the box, or it may have been made
			// again under its name, so the upload may be gone. Nothing has run.
			if err == nil {
				err = fmt.Errorf("setting up %s took longer than its %s lease", box, jobrun.RepoLease)
			}
			return fmt.Errorf("%w: %v", errLeaseRanOut, err)
		}
	}
	if err := w.Queue.markScript(it, now, uid); err != nil {
		return fmt.Errorf("record the start: %w", err)
	}
	dispatched = true
	if _, err := w.Incus.CLI(ctx, "", "exec", box, "--", "bash", "-lc", jobrun.StartScript(workRoot, it.Job, it.Ref, it.Checkout, payload, jobrun.HistoryDir(it.HistoryKey), it.User, it.Keep)); err != nil {
		// The job may have started and only the wait for its PID or the
		// stream failed, as box run allows for: then it runs, and is ours.
		check, cancel := context.WithTimeout(context.WithoutCancel(ctx), execTimeout)
		defer cancel()
		if _, perr := w.Incus.Exec(check, box, "test -e "+remote+".pid -o -e "+remote+".exit"); perr != nil {
			return fmt.Errorf("%w: start: %w", errMayHaveRun, err)
		}
	}
	check, cancel := context.WithTimeout(context.WithoutCancel(ctx), execTimeout)
	defer cancel()
	if _, err := w.Incus.SetConfigIf(check, box, func(in Instance) map[string]string {
		owner, _ := jobrun.SetupOwner(in.Config)
		if owner != it.Job || mode.ProtectedDeadline(in.Config[jobrun.ExpiresKey]) {
			return nil
		}
		out, err := w.Incus.Exec(check, box, jobrun.RunningScript(workRoot))
		if err != nil || !slices.Contains(strings.Fields(string(out)), it.Job) {
			return nil
		}
		return map[string]string{jobrun.ExpiresKey: jobrun.ProtectedExpiry}
	}); err != nil {
		w.logf("boxd: check protection for %s: %v", it.Job, err)
	}
	return nil
}

// renewLease renews job's setup lease on box, if it is still the box with
// uid. Under the same name, a box made since doesn't hold the upload, so its
// lease isn't renewed and runs out: the start then runs nothing.
func (w *Watcher) renewLease(ctx context.Context, box, uid, job string) (time.Time, error) {
	var renewed time.Time
	ok, err := w.Incus.SetConfigIf(ctx, box, func(in Instance) map[string]string {
		if boxUID(in) != uid {
			return nil
		}
		var v string
		v, renewed = jobrun.Lease(in.Config, job, w.Now())
		return map[string]string{jobrun.SetupKey: v}
	})
	if err == nil && !ok {
		err = fmt.Errorf("%w: %s was deleted or replaced", jobrun.ErrLeaseLost, box)
	}
	return renewed, err
}

// reapEnded gives a box whose job has ended, with nothing else running
// there, box new's idle expiry, idleTTL. box shortens the expiry only when it
// reads a job's exit (markIdle), so a job nobody read (push false and no
// box_job, a watcher gone, a box run left detached) kept its 24h job expiry
// (#53). A throwaway gets jobrun.EndedKeep, as box gives it, so a launch
// short of room can take it (spareThrowaways, box's keptThrowaways): its exit
// and tail are in boxd's history, which box job reads once the box is gone
// (#90). A repo box gets idleTTL. A box whose expiry is still setup's
// protected one gets the reaper's check instead (reapNow).
// With w.mu held.
//
// Each try of the write (SetConfigIf) reads the box, then checks, as
// markIdle does, that no other job runs or is being started there, then
// writes with the box's ETag. A job that starts there sets its 24h after its
// PID file exists: before the check, the check sees it; after it, the write
// fails on its ETag and is decided again, or comes after ours and wins.
func (w *Watcher) reapEnded(j *dash.Job) {
	box, own := j.Box, j.Box+"."+j.ID
	job := *j
	if w.boxBusy(box, own) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, err := w.Incus.SetConfigIf(ctx, box, func(in Instance) map[string]string {
			now := w.Now().UTC()
			if in.Config[jobrun.ThrowawayRepoKey] != "" {
				if ranOnInstance(job, in) {
					return w.poolExpiryConfig(ctx, in, own, true)
				}
				return nil
			}
			until, ok := endedExpiry(in, job, now)
			if !ok || in.Status != "Running" || jobrun.ThrowawayClaimed(in.Config, now) {
				return nil
			}
			w.mu.Lock()
			busy := w.boxBusy(box, own)
			w.mu.Unlock()
			if busy {
				return nil
			}
			out, err := w.Incus.Exec(ctx, box, jobrun.RunningScript(workRoot))
			if err != nil {
				return nil
			}
			for _, name := range strings.Fields(string(out)) {
				if name != own {
					return nil // another job runs there
				}
			}
			return map[string]string{jobrun.ExpiresKey: until.Format(time.RFC3339)}
		})
		if err != nil {
			w.logf("boxd: after %s's job: %v", box, err)
		}
		if err := w.reapNow(ctx, job); err != nil {
			w.logf("boxd: reap %s now: %v", box, err)
		}
	}()
}

// reapNowTries is how many times reapNow runs the check while an Incus
// operation is open on the box: about 20s at the default 2s apart.
const reapNowTries = 10

// reapNow runs the reaper timer's check (reapInstance) on the box a job ended
// on, when its expiry is still setup's protected one (#266). Neither box's
// markIdle nor reapEnded's own write changes that expiry, so without this the
// box keeps it until the timer's next pass, up to a minute later, and box can't
// reuse it or count it as room meanwhile (#346). It takes the same evidence and
// conditional write as the timer, which stays the fallback; whichever writes
// second finds the expiry changed and leaves it.
//
// The check defers while any Incus operation is open on the box, and boxd's
// poll often sees a job end while box's follow exec (box run, box job, a push
// wait) is still open: up to ~10s for its digest. So that one case is tried
// again, reading the box afresh each time, for about 20s; after that it is
// left to the timer.
func (w *Watcher) reapNow(ctx context.Context, job dash.Job) error {
	wait := w.reapRetry
	if wait == 0 {
		wait = 2 * time.Second
	}
	for try := 1; ; try++ {
		ins, err := w.Incus.Instances(ctx)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(ins, func(in Instance) bool { return in.Name == job.Box })
		if i < 0 || !ranOnInstance(job, ins[i]) || !mode.ProtectedDeadline(ins[i].Config[jobrun.ExpiresKey]) {
			return nil
		}
		w.mu.Lock()
		busy := w.boxBusy(job.Box, job.Box+"."+job.ID)
		w.mu.Unlock()
		if busy {
			return nil
		}
		rctx, cancel := context.WithTimeout(ctx, jobrun.EvictTTL/2)
		err = w.reapInstance(rctx, ins[i], false)
		cancel()
		if !errors.Is(err, errIncusBusy) || try == reapNowTries {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// sweepEnded catches, once for each box, on the first poll that scans it
// running (a box frozen when boxd starts waits for its thaw), the reapEnded
// that settle missed: a box whose jobs had all ended in boxd's history (the scan skipped
// every one), with none of them live, whose expiry is still its last job's
// own 24h. A boxd restarted while the job ended, or before reapEnded's write,
// left a throwaway that 24h (#156). An expiry shortened already, or extended
// from the page since, is no longer the job's, so the sweep leaves it;
// reapEnded does the rest as it would. Once, so a late extend that lands
// near the job's 24h isn't undone. With w.mu held.
func (w *Watcher) sweepEnded(now time.Time, ins []Instance, scans map[string][]scanned) {
	seen := make(map[string]bool, len(ins))
	for _, in := range ins {
		key := in.Name + "@" + in.CreatedAt.UTC().Format(time.RFC3339Nano)
		jobs, scanned := scans[in.Name]
		if w.swept[key] {
			seen[key] = true
			continue
		}
		if in.Status != "Running" || !scanned {
			continue // swept once it is
		}
		seen[key] = true
		if len(jobs) == 0 || w.boxBusy(in.Name, "") {
			continue
		}
		ended := true
		for _, s := range jobs {
			if !s.Skipped || s.State == "running" || s.State == "starting" {
				ended = false // one boxd hasn't recorded as ended goes through settle
				break
			}
		}
		if !ended {
			continue
		}
		last, ok := w.Hist.LastEnded(in)
		if !ok {
			continue
		}
		cur, err := time.Parse(time.RFC3339, in.Config[jobrun.ExpiresKey])
		if err != nil || cur.Before(last.StartedAt.Add(jobTTL-jobExpirySlack)) {
			continue // not the job's 24h: shortened already, or extended from the page since
		}
		if _, ok := endedExpiry(in, last, now); ok {
			w.reapEnded(&last)
		}
	}
	w.swept = seen
}

// boxBusy says whether a job other than own runs, or is being started, in
// box, as far as boxd knows. With w.mu held.
func (w *Watcher) boxBusy(box, own string) bool {
	if w.Queue != nil {
		for _, j := range w.Queue.StartingFor(box) {
			if j.Box+"."+j.ID != own {
				return true
			}
		}
	}
	for _, o := range w.live {
		if o.Box == box && o.Box+"."+o.ID != own {
			return true
		}
	}
	if b, _, _ := strings.Cut(w.starting, "."); w.starting != "" && b == box && w.starting != own {
		return true
	}
	for name, sj := range w.started {
		if sj.Box == box && name != own {
			return true
		}
	}
	return false
}

// jobExpirySlack is how far past its start plus jobTTL a job's own expiry
// may be: box run sets it a few seconds after the job's ID, and again once
// the job runs.
const jobExpirySlack = 10 * time.Minute

// endedExpiry is the expiry a box gets once the job that started at started
// has ended, and whether to write it: only to shorten an expiry no later
// than that job's own (a later job's 24h, or one set by hand, is left alone),
// on the job's box (ranOnInstance), and never past its hold (mode.Held).
func endedExpiry(in Instance, j dash.Job, now time.Time) (time.Time, bool) {
	started := j.StartedAt
	if !ranOnInstance(j, in) {
		return time.Time{}, false
	}
	cur, err := time.Parse(time.RFC3339, in.Config[jobrun.ExpiresKey])
	if err != nil || cur.After(started.Add(jobTTL+jobExpirySlack)) {
		return time.Time{}, false // not this job's expiry: a later job's, or set by hand
	}
	ttl := idleTTL
	if in.Config[jobrun.ThrowawayKey] == "true" {
		ttl = jobrun.EndedKeep // its result is in boxd's history too
	}
	until := mode.Held(in.Config, now.Add(ttl).Truncate(time.Second))
	if !cur.After(until) {
		return time.Time{}, false // already as short: box read the exit, or an extend
	}
	return until, true
}
