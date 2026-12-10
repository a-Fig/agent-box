package wake

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/mode"
)

func size(t *testing.T, name string) mode.Size {
	t.Helper()
	sz, ok := mode.LookupSize(name)
	if !ok {
		t.Fatalf("no size %q", name)
	}
	return sz
}

// A box fits when the machine has its memory and CPUs free now, beyond what is kept back for
// the person using the machine and for the runtime itself.
func TestFitsKeepsTheOwnersShare(t *testing.T) {
	roomy := Machine{CPUs: 16, CPUPct: 10, MemTotal: 16 << 30, MemFree: 9 << 30, DiskFree: 40 << 30}
	for name, c := range map[string]struct {
		change  func(*Machine)
		size    string
		why     string // "" when it fits
		largest string
	}{
		"room for it":              {func(*Machine) {}, "medium", "", "medium"},
		"just enough memory":       {func(m *Machine) { m.MemFree = 7 << 30 }, "medium", "", "medium"},
		"a little short of memory": {func(m *Machine) { m.MemFree = 7<<30 - 1 }, "medium", "7.0GiB RAM free, and a medium box needs 4GiB with 3.0GiB kept back", "small"},
		"a small box still fits":   {func(m *Machine) { m.MemFree = 5 << 30 }, "small", "", "small"},
		"nothing fits":             {func(m *Machine) { m.MemFree = 4 << 30 }, "small", "4.0GiB RAM free, and a small box needs 2GiB with 3.0GiB kept back", ""},
		"less free than is kept":   {func(m *Machine) { m.MemFree = 1 << 30 }, "small", "1.0GiB RAM free", ""},
		"large needs 11GiB":        {func(m *Machine) { m.MemFree = 11 << 30 }, "large", "", "large"},
		"CPUs busy":                {func(m *Machine) { m.CPUPct = 80 }, "medium", "CPU 80% busy on 16 CPUs, and a medium box needs 2 idle with 2 kept back", "small"},
		"CPUs busy, small fits":    {func(m *Machine) { m.CPUPct = 80 }, "small", "", "small"},
		"no CPU count, no CPU bar": {func(m *Machine) { m.CPUs, m.CPUPct = 0, 99 }, "medium", "", "medium"},
		"disk nearly full":         {func(m *Machine) { m.DiskFree = 10<<30 - 1 }, "small", "10.0GiB disk free, and 10.0GiB is kept back", ""},
		// WSL's VM has half of a 16GiB machine by default, and boxes 3/4 of that: 6GiB.
		"the VM is too small for it": {func(m *Machine) { m.MemFree, m.RuntimeMax = 14<<30, 8<<30 }, "large", "its runtime may have 8.0GiB of memory, 6.0GiB of it for boxes, and a large box needs 8GiB", "medium"},
		"the VM holds a medium box":  {func(m *Machine) { m.MemFree, m.RuntimeMax = 14<<30, 8<<30 }, "medium", "", "medium"},
	} {
		m := roomy
		c.change(&m)
		if why := m.Fits(size(t, c.size)); why != c.why && (c.why == "" || !strings.HasPrefix(why, c.why)) {
			t.Errorf("%s: Fits = %q, want %q", name, why, c.why)
		}
		if got := m.Largest(); got != c.largest {
			t.Errorf("%s: Largest = %q, want %q", name, got, c.largest)
		}
	}
	// The caps are the budget: whole GiB, and limits.cpu at twice the CPUs boxes run on.
	if cpus, memory := roomy.Budget().Caps(); cpus != 24 || memory != 6<<30 {
		t.Errorf("caps = %d CPUs, %d bytes; want 24 and 6GiB", cpus, memory)
	}
	// And never more than the runtime can give its boxes.
	roomy.MemFree, roomy.RuntimeMax = 14<<30, 8<<30
	if _, memory := roomy.Budget().Caps(); memory != 6<<30 {
		t.Errorf("memory cap inside an 8GiB VM = %d bytes, want 6GiB", memory)
	}
}

// A start on a machine too busy for the run is refused, and starts nothing, whatever the
// caller read earlier. A smaller run that fits is started.
func TestStartIsRefusedWhileTheMachineIsBusy(t *testing.T) {
	read := &fakeReader{}
	read.setMachine(Machine{CPUs: 8, CPUPct: 5, MemTotal: 16 << 30, MemFree: 6 << 30, DiskFree: 50 << 30})
	c, release := startWaker(t, read)
	ctx := context.Background()
	var busy *BusyError
	for _, sz := range []string{"", "medium", "large", "no-such-size"} {
		c.Size = sz
		if st, err := c.Start(ctx); !errors.As(err, &busy) || !strings.Contains(err.Error(), "its machine is in use: 6.0GiB RAM free, and a ") {
			t.Fatalf("start for size %q = %+v, %v; want a refusal that says why", sz, st, err)
		}
	}
	if _, err := c.Wake(ctx, time.Millisecond, nil); !errors.As(err, &busy) {
		t.Fatalf("wake = %v, want the refusal", err)
	}
	if st, err := c.State(ctx); err != nil || st.Runtime != Off {
		t.Fatalf("after the refusals: %+v, %v; want off, not failed", st, err)
	}
	if starts, _ := read.counts(); starts != 0 {
		t.Fatalf("%d starts on a busy machine", starts)
	}
	c.Size = "small"
	if st, err := c.Start(ctx); err != nil || st.Runtime != Starting {
		t.Fatalf("start for a small box = %+v, %v", st, err)
	}
	read.set(true)
	close(release)
	if st := settled(t, c); st.Runtime != Ready {
		t.Fatalf("after the start: %+v", st)
	}
	// 6GiB free less 3 kept back; 7 idle CPUs less 2, at limits.cpu's two a CPU.
	if got := read.limited(); !slices.Equal(got, []string{"10 CPUs, 3GiB"}) {
		t.Fatalf("caps set = %v", got)
	}
}

// A machine that can't be read has room nobody knows of: it starts nothing.
func TestStartIsRefusedWhenTheMachineCantBeRead(t *testing.T) {
	read := &fakeReader{machErr: errors.New("no counters")}
	c, _ := startWaker(t, read)
	var busy *BusyError
	if _, err := c.Start(context.Background()); !errors.As(err, &busy) || !strings.Contains(err.Error(), "can't be read") {
		t.Fatalf("start = %v", err)
	}
	if starts, _ := read.counts(); starts != 0 {
		t.Fatalf("%d starts", starts)
	}
}

// Caps Incus refuses (stopped repo boxes hold more) don't fail the start: the run that asked fits.
func TestStartGoesOnWhenTheCapsCantBeSet(t *testing.T) {
	read := &fakeReader{limitErr: errors.New("limits.memory is below the current project usage")}
	c, release := startWaker(t, read)
	if st, err := c.Start(context.Background()); err != nil || st.Runtime != Starting {
		t.Fatalf("start = %+v, %v", st, err)
	}
	read.set(true)
	close(release)
	if st := settled(t, c); st.Runtime != Ready {
		t.Fatalf("after the start: %+v", st)
	}
	if got := read.limited(); len(got) != 1 {
		t.Fatalf("caps asked for: %v", got)
	}
}

// A start asked for during an idle shutdown is held to the same check, then and once the
// runtime is down.
func TestStartDuringAShutdownIsRefusedOnABusyMachine(t *testing.T) {
	now := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)
	read := &fakeReader{up: true, stopWait: make(chan struct{})}
	srv, c, _ := idleWaker(t, read, &now)
	srv.mu.Lock()
	srv.ours = true
	srv.mu.Unlock()
	ctx := context.Background()
	srv.idleTick(ctx, IdleAfter)
	now = now.Add(IdleAfter)
	done := make(chan struct{})
	go func() { srv.idleTick(ctx, IdleAfter); close(done) }()
	for i := 0; ; i++ {
		if st, err := c.State(ctx); err == nil && st.Runtime == Stopping {
			break
		}
		if i == 400 {
			t.Fatal("the shutdown never showed as stopping")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Roomy now: the start is taken, to follow the shutdown.
	if st, err := c.Start(ctx); err != nil || st.Runtime != Stopping {
		t.Fatalf("start during the shutdown = %+v, %v", st, err)
	}
	// Busy by the time the runtime is down: no start follows.
	read.setMachine(Machine{CPUs: 8, MemTotal: 16 << 30, MemFree: 2 << 30, DiskFree: 50 << 30})
	var busy *BusyError
	if _, err := c.Start(ctx); !errors.As(err, &busy) {
		t.Fatalf("a second start, on a machine now busy = %v", err)
	}
	close(read.stopWait)
	<-done
	// The caller who waited through the shutdown is told why no start followed it.
	if st, err := c.State(ctx); err != nil || st.Runtime != Off || !strings.Contains(st.Reason, "its machine is in use: 2.0GiB RAM free") {
		t.Fatalf("after the shutdown: %+v, %v", st, err)
	}
	if starts, _ := read.counts(); starts != 0 {
		t.Fatalf("%d starts on a machine with no room", starts)
	}
}
