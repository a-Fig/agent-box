package jobrun

import (
	"context"
	"sync"
	"time"
)

// Held is the end of the setup lease a run knows it holds on a repo box
// (#371), by the wall clock: Go's monotonic clock may not count time the
// laptop spent asleep, so every time here is .Round(0).
//
// Once the lease has run out, the reaper may have stopped the box, or it may
// have been deleted and made again under the same name, and the upload would
// be gone. So a run whose lease ran out never starts its job, even if a later
// renewal succeeds.
type Held struct {
	mu      sync.Mutex
	until   time.Time
	expired bool
}

// NewHeld starts from the lease written by the run's reservation.
func NewHeld(until time.Time) *Held {
	return &Held{until: until.Round(0)}
}

// Renewed records a write, finished at done, that keeps the lease until
// until. A write that finishes after the known end doesn't extend it.
func (h *Held) Renewed(until, done time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case h.expired:
	case !done.Round(0).Before(h.until):
		h.expired = true
	case until.After(h.until):
		h.until = until.Round(0)
	}
}

// Valid says whether the lease is still held at now.
func (h *Held) Valid(now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.expired && !now.Round(0).Before(h.until) {
		h.expired = true
	}
	return !h.expired
}

// StartLease runs KeepLease in the background. The stop it returns ends the
// renewals and waits for one in progress; it can be called more than once.
func StartLease(ctx context.Context, h *Held, every time.Duration, now func() time.Time, renew func(context.Context) (time.Time, error)) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		KeepLease(ctx, h, every, now, renew)
	}()
	return func() {
		cancel()
		<-done
	}
}

// KeepLease renews the lease every LeaseRenew (every, in tests) until ctx
// ends or the lease has run out. A failed renewal is tried again at the next
// tick.
func KeepLease(ctx context.Context, h *Held, every time.Duration, now func() time.Time, renew func(context.Context) (time.Time, error)) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if !h.Valid(now()) {
			return
		}
		if until, err := renew(ctx); err == nil {
			h.Renewed(until, now())
		}
	}
}
