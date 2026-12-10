package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/version"
	"github.com/a-Fig/agent-box/internal/wake"
)

// wakeProbeTimeout bounds one question to a waker. It is shorter than fleetProbeTimeout so
// that a waker that doesn't answer still leaves time to ask the host's Incus.
const wakeProbeTimeout = 2 * time.Second

// wakeState asks an overflow host's waker for its runtime's state (#439). ok is false when
// the host has no waker or the waker doesn't answer: the host is then probed as any other,
// so a machine that is off shows as unreachable. Asking never starts the runtime.
func (a *App) wakeState(ctx context.Context, host fleetHost) (st wake.State, ok bool) {
	if host.Wake == "" {
		return wake.State{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, wakeProbeTimeout)
	defer cancel()
	c := wake.Client{URL: host.Wake}
	if a.HTTP != nil {
		c.HTTP = &http.Client{Transport: roundTripFunc(a.HTTP)}
	}
	st, err := c.State(ctx)
	return st, err == nil
}

// clock is a.Now, or the wall clock for an App built without one.
func (a *App) clock() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// asleepWhy is why box won't start a run on a host whose runtime isn't up. Until box can
// wake a host on demand, an asleep host takes no runs.
func asleepWhy(st wake.State) string {
	if st.Runtime == wake.Failed {
		return fmt.Sprintf("asleep (runtime failed: %s)", st.Reason)
	}
	return fmt.Sprintf("asleep (runtime %s)", st.Runtime)
}

// asleepRow is an asleep host's line in box hosts and box status: what its waker said, with
// nothing asked of its runtime.
func asleepRow(host fleetHost, st wake.State, now time.Time) fleetHostStatus {
	row := fleetHostStatus{
		Name: host.Name, Remote: host.Remote, Project: host.Project, Priority: host.Priority, Role: host.Role,
		Reachable: true, Asleep: true, Runtime: st.Runtime, RuntimeReason: st.Reason,
		Machine: st.Machine, now: now,
	}
	if !st.Since.IsZero() {
		row.RuntimeSince = &st.Since
	}
	return row
}

// asleepReport stands in for the default host's own report when it is asleep: its runtime is
// asked nothing, like any asleep host's. Error keeps the capacity lines, which nobody read,
// out of the report.
func (a *App) asleepReport(host fleetHost, st wake.State) StatusReport {
	return StatusReport{
		Remote: host.Remote, Reachable: true, MaxBoxes: -1, SlotsFree: -1, Error: asleepWhy(st),
		Advice: fmt.Sprintf("unavailable: %s is %s", host.Name, asleepWhy(st)),
		Update: behind(a.StateDir, version.Tag),
	}
}

// asleepLine is the text after an asleep host's name, like
// "asleep, runtime off for 2h10m; machine 12% CPU, 9.1GiB of 15.8GiB RAM free, 80GiB disk free".
func asleepLine(host fleetHostStatus) string {
	var b strings.Builder
	b.WriteString("asleep, runtime " + host.Runtime)
	if host.RuntimeReason != "" {
		b.WriteString(" (" + host.RuntimeReason + ")")
	}
	if host.RuntimeSince != nil && host.now.After(*host.RuntimeSince) {
		d := host.now.Sub(*host.RuntimeSince)
		if d >= time.Minute {
			d = d.Round(time.Minute)
		} else {
			d = d.Round(time.Second)
		}
		b.WriteString(" for " + shortDuration(d))
	}
	if m := host.Machine; m != nil {
		fmt.Fprintf(&b, "; machine %.0f%% CPU, %s of %s RAM free, %s disk free", m.CPUPct, gib(m.MemFree), gib(m.MemTotal), gib(m.DiskFree))
		if age := host.now.Sub(m.At); !m.At.IsZero() && age >= 5*time.Minute {
			b.WriteString(" (read " + shortDuration(age.Round(time.Minute)) + " ago)")
		}
	}
	return b.String()
}
