//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unsafe"

	"github.com/a-Fig/agent-box/internal/wake"
	"golang.org/x/sys/windows"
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
	disk := cfg.Disk
	if disk == "" {
		disk = os.Getenv("SystemDrive") + `\`
	}
	return winReader{distro: cfg.Distro, disk: disk}, nil
}

// Up asks wsl.exe which distros run. Listing never starts one.
func (r winReader) Up(ctx context.Context) (bool, error) {
	cmd := exec.CommandContext(ctx, "wsl.exe", "-l", "--running", "-q")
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
	m := wake.Machine{At: time.Now().UTC()}
	if total := (idle1 - idle0) + (busy1 - busy0); total > 0 {
		m.CPUPct = 100 * float64(busy1-busy0) / float64(total)
	}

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

	path, err := windows.UTF16PtrFromString(r.disk)
	if err != nil {
		return wake.Machine{}, err
	}
	var free, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(path, &free, &total, &totalFree); err != nil {
		return wake.Machine{}, fmt.Errorf("free space on %s: %w", r.disk, err)
	}
	m.DiskFree = int64(free)
	return m, nil
}

// cpuTimes is the machine's idle and busy CPU time so far, in 100ns units. GetSystemTimes
// counts idle time inside kernel time.
func cpuTimes() (idle, busy uint64, err error) {
	var i, k, u windows.Filetime
	if ok, _, err := procGetSystemTimes.Call(uintptr(unsafe.Pointer(&i)), uintptr(unsafe.Pointer(&k)), uintptr(unsafe.Pointer(&u))); ok == 0 {
		return 0, 0, fmt.Errorf("GetSystemTimes: %w", err)
	}
	ticks := func(f windows.Filetime) uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) }
	return ticks(i), ticks(k) + ticks(u) - ticks(i), nil
}
