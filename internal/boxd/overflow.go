package boxd

import (
	"context"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

// RoleOverflow is boxd.json's "role" on an overflow host: a machine someone
// also uses, lent for runs the always-on hosts can't take (#439). It matches
// the role in box's hosts.json.
const RoleOverflow = "overflow"

// overflowKeep is how long an overflow host keeps a box after its last job
// ended, a throwaway and a repo box alike. An always-on host keeps a throwaway
// jobrun.EndedKeep and a repo box idleTTL, so the next run finds its checkout
// and caches. An overflow host's runtime shuts down once its boxes are gone,
// so every minute a finished box stays is a minute the owner's machine holds
// the whole runtime's memory for nothing. Five minutes leaves time to pull a
// run's files and to start the next run of a batch on the same box.
const overflowKeep = 5 * time.Minute

// CoolIdle says whether this host stops boxes that have run no job for
// idleStopAfter. An overflow host doesn't: a finished box there is deleted
// two minutes later anyway, and a run inside those minutes would have to
// start it again.
func (c Config) CoolIdle() bool {
	return c.CoolIdleThrowaways && c.Role != RoleOverflow
}

// endedKeep is how long a box with config cfg stays after its last job ended.
func (w *Watcher) endedKeep(cfg map[string]string) time.Duration {
	if w.Overflow {
		return overflowKeep
	}
	if cfg[jobrun.ThrowawayKey] == "true" {
		return jobrun.EndedKeep
	}
	return idleTTL
}

// hostConfig is HostConfig with this host's own keep time. IdleExpiry stays:
// a box launched with no job yet still gets idleTTL, here too.
func (w *Watcher) hostConfig(gpu bool) dash.Config {
	c := HostConfig(gpu)
	if w.Overflow {
		c.KeptAfterJob = int(overflowKeep / time.Second)
		c.Overflow = true
	}
	return c
}

// capOverflowExpiries runs between polls on an overflow host, outside the
// watcher lock. It pulls the expiry of each box whose last job has ended down
// to that end plus overflowKeep. reapEnded, the pool and an older box client
// write the always-on times when a job ends (the client from the laptop,
// without knowing the host's role), so the cap is applied here, after them.
// The reaper deletes the box once the expiry passes, and reads the box's jobs
// itself before it does.
func (w *Watcher) capOverflowExpiries(ctx context.Context) {
	if !w.Overflow {
		return
	}
	w.mu.Lock()
	if !w.machine.Reachable {
		w.mu.Unlock()
		return
	}
	now := w.Now()
	var due []idleBox
	for _, in := range w.lastIns {
		if j, _, ok := w.overflowCap(in, now); ok && !w.boxBusy(in.Name, "") {
			due = append(due, idleBox{in: in, job: j})
		}
	}
	w.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for _, c := range due {
		var until time.Time
		wrote, err := w.Incus.SetConfigIf(ctx, c.in.Name, func(in Instance) map[string]string {
			j, at, ok := w.overflowCap(in, w.Now())
			if !ok || boxUID(in) != boxUID(c.in) || j.Key != c.job.Key {
				return nil
			}
			w.mu.Lock()
			busy := w.boxBusy(in.Name, "")
			w.mu.Unlock()
			if busy {
				return nil
			}
			until = at
			return map[string]string{jobrun.ExpiresKey: at.Format(time.RFC3339)}
		})
		if err != nil {
			w.logf("boxd: shortening %s's expiry: %v", c.in.Name, err)
		} else if wrote {
			w.logf("boxd: overflow host: %s expires %s, %s after its last job ended", c.in.Name,
				until.Format(time.RFC3339), overflowKeep)
		}
	}
}

// overflowCap is the last job on in, once it has ended, and the expiry an
// overflow host gives the box for it. It is false unless that expiry is
// earlier than the one the box has, and unless the box's expiry is still the
// one a job's end gave it (idleExpiry): a running job's, a setup's, a claim's
// or a service's is left alone, and a hold still stands (mode.Held).
func (w *Watcher) overflowCap(in Instance, now time.Time) (dash.Job, time.Time, bool) {
	if !validBoxName.MatchString(in.Name) || !idleExpiry(in, now) || jobrun.ThrowawayClaimed(in.Config, now) {
		return dash.Job{}, time.Time{}, false
	}
	j, ok := w.finishedIdleJob(in)
	if !ok {
		return dash.Job{}, time.Time{}, false
	}
	// The keep runs from the last end on the box, as the reaper's does (it
	// reads the newest exit file). An earlier job can end after the last one
	// started, and counting from the wrong end had the two rewrite each other.
	end := w.Hist.LatestEnd(in)
	if end.Before(*j.EndedAt) {
		end = *j.EndedAt
	}
	cur, err := time.Parse(time.RFC3339, in.Config[jobrun.ExpiresKey])
	until := mode.Held(in.Config, end.Add(overflowKeep)).UTC().Truncate(time.Second)
	if err != nil || !cur.After(until) {
		return dash.Job{}, time.Time{}, false
	}
	return j, until, true
}
