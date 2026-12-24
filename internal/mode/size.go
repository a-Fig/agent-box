package mode

import (
	"cmp"
	"math"
	"strconv"
	"strings"
)

// Size is one box size, the same in every mode. A box records its size in
// SizeKey when `box` launches it, with its CPUs, memory and root disk; the
// tray puts limits.cpu back to the size's CPUs on every tick, so an agent
// can't raise its own. A mode decides how many boxes fit (CPUBudgets,
// MemoryBudgets), never how big one is (#597).
type Size struct {
	Name   string `json:"name"`
	CPUs   int    `json:"cpus"`   // limits.cpu
	Memory string `json:"memory"` // limits.memory
	Disk   string `json:"disk"`   // root disk size
	// GPU boxes get the PC's RTX 3070 (GPUDevices, GPUEnv). Up to GPUBoxes
	// share it, always as throwaways, and the tray stops them rather than
	// pausing them, because a frozen CUDA process keeps its VRAM. The gpu size
	// always has it; a box of any other size can too (WithGPU).
	GPU bool `json:"gpu,omitempty"`
}

// Label is the size as LookupSize reads it back: "medium", "gpu", or
// "medium+gpu" for a medium box with the GPU.
func (s Size) Label() string {
	if s.GPU {
		return WithGPU(s.Name)
	}
	return s.Name
}

// SizeText is a size label as a person reads it: "small GPU" for "small+gpu".
func SizeText(label string) string {
	return strings.Replace(label, plusGPU, " GPU", 1)
}

// Sizes is the size table, smallest first. docs/DESIGN.md and the box skill
// quote it.
var Sizes = []Size{
	{Name: "mini", CPUs: 1, Memory: "1GiB", Disk: "18GiB"},
	{Name: "small", CPUs: 2, Memory: "2GiB", Disk: "18GiB"},
	{Name: "medium", CPUs: 4, Memory: "4GiB", Disk: "30GiB"},
	{Name: "large", CPUs: 8, Memory: "8GiB", Disk: "40GiB"},
	{Name: GPUSize, CPUs: 6, Memory: "8GiB", Disk: "40GiB", GPU: true},
}

// CPUBudgets is the project's limits.cpu in each mode: the CPUs all boxes
// together may be launched with. Full's 32 is eight medium boxes on 12
// threads: at 24, boxes used about 8 threads half the time a job was queued
// (#733). Shared is 12, so boxes leave Tyler most of the PC; that is also what
// Shared's memory holds (three medium boxes). My PC launches nothing, so it keeps Shared's. Like
// MemoryBudgets, the tray sets it every tick, never below what existing boxes
// hold, so a switch to Shared lets running boxes finish and queues new ones.
var CPUBudgets = map[Mode]int{MyPC: 12, Shared: 12, Full: 32}

// CPUCapKey is the project key the tray sets from CPUBudgets.
const CPUCapKey = "limits.cpu"

// MemoryBudgets is the project's limits.memory in each mode: the RAM all
// boxes together may be launched with. The WSL VM's ceiling is the PC's 32GB
// minus 6GB for Windows (provision/install-pc.ps1); the distro itself (Incus,
// Tailscale, lxcfs) takes 1-2GB of that. Full's 32GiB is more than the VM has,
// because jobs use far less than their limits: in two weeks, whenever a job
// was queued, the running ones' peaks came to 14.7GiB at most (#733). Swap covers the rest. In Shared Tyler
// uses the PC, so boxes get the 12GiB they had before Full had its own budget;
// My PC launches nothing new, so it keeps that too. The tray sets the cap
// every tick, never below what existing boxes already hold (Manager.Tick).
var MemoryBudgets = map[Mode]string{MyPC: "12GiB", Shared: "12GiB", Full: "32GiB"}

// MemoryCapKey is the project key the tray sets from MemoryBudgets.
const MemoryCapKey = "limits.memory"

// GPUSize is the size of a box asked for with the GPU and no size.
const GPUSize = "gpu"

// GPUKey is the instance config key, "true", of a box that has the GPU.
const GPUKey = "user.box.gpu"

const plusGPU = "+gpu"

// WithGPU is the label of size name with the GPU; "" is the gpu size.
func WithGPU(name string) string {
	if name == "" || name == GPUSize || strings.HasSuffix(name, plusGPU) {
		return cmp.Or(name, GPUSize)
	}
	return name + plusGPU
}

// GPUBoxes is how many GPU boxes may run at once. They share the card's time
// about evenly, but nothing divides its 8GB: past that, Windows moves the overflow
// to the PC's RAM and the jobs in both slow down (measured 2026-12-23, #745;
// docs/DESIGN.md, "The GPU box").
const GPUBoxes = 2

// GPUDevices are the Incus devices that give a box the GPU under WSL2,
// proven by hand on the PC on 2026-11-24: WSL exposes the GPU as /dev/dxg,
// its user-space libraries (libcuda, libnvidia-ml, nvidia-smi) in
// /usr/lib/wsl/lib, and Windows' driver store in /usr/lib/wsl/drivers,
// without which nvidia-smi can't reach the driver. The project must allow
// unix-char devices and these two host paths (provision/setup-host.sh).
var GPUDevices = map[string]map[string]string{
	"dxg":        {"type": "unix-char", "path": "/dev/dxg", "mode": "0666"},
	"wsllib":     {"type": "disk", "source": "/usr/lib/wsl/lib", "path": "/usr/lib/wsl/lib", "readonly": "true"},
	"wsldrivers": {"type": "disk", "source": "/usr/lib/wsl/drivers", "path": "/usr/lib/wsl/drivers", "readonly": "true"},
}

// GPUEnv is the instance config a GPU box gets beside GPUDevices, so CUDA
// programs find WSL's libcuda and nvidia-smi is on PATH. The PATH is incus
// exec's default plus the WSL folder; a login shell still adds Go to it.
// GALLIUM_DRIVER makes Mesa draw OpenGL on the card through /dev/dxg; left to
// itself it draws on the CPU.
var GPUEnv = map[string]string{
	"environment.LD_LIBRARY_PATH": "/usr/lib/wsl/lib",
	"environment.GALLIUM_DRIVER":  "d3d12",
	"environment.PATH":            "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/usr/lib/wsl/lib",
}

// StoppedKey is the instance key the tray sets on a GPU box just before it
// stops it in My PC (the value is "mypc"),
// so `box` can tell the agent its job was killed on purpose.
const StoppedKey = "user.box.stopped"

// IsGPU says whether an instance's config records that it has the GPU.
func IsGPU(config map[string]string) bool { return SizeOf(config).GPU }

// SizeKey is the instance config key that holds a box's size.
const SizeKey = "user.box.size"

// DefaultSize is the size of a box without SizeKey, and of a new box when
// none is asked for.
const DefaultSize = "medium"

// SizeNames is "mini, small, medium, large, gpu", for help text and errors.
func SizeNames() string {
	n := make([]string, len(Sizes))
	for i, s := range Sizes {
		n[i] = s.Name
	}
	return strings.Join(n, ", ")
}

// LookupSize finds a size by name or label ("medium", "medium+gpu").
func LookupSize(name string) (Size, bool) {
	name, gpu := strings.CutSuffix(name, plusGPU)
	for _, s := range Sizes {
		if s.Name == name && !(gpu && s.GPU) {
			s.GPU = s.GPU || gpu
			return s, true
		}
	}
	return Size{}, false
}

// SizeOf is the size an instance's config records, with the GPU if it has
// it; medium when the size is missing or unknown.
func SizeOf(config map[string]string) Size {
	s, ok := LookupSize(config[SizeKey])
	if !ok {
		s, _ = LookupSize(DefaultSize)
	}
	s.GPU = s.GPU || config[GPUKey] == "true"
	return s
}

// FormatBytes writes n the way Incus sizes are written: whole GiB or MiB
// when it divides evenly, else plain bytes.
func FormatBytes(n int64) string {
	switch {
	case n != 0 && n%(1<<30) == 0:
		return strconv.FormatInt(n>>30, 10) + "GiB"
	case n != 0 && n%(1<<20) == 0:
		return strconv.FormatInt(n>>20, 10) + "MiB"
	}
	return strconv.FormatInt(n, 10)
}

// ParseBytes reads an Incus size like "4GiB", "512MB" or "1073741824".
func ParseBytes(v string) (int64, bool) {
	v = strings.TrimSpace(v)
	units := []struct {
		suffix string
		mult   int64
	}{
		{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"TiB", 1 << 40}, {"PiB", 1 << 50}, {"EiB", 1 << 60},
		{"kB", 1e3}, {"KB", 1e3}, {"MB", 1e6}, {"GB", 1e9}, {"TB", 1e12}, {"PB", 1e15}, {"EB", 1e18}, {"B", 1}, {" bytes", 1},
	}
	mult := int64(1)
	for _, u := range units {
		if strings.HasSuffix(v, u.suffix) {
			v, mult = strings.TrimSuffix(v, u.suffix), u.mult
			break
		}
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || n < 0 || n > math.MaxInt64/mult {
		return 0, false
	}
	return n * mult, true
}
