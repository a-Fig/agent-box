package main

import "strings"

// process is what the waker reads of one running process to tell Tailscale's own from
// the rest.
type process struct {
	parent  uint32
	created int64 // when it started, in the system's own ticks: only compared
	name    string
	session uint32
}

// tailscaledExe is the program the Tailscale service runs, and starts a second copy of.
const tailscaledExe = "tailscaled.exe"

// fromTailscale says whether owner, the process at the caller's end of a connection, is
// Tailscale's: svc, the service's own process, or the worker that process started.
//
// A process's parent is only a number written down when it started, and Windows hands a
// dead process's number to a new one. So a worker must also have started after the service
// process did: a program whose parent died, and whose parent's number the service later
// got on a restart, started before it. That is the check that carries the weight. The
// worker must also carry tailscaled's name and run in the service's session, which a
// program started at the desktop doesn't (one started over SSH or by a background task can).
func fromTailscale(owner, svc uint32, procs map[uint32]process) bool {
	if owner == 0 || svc == 0 {
		return false
	}
	if owner == svc {
		return true
	}
	p, ok := procs[owner]
	s, found := procs[svc]
	return ok && found && p.parent == svc && p.created >= s.created && p.session == s.session &&
		strings.EqualFold(p.name, tailscaledExe)
}
