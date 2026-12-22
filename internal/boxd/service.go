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

// keepServices is all boxd does for service boxes, once per poll.
//
// It clears any expiry written by a job or by Extend on the dashboard.
// The service marker protects the box even between polls.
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
	if reachable {
		expCtx, expCancel := context.WithTimeout(ctx, 10*time.Second)
		for _, in := range ins {
			if !jobrun.IsService(in.Config) || in.Config[jobrun.ExpiresKey] == "" {
				continue
			}
			wrote, err := w.Incus.SetConfigIf(expCtx, in.Name, func(in Instance) map[string]string {
				if !jobrun.IsService(in.Config) || in.Config[jobrun.ExpiresKey] == "" {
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
		expCancel()
	}
	w.mu.Lock()
	var box string
	for _, in := range ins {
		if ok && jobrun.IsService(in.Config) && in.Status == "Stopped" && validBoxName.MatchString(in.Name) &&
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
