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
	st, err := a.wakeClient(host).State(ctx)
	return st, err == nil
}

// clock is a.Now, or the wall clock for an App built without one.
func (a *App) clock() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// wakeTimeout bounds one wake as box waits on it, so that the waker's own reason for a
// failed start arrives before box gives up: an idle shutdown the start may have to follow
// (up to 90 s), the waker's reading (10 s), its limit for the start, and its shutdown after
// a failed one (30 s).
const wakeTimeout = wake.StartTimeout + 3*time.Minute

// wakeRetryAfter is how long box leaves a host alone after its start failed. Without it
// every run would wait out the same failing start before going elsewhere.
const wakeRetryAfter = 10 * time.Minute

// wakeProbes is how many times box probes a host its waker just called ready before it
// takes the host as unreachable: the runtime's own Tailscale can lag the waker's word.
const wakeProbes = 5

// wakePoll is how often box asks a waker whether the runtime is ready yet, and wakeSettle
// the pause between those probes. Tests shorten both.
var wakePoll, wakeSettle = 2 * time.Second, 3 * time.Second

func (a *App) wakeClient(host fleetHost) wake.Client {
	c := wake.Client{URL: host.Wake}
	if a.HTTP != nil {
		c.HTTP = &http.Client{Transport: roundTripFunc(a.HTTP)}
	}
	return c
}

// noWake is why box won't wake a host whose waker says st, or "" when a run may wake it.
func noWake(st wake.State, now time.Time) string {
	// A runtime that is shutting down after idling is woken like one that is off: the
	// waker finishes the shutdown and starts it again.
	if st.Runtime == wake.Failed && now.Sub(st.Since) < wakeRetryAfter {
		return asleepWhy(st) + ": box tries it again " + shortDuration(wakeRetryAfter) + " after a failed start"
	}
	return ""
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// wakeCandidate wakes the asleep host the router picked and probes it as any host, so the
// run then goes through the ordinary path. A host that can't be woken comes back
// unavailable with the reason, and the router picks again without it. Two runs waking one
// host wait on the same start: the waker runs one.
func (a *App) wakeCandidate(ctx context.Context, c fleetCandidate, req pickRequest, repoOrigin string) fleetCandidate {
	host := c.Host
	gone := func(why string) fleetCandidate {
		fmt.Fprintf(a.Err, "box: %s: %s\n", host.Name, why)
		return fleetCandidate{Host: host, Priority: c.Priority, Reachable: true, Unavailable: why}
	}
	fmt.Fprintf(a.Err, "box: waking %s, about 20-30 s\n", host.Name)
	wctx, cancel := context.WithTimeout(ctx, wakeTimeout)
	_, err := a.wakeClient(host).Wake(wctx, wakePoll, sleepCtx)
	cancel()
	if err != nil {
		return gone(fmt.Sprintf("couldn't wake it: %v", err))
	}
	for try := 1; ; try++ {
		next := a.probeFleetCandidates(ctx, []fleetHost{host}, req, repoOrigin)[0]
		switch {
		case next.Asleep != nil || next.asleep:
			return gone("its waker called it ready, and it is asleep again")
		case next.Reachable && next.Error == "":
			return next
		case try == wakeProbes || sleepCtx(ctx, wakeSettle) != nil:
			return next
		}
	}
}

// wentDown says whether a host that just turned a run away, or failed to set it up, did so
// because its runtime is shutting down or off: its waker says.
func (a *App) wentDown(ctx context.Context, host fleetHost) bool {
	st, ok := a.wakeState(ctx, host)
	return ok && st.Asleep()
}

// asleepWhy says what an asleep host's runtime is doing, for the lines that name it.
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
// out of the report. Looking never wakes the host; the advice says a run would.
func (a *App) asleepReport(host fleetHost, st wake.State) StatusReport {
	advice := fmt.Sprintf("%s is %s: a run that may wait wakes it, about 20-30 s", host.Name, asleepWhy(st))
	if why := noWake(st, a.clock()); why != "" {
		advice = fmt.Sprintf("unavailable: %s is %s", host.Name, why)
	}
	return StatusReport{
		Remote: host.Remote, Reachable: true, MaxBoxes: -1, SlotsFree: -1, Error: asleepWhy(st),
		Advice: advice,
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
