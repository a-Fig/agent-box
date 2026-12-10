//go:build !windows

package main

import (
	"errors"
	"net/netip"
)

// viaServe can't tell who made a connection off Windows yet, so it vouches for none
// (reader_other.go: the waker runs on a Windows overflow host only, for now).
func viaServe(netip.AddrPort, netip.AddrPort) (bool, error) {
	return false, errors.New("boxwake can tell tailscale serve's connections on Windows only, for now")
}
