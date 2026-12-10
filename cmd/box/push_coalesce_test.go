package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Three runs of thread-1 end together; one of thread-2 ends too.
func TestEndsCloseTogetherGoInOneTurn(t *testing.T) {
	e := newPushEnv(t, &fakePC{t: t}, "thread-1")
	ctx := context.Background()
	unit := saveRun(t, e.a, runA, "go test ./internal/...")
	endRun(t, e.a, runA, 0)
	saveRun(t, e.a, runB, "go vet ./...")
	endRun(t, e.a, runB, 1)
	other := jobRecord{Job: runC, Thread: "thread-2", Command: "go test ./...", Worktree: "/w/other"}
	if err := writeJSON(e.a.statePath(runC, ".json"), other); err != nil {
		t.Fatal(err)
	}
	endRun(t, e.a, runC, 0)
	sending := "repo.20261210-060300-5e5e"
	saveRun(t, e.a, sending, "go build ./...")
	endRun(t, e.a, sending, 0)
	token, err := e.a.acquireLease(ctx, sending, ".sending", sendLease) // its own watcher is sending it
	if err != nil {
		t.Fatal(err)
	}

	if err := e.a.deliver(ctx, unit, jobEnd{Code: 0, Tail: "measured\n"}); err != nil || e.push.count() != 1 {
		t.Fatalf("deliver: %v, %d pushes", err, e.push.count())
	}
	msg := e.push.sent[0].msg
	t.Log("\n" + msg)
	if e.push.sent[0].thread != "thread-1" || !strings.Contains(msg, "box: job "+runA+" ended, exit 0") ||
		!strings.Contains(msg, "box: job "+runB+" ended, exit 1") {
		t.Fatalf("one turn should tell both of thread-1's ends:\n%s", msg)
	}
	if strings.Contains(msg, runC) || strings.Contains(msg, sending) {
		t.Fatalf("the turn told another thread's end, or one being sent:\n%s", msg)
	}
	for _, job := range []string{runA, runB} {
		if got := e.a.notifiedBy(job); got != "watcher" {
			t.Errorf("%s .notified = %q", job, got)
		}
		if e.a.exists(job, ".sending") {
			t.Errorf("%s's sending lease was kept", job)
		}
	}
	if e.a.exists(runC, ".notified") || e.a.exists(sending, ".notified") {
		t.Error("an end the turn didn't tell was marked delivered")
	}
	e.a.releaseLease(sending, ".sending", token)

	// B's own watcher finds it delivered and sends nothing.
	b, _ := e.a.readWatchRecord(runB)
	if err := e.a.deliver(ctx, b, jobEnd{Code: 1}); err != nil || e.push.count() != 1 {
		t.Fatalf("B was pushed again: %v, %d", err, e.push.count())
	}
}

// A send that fails leaves every end it carried owed, with no lease held.
func TestFailedTurnLeavesEveryEndOwed(t *testing.T) {
	e := newPushEnv(t, &fakePC{t: t}, "thread-1")
	a := saveRun(t, e.a, runA, "go test ./internal/...")
	endRun(t, e.a, runA, 0)
	saveRun(t, e.a, runB, "go vet ./...")
	endRun(t, e.a, runB, 1)
	e.push.setErr(errors.New("t3 thread send: T3 isn't running"))
	if err := e.a.deliver(context.Background(), a, jobEnd{Code: 0}); err == nil {
		t.Fatal("the failed send wasn't reported")
	}
	for _, job := range []string{runA, runB} {
		if e.a.exists(job, ".notified") || e.a.exists(job, ".sending") {
			t.Errorf("%s: notified %v, sending lease %v", job, e.a.exists(job, ".notified"), e.a.exists(job, ".sending"))
		}
	}
}

// Two watchers deliver at once: the one whose wait ends first takes the
// other's end into its turn, and the other sends nothing.
func TestTwoWatchersShareOneTurn(t *testing.T) {
	e := newPushEnv(t, &fakePC{t: t}, "thread-1")
	a := saveRun(t, e.a, runA, "go test ./internal/...")
	endA := endRun(t, e.a, runA, 0)
	b := saveRun(t, e.a, runB, "go vet ./...")
	endB := endRun(t, e.a, runB, 1)
	slow := *e.a
	slow.WatchPoll = 300 * time.Millisecond // B's watcher is still in its wait when A's sends
	done := make(chan error, 1)
	go func() { done <- slow.deliver(context.Background(), b, endB) }()
	if err := e.a.deliver(context.Background(), a, endA); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("B's watcher: %v", err)
	}
	if e.push.count() != 1 || !strings.Contains(e.push.sent[0].msg, runB) {
		t.Fatalf("%d pushes, want one telling both", e.push.count())
	}
}

// A watcher that finds its end's sending lease held by another watcher's turn
// says so, so it looks again later instead of leaving the end unwatched.
func TestWatcherWhoseEndIsBeingSentElsewhereLooksAgain(t *testing.T) {
	e := newPushEnv(t, &fakePC{t: t}, "thread-1")
	b := saveRun(t, e.a, runB, "go vet ./...")
	endB := endRun(t, e.a, runB, 1)
	token, err := e.a.acquireLease(context.Background(), runB, ".sending", sendLease)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.a.deliver(context.Background(), b, endB); !errors.Is(err, errSentElsewhere) || e.push.count() != 0 {
		t.Fatalf("deliver = %v, %d pushes", err, e.push.count())
	}
	e.a.releaseLease(runB, ".sending", token)
	if err := e.a.deliver(context.Background(), b, endB); err != nil || e.push.count() != 1 {
		t.Fatalf("after the other send gave up: %v, %d pushes", err, e.push.count())
	}
}
