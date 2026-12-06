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

// startServices starts service boxes that are stopped, one per pass, while
// boxes may run (Shared or Full). That is what brings a service back after My
// PC, where the tray stops a box left frozen, and after anything else stopped
// it; Incus itself restarts the ones that were running when the host went
// down. The reaper, idle cooling and launches short of room all go by
// user.expires, which a service box doesn't have, so nothing else here needs
// to know about services.
func (w *Watcher) startServices(ctx context.Context) {
	w.mu.Lock()
	ok := w.machine.Reachable && (w.machine.Mode == string(mode.Shared) || w.machine.Mode == string(mode.Full))
	ins := w.lastIns
	now := w.Now()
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
