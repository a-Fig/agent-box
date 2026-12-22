//go:build windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/a-Fig/agent-box/internal/mode"
	"golang.org/x/sys/windows"
)

// keepAliveTask is the scheduled task provision/install-pc.ps1 registers: its
// `wsl.exe -d agents --exec sleep infinity` keeps the distro running. When the
// distro is terminated that wsl.exe exits 1 and the task doesn't rerun it.
const keepAliveTask = "agent-box-wsl-keepalive"

var (
	shell32  = windows.NewLazySystemDLL("shell32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procPowerCreate = kernel32.NewProc("PowerCreateRequest")
	procPowerSet    = kernel32.NewProc("PowerSetRequest")
	procPowerClear  = kernel32.NewProc("PowerClearRequest")
)

// hidden stops wsl.exe from flashing a console window.
func hidden(cmd *exec.Cmd) *exec.Cmd {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd
}

// Every wsl.exe call has a deadline, so a hung WSL can't stall the mode
// loop for good: the next tick tries again.
const (
	wslIncusTimeout     = 30 * time.Second
	wslRootTimeout      = mode.ReclaimTimeout + 15*time.Second // the reclaim's own bound, plus start-up
	wslListTimeout      = 10 * time.Second
	wslTerminateTimeout = time.Minute
	schtasksTimeout     = 30 * time.Second
)

// wslIncus runs `incus <args>` inside the agents distro. Inside WSL the
// root user talks to Incus over the local socket, which is admin. It runs
// with --exec, without a shell: a shell ate the quotes of a JSON project
// value (the chosen mode and the mode request), found live on 2026-11-24.
func wslIncus(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, wslIncusTimeout)
	defer cancel()
	full := append([]string{"-d", distro, "-u", "root", "--exec", "incus"}, args...)
	return hidden(exec.CommandContext(ctx, "wsl.exe", full...)).Output()
}

// wslRoot runs a command as root inside the agents distro, without a shell
// in between (--exec), for the cgroup writes Incus has no command for.
func wslRoot(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, wslRootTimeout)
	defer cancel()
	full := append([]string{"-d", distro, "-u", "root", "--exec"}, args...)
	return hidden(exec.CommandContext(ctx, "wsl.exe", full...)).Output()
}

// newCacheDrop is the cacheDrop both enforcers use on the PC.
func newCacheDrop(s *winSensors, busy func() bool) *cacheDrop {
	return &cacheDrop{
		hostUp: s.HostUp,
		run: func(ctx context.Context) error {
			_, err := wslRoot(ctx, "sh", "-c", dropCachesScript)
			return err
		},
		logf: lg.Printf,
		busy: busy,
	}
}

// runningDistros asks wsl.exe which distros run. It never starts one.
func runningDistros(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, wslListTimeout)
	defer cancel()
	out, err := hidden(exec.CommandContext(ctx, "wsl.exe", "-l", "--running", "-q")).Output()
	return distroNames(out), err
}

// shutdownWSL stops every distro and the WSL VM.
func shutdownWSL(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, wslTerminateTimeout)
	defer cancel()
	if err := hidden(exec.CommandContext(ctx, "wsl.exe", "--shutdown")).Run(); err != nil {
		return fmt.Errorf("wsl --shutdown: %w", err)
	}
	return nil
}

const shutdownBatchSep = "\n---BOXTRAY-SHUTDOWN-SEP---\n"

const shutdownBatchScript = "set -e\n" +
	"incus project show " + mode.Project + " --format json\n" +
	"printf '\\n---BOXTRAY-SHUTDOWN-SEP---\\n'\n" +
	"incus list --all-projects --format json\n" +
	"printf '\\n---BOXTRAY-SHUTDOWN-SEP---\\n'\n" +
	"incus operation list --all-projects --format json\n"

type wslShutdownIncus struct {
	mode.CLI
}

func (w wslShutdownIncus) ShutdownSnapshot(ctx context.Context) (map[string]string, []mode.Instance, []mode.Operation, error) {
	ctx, cancel := context.WithTimeout(ctx, wslIncusTimeout)
	defer cancel()
	out, err := wslRoot(ctx, "sh", "-c", shutdownBatchScript)
	if err != nil {
		return nil, nil, nil, err
	}
	parts := bytes.Split(out, []byte(shutdownBatchSep))
	if len(parts) != 3 {
		return nil, nil, nil, fmt.Errorf("unexpected shutdown snapshot (%d sections)", len(parts))
	}
	var proj struct {
		Config map[string]string `json:"config"`
	}
	if err := json.Unmarshal(parts[0], &proj); err != nil {
		return nil, nil, nil, fmt.Errorf("parse incus project show: %w", err)
	}
	var ins []mode.Instance
	if err := json.Unmarshal(parts[1], &ins); err != nil {
		return nil, nil, nil, fmt.Errorf("parse incus list: %w", err)
	}
	var allOps, openOps []mode.Operation
	if err := json.Unmarshal(parts[2], &allOps); err != nil {
		return nil, nil, nil, fmt.Errorf("parse incus operation list: %w", err)
	}
	for _, op := range allOps {
		switch strings.ToLower(op.Status) {
		case "success", "failure", "cancelled":
		default:
			openOps = append(openOps, op)
		}
	}
	return proj.Config, ins, openOps, nil
}

// newShutdown is the wslShutdown both enforcers use on the PC.
func newShutdown(host *hostFile, drop *cacheDrop, aside func() bool) *wslShutdown {
	return &wslShutdown{inc: wslShutdownIncus{mode.CLI{Run: wslIncus}}, host: host.load, distros: runningDistros,
		stop: shutdownWSL, aside: aside, drop: drop, logf: lg.Printf}
}

// winSensors implements Sensors with Windows APIs.
type winSensors struct {
	mu      sync.Mutex
	request windows.Handle // power request handle, 0 when not held
}

// HostUp asks wsl.exe which distros run. It never starts one.
func (*winSensors) HostUp(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, wslListTimeout)
	defer cancel()
	out, err := hidden(exec.CommandContext(ctx, "wsl.exe", "-l", "--running", "-q")).Output()
	return err == nil && distroListed(out, distro)
}

// StartHost runs the keep-alive task, which starts the distro and keeps it
// running outside this process. With the task already running it does nothing
// (MultipleInstances IgnoreNew).
func (*winSensors) StartHost(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, schtasksTimeout)
	defer cancel()
	out, err := hidden(exec.CommandContext(ctx, "schtasks.exe", "/run", "/tn", keepAliveTask)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("schtasks /run %s: %v: %s", keepAliveTask, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// reasonContext is REASON_CONTEXT with a simple string. The union is as big
// as its largest member (the detailed form), hence the padding.
type reasonContext struct {
	version uint32
	flags   uint32
	reason  *uint16
	_       [2]uintptr
}

// HoldAwake keeps the PC from sleeping while on is true, with a Windows power
// request (unlike SetThreadExecutionState it isn't tied to one OS thread).
func (w *winSensors) HoldAwake(on bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if on && w.request == 0 {
		reason, _ := windows.UTF16PtrFromString("Agent Box instances are running")
		rc := reasonContext{flags: 1 /* POWER_REQUEST_CONTEXT_SIMPLE_STRING */, reason: reason}
		h, _, _ := procPowerCreate.Call(uintptr(unsafe.Pointer(&rc)))
		if windows.Handle(h) == windows.InvalidHandle || h == 0 {
			return
		}
		const powerRequestSystemRequired = 1
		if ok, _, _ := procPowerSet.Call(h, powerRequestSystemRequired); ok == 0 {
			windows.CloseHandle(windows.Handle(h))
			return
		}
		w.request = windows.Handle(h)
	} else if !on && w.request != 0 {
		procPowerClear.Call(uintptr(w.request), 1)
		windows.CloseHandle(w.request)
		w.request = 0
	}
}
