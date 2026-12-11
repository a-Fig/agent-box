package wake

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// idleWaker is a waker over read with a clock the test moves, and its log.
func idleWaker(t *testing.T, read *fakeReader, now *time.Time) (*Server, Client, func() string) {
	t.Helper()
	var mu sync.Mutex
	var logged []string
	srv := &Server{Owners: []string{"owner@example.com"}, ViaServe: fromServe, Read: read, Now: func() time.Time { return *now },
		Logf: func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			logged = append(logged, format)
		}}
	srv.ours = read.up // as if this waker had started the runtime that is up
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, Client{URL: ts.URL, HTTP: &http.Client{Transport: ownerClient{"owner@example.com"}}}, func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(logged, "\n")
	}
}

func (f *fakeReader) idleCounts() (idles, drains, stops int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.idles, f.drains, f.stops
}

func (f *fakeReader) hold(what string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.holds = what
}

// A runtime that has held nothing for the whole spell is drained and shut down, and one
// that is off is asked nothing: asking inside it would start it.
func TestIdleRuntimeIsShutDownAfterTheSpell(t *testing.T) {
	now := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)
	read := &fakeReader{up: true}
	srv, c, _ := idleWaker(t, read, &now)
	ctx := context.Background()

	srv.idleTick(ctx, IdleAfter) // the spell starts here
	now = now.Add(IdleAfter - time.Second)
	srv.idleTick(ctx, IdleAfter)
	if _, drains, stops := read.idleCounts(); drains != 0 || stops != 0 {
		t.Fatalf("before the spell is over: %d drains, %d stops", drains, stops)
	}
	now = now.Add(time.Second)
	srv.idleTick(ctx, IdleAfter)
	if idles, drains, stops := read.idleCounts(); idles != 3 || drains != 1 || stops != 1 {
		t.Fatalf("after the spell: %d questions, %d drains, %d stops", idles, drains, stops)
	}
	if st, err := c.State(ctx); err != nil || st.Runtime != Off {
		t.Fatalf("after the shutdown: %+v, %v", st, err)
	}
	// What comes up next isn't the waker's: its owner may start it by hand at once.
	srv.mu.Lock()
	ours := srv.ours
	srv.mu.Unlock()
	if ours {
		t.Fatal("the waker still takes the runtime for its own after shutting it down")
	}
	// Off: fakeReader.Idle panics if it is asked now.
	now = now.Add(time.Hour)
	srv.idleTick(ctx, IdleAfter)
	if idles, _, _ := read.idleCounts(); idles != 3 {
		t.Fatalf("a runtime that is off was asked whether it is idle (%d questions)", idles)
	}
}

// Anything the runtime holds starts the spell over, and so does a question that fails.
func TestIdleSpellStartsOverWhenTheRuntimeHoldsSomething(t *testing.T) {
	now := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)
	read := &fakeReader{up: true}
	srv, _, _ := idleWaker(t, read, &now)
	ctx := context.Background()
	step := func(what string, err error) {
		t.Helper()
		read.mu.Lock()
		read.holds, read.idleErr = what, err
		read.mu.Unlock()
		now = now.Add(IdleAfter - time.Second)
		srv.idleTick(ctx, IdleAfter)
		if _, drains, stops := read.idleCounts(); drains != 0 || stops != 0 {
			t.Fatalf("holding %q (%v): %d drains, %d stops", what, err, drains, stops)
		}
	}
	step("", nil)
	step("1 box(es): site", nil)
	step("", nil) // idle again: the spell starts here, not at the first tick
	step("", errors.New("boxd didn't answer"))
	step("", nil) // and here again, after the question that failed
	now = now.Add(IdleAfter)
	srv.idleTick(ctx, IdleAfter)
	if _, drains, stops := read.idleCounts(); drains != 1 || stops != 1 {
		t.Fatalf("a full spell: %d drains, %d stops", drains, stops)
	}
}

// A run that lands between the last question and the drain keeps the runtime up: boxd
// refuses the drain, and nothing is shut down.
func TestRunThatArrivesBeforeTheDrainKeepsTheRuntimeUp(t *testing.T) {
	now := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)
	read := &fakeReader{up: true}
	read.onDrain = func() { read.hold("1 box(es): site") }
	srv, c, logged := idleWaker(t, read, &now)
	ctx := context.Background()
	srv.idleTick(ctx, IdleAfter)
	now = now.Add(IdleAfter)
	srv.idleTick(ctx, IdleAfter)
	if _, drains, stops := read.idleCounts(); drains != 1 || stops != 0 {
		t.Fatalf("%d drains, %d stops: want the drain refused and no shutdown", drains, stops)
	}
	if st, err := c.State(ctx); err != nil || st.Runtime != Ready {
		t.Fatalf("after a refused drain: %+v, %v", st, err)
	}
	if !strings.Contains(logged(), "no idle shutdown: the runtime holds") {
		t.Fatalf("log: %q", logged())
	}
	// And the spell starts over.
	read.hold("")
	now = now.Add(IdleAfter - time.Second)
	srv.idleTick(ctx, IdleAfter)
	if _, drains, _ := read.idleCounts(); drains != 1 {
		t.Fatalf("drained again %s after a refused drain", IdleAfter-time.Second)
	}
}

// A start asked for while the runtime goes down isn't refused or lost: the shutdown ends,
// and the runtime comes straight back up. The caller sees stopping, then ready.
func TestStartDuringAnIdleShutdownFollowsIt(t *testing.T) {
	now := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)
	read := &fakeReader{up: true, stopWait: make(chan struct{})}
	read.onStart = func() { read.up = true }
	srv, c, _ := idleWaker(t, read, &now)
	ctx := context.Background()
	srv.idleTick(ctx, IdleAfter)
	now = now.Add(IdleAfter)
	done := make(chan struct{})
	go func() {
		srv.idleTick(ctx, IdleAfter)
		close(done)
	}()
	for i := 0; ; i++ {
		if st, err := c.State(ctx); err == nil && st.Runtime == Stopping {
			break
		}
		if i == 400 {
			t.Fatal("the shutdown never showed as stopping")
		}
		time.Sleep(5 * time.Millisecond)
	}
	woke := make(chan error, 1)
	go func() {
		st, err := c.Wake(ctx, time.Millisecond, func(ctx context.Context, d time.Duration) error { time.Sleep(d); return ctx.Err() })
		if err == nil && st.Runtime != Ready {
			err = errors.New("woke to " + st.Runtime)
		}
		woke <- err
	}()
	// Its start is taken while the runtime is still going down, and starts nothing yet.
	for i := 0; ; i++ {
		srv.mu.Lock()
		want := srv.wantStart
		srv.mu.Unlock()
		if want {
			break
		}
		if i == 400 {
			t.Fatal("the start asked for during the shutdown wasn't kept")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if starts, _ := read.counts(); starts != 0 {
		t.Fatalf("%d starts while the runtime was still going down", starts)
	}
	close(read.stopWait)
	<-done
	if err := <-woke; err != nil {
		t.Fatalf("wake through a shutdown: %v", err)
	}
	if starts, stops := read.counts(); starts != 1 || stops != 1 {
		t.Fatalf("%d starts, %d stops: want the shutdown, then one start", starts, stops)
	}
	// That start set the boxes' caps, from a reading taken after the shutdown.
	if got := read.limited(); len(got) != 1 || got[0] != "10 CPUs, 5GiB" {
		t.Fatalf("caps set by the start that followed the shutdown: %v", got)
	}
}

// A shutdown that fails leaves the runtime up and says so; the next spell tries again.
func TestIdleShutdownThatFailsIsTriedAgain(t *testing.T) {
	now := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)
	read := &fakeReader{up: true, stopErr: errors.New("wsl.exe --terminate: access denied")}
	srv, c, logged := idleWaker(t, read, &now)
	ctx := context.Background()
	for range 2 {
		srv.idleTick(ctx, IdleAfter)
		now = now.Add(IdleAfter)
		srv.idleTick(ctx, IdleAfter)
		now = now.Add(time.Second)
	}
	if _, drains, stops := read.idleCounts(); drains != 2 || stops != 2 {
		t.Fatalf("%d drains, %d stops over two spells", drains, stops)
	}
	if st, err := c.State(ctx); err != nil || st.Runtime != Ready {
		t.Fatalf("a runtime that couldn't be shut down: %+v, %v", st, err)
	}
	if !strings.Contains(logged(), "couldn't be shut down") {
		t.Fatalf("log: %q", logged())
	}
}

// A start ends the idle spell that was running: the run that asked for it is on its way.
func TestStartEndsTheIdleSpell(t *testing.T) {
	read := &fakeReader{}
	read.onStart = func() { read.up = true }
	now := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)
	srv, c, _ := idleWaker(t, read, &now)
	srv.mu.Lock()
	srv.idleSince = now.Add(-time.Hour)
	srv.mu.Unlock()
	if _, err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	settled(t, c)
	srv.mu.Lock()
	since := srv.idleSince
	srv.mu.Unlock()
	if !since.IsZero() {
		t.Fatalf("idle since %s after a start", since)
	}
	now = now.Add(time.Minute)
	srv.idleTick(context.Background(), IdleAfter)
	if _, drains, _ := read.idleCounts(); drains != 0 {
		t.Fatal("drained a minute after a start")
	}
}

// WatchIdle asks on its timer until its context ends.
func TestWatchIdleStopsWithItsContext(t *testing.T) {
	read := &fakeReader{up: true, holds: "1 box(es): site"}
	ticks := make(chan struct{})
	srv := &Server{Read: read, Sleep: func(ctx context.Context, d time.Duration) error {
		if d != idlePoll {
			t.Errorf("slept %s between questions, want %s", d, idlePoll)
		}
		select {
		case ticks <- struct{}{}:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	srv.ours = true
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { srv.WatchIdle(ctx, IdleAfter); close(done) }()
	<-ticks
	<-ticks
	cancel()
	<-done
	if idles, _, _ := read.idleCounts(); idles < 1 {
		t.Fatal("WatchIdle never asked")
	}
}

// A start asked for during a shutdown that is then called off finds the runtime ready, and
// starts nothing: a start that failed would shut down the runtime that just took a run.
func TestStartDuringAShutdownThatIsCalledOffFindsItReady(t *testing.T) {
	now := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)
	gate := make(chan struct{})
	read := &fakeReader{up: true}
	srv, c, _ := idleWaker(t, read, &now)
	read.onDrain = func() {
		<-gate
		read.hold("1 box(es): site")
	}
	ctx := context.Background()
	srv.idleTick(ctx, IdleAfter)
	now = now.Add(IdleAfter)
	done := make(chan struct{})
	go func() { srv.idleTick(ctx, IdleAfter); close(done) }()
	for i := 0; ; i++ {
		if st, err := c.Start(ctx); err == nil && st.Runtime == Stopping {
			break
		}
		if i == 400 {
			t.Fatal("the shutdown never showed as stopping")
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(gate)
	<-done
	if st := settled(t, c); st.Runtime != Ready {
		t.Fatalf("after a shutdown that was called off: %+v", st)
	}
	if starts, stops := read.counts(); starts != 0 || stops != 0 {
		t.Fatalf("%d starts, %d stops: want neither for a runtime that stayed up", starts, stops)
	}
	if _, err := c.Wake(ctx, time.Millisecond, func(ctx context.Context, d time.Duration) error { time.Sleep(d); return ctx.Err() }); err != nil {
		t.Fatalf("a wake after the shutdown was called off: %v", err)
	}
}

// A runtime that went off by itself before the drain is asked nothing: asking would start it.
func TestShutdownOfARuntimeThatWentOffAsksNothing(t *testing.T) {
	now := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)
	read := &fakeReader{}
	srv, _, logged := idleWaker(t, read, &now)
	srv.mu.Lock()
	srv.stopping = true
	srv.mu.Unlock()
	srv.shutDown()
	if _, drains, stops := read.idleCounts(); drains != 0 || stops != 0 || !strings.Contains(logged(), "went off by itself") {
		t.Fatalf("%d drains, %d stops, log %q", drains, stops, logged())
	}
}

// A shutdown that fails but takes the runtime down all the same (Stop gave up waiting)
// still owes the start that was asked for during it.
func TestStartDuringAShutdownThatFailsButWentDownStillRuns(t *testing.T) {
	now := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)
	read := &fakeReader{up: true, stopErr: errors.New("wsl.exe --terminate: timed out"), stopDown: true}
	read.onStart = func() { read.up = true }
	srv, c, _ := idleWaker(t, read, &now)
	gate := make(chan struct{})
	read.onDrain = func() { <-gate }
	ctx := context.Background()
	srv.idleTick(ctx, IdleAfter)
	now = now.Add(IdleAfter)
	done := make(chan struct{})
	go func() { srv.idleTick(ctx, IdleAfter); close(done) }()
	for i := 0; ; i++ {
		if st, err := c.Start(ctx); err == nil && st.Runtime == Stopping {
			break
		}
		if i == 400 {
			t.Fatal("the shutdown never showed as stopping")
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(gate) // Stop fails, and the runtime is down anyway
	<-done
	if st := settled(t, c); st.Runtime != Ready {
		t.Fatalf("after a shutdown that failed and went down: %+v", st)
	}
	if starts, _ := read.counts(); starts != 1 {
		t.Fatalf("%d starts, want the one that was asked for", starts)
	}
}

// A runtime the waker didn't start is its owner's: it is never asked whether it is idle and
// never shut down, however long it holds nothing. One the waker started that then went off
// and was started by hand is the owner's too.
func TestRuntimeTheOwnerStartedIsNeverShutDown(t *testing.T) {
	now := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)
	read := &fakeReader{up: true}
	srv, c, _ := idleWaker(t, read, &now)
	srv.ours = false
	ctx := context.Background()
	for range 5 {
		srv.idleTick(ctx, IdleAfter)
		now = now.Add(IdleAfter)
	}
	if idles, drains, stops := read.idleCounts(); idles != 0 || drains != 0 || stops != 0 {
		t.Fatalf("the owner's runtime: %d questions, %d drains, %d stops", idles, drains, stops)
	}

	// The waker starts one, it goes off by itself, and the owner starts it by hand.
	read.set(false)
	read.onStart = func() { read.up = true }
	if _, err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if st := settled(t, c); st.Runtime != Ready || !srv.ours {
		t.Fatalf("after the waker's own start: %+v, ours %v", st, srv.ours)
	}
	read.set(false)
	srv.idleTick(ctx, IdleAfter) // sees it off
	read.set(true)               // the owner's hand
	for range 5 {
		now = now.Add(IdleAfter)
		srv.idleTick(ctx, IdleAfter)
	}
	if idles, drains, stops := read.idleCounts(); idles != 0 || drains != 0 || stops != 0 {
		t.Fatalf("a runtime the owner restarted: %d questions, %d drains, %d stops", idles, drains, stops)
	}
}

// Another waker takes this one's place only while it has no runtime to look after: the next one
// would take that for its owner's, and never shut it down.
func TestHandOverWaitsForTheWakersOwnRuntime(t *testing.T) {
	now := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)
	read := &fakeReader{up: true}
	srv, _, _ := idleWaker(t, read, &now)
	ctx := context.Background()
	ran := 0
	if srv.HandOver(func() { ran++ }) || ran != 0 {
		t.Fatal("handed over while the runtime it started is up")
	}
	srv.idleTick(ctx, IdleAfter)
	now = now.Add(IdleAfter)
	srv.idleTick(ctx, IdleAfter) // shuts it down
	if !srv.HandOver(func() { ran++ }) || ran != 1 {
		t.Fatal("not handed over with the runtime down")
	}
	for name, set := range map[string]func(bool){
		"a start under way":    func(v bool) { srv.starting = v },
		"a shutdown under way": func(v bool) { srv.stopping = v },
	} {
		set(true)
		if srv.HandOver(func() { ran++ }) {
			t.Errorf("handed over during %s", name)
		}
		set(false)
	}
	// One its owner started isn't this waker's to shut down, so nothing is lost.
	read.mu.Lock()
	read.up = true
	read.mu.Unlock()
	if !srv.HandOver(func() { ran++ }) {
		t.Error("not handed over while its owner's runtime is up")
	}
}
