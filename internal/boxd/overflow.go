package boxd

import (
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
)

// RoleOverflow is boxd.json's "role" on an overflow host: a machine someone
// also uses, lent for runs the always-on hosts can't take (#439). It matches
// the role in box's hosts.json.
const RoleOverflow = "overflow"

const overflowKeep = jobrun.OverflowKeep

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
