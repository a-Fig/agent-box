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
// waiting job waits for, and starts at most one (docs/queue.md): when a
// local waiting job holds the next room (moved to front, or passed by at
// least its own CPUs), no other new box starts ahead of it; otherwise any
// job whose turn has come in the fleet's queue goes first (tickets.go),
// followed by local jobs in turn order (moved to front, earned hold, then
// oldest job of the session with the fewest running). A start launches or
// reuses the box and starts the job as box run does (internal/jobrun), so
// it then looks like any other job.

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

// errBoxReplaced is a start whose repo box was deleted or made again under its
// name during setup: the job stays queued and is set up again.
var errBoxReplaced = errors.New("its box was replaced during setup")

// HostConfig is Machine.Config: the size table and the expiry constants, and whether this host
// has a GPU for a GPU box.
func HostConfig(gpu bool) dash.Config {
	c := dash.Config{GPU: gpu, IdleExpiry: int(idleTTL / time.Second),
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
	return w.waitsForState(it, byName, w.lastProj, w.lastIns, true)
}

func (w *Watcher) waitsForState(it *queued, byName map[string]Instance, baseProj Project, baseIns []Instance, setEvict bool) string {
	if setEvict {
		it.evict = nil
	}
	// Room is judged under the caps the enforcer is about to set, not the ones it has yet to
	// lower: a box reaped or removed after a switch to Shared would otherwise be replaced under
	// Full's cap before the tray's next tick (#597).
	_, _, room := allot(w.capsAfter(baseProj.Config, baseProj, baseIns), baseProj, baseIns)
	why := w.roomForIns(it, byName, room, baseIns)
	if why != dash.RefusedFull && why != dash.RefusedGPUBusy {
		return why
	}
	fits := func(gone []Instance) bool {
		rest := slices.DeleteFunc(slices.Clone(baseIns), func(in Instance) bool {
			return slices.ContainsFunc(gone, func(g Instance) bool { return g.Name == in.Name })
		})
		proj := withoutDisk(baseProj, gone)
		_, _, room := allot(w.capsAfter(baseProj.Config, proj, rest), proj, rest)
		return w.roomForIns(it, byName, room, rest) == ""
	}
	spare := w.spareBoxes(baseIns, w.Now().UTC())
	for k := 1; k <= len(spare); k++ {
		if !fits(spare[:k]) {
			continue
		}
		if setEvict {
			// The last one made room. Of those before it, keep each the job can start without: one
			// waiting only for the GPU needs no CPU box gone (#751).
			it.evict = slices.Clone(spare[:k])
			for i := k - 2; i >= 0; i-- {
				if less := slices.Delete(slices.Clone(it.evict), i, i+1); fits(less) {
					it.evict = less
				}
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
// (jobrun.EndedKeep, from reapInstance) with nothing running in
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
// It may be a throwaway boxd stopped for idling: the client starts what it claims.
func (w *Watcher) claimThrowaway(ctx context.Context, box, repoKey, size, job string) (bool, error) {
	return w.reserveThrowaway(ctx, box, job, func(in Instance) bool {
		return claimable(in, w.Now()) && in.Config[jobrun.ThrowawayRepoKey] == repoKey &&
			mode.SizeOf(in.Config).Label() == size
	})
}

func claimable(in Instance, now time.Time) bool {
	expires, _ := time.Parse(time.RFC3339, in.Config[jobrun.ExpiresKey])
	cooled := in.Status == "Stopped" && in.Config[jobrun.ThrowawayStopKey] == jobrun.ThrowawayStopped
	return (in.Status == "Running" || cooled) && in.Config[jobrun.ThrowawayRepoKey] != "" && expires.After(now.Add(controlTimeout))
}

// A run and an eviction compete for the same Incus reservation. An eviction's
// has an empty owner, which evictThrowaway checks before it deletes.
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

// idleRepoBoxes lists the repo boxes (not throwaways) idle since their last
// job, the longest idle first, for a queued job short of room (#187), as box's
// launch takes them. A repo box is a cache: deleting it costs the repo's next
// run a fresh checkout and a cold build cache. Idle is what spareThrowaways
// checks: running or stopped, no job running or being started there (boxBusy),
// one ended in boxd's history on this very box (its UID: EndedHere) or a mark
// that says it was stopped for idling (a cloud session's machine runs no jobs,
// #675), and an expiry still the idle one set when its last job ended
// (idleTTL), not a later job's protected one. Never a held one (mode.Held):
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
	return w.roomForIns(it, byName, room, w.lastIns)
}

func (w *Watcher) roomForIns(it *queued, byName map[string]Instance, room dash.Room, ins []Instance) string {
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
	case sz.GPU && gpuBoxes(ins) >= mode.GPUBoxes:
		return dash.RefusedGPUBusy // else the GPU can take one more, and a box this size has no room (#632)
	}
	return dash.RefusedFull
}

// smallerSize reports whether a takes strictly less CPU or memory than b, and no more of either.
func smallerSize(a, b mode.Size) bool {
	am, _ := mode.ParseBytes(a.Memory)
	bm, _ := mode.ParseBytes(b.Memory)
	return a.CPUs > 0 && a.CPUs <= b.CPUs && am <= bm && (a.CPUs < b.CPUs || am < bm)
}

// canHoldRoom says whether room alone can start a waiting job (so holding the next room won't
// leave boxes idle for nothing): not a job in My PC, one waiting for the GPU while others have it,
// one Incus just refused (noRoomBackoff), one with a box already, or one too big for the caps even
// once every box that ends by itself is gone. A GPU job too big to fit beside another GPU box (two
// of the gpu size in Shared) waits for that box, which can train for hours, and holds nothing
// (#745). With w.mu held.
func (w *Watcher) canHoldRoom(it *queued, why string, now time.Time, byName map[string]Instance) bool {
	if _, exists := byName[it.Box]; exists || now.Before(w.noRoom[it.Job]) {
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

// joinedBefore reports whether a joined the queue earlier than b, independent of Front reordering.
func joinedBefore(a, b *queued) bool {
	if !a.QueuedAt.Equal(b.QueuedAt) {
		return a.QueuedAt.Before(b.QueuedAt)
	}
	if a.JoinOrder != 0 && b.JoinOrder != 0 && a.JoinOrder != b.JoinOrder {
		return a.JoinOrder < b.JoinOrder
	}
	if a.Order != b.Order {
		return a.Order < b.Order
	}
	return a.Job < b.Job
}

// withBox returns a copy of proj/ins with gone removed and a synthetic running box for pick added.
func (w *Watcher) withBox(pick *queued, sz mode.Size) (Project, []Instance, map[string]Instance) {
	rest := slices.DeleteFunc(slices.Clone(w.lastIns), func(in Instance) bool {
		return slices.ContainsFunc(pick.evict, func(g Instance) bool { return g.Name == in.Name })
	})
	cfg := map[string]string{mode.SizeKey: sz.Name, "limits.cpu": strconv.Itoa(sz.CPUs), "limits.memory": sz.Memory}
	if sz.GPU {
		cfg[mode.GPUKey] = "true"
	}
	rest = append(rest, Instance{Name: pick.Box, Status: "Running", Config: cfg})
	proj := withoutDisk(w.lastProj, pick.evict)
	if d, ok := proj.Resources["disk"]; ok && d.Usage >= 0 {
		if b, ok := mode.ParseBytes(sz.Disk); ok {
			d.Usage += b
			proj.Resources = maps.Clone(proj.Resources)
			proj.Resources["disk"] = d
		}
	}
	byName := make(map[string]Instance, len(rest))
	for _, in := range rest {
		byName[in.Name] = in
	}
	return proj, rest, byName
}

// creditDirectBox credits waiting jobs passed by a smaller box launched outside boxd's queue
// (for example, a direct run while no hold was active), at most one job per session. With w.mu held.
func (w *Watcher) creditDirectBox(now time.Time, in Instance) {
	if w.Queue == nil || unsetTime(in.CreatedAt) {
		return
	}
	sz := mode.SizeOf(in.Config)
	if sz.CPUs <= 0 {
		return
	}
	byName := map[string]Instance{}
	for _, x := range w.lastIns {
		byName[x.Name] = x
	}
	items := w.Queue.list()
	slices.SortFunc(items, func(a, b *queued) int {
		if joinedBefore(a, b) {
			return -1
		}
		if joinedBefore(b, a) {
			return 1
		}
		return 0
	})
	creditedSession := map[string]bool{}
	var passed []string
	for _, it := range items {
		if w.inFleetLine(it) || in.CreatedAt.Before(it.QueuedAt) || !smallerSize(sz, it.sizeOf()) {
			continue
		}
		if _, exists := byName[it.Box]; exists {
			continue
		}
		if w.waitsForState(it, byName, w.lastProj, w.lastIns, false) != dash.RefusedFull || !w.canHoldRoom(it, dash.RefusedFull, now, byName) {
			continue
		}
		sess := it.view.Agent.Session
		if creditedSession[sess] {
			continue
		}
		creditedSession[sess] = true
		if w.Queue.passedCPUs(it) >= it.sizeOf().CPUs {
			continue
		}
		passed = append(passed, it.Job)
	}
	w.Queue.AddPassed(passed, sz.CPUs)
}

// noRoomBackoff is how long a job waits after Incus refused its launch for
// room that boxd's own count said was there, or after a look in its box that
// couldn't tell whether it had run. Other jobs start meanwhile.
const noRoomBackoff = 30 * time.Second

type queueItemState struct {
	it      *queued
	run     *scriptRun
	fleet   bool
	rawWhy  string
	canHold bool
	front   *time.Time
	earned  bool
	rank    int
	idx     int
}

// orderQueue computes each waiting job's scheduling state and sorts items into turn order: moved to
// front (last moved first), then jobs that earned a hold by being passed by at least their own CPUs
// (oldest first), then the oldest job of the session with the fewest running (#847). With w.mu held.
func (w *Watcher) orderQueue(items []*queued, now time.Time, byName map[string]Instance) []queueItemState {
	running := map[string]int{}
	for _, j := range w.live {
		running[j.Agent.Session]++
	}
	out := make([]queueItemState, 0, len(items))
	for _, it := range items {
		fleet := w.inFleetLine(it)
		rawWhy := w.waitsFor(it, byName)
		canHold := !fleet && w.canHoldRoom(it, rawWhy, now, byName)
		var front *time.Time
		if !fleet {
			front = w.Queue.frontAt(it)
		}
		sz := it.sizeOf()
		earned := canHold && sz.CPUs > 0 && w.Queue.passedCPUs(it) >= sz.CPUs
		rk := 2
		switch {
		case front != nil:
			rk = 0
		case earned:
			rk = 1
		}
		out = append(out, queueItemState{it: it, run: w.Queue.scriptRun(it), fleet: fleet, rawWhy: rawWhy, canHold: canHold, front: front, earned: earned, rank: rk, idx: len(out)})
	}
	slices.SortFunc(out, func(a, b queueItemState) int {
		if a.rank != b.rank {
			return a.rank - b.rank
		}
		if a.rank == 0 {
			if c := b.front.Compare(*a.front); c != 0 {
				return c
			}
		}
		if a.rank == 2 {
			if ra, rb := running[a.it.view.Agent.Session], running[b.it.view.Agent.Session]; ra != rb {
				return ra - rb
			}
		}
		return a.idx - b.idx
	})
	return out
}

// schedule runs at the end of each poll, with w.mu held. now is when the
// poll began: a start that finished after it ran on room this poll's data
// doesn't show yet, so nothing starts until the next poll.
func (w *Watcher) schedule(now time.Time, ins []Instance) {
	stale := w.startDone.After(now)
	byName := map[string]Instance{}
	for _, in := range ins {
		byName[in.Name] = in
	}
	var keep []*queued
	for _, it := range w.Queue.list() {
		run := w.Queue.scriptRun(it)
		if run != nil && !stale && !w.Queue.isStarting(it) && w.settleRun(it, run, now, byName) {
			continue
		}
		if now.Sub(it.QueuedAt) > dash.QueueMaxAge && !w.Queue.isStarting(it) && run == nil {
			w.dropQueued(it, it.view, now, "waited over 24 hours")
			continue
		}
		keep = append(keep, it)
	}
	active := w.orderQueue(keep, now, byName)
	var pick *queued
	pickFleet := false // the fleet's queue gave pick its turn, so it goes before this queue's own
	held := false      // a job nearer the front holds the room
	pos := 0
	for _, s := range active {
		it := s.it
		j := it.view
		j.Why = s.rawWhy
		if !s.fleet {
			pos++
			j.Position = pos
		}
		_, exists := byName[it.Box]
		if held && !exists && j.Why == "" {
			j.Why = dash.RefusedFull // its room is the holder's
		}
		if s.fleet {
			j.Position, j.Why = w.fleetPlace(it, j.Why)
		}
		j.Holding = !held && !s.fleet && s.canHold && (s.front != nil || s.earned)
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
		look := s.run != nil && (st == "Running" || st == "Stopped")
		if (j.Why == "" || look) && w.starting == "" && !stale && !now.Before(w.noRoom[it.Job]) &&
			(pick == nil || s.fleet && !pickFleet) {
			pick, pickFleet = it, s.fleet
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
	if !reuse {
		// Credit older waiting jobs (wherever they sorted in fair order) that need strictly more
		// and are blocked only by room once pick takes its box, at most one per session (#847).
		afterProj, afterIns, afterByName := w.withBox(pick, sz)
		cands := slices.Clone(active)
		slices.SortFunc(cands, func(a, b queueItemState) int {
			if joinedBefore(a.it, b.it) {
				return -1
			}
			if joinedBefore(b.it, a.it) {
				return 1
			}
			return 0
		})
		creditedSession := map[string]bool{}
		var passing []string
		for _, s := range cands {
			if s.it == pick || s.fleet || !joinedBefore(s.it, pick) || !s.canHold || !smallerSize(sz, s.it.sizeOf()) {
				continue
			}
			if _, ok := byName[s.it.Box]; ok {
				continue
			}
			if s.rawWhy != dash.RefusedFull && w.waitsForState(s.it, afterByName, afterProj, afterIns, false) != dash.RefusedFull {
				continue
			}
			sess := s.it.view.Agent.Session
			if creditedSession[sess] {
				continue
			}
			creditedSession[sess] = true
			if s.earned {
				continue
			}
			passing = append(passing, s.it.Job)
		}
		w.Queue.SetPassing(pick, passing, sz.CPUs)
		w.queueBoxes[pick.Box] = true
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
		// Keep Passing: the box may still exist and be reused on retry; a fresh launch overwrites it.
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

// queuedJobs lists the waiting jobs in order. With w.mu held.
func (w *Watcher) queuedJobs() []dash.Job {
	out := []dash.Job{}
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
	if w.drainUntil.After(w.Now()) {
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
	j := it.view
	for _, s := range w.orderQueue(w.Queue.list(), w.Now().UTC(), byName) {
		if !s.fleet {
			j.Position++
		}
		if s.it == it {
			break
		}
	}
	j.Why = w.waitsFor(it, byName)
	if _, exists := byName[it.Box]; !exists && j.Why == "" && w.roomHeld() {
		j.Why = dash.RefusedFull
	}
	if w.inFleetLine(it) {
		j.Position, j.Why = w.fleetPlace(it, j.Why)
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
	w.cancelQueued(it, by)
	return true
}

// cancelQueued drops it as cancelled. With w.mu held.
func (w *Watcher) cancelQueued(it *queued, by string) {
	w.Queue.Remove(it.Job)
	delete(w.qview, it.Job)
	delete(w.noRoom, it.Job)
	w.endTicket(it.Ticket)
	w.record(record{Type: recQueueCancel, Job: &it.view, Control: &controlRec{Action: "cancel", Target: it.Job, By: by}})
	w.emit(dash.Event{Name: dash.EventJobGone, Data: dash.JobGone{Key: it.view.Key}})
}

// FrontQueued moves a waiting job to the front.
func (w *Watcher) FrontQueued(job, by string) (dash.Job, bool) {
	if !w.Queue.Front(job, w.Now()) {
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

// leaveQueue takes a job that started, as j, off the queue, crediting any waiting jobs it passed.
// With w.mu held.
func (w *Watcher) leaveQueue(it *queued, j dash.Job) {
	passing, cpus := w.Queue.passing(it)
	w.Queue.AddPassed(passing, cpus)
	w.Queue.Remove(it.Job)
	delete(w.qview, it.Job)
	delete(w.noRoom, it.Job)
	if w.turns[it.Ticket].confirmed {
		delete(w.turns, it.Ticket) // settle ends the ticket with the run
	} else {
		w.endTicket(it.Ticket) // the controller may still think it waits
	}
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
	w.endTicket(it.Ticket)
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

// stillIdle checks a repo box for running jobs, then reads it again to verify
// its UID, status, expiry and hold before each delete attempt.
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
		box, what := in.Name, "idle box"
		if in.Config[jobrun.ThrowawayKey] == "true" {
			what = "kept throwaway"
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
	case errors.Is(err, errBoxReplaced):
		delete(w.queueBoxes, it.Box)
		w.Queue.SetPassing(it, nil, 0)
		w.logf("boxd: queue: %s: %v; it waits to be set up again", it.Job, err) // it waits on
		w.noRoom[it.Job] = w.startDone.Add(noRoomBackoff)
	case errors.Is(err, errNoRoom):
		delete(w.queueBoxes, it.Box)
		w.Queue.SetPassing(it, nil, 0)
		w.logf("boxd: queue: %s: no room yet: %v", it.Job, err) // it waits on
		w.noRoom[it.Job] = w.startDone.Add(noRoomBackoff)
	case err != nil && w.machine.Mode == dash.ModeMyPC:
		// My PC froze the box mid-start: wait for it to end.
		w.logf("boxd: queue: %s: paused mid-start: %v", it.Job, err)
	case err != nil:
		delete(w.queueBoxes, it.Box)
		w.Queue.SetPassing(it, nil, 0)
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
	if !reuse {
		extra := []string{"-c", jobrun.SetupKey + "=" + jobrun.SetupValue(it.Job, w.Now())}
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
	var others time.Time // the end of another run's reservation this one takes over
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
		others = jobrun.OtherSetup(in.Config, it.Job, others)
		changes := map[string]string{
			jobrun.ExpiresKey: jobrun.ProtectedExpiry,
			jobrun.SetupKey:   jobrun.SetupValue(it.Job, w.Now()),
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
	if start {
		if _, err := w.Incus.CLI(ctx, "", "start", box); err != nil && !strings.Contains(strings.ToLower(err.Error()), "already running") {
			return fmt.Errorf("start %s: %w", box, err)
		}
	}
	remote := workRoot + "/.box/" + it.Job
	pushStart := time.Now()
	if _, err := w.Incus.CLI(ctx, "", "file", "push", "--create-dirs", w.Queue.bundle(it.Job), box+remote+".bundle"); err != nil {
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
	if it.Ticket != "" {
		m["ticket"] = it.Ticket
	}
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
	if !it.New {
		// A box made again under its name doesn't hold the upload. Nothing has run.
		same := false
		if _, err := w.Incus.SetConfigIf(ctx, box, func(in Instance) map[string]string {
			same = boxUID(in) == uid
			return nil
		}); err == nil && !same {
			return fmt.Errorf("%w: %s", errBoxReplaced, box)
		}
	}
	if err := w.startTurn(ctx, it); err != nil {
		return err
	}
	if err := w.Queue.markScript(it, now, uid); err != nil {
		return fmt.Errorf("record the start: %w", err)
	}
	dispatched = true
	if _, err := w.Incus.CLI(ctx, "", "exec", box, "--", "bash", "-lc", jobrun.StartScript(workRoot, it.Job, it.Ref, it.Checkout, payload, jobrun.HistoryDir(it.HistoryKey), it.User, it.Keep, keepFor(it.Meta))); err != nil {
		// The job may have started and only the wait for its PID or the
		// stream failed, as box run allows for: then it runs, and is ours.
		check, cancel := context.WithTimeout(context.WithoutCancel(ctx), execTimeout)
		defer cancel()
		if _, perr := w.Incus.Exec(check, box, "test -e "+remote+".pid -o -e "+remote+".exit"); perr != nil {
			return fmt.Errorf("%w: start: %w", errMayHaveRun, err)
		}
	}
	if !it.New {
		w.endSetup(ctx, box, it.Job, others)
	}
	return nil
}

// endSetup ends job's reservation on a repo box once the job has started, so
// the box can stop soon after its last job (#371). It leaves others, the end
// of a reservation job took over, and a box another run has reserved since.
func (w *Watcher) endSetup(ctx context.Context, box, job string, others time.Time) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), execTimeout)
	defer cancel()
	if _, err := w.Incus.SetConfigIf(ctx, box, func(in Instance) map[string]string {
		if owner, _ := jobrun.SetupOwner(in.Config); owner != job {
			return nil
		}
		return map[string]string{jobrun.SetupKey: jobrun.SetupUntil(job, others)}
	}); err != nil {
		w.logf("boxd: queue: %s: ending its setup reservation: %v", job, err)
	}
}

// reapEnded runs the reaper's check on a box whose job has ended (reapNow),
// unless another job runs or is being started there. With w.mu held.
func (w *Watcher) reapEnded(j *dash.Job) {
	job := *j
	if w.boxBusy(job.Box, job.Box+"."+job.ID) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := w.reapNow(ctx, job); err != nil {
			w.logf("boxd: reap %s now: %v", job.Box, err)
		}
	}()
}

// reapNowTries is how many times reapNow runs the check while an Incus
// operation is open on the box: about 20s at the default 2s apart.
const reapNowTries = 10

// reapNow runs the reaper timer's check (reapInstance) on the box a job ended
// on, when its expiry is still setup's protected one (#266). Without this the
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
