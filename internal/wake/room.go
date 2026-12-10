package wake

import (
	"fmt"

	"github.com/a-Fig/agent-box/internal/mode"
)

// An overflow host is someone's own machine, in use. A run goes there only when it fits in
// what the machine has free now, after what is kept back for the person using it. box
// applies this to the waker's reading before it wakes the host, and the waker applies it
// again to a fresh reading before it starts anything, so an old reading starts nothing.
const (
	// OwnerMemory, OwnerCPUs and OwnerDisk stay free for the person using the machine.
	OwnerMemory = 2 << 30
	OwnerCPUs   = 2
	OwnerDisk   = 10 << 30
	// RuntimeMemory is what the runtime takes before any box: WSL's VM, Incus, Tailscale
	// and boxd. The live test saw 0.7 and 1.5 GiB less free with it up and no box
	// (2026-12-10, docs/overflow.md).
	RuntimeMemory = 1 << 30
)

// Budget is what boxes may take of a machine.
type Budget struct {
	CPUs   int   // idle CPUs, less the owner's
	Memory int64 // free bytes, less the owner's and the runtime's
}

// Budget is what boxes may take of a machine read as m, whose runtime is off: what is free,
// less the owner's share and the runtime's own, and never more than the runtime can give
// its boxes (boxShare). Memory is in whole GiB, as Incus caps are. A reading without a CPU
// count (a waker from before the count) gives no CPU budget: -1.
func (m Machine) Budget() Budget {
	b := Budget{CPUs: -1, Memory: (m.MemFree - OwnerMemory - RuntimeMemory) >> 30 << 30}
	if b.Memory < 0 {
		b.Memory = 0
	}
	if m.RuntimeMax > 0 {
		b.Memory = min(b.Memory, m.boxShare())
	}
	if m.CPUs > 0 {
		b.CPUs = max(int(float64(m.CPUs)*(100-m.CPUPct)/100)-OwnerCPUs, 0)
	}
	return b
}

// Fits is "" when a box of size sz fits in m's budget, and otherwise why it doesn't, like
// "4.1GiB RAM free, and a medium box needs 4GiB with 3GiB kept back". A box runs on its
// Shared CPUs here: an overflow host has no tray, so its mode never leaves Shared.
func (m Machine) Fits(sz mode.Size) string {
	b := m.Budget()
	need, _ := mode.ParseBytes(sz.Memory)
	switch {
	case m.RuntimeMax > 0 && m.boxShare() < need:
		return fmt.Sprintf("its runtime may have %s of memory, %s of it for boxes, and a %s box needs %s", gib(m.RuntimeMax), gib(m.boxShare()), sz.Name, sz.Memory)
	case b.Memory < need:
		return fmt.Sprintf("%s RAM free, and a %s box needs %s with %s kept back", gib(m.MemFree), sz.Name, sz.Memory, gib(OwnerMemory+RuntimeMemory))
	case b.CPUs >= 0 && b.CPUs < sz.SharedCPUs:
		return fmt.Sprintf("CPU %.0f%% busy on %d CPUs, and a %s box needs %d idle with %d kept back", m.CPUPct, m.CPUs, sz.Name, sz.SharedCPUs, OwnerCPUs)
	case m.DiskFree < OwnerDisk:
		return fmt.Sprintf("%s disk free, and %s is kept back", gib(m.DiskFree), gib(OwnerDisk))
	}
	return ""
}

// boxShare is the most memory the runtime gives all its boxes: 3/4 of what the runtime may
// have, in whole GiB, the cap provision/setup-host.sh gives a host. It counts only when
// RuntimeMax is known.
func (m Machine) boxShare() int64 { return m.RuntimeMax * 3 / 4 >> 30 << 30 }

// Largest is the name of the largest size without a GPU that fits in m, or "" when none does.
func (m Machine) Largest() string {
	name := ""
	for _, sz := range mode.Sizes {
		if !sz.GPU && m.Fits(sz) == "" {
			name = sz.Name
		}
	}
	return name
}

// Caps are the Incus project limits for b: limits.cpu counts a box at its Full CPUs, twice
// what it runs on in Shared, so the cap is twice the CPUs.
func (b Budget) Caps() (cpus int, memory int64) { return 2 * b.CPUs, b.Memory }

func gib(n int64) string { return fmt.Sprintf("%.1fGiB", float64(n)/(1<<30)) }
