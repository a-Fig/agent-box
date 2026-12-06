package boxd

import (
	"context"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

// serviceStartEvery is how often boxd tries again to start a service box that
// didn't start.
const serviceStartEvery = time.Minute

// IsService says whether a box is a service box (docs/services.md): one that
// runs a long-lived command and is meant to be up whenever boxes may run.
func IsService(config map[string]string) bool { return config[jobrun.ServiceKey] == "true" }

// keepServices is all boxd does for service boxes, once per poll.
//
// It removes an expiry from a service box. The reaper, idle cooling and
// launches short of room all go by user.expires, so a box without one is left
// alone by each, and nothing else here needs to know about services. But a job
// run on the box, or Extend on the dashboard, writes one, and the box would
// then be cooled, taken for room or deleted like any other.
//
// And it starts service boxes that are stopped, one per pass, while boxes may
// run (Shared or Full). That is what brings a service back after My PC, where
// the tray stops a box left frozen, and after anything else stopped it; Incus
// itself restarts the ones that were running when the host went down.
func (w *Watcher) keepServices(ctx context.Context) {
	w.mu.Lock()
	ok := w.machine.Reachable && (w.machine.Mode == string(mode.Shared) || w.machine.Mode == string(mode.Full))
	ins, reachable := w.lastIns, w.machine.Reachable
	now := w.Now()
	w.mu.Unlock()
	for _, in := range ins {
		if !reachable || !IsService(in.Config) || in.Config[jobrun.ExpiresKey] == "" {
			continue
		}
		wrote, err := w.Incus.SetConfigIf(ctx, in.Name, func(in Instance) map[string]string {
			if !IsService(in.Config) || in.Config[jobrun.ExpiresKey] == "" {
				return nil
			}
			return map[string]string{jobrun.ExpiresKey: ""}
		})
		if err != nil {
			w.logf("boxd: service %s: removing its expiry: %v", in.Name, err)
		} else if wrote {
			w.logf("boxd: service box %s had an expiry (%s); removed it", in.Name, in.Config[jobrun.ExpiresKey])
		}
	}
	w.mu.Lock()
	var box string
	for _, in := range ins {
		if ok && IsService(in.Config) && in.Status == "Stopped" && validBoxName.MatchString(in.Name) &&
			!w.deleting[in.Name] && !now.Before(w.serviceTried[in.Name].Add(serviceStartEvery)) {
			box = in.Name
			break
		}
	}
	if box != "" {
		if w.serviceTried == nil {
			w.serviceTried = map[string]time.Time{}
		}
		w.serviceTried[box] = now
	}
	w.mu.Unlock()
	if box == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := w.Incus.CLI(ctx, "", "start", box); err != nil {
		w.logf("boxd: service %s didn't start: %v", box, err)
		return
	}
	w.logf("boxd: started service box %s", box)
}
