package jobrun

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var leaseT0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func TestLeaseKeepsTheLaterEnd(t *testing.T) {
	_, until := Lease(nil, "a.1", leaseT0)
	if !until.Equal(leaseT0.Add(RepoLease)) {
		t.Fatalf("a new lease ends %v, want %v", until, leaseT0.Add(RepoLease))
	}
	// An older client's 10 minutes, or another run's later lease, stays.
	old := map[string]string{SetupKey: SetupValue("b.2", leaseT0)}
	v, until := Lease(old, "a.1", leaseT0.Add(time.Minute))
	if !until.Equal(leaseT0.Add(SetupTTL)) {
		t.Fatalf("over a 10-minute reservation the lease ends %v, want %v", until, leaseT0.Add(SetupTTL))
	}
	if owner, end := SetupOwner(map[string]string{SetupKey: v}); owner != "a.1" || !end.Equal(until) {
		t.Fatalf("Lease wrote %q", v)
	}
	// A run renewing after another took the key protects itself again.
	b := map[string]string{SetupKey: SetupUntil("b.2", leaseT0.Add(RepoLease))}
	if _, until := Lease(b, "a.1", leaseT0.Add(2*time.Minute)); !until.Equal(leaseT0.Add(2*time.Minute + RepoLease)) {
		t.Fatalf("renewing over another run's lease ends %v", until)
	}
}

func TestHeldNeverComesBack(t *testing.T) {
	h := NewHeld(leaseT0.Add(RepoLease), 0)
	h.Renewed(leaseT0.Add(time.Minute+RepoLease), leaseT0.Add(time.Minute))
	if !h.Valid(leaseT0.Add(RepoLease + 30*time.Second)) {
		t.Fatal("a renewal that finished in time didn't extend the lease")
	}
	// The next renewal finishes only after the lease ran out: it doesn't count.
	h.Renewed(leaseT0.Add(10*time.Minute), leaseT0.Add(time.Minute+RepoLease))
	if h.Valid(leaseT0.Add(time.Minute + RepoLease)) {
		t.Fatal("a renewal that finished after the lease ran out revived it")
	}
	h.Renewed(leaseT0.Add(20*time.Minute), leaseT0.Add(time.Minute))
	if h.Valid(leaseT0) {
		t.Fatal("a lease that ran out came back")
	}

	h = NewHeld(leaseT0.Add(RepoLease), 0)
	if h.Valid(leaseT0.Add(RepoLease)) {
		t.Fatal("valid at its end")
	}
	h.Renewed(leaseT0.Add(time.Hour), leaseT0)
	if h.Valid(leaseT0) {
		t.Fatal("a check past the end didn't stick")
	}
}

func TestStartLeaseRenewsAndStops(t *testing.T) {
	var mu sync.Mutex
	now := leaseT0
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	h := NewHeld(leaseT0.Add(RepoLease), 0)
	var calls atomic.Int32
	renewed := make(chan struct{}, 100)
	stop := StartLease(context.Background(), h, time.Millisecond, clock, func(context.Context) (time.Time, error) {
		calls.Add(1)
		advance(time.Minute)
		renewed <- struct{}{}
		return clock().Add(RepoLease), nil
	})
	for range 5 {
		<-renewed
	}
	stop()
	stop()
	n := calls.Load()
	if !h.Valid(clock()) {
		t.Fatal("renewals every minute let the lease run out")
	}
	time.Sleep(20 * time.Millisecond)
	if calls.Load() != n {
		t.Fatal("renewals went on after stop")
	}

	// A renewal that keeps failing lets it run out, and then the loop ends.
	h = NewHeld(clock().Add(RepoLease), 0)
	done := make(chan struct{})
	go func() {
		KeepLease(context.Background(), h, time.Millisecond, clock, func(context.Context) (time.Time, error) {
			advance(time.Minute)
			return time.Time{}, context.DeadlineExceeded
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the renewal loop didn't end once the lease ran out")
	}
	if h.Valid(clock()) {
		t.Fatal("failed renewals extended the lease")
	}
}

// box's margin applies to late renewals too, and a lost lease ends the loop.
func TestHeldMarginAndLoss(t *testing.T) {
	h := NewHeld(leaseT0.Add(RepoLease), LeaseMargin)
	if h.Valid(leaseT0.Add(RepoLease - LeaseMargin)) {
		t.Fatal("valid with less than the margin left")
	}
	h = NewHeld(leaseT0.Add(RepoLease), LeaseMargin)
	h.Renewed(leaseT0.Add(time.Hour), leaseT0.Add(RepoLease-LeaseMargin+time.Second))
	if h.Valid(leaseT0) {
		t.Fatal("a renewal finishing inside the margin extended the lease")
	}

	h = NewHeld(leaseT0.Add(RepoLease), 0)
	done := make(chan struct{})
	go func() {
		KeepLease(context.Background(), h, time.Millisecond, func() time.Time { return leaseT0 }, func(context.Context) (time.Time, error) {
			return time.Time{}, ErrLeaseLost
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop went on after the lease was lost")
	}
	if h.Valid(leaseT0) {
		t.Fatal("a lost lease is still valid")
	}
}
