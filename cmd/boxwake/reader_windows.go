//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/a-Fig/agent-box/internal/mode"
	"github.com/a-Fig/agent-box/internal/wake"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	kernel32             = windows.NewLazySystemDLL("kernel32.dll")
	procGetSystemTimes   = kernel32.NewProc("GetSystemTimes")
	procGlobalMemoryStat = kernel32.NewProc("GlobalMemoryStatusEx")
)

// cpuSample is how long the CPU reading watches the machine. It is read only when someone
// asks, so an idle waker does no work at all between questions.
const cpuSample = 200 * time.Millisecond

// winReader reads a Windows host: its one WSL distro and the machine around it.
type winReader struct {
	distro string
	disk   string

	mu   sync.Mutex
	keep *exec.Cmd // the wsl.exe that holds the distro up, while this waker started it
}

func newReader(cfg config) (wake.Reader, error) {
	r := &winReader{distro: cfg.Distro, disk: cfg.Disk}
	if r.disk == "" {
		r.disk = os.Getenv("SystemDrive") + `\`
	}
	if _, err := r.diskFree(); err != nil {
		return nil, err
	}
	return r, nil
}

// wslExe is Windows's own wsl.exe, not whatever PATH finds first.
func wslExe() string {
	if root := os.Getenv("SystemRoot"); root != "" {
		return filepath.Join(root, "System32", "wsl.exe")
	}
	return "wsl.exe"
}

// distroRegistered reports whether this Windows account has a WSL distro of that name. WSL
// keeps its distros per account in the registry, and reading it touches nothing of WSL.
func distroRegistered(name string) (bool, error) {
	lxss, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Lxss`, registry.ENUMERATE_SUB_KEYS)
	if errors.Is(err, registry.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer lxss.Close()
	ids, err := lxss.ReadSubKeyNames(-1)
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		k, err := registry.OpenKey(lxss, id, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		got, _, err := k.GetStringValue("DistributionName")
		k.Close()
		if err == nil && strings.EqualFold(got, name) {
			return true, nil
		}
	}
	return false, nil
}

// Up asks wsl.exe which distros run. Listing never starts one.
func (r *winReader) Up(ctx context.Context) (bool, error) {
	// wsl.exe lists nothing both when the distro is stopped and when it doesn't exist for
	// this account (a mistyped name, or a task running as someone else). Only the first is "off".
	if ok, err := distroRegistered(r.distro); err != nil {
		return false, fmt.Errorf("reading WSL's distros: %w", err)
	} else if !ok {
		return false, fmt.Errorf("this Windows account has no WSL distro named %q", r.distro)
	}
	out, err := hidden(ctx, "-l", "--running", "-q").Output()
	if ctx.Err() != nil {
		return false, fmt.Errorf("wsl.exe -l --running: %w", ctx.Err())
	}
	// With no distro running wsl.exe exits non-zero and lists nothing: that is "off".
	// Anything else that isn't an exit code means wsl.exe didn't run.
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return false, err
	}
	return distroListed(out, r.distro), nil
}

// hidden is a wsl.exe command with no console window.
func hidden(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, wslExe(), args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd
}

// readyUnits are the services a runtime that takes runs has up: Incus for the boxes, boxd
// for the queue and the page, and Tailscale, which is how box reaches both.
var readyUnits = []string{"incus", "agent-box-boxd", "tailscaled"}

// Ready asks the distro's systemd whether every one of readyUnits is active. Running a
// command in a distro starts it, so only a start asks, of the distro it is starting.
func (r *winReader) Ready(ctx context.Context) (bool, error) {
	// No --quiet: with several units systemctl's exit code says only that one is active.
	args := append([]string{"-d", r.distro, "-u", "root", "--exec", "systemctl", "is-active"}, readyUnits...)
	out, err := hidden(ctx, args...).Output()
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || ctx.Err() != nil) {
		return false, err
	}
	if allActive(out, len(readyUnits)) {
		return true, nil
	}
	// What systemctl, or wsl.exe in its place, said goes into the start's reason.
	said := strings.Join(strings.Fields(strings.ReplaceAll(string(out), "\x00", "")), " ")
	if said == "" && exit != nil {
		said = strings.Join(strings.Fields(strings.ReplaceAll(string(exit.Stderr), "\x00", "")), " ")
	}
	if said == "" {
		return false, nil
	}
	return false, fmt.Errorf("systemctl is-active %s: %s", strings.Join(readyUnits, " "), said)
}

// Start holds the distro up the way the PC's keep-alive task does (provision/install-pc.ps1):
// one `wsl.exe -d <distro> --exec sleep infinity`, which starts the distro and stops WSL
// from shutting it down as idle. It names the distro, so no other distro is touched.
func (r *winReader) Start(context.Context) error {
	if ok, err := distroRegistered(r.distro); err != nil {
		return fmt.Errorf("reading WSL's distros: %w", err)
	} else if !ok {
		return fmt.Errorf("this Windows account has no WSL distro named %q", r.distro)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.keep != nil {
		return nil
	}
	// It outlives the request that asked for it, so it takes no request's context.
	cmd := hidden(context.Background(), "-d", r.distro, "--exec", "sleep", "infinity")
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting the %s distro: %w", r.distro, err)
	}
	r.keep = cmd
	go func() {
		cmd.Wait()
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.keep == cmd {
			r.keep = nil
		}
	}()
	return nil
}

// Stop lets go of the distro and terminates it: `wsl.exe --terminate <distro>`, never
// `--shutdown`, which would take the machine's other distros down too.
func (r *winReader) Stop(ctx context.Context) error {
	r.mu.Lock()
	keep := r.keep
	r.keep = nil // so a start right after this one launches its own
	r.mu.Unlock()
	if keep != nil {
		keep.Process.Kill()
	}
	if out, err := hidden(ctx, "--terminate", r.distro).CombinedOutput(); err != nil {
		return fmt.Errorf("wsl.exe --terminate %s: %w: %s", r.distro, err, strings.TrimSpace(strings.ReplaceAll(string(out), "\x00", "")))
	}
	return nil
}

// boxdPath is where provision/setup-host.sh installs boxd in the distro.
const boxdPath = "/opt/agent-box/bin/boxd"

// Idle and Drain ask the distro's boxd, with `boxd -idle` and `boxd -drain` run inside it:
// boxd answers on the distro's own loopback, to the host's owner.
func (r *winReader) Idle(ctx context.Context) (bool, string, error) { return r.askBoxd(ctx, "-idle") }

func (r *winReader) Drain(ctx context.Context) (bool, string, error) {
	return r.askBoxd(ctx, "-drain")
}

func (r *winReader) askBoxd(ctx context.Context, flag string) (bool, string, error) {
	out, err := hidden(ctx, "-d", r.distro, "-u", "root", "--exec", boxdPath, flag).Output()
	if err == nil {
		return true, "", nil
	}
	said := strings.Join(strings.Fields(strings.ReplaceAll(string(out), "\x00", "")), " ")
	var exit *exec.ExitError
	if errors.As(err, &exit) && ctx.Err() == nil {
		if exit.ExitCode() == wake.ExitHolds && said != "" {
			return false, said, nil
		}
		said = strings.TrimSpace(said + " " + strings.Join(strings.Fields(strings.ReplaceAll(string(exit.Stderr), "\x00", "")), " "))
	}
	return false, "", fmt.Errorf("boxd %s in the %s distro: %w: %s", flag, r.distro, err, said)
}

// Limit sets the caps of the project the boxes live in, with the distro's own incus, held
// inside what the distro has (vmCaps). An overflow host's project is always agents (cmd/box
// refuses a waker on any other).
func (r *winReader) Limit(ctx context.Context, cpus int, memory int64) error {
	vm, err := hidden(ctx, "-d", r.distro, "-u", "root", "--exec", "sh", "-c", vmRead).Output()
	if err != nil {
		return fmt.Errorf("reading the %s distro's CPUs and memory: %w", r.distro, err)
	}
	if cpus, memory = vmCaps(vm, cpus, memory); cpus < 1 || memory < 1<<30 {
		return fmt.Errorf("the %s distro has too little for a box: caps of %d CPUs and %s", r.distro, cpus, mode.FormatBytes(memory))
	}
	out, err := hidden(ctx, "-d", r.distro, "-u", "root", "--exec", "incus", "project", "set", "agents",
		"limits.cpu="+strconv.Itoa(cpus), "limits.memory="+mode.FormatBytes(memory)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("incus project set agents: %w: %s", err, strings.Join(strings.Fields(strings.ReplaceAll(string(out), "\x00", "")), " "))
	}
	return nil
}

func (r *winReader) Machine(ctx context.Context) (wake.Machine, error) {
	idle0, busy0, err := cpuTimes()
	if err != nil {
		return wake.Machine{}, err
	}
	select {
	case <-ctx.Done():
		return wake.Machine{}, ctx.Err()
	case <-time.After(cpuSample):
	}
	idle1, busy1, err := cpuTimes()
	if err != nil {
		return wake.Machine{}, err
	}
	m := wake.Machine{At: time.Now().UTC(), CPUPct: cpuPct(idle0, busy0, idle1, busy1), CPUs: runtime.NumCPU()}

	// MEMORYSTATUSEX
	var mem struct {
		length               uint32
		memoryLoad           uint32
		totalPhys, availPhys uint64
		totalPage, availPage uint64
		totalVirt, availVirt uint64
		availExtendedVirtual uint64
	}
	mem.length = uint32(unsafe.Sizeof(mem))
	if ok, _, err := procGlobalMemoryStat.Call(uintptr(unsafe.Pointer(&mem))); ok == 0 {
		return wake.Machine{}, fmt.Errorf("GlobalMemoryStatusEx: %w", err)
	}
	m.MemTotal, m.MemFree = int64(mem.totalPhys), int64(mem.availPhys)
	// Read, never written: the file is the owner's, and every distro's.
	cfg, _ := os.ReadFile(filepath.Join(os.Getenv("USERPROFILE"), ".wslconfig"))
	m.RuntimeMax = wslMemory(string(cfg), m.MemTotal)

	free, err := r.diskFree()
	if err != nil {
		return wake.Machine{}, err
	}
	m.DiskFree = free
	return m, nil
}

// diskFree is the space this account can use on the drive that holds the distro's disk.
func (r *winReader) diskFree() (int64, error) {
	path, err := windows.UTF16PtrFromString(r.disk)
	if err != nil {
		return 0, err
	}
	var free, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(path, &free, &total, &totalFree); err != nil {
		return 0, fmt.Errorf("free space on %s: %w", r.disk, err)
	}
	return int64(free), nil
}

// cpuTimes is the machine's idle and busy CPU time so far, in 100ns units. GetSystemTimes
// counts idle time inside kernel time.
func cpuTimes() (idle, busy uint64, err error) {
	var i, k, u windows.Filetime
	if ok, _, err := procGetSystemTimes.Call(uintptr(unsafe.Pointer(&i)), uintptr(unsafe.Pointer(&k)), uintptr(unsafe.Pointer(&u))); ok == 0 {
		return 0, 0, fmt.Errorf("GetSystemTimes: %w", err)
	}
	ticks := func(f windows.Filetime) uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) }
	total := ticks(k) + ticks(u)
	if total < ticks(i) {
		// Windows adds the counters up without a lock; a sample like this can't be used.
		return 0, 0, errors.New("GetSystemTimes: idle time above the total")
	}
	return ticks(i), total - ticks(i), nil
}
