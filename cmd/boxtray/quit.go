package main

import (
	"sync"
	"time"

	"github.com/a-Fig/agent-box/internal/mode"
)

// quitTimeout bounds each of Quit's waits: the mode loop and a release in flight.
const quitTimeout = 30 * time.Second

// releaseMemory is the tray's Release memory. One release runs at a time;
// while it runs, no tick, reclaim or swap call starts a wsl.exe that would
// bring the distro back. It ends the release before poke, so the tick that wakes starts the distro
// again, without the boxes' memory (#204).
func releaseMemory(mgr *mode.Manager, drop *cacheDrop, terminate func() error, poke func(), logf func(string, ...any)) {
	if !mgr.BeginRelease() {
		logf("release memory: already running")
		return
	}
	if drop != nil {
		drop.stop()
	}
	if err := terminate(); err != nil {
		logf("release memory: wsl --terminate: %v", err)
	} else if drop != nil {
		drop.arm()
	}
	mgr.EndRelease()
	poke()
}

// beforeQuit waits for Release memory to finish, at most limit. With none in
// flight it returns at once. A pick no tick has stored in the project is in
// host.json, which the next enforcer starts from. The tray menu and mode loop
// must have stopped taking actions.
func beforeQuit(releases *sync.WaitGroup, limit time.Duration, logf func(string, ...any)) {
	done := make(chan struct{})
	go func() { releases.Wait(); close(done) }()
	select {
	case <-done:
		return
	default:
	}
	logf("quit: waiting for Release memory to finish")
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-done:
		logf("quit: Release memory finished")
	case <-timer.C:
		logf("quit: gave up waiting for Release memory after %s", limit)
	}
}

// finishUpdate starts the replacement after the slow work. Even older
// binaries (v0.1.7) give the outgoing tray only 20 s to free its mutex.
func finishUpdate(releases *sync.WaitGroup, limit time.Duration, logf func(string, ...any), start func() bool) bool {
	beforeQuit(releases, limit, logf)
	return start()
}
