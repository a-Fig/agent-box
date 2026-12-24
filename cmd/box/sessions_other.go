//go:build !windows

package main

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// lockFile opens path, making it if needed, and locks it, shared or exclusive. Without wait it
// returns errLocked when someone else holds it. Unlike Go's own files it stays open, and locked,
// in the program become starts.
func lockFile(path string, exclusive, wait bool) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT, 0o600)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	how := unix.LOCK_SH
	if exclusive {
		how = unix.LOCK_EX
	}
	if !wait {
		how |= unix.LOCK_NB
	}
	for {
		err = unix.Flock(fd, how)
		if err != unix.EINTR {
			break
		}
	}
	if err != nil {
		unix.Close(fd)
		if err == unix.EWOULDBLOCK {
			return nil, errLocked
		}
		return nil, &os.PathError{Op: "lock", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

// become replaces this process with another program, so signals, exit codes, the terminal and
// the streams are its own. It returns only if that failed.
func become(path string, argv []string) int {
	err := unix.Exec(path, argv, os.Environ())
	fmt.Fprintf(os.Stderr, "box: %s: %v\n", path, err)
	return 126
}

// reclaim asks the kernel, through memory.reclaim, to take back the memory a cgroup holds now, and
// no more, so it doesn't go on fighting for pages that come back into use meanwhile.
// It answers EAGAIN when some was still in use, as it always is here. os.WriteFile would take that
// for "try again" and never return.
func reclaim(cgroup string) error {
	held, err := os.ReadFile(filepath.Join(cgroup, "memory.current"))
	if err != nil {
		return err
	}
	path := filepath.Join(cgroup, "memory.reclaim")
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer unix.Close(fd)
	if _, err := unix.Write(fd, held); err != nil && err != unix.EAGAIN {
		return &os.PathError{Op: "write", Path: path, Err: err}
	}
	return nil
}
