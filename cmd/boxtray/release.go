package main

import (
	"context"
	"sync"

	"github.com/a-Fig/agent-box/internal/mode"
)

// dropCachesScript frees the page cache and reclaimable slab and compacts
// memory. autoMemoryReclaim=gradual alone left about 10GB of cache in
// vmmemWSL on 2026-11-30 (#365), some 2.2GB of it slab (dentries, inodes),
// which is why it writes 3: 1 frees only the page cache. After a Release
// memory, `wsl --terminate` stops the distro, not the WSL VM, so the
// restarted distro's startup cache would stay too (#214). The cache is the
// WSL VM kernel's, shared by every distro in the VM, so the drop is VM-wide.
// The commands chain with &&, so a failed drop cannot log success just
// because compaction ran. It has no double quotes or backslashes, so it
// passes through wsl.exe's command line intact.
const dropCachesScript = `sync && echo 3 > /proc/sys/vm/drop_caches && echo 1 > /proc/sys/vm/compact_memory`

// Why a drop is owed; the log lines start with it.
const (
	dropRelease = "release memory"
	dropMyPC    = "switch to My PC"
)

// cacheDrop drops the cache once after a Release memory, when a tick sees
// the distro running again, and once after a switch to My PC (#366), when a
// tick without errors finds no box running and no reclaim in flight. One
// drop covers both, when Release memory's is due: it doesn't wait for that.
// It runs in the background so a slow `sync` cannot hold up the mode loop.
// A failed drop is logged once and left to WSL reclaim.
//
// The drop calls wsl.exe, so it coordinates with Release memory like the
// background reclaim work does: observe starts nothing while a release
// runs (busy), and stop cancels an in-flight drop and waits for it, so
// its call cannot start the distro again during the next termination.
type cacheDrop struct {
	hostUp func(context.Context) bool
	run    func(context.Context) error
	logf   func(format string, args ...any)
	busy   func() bool // a Release memory is in progress, or a tray took over from headless; nil is never

	mu     sync.Mutex
	owed   string    // dropRelease or dropMyPC; empty when no drop is owed
	last   mode.Mode // mode of the last tick that reached Incus; empty before the first
	paused bool
	cancel context.CancelFunc
	done   chan struct{}
}

// arm records that a Release memory terminated the distro: the next
// running tick owes one drop.
func (d *cacheDrop) arm() {
	d.mu.Lock()
	d.owed = dropRelease
	d.mu.Unlock()
}

// reset forgets the last mode and any owed drop. The headless enforcer calls
// it when it resumes: a switch made while it stood aside was the tray's.
func (d *cacheDrop) reset() {
	d.mu.Lock()
	d.owed, d.last = "", ""
	d.mu.Unlock()
}

// observe notes a switch to or from My PC, and schedules an owed drop, from
// a tick that reports an up distro. The first mode seen is not a switch, so
// restarting the tray in My PC drops nothing.
func (d *cacheDrop) observe(st mode.Status) {
	if st.Down {
		return
	}
	d.mu.Lock()
	switch {
	case st.Chosen != mode.MyPC:
		if d.owed == dropMyPC {
			d.owed = ""
		}
	case d.last != "" && d.last != mode.MyPC && d.owed == "":
		d.owed = dropMyPC
	}
	d.last = st.Chosen
	// A tick that couldn't list the boxes repeats the last Running count, so
	// one with an error doesn't show that they are paused.
	settling := d.owed == dropMyPC && (st.Err != nil || st.Running > 0 || st.Reclaiming > 0)
	if d.owed == "" || settling || d.paused || d.done != nil || (d.busy != nil && d.busy()) {
		d.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	d.cancel, d.done = cancel, done
	d.mu.Unlock()
	go func() {
		defer func() {
			cancel()
			d.mu.Lock()
			d.cancel, d.done = nil, nil
			close(done)
			d.mu.Unlock()
		}()
		// The report can come from a tick that finished before termination.
		// Check again without starting WSL or spending the drop on a down distro.
		if !d.hostUp(ctx) {
			return
		}
		d.mu.Lock()
		why := d.owed
		if why == "" || ctx.Err() != nil || d.paused || (d.busy != nil && d.busy()) {
			d.mu.Unlock()
			return
		}
		d.owed = ""
		d.mu.Unlock()
		if err := d.run(ctx); err != nil {
			d.logf("%s: dropping WSL's cache: %v", why, err)
			return
		}
		d.logf("%s: dropped WSL's cache", why)
	}()
}

// stop cancels an in-flight drop and waits for its wsl.exe call to end.
// The caller blocks new drops during Release memory or a handoff.
func (d *cacheDrop) stop() {
	d.mu.Lock()
	cancel, done := d.cancel, d.done
	d.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

// setPaused keeps the drop out of Quit, self-update and, for the headless
// enforcer, the time it stands aside for a tray. A failed update clears the
// pause so the current process can resume.
func (d *cacheDrop) setPaused(paused bool) {
	d.mu.Lock()
	d.paused = paused
	d.mu.Unlock()
	if paused {
		d.stop()
	}
}
