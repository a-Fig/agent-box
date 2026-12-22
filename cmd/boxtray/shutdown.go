package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

// shutdownAfter is how long nothing may need WSL before it is shut down. A
// run that passed box's mode check just before the switch to My PC has this
// long to show up in Incus.
const shutdownAfter = time.Minute

// keepOff says whether WSL may stay down: the owner turned the shutdown on,
// and My PC is both the mode applied here and the one saved on Windows. Then
// no enforcer starts a distro that is down, whatever stopped it: no run can
// start in My PC, and a crash has already ended the jobs. So nothing records
// that WSL is meant to be off.
func keepOff(hs hostState, m *mode.Manager) bool {
	return hs.WSLShutdown && hs.Mode == mode.MyPC && m.Chosen() == mode.MyPC
}

// shutdownIncus is what the shutdown reads from Incus (mode.CLI).
type shutdownIncus interface {
	ProjectConfig(ctx context.Context, key string) (string, error)
	ListAll(context.Context) ([]mode.Instance, error)
	OpenOperations(context.Context) ([]mode.Operation, error)
}

// shutdownReader is optionally implemented by the live Windows WSL adapter so
// needed() reads the project config, instances, and operations in one wsl.exe call.
type shutdownReader interface {
	ShutdownSnapshot(ctx context.Context) (cfg map[string]string, ins []mode.Instance, ops []mode.Operation, err error)
}

// wslShutdown shuts the WSL VM down in My PC once nothing has needed it for
// shutdownAfter (#367). The mode loop calls observe after each tick, so an
// attempt never overlaps a tick, a start, a heartbeat or a self-update of
// this process.
type wslShutdown struct {
	inc     shutdownIncus
	host    func() hostState
	distros func(context.Context) ([]string, error) // the running ones
	stop    func(context.Context) error             // wsl --shutdown
	aside   func() bool                             // a tray took over from the headless enforcer; nil is never
	drop    *cacheDrop
	logf    func(format string, args ...any)

	since time.Time // when the checks began to pass; zero while something needs WSL
	why   string    // the last reason logged
}

// It reports whether it ran `wsl --shutdown`.
func (w *wslShutdown) observe(ctx context.Context, m *mode.Manager, st mode.Status, now time.Time) bool {
	if st.Down || !keepOff(w.host(), m) {
		w.since, w.why = time.Time{}, ""
		return false
	}
	why := "the last tick had an error"
	if st.Err == nil {
		// Guarded, because any of these calls would start the distro that a
		// Release memory is stopping. attempt takes the same lock, so it
		// comes after.
		ran, _ := m.Guard(ctx, func(ctx context.Context) error { why = w.needed(ctx, now); return nil })
		if !ran {
			w.since = time.Time{}
			return false
		}
	}
	if why != "" {
		w.hold(why)
		return false
	}
	w.why = ""
	if w.since.IsZero() {
		w.since = now
	}
	return now.Sub(w.since) >= shutdownAfter && w.attempt(ctx, m)
}

// hold starts the wait again, and logs why when the reason changes.
func (w *wslShutdown) hold(why string) {
	w.since = time.Time{}
	if why != w.why {
		w.logf("shut WSL down: not yet: %s", why)
	}
	w.why = why
}

// attempt checks everything again, with ticks and reclaims held off as for
// Release memory, then shuts WSL down. A pick made once `wsl --shutdown` has
// begun doesn't stop it; the next tick starts WSL again.
func (w *wslShutdown) attempt(ctx context.Context, m *mode.Manager) bool {
	if !m.BeginRelease(ctx) {
		return false // Release memory is running
	}
	defer m.EndRelease()
	w.drop.stop()
	if why := w.needed(ctx, time.Now()); why != "" {
		w.hold(why)
		return false
	}
	// Last, because they can change without Incus: a click, Quit, or a tray.
	if !keepOff(w.host(), m) || ctx.Err() != nil || (w.aside != nil && w.aside()) {
		w.since = time.Time{}
		return false
	}
	w.since = time.Time{}
	w.logf("shut WSL down: nothing has needed it for %s", shutdownAfter)
	// Quit cancels ctx and waits for the mode loop: let the call finish.
	if err := w.stop(context.WithoutCancel(ctx)); err != nil {
		w.logf("shut WSL down: %v", err)
	}
	return true
}

// needed says what needs WSL, or "". Boxes and operations count in every
// project: `wsl --shutdown` would end a job in one My PC doesn't manage. The
// mode label and request are the agents project's.
func (w *wslShutdown) needed(ctx context.Context, now time.Time) string {
	var (
		label, req string
		ins        []mode.Instance
		ops        []mode.Operation
		err        error
	)
	if sr, ok := w.inc.(shutdownReader); ok {
		var cfg map[string]string
		cfg, ins, ops, err = sr.ShutdownSnapshot(ctx)
		if err != nil {
			return "can't read Incus state: " + err.Error()
		}
		label = cfg[mode.ProjectModeKey]
		req = cfg[mode.ProjectModeRequestKey]
		if label != string(mode.MyPC) {
			return fmt.Sprintf("the mode label is %q", label)
		}
		if req != "" {
			return "a mode request is waiting"
		}
	} else {
		if pr, ok := w.inc.(projectConfigReader); ok {
			cfg, perr := pr.ProjectConfigs(ctx)
			if perr != nil {
				return "can't read the mode label: " + perr.Error()
			}
			label = cfg[mode.ProjectModeKey]
			req = cfg[mode.ProjectModeRequestKey]
		} else {
			label, err = w.inc.ProjectConfig(ctx, mode.ProjectModeKey)
			if err != nil {
				return "can't read the mode label: " + err.Error()
			}
		}
		if label != string(mode.MyPC) {
			return fmt.Sprintf("the mode label is %q", label)
		}
		if _, ok := w.inc.(projectConfigReader); !ok {
			req, err = w.inc.ProjectConfig(ctx, mode.ProjectModeRequestKey)
			if err != nil {
				return "can't read the mode request: " + err.Error()
			}
		}
		if req != "" {
			return "a mode request is waiting"
		}
		ins, err = w.inc.ListAll(ctx)
		if err != nil {
			return "can't list the boxes: " + err.Error()
		}
		for _, in := range ins {
			if !strings.EqualFold(in.Status, "stopped") {
				return fmt.Sprintf("%s (project %s) is %s", in.Name, in.Project, in.Status)
			}
			if _, setup := jobrun.SetupOwner(in.Config); setup.After(now) || jobrun.ThrowawayClaimed(in.Config, now) {
				return fmt.Sprintf("%s (project %s) is reserved", in.Name, in.Project)
			}
		}
		ops, err = w.inc.OpenOperations(ctx)
		if err != nil {
			return "can't list Incus's operations: " + err.Error()
		}
		if len(ops) > 0 {
			return fmt.Sprintf("an Incus operation is open (%s)", ops[0].Description)
		}
		// Last: nothing can keep another distro from starting before the shutdown.
		if err := onlyAgents(ctx, w.distros); err != nil {
			return err.Error()
		}
		return ""
	}
	for _, in := range ins {
		if !strings.EqualFold(in.Status, "stopped") {
			return fmt.Sprintf("%s (project %s) is %s", in.Name, in.Project, in.Status)
		}
		if _, setup := jobrun.SetupOwner(in.Config); setup.After(now) || jobrun.ThrowawayClaimed(in.Config, now) {
			return fmt.Sprintf("%s (project %s) is reserved", in.Name, in.Project)
		}
	}
	if len(ops) > 0 {
		return fmt.Sprintf("an Incus operation is open (%s)", ops[0].Description)
	}
	// Last: nothing can keep another distro from starting before the shutdown.
	if err := onlyAgents(ctx, w.distros); err != nil {
		return err.Error()
	}
	return ""
}

// onlyAgents returns an error unless agents is the only distro that runs, or
// none does: `wsl --shutdown` stops them all.
func onlyAgents(ctx context.Context, distros func(context.Context) ([]string, error)) error {
	names, err := distros(ctx)
	if err != nil {
		return fmt.Errorf("can't list the running distros: %w", err)
	}
	for _, n := range names {
		if !strings.EqualFold(n, distro) {
			return errors.New("another distro is running (" + n + ")")
		}
	}
	return nil
}
