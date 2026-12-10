//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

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
}

func newReader(cfg config) (wake.Reader, error) {
	r := winReader{distro: cfg.Distro, disk: cfg.Disk}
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
func (r winReader) Up(ctx context.Context) (bool, error) {
	// wsl.exe lists nothing both when the distro is stopped and when it doesn't exist for
	// this account (a mistyped name, or a task running as someone else). Only the first is "off".
	if ok, err := distroRegistered(r.distro); err != nil {
		return false, fmt.Errorf("reading WSL's distros: %w", err)
	} else if !ok {
		return false, fmt.Errorf("this Windows account has no WSL distro named %q", r.distro)
	}
	cmd := exec.CommandContext(ctx, wslExe(), "-l", "--running", "-q")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	out, err := cmd.Output()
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

func (r winReader) Machine(ctx context.Context) (wake.Machine, error) {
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
	m := wake.Machine{At: time.Now().UTC(), CPUPct: cpuPct(idle0, busy0, idle1, busy1)}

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

	free, err := r.diskFree()
	if err != nil {
		return wake.Machine{}, err
	}
	m.DiskFree = free
	return m, nil
}

// diskFree is the space this account can use on the drive that holds the distro's disk.
func (r winReader) diskFree() (int64, error) {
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
