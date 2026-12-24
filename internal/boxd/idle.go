package boxd

import (
	"context"
	"crypto/rand"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

type idleBox struct {
	in  Instance
	job dash.Job
}

// A timed-out request can still have reached Incus. Give it time to appear
// in the operation list before treating an unchanged Running state as failed.
const idleStopSettleAfter = time.Minute

// idleStopAfter is how long a box runs with no job before boxd stops it.
// Starting it again costs the next run a few seconds; staying up costs the
// PC the box's whole memory and CPUs for as long as it idles (2026-11-30: idle
// boxes held 29 CPU-hours and 29 GiB-hours over one range).
//
// A throwaway whose job's files boxd has saved, or whose job was cancelled, doesn't wait: nothing
// needs it running, and a reuse starts it.
const idleStopAfter = 3 * time.Minute

// coolIdleBoxes runs between polls, outside the watcher lock. It stops one
// box per pass, the longest idle first. Expiry, checkout, caches and logs
// stay as they were; the next run on the box starts it.
func (w *Watcher) coolIdleBoxes(ctx context.Context) {
	w.reconcileIdleStops(ctx)
	w.mu.Lock()
	if !w.machine.Reachable || (w.machine.Mode != string(mode.Shared) && w.machine.Mode != string(mode.Full)) {
		w.mu.Unlock()
		return
	}
	now := w.Now()
	var idle []idleBox
	for _, in := range w.lastIns {
		if !w.boxBusy(in.Name, "") && !jobrun.ThrowawayClaimed(in.Config, now) {
			if j, ok := w.idleStopJob(in, now); ok {
				idle = append(idle, idleBox{in: in, job: j})
			}
		}
	}
	w.mu.Unlock()
	maps.DeleteFunc(w.idleSkips, func(box, _ string) bool {
		return !slices.ContainsFunc(idle, func(c idleBox) bool { return c.in.Name == box })
	})

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	slices.SortFunc(idle, func(a, b idleBox) int {
		if n := a.job.EndedAt.Compare(*b.job.EndedAt); n != 0 {
			return n
		}
		return strings.Compare(a.in.Name, b.in.Name)
	})
	for _, candidate := range idle {
		if ctx.Err() != nil || w.stopIdleBox(ctx, candidate) {
			return
		}
	}
}

func (w *Watcher) reconcileIdleStops(ctx context.Context) {
	w.mu.Lock()
	instances, stopping, reachable := w.lastIns, w.idleStopping, w.machine.Reachable
	w.mu.Unlock()
	if !reachable {
		return
	}
	look, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	for _, in := range instances {
		if in.Name != stopping && jobrun.IdleStopReserved(in.Config) {
			w.finishIdleStop(look, in, in.Config[jobrun.ThrowawayStopKey], false)
		}
	}
}

func (w *Watcher) idleStopJob(in Instance, now time.Time) (dash.Job, bool) {
	_, known := mode.LookupSize(in.Config[mode.SizeKey])
	if in.Status != "Running" || !validBoxName.MatchString(in.Name) || !known || mode.IsGPU(in.Config) || !idleExpiry(in, now) {
		return dash.Job{}, false
	}
	j, ok := w.finishedIdleJob(in)
	after := idleStopAfter
	if in.Config[jobrun.ThrowawayKey] == "true" && jobrun.FilesSaved(in.Config) {
		after = 0
	}
	if !ok || now.Before(j.EndedAt.Add(after)) {
		return dash.Job{}, false
	}
	return j, true
}

// idleExpiry says whether in's expiry is still the one its last job's end
// gave it (jobrun.EndedKeep for a throwaway, idleTTL for a repo box), so no
// job runs or is being set up there. A hold may
// stand in for that expiry: it keeps a box from being deleted, not running.
//
// A throwaway's launch reserves setup for SetupTTL, which can outlast its job. Once that job's
// files are saved the job has ended, so its own reservation protects nothing (#640). A repo box's
// can still stand for another run's upload (jobrun.Lease keeps the later end).
func idleExpiry(in Instance, now time.Time) bool {
	exp, err := time.Parse(time.RFC3339, in.Config[jobrun.ExpiresKey])
	ttl := idleTTL
	if in.Config[jobrun.ThrowawayKey] == "true" {
		ttl = jobrun.EndedKeep
	}
	_, setup := jobrun.SetupOwner(in.Config)
	reserved := setup.After(now) && !(in.Config[jobrun.ThrowawayKey] == "true" && jobrun.FilesSaved(in.Config))
	return !jobrun.IsService(in.Config) && err == nil && exp.After(now) && !exp.After(mode.Held(in.Config, now.Add(ttl+time.Minute))) &&
		!reserved
}

// finishedIdleJob is the last job on in, once it has ended. A lost one counts
// too: idleStopScript checks in the box that nothing of it still runs.
func (w *Watcher) finishedIdleJob(in Instance) (dash.Job, bool) {
	if w.Hist == nil || (in.Config["volatile.uuid"] == "" && unsetTime(in.CreatedAt)) {
		return dash.Job{}, false
	}
	j, found := w.Hist.LastEnded(in)
	return j, found && (j.State == dash.JobLost || j.Exit != nil) && j.EndedAt != nil &&
		j.BoxUID != "" && ranOnInstance(j, in) && validJob.MatchString(j.Box+"."+j.ID)
}

// stopIdleBox says whether it issued a stop, even if the outcome is
// ambiguous. The persistent reservation fences claims and pressure eviction
// until boxd sees a definitive outcome on the original instance.
func (w *Watcher) stopIdleBox(ctx context.Context, c idleBox) bool {
	box := c.in.Name
	w.mu.Lock()
	// A box finishes, and the poll that sees it picks it both for a waiting job's room and for this
	// stop. The stop's reservation would refuse the job, which then lost its turn (#644).
	evicting := slices.ContainsFunc(w.evicting, func(in Instance) bool { return in.Name == box })
	if w.idleStopping != "" || evicting || w.deleting[box] || w.boxBusy(box, "") {
		w.mu.Unlock()
		return false
	}
	w.idleStopping = box
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.idleStopping = ""
		w.mu.Unlock()
	}()

	token := boxUID(c.in) + " " + w.Now().UTC().Format(time.RFC3339Nano) + " " + rand.Text()
	reserved, err := w.Incus.SetConfigIf(ctx, box, func(in Instance) map[string]string {
		now := w.Now()
		if boxUID(in) != boxUID(c.in) || jobrun.ThrowawayClaimed(in.Config, now) {
			return nil
		}
		if j, ok := w.idleStopJob(in, now); !ok || j.Key != c.job.Key {
			return nil
		}
		return map[string]string{jobrun.ThrowawayStopKey: token}
	})
	if err != nil {
		look, cancel := context.WithTimeout(context.WithoutCancel(ctx), execTimeout)
		defer cancel()
		w.finishIdleStop(look, c.in, token, true) // the reservation write may have landed
		return w.skipIdleStop(box, "reserving it: "+err.Error())
	}
	if !reserved {
		return w.skipIdleStop(box, "it changed or is reserved")
	}

	dispatch := false
	defer func() {
		look, cancel := context.WithTimeout(context.WithoutCancel(ctx), execTimeout)
		defer cancel()
		w.finishIdleStop(look, c.in, token, !dispatch)
	}()

	job := c.job.Box + "." + c.job.ID
	if _, _, err := w.Incus.FileRange(ctx, box, jobDir+"/"+job+".log", 0, 1); err != nil {
		return w.skipIdleStop(box, "reading "+job+".log: "+err.Error())
	}
	if _, err := w.Incus.Exec(ctx, box, idleStopScript(job)); err != nil {
		return w.skipIdleStop(box, "checking its jobs: "+err.Error())
	}
	if busy, err := w.Incus.InstanceBusy(ctx, box); err != nil {
		return w.skipIdleStop(box, "reading its operations: "+err.Error())
	} else if busy {
		return w.skipIdleStop(box, "an Incus operation is open on it")
	}
	ins, err := w.Incus.Instances(ctx)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return w.skipIdleStop(box, "reading it again: "+err.Error())
	}
	for _, in := range ins {
		if in.Name != box || boxUID(in) != boxUID(c.in) || in.Config[jobrun.ThrowawayStopKey] != token {
			continue
		}
		j, ok := w.idleStopJob(in, w.Now())
		w.mu.Lock()
		busy := w.boxBusy(box, "")
		w.mu.Unlock()
		if !ok || j.Key != c.job.Key || busy {
			return w.skipIdleStop(box, "it changed during the checks")
		}
		// Incus state changes are name-bound. The fresh read and reservation
		// fence boxd controls and reserved evictions. Raw deletes can race (#217).
		dispatch = true
		if _, err := w.Incus.CLI(ctx, "", "stop", box, "--force"); err != nil {
			w.logf("boxd: stopping idle box %s: %v", box, err)
		}
		return true
	}
	return w.skipIdleStop(box, "it changed during the checks")
}

// skipIdleStop logs why an idle stop didn't go ahead, and returns false for
// stopIdleBox. Each poll tries again, so it logs a box's reason only when it
// changes.
func (w *Watcher) skipIdleStop(box, why string) bool {
	if w.idleSkips[box] != why {
		if w.idleSkips == nil {
			w.idleSkips = map[string]string{}
		}
		w.idleSkips[box] = why
		w.logf("boxd: not stopping idle box %s: %s", box, why)
	}
	return false
}

// finishIdleStop clears its own reservation before dispatch, or replaces it
// with the stopped marker only after verifying the original stopped box.
// A later poll can finish a stop that completed after its client timed out.
func (w *Watcher) finishIdleStop(ctx context.Context, selected Instance, token string, aborted bool) {
	fields := strings.Fields(token)
	if len(fields) != 3 || fields[0] != boxUID(selected) {
		return
	}
	uid := fields[0]
	since, err := time.Parse(time.RFC3339Nano, fields[1])
	if err != nil {
		return
	}
	freeToRelease := false
	if !aborted && !w.Now().Before(since.Add(idleStopSettleAfter)) {
		busy, err := w.Incus.InstanceBusy(ctx, selected.Name)
		freeToRelease = err == nil && !busy
	}
	_, err = w.Incus.SetConfigIf(ctx, selected.Name, func(in Instance) map[string]string {
		if boxUID(in) != uid || in.Config[jobrun.ThrowawayStopKey] != token {
			return nil
		}
		if aborted {
			return map[string]string{jobrun.ThrowawayStopKey: ""}
		}
		if in.Status == "Running" && freeToRelease {
			return map[string]string{jobrun.ThrowawayStopKey: ""}
		}
		if in.Status != "Stopped" || mode.IsGPU(in.Config) {
			return nil
		}
		if _, ok := w.finishedIdleJob(in); !ok {
			return nil
		}
		return map[string]string{jobrun.ThrowawayStopKey: jobrun.ThrowawayStopped}
	})
	if err != nil {
		w.logf("boxd: settling idle stop of %s: %v", selected.Name, err)
	}
}

// idleStopScript exits 0 only if every job with a log has ended, and otherwise
// says why not. A job with no exit file has ended only if jobstate says it died
// and no process names it. A killed wrapper can leave its command running, and
// jobstate also calls a start that takes over a minute to publish its PID died.
// A forked subshell names the job only in its command line, and what it runs
// may name it only in its environment (BOX_JOB_FILES), so both are read.
//
// A process that can't be read keeps the box up, but only after the whole scan
// found none that names the job, and only if it still can't be read then. Two
// kinds were seen under a full test run on a box (#414). A multithreaded
// process caught exiting is unreadable for a moment, and has usually gone by the
// second look. A zombie stays unreadable until its parent reaps it: once its memory is
// gone its environ belongs to the host's root, which root in a box isn't. One
// with a single thread has ended, so it is skipped. A zombie leader whose other
// threads still run shows more than one thread, and still counts.
//
// The script's own command line names job, so it skips itself. What it says
// has no PID, so it's the same each time for skipIdleStop.
func idleStopScript(job string) string {
	return "# idle stop\n" + jobrun.AliveFn + jobStateFn + `keep() { echo "$1" >&2; exit 4; }
names() { # names JOB DIR: exits 4 if it names JOB; 1 it doesn't, 2 can't be read
  grep -qaF -- "$1" "$2/cmdline" "$2/environ" 2>/dev/null
  local code=$?
  [ "$code" != 0 ] || keep "$1 has no exit file, and a process is still part of it"
  [ "$code" = 1 ] || [ ! -d "$2" ] && return 1
  # A zombie with one thread has ended, though its environ can't be read.
  [ "$(grep -cE '^(State:.Z|Threads:.1$)' "$2/status" 2>/dev/null)" = 2 ] && return 1
  return 2
}
gone() {
  local d unread=()
  for d in /proc/[0-9]*; do
    [ "$d" = "/proc/$$" ] && continue
    names "$1" "$d" || [ $? = 1 ] || unread+=("$d")
  done
  for d in "${unread[@]}"; do
    names "$1" "$d" || [ $? = 1 ] || keep "$1 has no exit file, and a process can't be read"
  done
}
cd ` + jobDir + ` || exit 3
test -f "` + job + `.log" || exit 3
for log in *.log; do
  [ -e "$log" ] || [ -L "$log" ] || continue
  j=${log%.log}
  for f in "$log" "$j.pid" "$j.exit"; do
    if { [ -e "$f" ] || [ -L "$f" ]; } && [ ! -f "$f" ]; then keep "$f is not a regular file"; fi
  done
  read -r state _ <<< "$(jobstate "$j")"
  case "$state" in
    done) ;;
    died) gone "$j";;
    *) keep "$j is ${state:-unknown}";;
  esac
done
`
}
