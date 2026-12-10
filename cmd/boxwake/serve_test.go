package main

import "testing"

func TestFromTailscale(t *testing.T) {
	const svc, worker = 6652, 8208
	procs := map[uint32]process{
		svc:    {parent: 900, created: 1000, name: "tailscaled.exe", session: 0},
		worker: {parent: svc, created: 1010, name: "Tailscaled.exe", session: 0},
		// A worker started in the same tick of the clock as its service.
		8209: {parent: svc, created: 1000, name: "tailscaled.exe", session: 0},
		// A program that named itself tailscaled.exe. Its parent died long ago, and the
		// service, restarted since, now has that parent's number.
		4000: {parent: svc, created: 990, name: "tailscaled.exe", session: 1},
		// The same, but started after the service: still not in the service's session.
		4001: {parent: svc, created: 1020, name: "tailscaled.exe", session: 1},
		// Something else the service started.
		4002: {parent: svc, created: 1020, name: "cmd.exe", session: 0},
		// A grandchild of the service, and an ordinary program.
		4003: {parent: worker, created: 1030, name: "tailscaled.exe", session: 0},
		4004: {parent: 5000, created: 1030, name: "curl.exe", session: 1},
		// Started before the service in its session, with its number as parent.
		4005: {parent: svc, created: 999, name: "tailscaled.exe", session: 0},
	}
	for owner, want := range map[uint32]bool{
		svc: true, worker: true, 8209: true,
		4000: false, 4001: false, 4002: false, 4003: false, 4004: false, 4005: false,
		7777: false, // not running any more
		0:    false,
	} {
		if got := fromTailscale(owner, svc, procs); got != want {
			t.Errorf("process %d (%+v) counted as Tailscale's: %v, want %v", owner, procs[owner], got, want)
		}
	}
	// With no service process to compare against, nothing passes but the service itself,
	// and with no service at all, nothing.
	if fromTailscale(worker, svc, map[uint32]process{worker: procs[worker]}) {
		t.Error("a worker passed with its service missing from the process list")
	}
	if fromTailscale(worker, 0, procs) || fromTailscale(0, 0, procs) {
		t.Error("something passed with no service process")
	}
}
