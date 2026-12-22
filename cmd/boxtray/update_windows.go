//go:build windows

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/a-Fig/agent-box/internal/mode"
	"github.com/a-Fig/agent-box/internal/update"
	"github.com/a-Fig/agent-box/internal/version"
	"golang.org/x/sys/windows"
)

// afterUpdate is the flag a restart passes to the new boxtray: its mutexes may still be held by
// the process it replaces for a moment, so it waits for them instead of exiting.
const afterUpdate = "--after-update"

// autoUpdater is the updater the mode loop runs, or nil when AGENT_BOX_NO_UPDATE is set. It reads
// the host's update choice through setting at each hourly check.
func autoUpdater(args []string, setting func(context.Context) (string, string, error), logf func(string, ...any), restart func(start func() bool)) *trayUpdater {
	if update.EnvOff(os.Getenv(update.NoUpdateEnv)) {
		logf("update: off (AGENT_BOX_NO_UPDATE)")
		return nil
	}
	u := newTrayUpdater(args, logf, restart)
	if u != nil {
		u.Setting = setting
		u.Box = boxAuto(logf)
		u.BoxStamp = filepath.Join(filepath.Dir(logPath()), "update.json") // beside box's jobs folder
	}
	return u
}

// boxAuto runs `box update --auto` with the box.exe on PATH, or nil when there is none: box.exe
// does its own update, and the tray only starts it (#552).
func boxAuto(logf func(string, ...any)) func(context.Context, ...string) (string, error) {
	exe, err := exec.LookPath("box")
	if err != nil {
		logf("update: no box.exe on PATH, so the tray doesn't update box")
		return nil
	}
	return func(ctx context.Context, args ...string) (string, error) {
		out, err := hidden(exec.CommandContext(ctx, exe, args...)).CombinedOutput()
		return string(out), err
	}
}

// newTrayUpdater is this process's updater. args are the process's own (without the program),
// passed on to the new boxtray; restart handles when to start it and exit.
func newTrayUpdater(args []string, logf func(string, ...any), restart func(start func() bool)) *trayUpdater {
	exe, err := os.Executable()
	if err != nil {
		logf("update: off (%v)", err)
		return nil
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	args = slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a == afterUpdate })
	return &trayUpdater{Exe: exe, Pin: filepath.Join(filepath.Dir(logPath()), "boxtray-update.json"), Tag: version.Tag, GitHub: update.Client{}, Run: runHidden, Now: time.Now, Logf: logf,
		Restart: func() {
			restart(func() bool {
				cmd := exec.Command(exe, append(args, afterUpdate)...)
				// Its own process group, and out of the scheduled task's job object when the job
				// allows it, so it outlives this process.
				cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_BREAKAWAY_FROM_JOB}
				err := cmd.Start()
				if errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
					cmd = exec.Command(exe, append(args, afterUpdate)...)
					cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
					err = cmd.Start()
				}
				if err != nil {
					logf("update: can't start %s (%v): carrying on with this one", exe, err)
					return false
				}
				logf("exit: replaced by the updated boxtray (pid %d)", cmd.Process.Pid)
				cmd.Process.Release()
				return true
			})
		}}
}

// installByHand is `boxtray.exe --update <tag>`. A windowsgui exe has no console, so it says what
// it did in boxtray.log and its exit code.
func installByHand(tag string) int {
	lg = openLog(logPath(), maxLogBytes)
	u := newTrayUpdater(nil, lg.Printf, nil) // AGENT_BOX_NO_UPDATE stops the hourly check, not this
	if u == nil {
		return 1
	}
	u.Setting = projectSetting(mode.CLI{Run: wslIncus}) // to pin against the host's channel
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := u.Install(ctx, tag); err != nil {
		lg.Printf("--update %s: %v", tag, err)
		return 1
	}
	lg.Printf("--update: installed %s (the old one is %s)", tag, update.OldPath(u.Exe))
	return 0
}

func runHidden(ctx context.Context, exe string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := hidden(exec.CommandContext(ctx, exe, args...)).Output()
	return string(out), err
}

// takeMutex creates the named mutex and reports false only if another process already holds it.
// Any other failure lets this process go on, as before. After an update it waits for the process
// it replaces to let go.
func takeMutex(name string) bool {
	wait := slices.Contains(os.Args[1:], afterUpdate)
	deadline := time.Now().Add(20 * time.Second)
	delay := 25 * time.Millisecond
	for {
		h, err := createMutex(name) // held for the life of the process
		held := errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
		if !held {
			return true
		}
		if h != 0 {
			windows.CloseHandle(h)
		}
		if !wait || time.Now().After(deadline) {
			return false
		}
		time.Sleep(delay)
		delay = min(delay*2, 500*time.Millisecond)
	}
}
