package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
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

// reportOverflow tells the default host's boxd what an overflow host's waker said, for the
// dashboard: the host's own boxd is off while it is asleep (#910). A best effort within
// cloudUsageTimeout, as reportCloudUsage is.
func (a *App) reportOverflow(ctx context.Context, host fleetHost, st wake.State) {
	to := a
	if a.home != nil {
		to = a.home
	}
	if st.Asleep() && host.Remote == to.Remote && host.Project == to.Project {
		return // the boxd to tell is the one that is off
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cloudUsageTimeout)
	defer cancel()
	o := dash.OverflowHost{ID: notesID(host.Name, host.ControllerID), Name: host.Name, Asleep: st.Asleep()}
	if noWake(st, a.clock()) != "" { // later, box tries it again
		o.Failed = st.Reason
	}
	if m := st.Machine; m != nil {
		o.CPUPct, o.MemFree, o.MemTotal, o.DiskFree = m.CPUPct, m.MemFree, m.MemTotal, m.DiskFree
		if o.Asleep { // awake, its runtime and boxes are already in what isn't free
			o.Size, o.NoRoom = m.Largest(), m.NoRoom()
		}
	}
	a.postCloud(ctx, dash.CloudUsageBody{Overflow: &o})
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
	// A runtime that is shutting down after idling is woken like one that is off: Wake
	// asks until the shutdown is done and a start follows it.
	if st.Runtime == wake.Failed && now.Sub(st.Since) < wakeRetryAfter {
		return asleepWhy(st) + ": box tries it again " + shortDuration(wakeRetryAfter) + " after a failed start"
	}
	return ""
}

// busyWhy is why a run of size sz won't wake a host whose waker says st: its machine hasn't
// room for the box now, after what is kept for the person using it (wake.Machine.Fits).
// The waker checks the same on a fresh reading before it starts anything. A state with no
// machine reading is let through to the waker, which refuses it there.
func busyWhy(st wake.State, sz mode.Size) string {
	if st.Machine == nil || sz.GPU {
		return ""
	}
	if sz.Name == "" {
		sz, _ = mode.LookupSize(mode.DefaultSize)
	}
	if why := st.Machine.Fits(sz); why != "" {
		return "asleep, and its machine is in use: " + why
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
	failed := func(why string) fleetCandidate {
		c := gone(why)
		c.broken = true
		return c
	}
	fmt.Fprintf(a.Err, "box: waking %s, about 20-30 s\n", host.Name)
	wctx, cancel := context.WithTimeout(ctx, wakeTimeout)
	waker := a.wakeClient(host)
	waker.Size = req.Size.Name
	_, err := waker.Wake(wctx, wakePoll, sleepCtx)
	cancel()
	var busy *wake.BusyError
	if errors.As(err, &busy) {
		return gone(busy.Error())
	}
	if err != nil {
		return failed(fmt.Sprintf("couldn't wake it: %v", err))
	}
	for try := 1; ; try++ {
		next := a.probeFleetCandidates(ctx, []fleetHost{host}, req, repoOrigin)[0]
		switch {
		case next.Asleep != nil || next.asleep:
			return failed("its waker called it ready, and it is asleep again")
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
// "asleep, runtime off for 2h10m; machine 12% CPU, 9.1GiB of 15.8GiB RAM free, 80GiB disk free; room for a medium box".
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
		if size := m.Largest(); size != "" {
			b.WriteString("; room for a " + size + " box")
		} else {
			b.WriteString("; no room for a box now")
		}
	}
	return b.String()
}
