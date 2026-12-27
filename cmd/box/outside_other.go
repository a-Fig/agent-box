//go:build !windows

package main

import "errors"

// startOutsideJob is Windows only: elsewhere a detached process is in no job object.
func startOutsideJob(dir, exe string, args ...string) error { return errors.ErrUnsupported }
