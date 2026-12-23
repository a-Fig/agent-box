//go:build !windows

package main

import (
	"fmt"
	"os"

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
