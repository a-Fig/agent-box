//go:build !windows

package main

import "os/exec"

// boxwake runs on a Windows overflow host only, for now (reader_other.go).
func onlyWaker(string, bool) bool { return true }

func startDetached(exe string, args []string) (*exec.Cmd, error) {
	cmd := exec.Command(exe, args...)
	return cmd, cmd.Start()
}

func noWindow(*exec.Cmd) {}
