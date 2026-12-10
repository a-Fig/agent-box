//go:build !windows

package main

import (
	"errors"

	"github.com/a-Fig/agent-box/internal/wake"
)

// newReader has no reader off Windows yet: a Linux overflow host's runtime isn't a WSL
// distro, and its waker waits on that host's setup (#439, "Left for later").
func newReader(config) (wake.Reader, error) {
	return nil, errors.New("boxwake runs on a Windows overflow host only, for now")
}
