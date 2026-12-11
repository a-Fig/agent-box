//go:build windows

package main

import (
	"errors"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// takeOverWait is how long a new waker waits for the one it replaces to exit.
const takeOverWait = 20 * time.Second

// onlyWaker says whether this is the one waker for listen, and holds that for the life of the
// process. A waker that updated itself runs outside its Scheduled Task, so the task's next logon
// starts a second one, which leaves it to the first. With wait it gives the waker it replaces time
// to exit. Only a name another process holds makes it false: any other failure lets this one run.
func onlyWaker(listen string, wait bool) bool {
	// Global: the task's wakers run in session 0, one started by hand in its owner's.
	name, err := windows.UTF16PtrFromString(`Global\agent-box-boxwake-` + strings.ReplaceAll(listen, `\`, "_"))
	if err != nil {
		return true
	}
	for deadline := time.Now().Add(takeOverWait); ; time.Sleep(100 * time.Millisecond) {
		h, err := windows.CreateMutex(nil, false, name)
		if !errors.Is(err, windows.ERROR_ALREADY_EXISTS) && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return true
		}
		if h != 0 {
			windows.CloseHandle(h)
		}
		if !wait || time.Now().After(deadline) {
			return false
		}
	}
}

// startDetached starts exe outside the Scheduled Task's job, so it outlives this process: Windows
// may end a job's processes with its task. A job that doesn't allow that gets it started inside.
func startDetached(exe string, args []string) (*exec.Cmd, error) {
	start := func(flags uint32) (*exec.Cmd, error) {
		cmd := exec.Command(exe, args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP | flags}
		return cmd, cmd.Start()
	}
	cmd, err := start(windows.CREATE_BREAKAWAY_FROM_JOB)
	if errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
		cmd, err = start(0)
	}
	return cmd, err
}

func noWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
}
