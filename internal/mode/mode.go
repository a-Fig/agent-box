// Package mode applies agent-box's three sharing modes (My PC / Shared / Full)
// to the Incus instances in the "agents" project. It knows nothing about
// Windows: it talks to Incus through the Incus interface, so it is tested with
// fakes and builds everywhere.
package mode

// Mode is how much of the PC agents get.
type Mode string

const (
	MyPC   Mode = "mypc"   // every instance paused; long-frozen ones stopped
	Shared Mode = "shared" // boxes run, normal priority; about a third of Full's room (CPUBudgets, MemoryBudgets)
	Full   Mode = "full"   // boxes run, higher priority; room for almost three times as many
)

// All lists the modes in menu order.
var All = []Mode{MyPC, Shared, Full}

// ProjectModeKey is the Incus project key `box` reads to learn the mode.
const ProjectModeKey = "user.agent-box.mode"

// DrainingKey is set on the project, to "true", when an overflow host's boxd agrees to an idle
// shutdown (#439), and DrainUntilKey to the time that ends (RFC3339): until then box leaves a
// run unstarted there, and wakes the host again. They are set and cleared together. A box from
// before DrainUntilKey knows only the "true".
const (
	DrainingKey   = "user.agent-box.draining"
	DrainUntilKey = "user.agent-box.draining-until"
)

// ProjectTraySeenKey is when the active enforcer last ticked (RFC3339, UTC),
// written at most every 30s. The dashboard counts the enforcer as down once
// it is stale.
const ProjectTraySeenKey = "user.agent-box.tray-seen"

// ProjectHostUsageKey is the whole machine's use, dash.HostUsage as JSON, written by the active
// enforcer with its heartbeat (#294): boxd runs inside WSL and can't see Windows.
const ProjectHostUsageKey = "user.agent-box.host-usage"

// ProjectEnforcerKey says which enforcer is active: EnforcerTray or EnforcerHeadless.
const ProjectEnforcerKey = "user.agent-box.enforcer"

// ProjectTrayVersionKey is the active enforcer's build, dash.Version as JSON,
// written when it starts enforcing.
const ProjectTrayVersionKey = "user.agent-box.tray-version"

// The two enforcers: the interactive tray, and boxtray --headless, which
// runs Full while nobody is logged on.
const (
	EnforcerTray     = "tray"
	EnforcerHeadless = "headless"
)

// Parse turns a stored string into a Mode.
func Parse(s string) (Mode, bool) {
	for _, m := range All {
		if string(m) == s {
			return m, true
		}
	}
	return "", false
}

// Label is the human name shown in the tray.
func (m Mode) Label() string {
	switch m {
	case MyPC:
		return "My PC"
	case Shared:
		return "Shared"
	case Full:
		return "Full"
	}
	return string(m)
}

// priority is the limits.cpu.priority a running mode (Shared, Full) sets on
// every box. The CPU count comes from the box's size (Size.CPUs) and is the
// same in every mode: limits.cpu=N is a real cap (N CPUs), unlike
// limits.cpu.allowance or this priority, which only weigh Linux processes
// against each other and do nothing against Windows. What a mode changes is
// the project's caps (CPUBudgets, MemoryBudgets): how many boxes fit.
func (m Mode) priority() string {
	if m == Full {
		return "10"
	}
	return "0"
}
