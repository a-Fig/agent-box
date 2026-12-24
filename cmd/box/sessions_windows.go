package main

import (
	"errors"
	"fmt"
	"os"
)

// Only the sessions box, which is Linux, runs commands for sessions (sessions_other.go).

func lockFile(path string, exclusive, wait bool) (*os.File, error) {
	return nil, errors.New("cloud sessions' machines are used from Linux only")
}

func become(path string, argv []string) int {
	fmt.Fprintln(os.Stderr, "box: this runs only in the sessions box")
	return 126
}

func reclaim(cgroup string) error { return nil }
