//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

// startOutsideJob starts exe in dir as a child of Windows' WMI service rather than of this process,
// so it isn't in this process's job object. T3 puts each agent session in one that refuses breakaway,
// and ends everything in it when it releases an idle session (after 2 or 30 minutes, going by T3's
// code on 2026-12-26). The new process gets the user's own environment, not this one's.
func startOutsideJob(dir, exe string, args ...string) error {
	line := []string{syscall.EscapeArg(exe)}
	for _, arg := range args {
		line = append(line, syscall.EscapeArg(arg))
	}
	// The command line goes through the environment, so PowerShell doesn't parse it.
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		`$ErrorActionPreference = 'Stop'
$hidden = New-CimInstance -ClassName Win32_ProcessStartup -ClientOnly -Property @{ShowWindow = [uint16]0}
$r = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{CommandLine = $env:BOX_START_LINE; CurrentDirectory = $env:BOX_START_DIR; ProcessStartupInformation = $hidden}
exit $r.ReturnValue`)
	cmd.Env = append(os.Environ(), "BOX_START_LINE="+strings.Join(line, " "), "BOX_START_DIR="+dir)
	hideWindow(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("can't start a process outside this session: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
