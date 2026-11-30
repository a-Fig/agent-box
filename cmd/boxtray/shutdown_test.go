package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

// shutdownHarness is a PC in My PC, with the shutdown on and nothing that needs WSL.
type shutdownHarness struct {
	w       *wslShutdown
	m       *mode.Manager
	hs      hostState
	project map[string]string
	ins     []mode.Instance
	ops     []mode.Operation
	distros []string
	err     error  // what every Incus read returns
	onList  func() // runs on each distro listing, the last check
	stops   int
	now     time.Time
}

func (h *shutdownHarness) ProjectConfig(_ context.Context, k string) (string, error) {
	return h.project[k], h.err
}
func (h *shutdownHarness) ListAll(context.Context) ([]mode.Instance, error) { return h.ins, h.err }
func (h *shutdownHarness) OpenOperations(context.Context) ([]mode.Operation, error) {
	return h.ops, h.err
}

func newShutdownHarness(t *testing.T) *shutdownHarness {
	h := &shutdownHarness{
		m:       mode.New(&noIncus{}, mode.MyPC),
		hs:      hostState{Mode: mode.MyPC, WSLShutdown: true},
		project: map[string]string{mode.ProjectModeKey: string(mode.MyPC)},
		ins:     []mode.Instance{{Name: "a", Project: "agents", Status: "Stopped"}},
		distros: []string{"agents"},
		now:     time.Now(),
	}
	h.w = &wslShutdown{
		inc:  h,
		host: func() hostState { return h.hs },
		distros: func(context.Context) ([]string, error) {
			if h.onList != nil {
				h.onList()
			}
			return h.distros, nil
		},
		stop: func(context.Context) error {
			if !h.m.Releasing() {
				t.Error("shut down without holding ticks off")
			}
			h.stops++
			return nil
		},
		drop: newDropHarness(nil).d,
		logf: t.Logf,
	}
	return h
}

// tick observes one clean tick, d after the last one.
func (h *shutdownHarness) tick(d time.Duration) bool {
	h.now = h.now.Add(d)
	return h.w.observe(context.Background(), h.m, mode.Status{Chosen: h.m.Chosen()}, h.now)
}

func TestShutdownWaitsAMinuteThenShutsDown(t *testing.T) {
	h := newShutdownHarness(t)
	h.tick(0)
	if h.tick(59*time.Second) || h.stops != 0 {
		t.Fatal("shut down before a minute had passed")
	}
	if !h.tick(time.Second) || h.stops != 1 {
		t.Fatalf("%d shutdowns after a minute, want 1", h.stops)
	}
	if h.m.Releasing() {
		t.Fatal("ticks are still held off")
	}
}

func TestWhateverNeedsWSLStartsTheMinuteAgain(t *testing.T) {
	soon := time.Now().Add(time.Hour)
	box := func(project, status string, cfg map[string]string) func(*shutdownHarness) {
		return func(h *shutdownHarness) {
			h.ins = append(h.ins, mode.Instance{Name: "b", Project: project, Status: status, Config: cfg})
		}
	}
	for name, need := range map[string]func(*shutdownHarness){
		"a running box":            box("agents", "Running", nil),
		"a paused box":             box("agents", "Frozen", nil),
		"a box in another project": box("other", "Running", nil),
		"a setup reservation":      box("agents", "Stopped", map[string]string{jobrun.SetupKey: jobrun.SetupValue("b.1", soon)}),
		"a claim":                  box("agents", "Stopped", map[string]string{jobrun.ThrowawayClaimKey: soon.Format(time.RFC3339)}),
		"a delete reservation":     box("agents", "Stopped", map[string]string{jobrun.DirectEvictKey: soon.Format(time.RFC3339Nano)}),
		"a stop reservation":       box("agents", "Stopped", map[string]string{jobrun.ThrowawayStopKey: "uid"}),
		"an open operation":        func(h *shutdownHarness) { h.ops = []mode.Operation{{Description: "Creating instance"}} },
		"another distro":           func(h *shutdownHarness) { h.distros = []string{"agents", "docker-desktop"} },
		"a waiting mode request":   func(h *shutdownHarness) { h.project[mode.ProjectModeRequestKey] = "{}" },
		"another mode label":       func(h *shutdownHarness) { h.project[mode.ProjectModeKey] = "full" },
		"an Incus error":           func(h *shutdownHarness) { h.err = errors.New("incus is down") },
	} {
		t.Run(name, func(t *testing.T) {
			h := newShutdownHarness(t)
			h.tick(0)
			h.tick(50 * time.Second)
			ins, project := h.ins, map[string]string{mode.ProjectModeKey: string(mode.MyPC)}
			need(h)
			h.tick(50 * time.Second)
			h.ins, h.project, h.ops, h.distros, h.err = ins, project, nil, []string{"agents"}, nil
			h.tick(5 * time.Second)
			h.tick(55 * time.Second)
			if h.stops != 0 {
				t.Fatal("the wait didn't start again")
			}
			if !h.tick(5*time.Second) || h.stops != 1 {
				t.Fatal("no shutdown a minute after it was gone")
			}
		})
	}
}

func TestATickWithAnErrorOrADownHostStartsTheMinuteAgain(t *testing.T) {
	for _, st := range []mode.Status{{Err: errors.New("boom")}, {Down: true}} {
		h := newShutdownHarness(t)
		h.tick(0)
		h.now = h.now.Add(time.Minute)
		st.Chosen = mode.MyPC
		if h.w.observe(context.Background(), h.m, st, h.now) || h.tick(5*time.Second) || h.stops != 0 {
			t.Fatalf("shut down after %+v", st)
		}
	}
}

func TestShutdownNeedsTheSettingAndMyPCSavedAndChosen(t *testing.T) {
	for name, change := range map[string]func(*shutdownHarness){
		"off by default": func(h *shutdownHarness) { h.hs.WSLShutdown = false },
		"no saved pick":  func(h *shutdownHarness) { h.hs.Mode = "" },
		"Full saved":     func(h *shutdownHarness) { h.hs.Mode = mode.Full },
		"Full chosen":    func(h *shutdownHarness) { h.m.SetChosen(mode.Full) },
	} {
		h := newShutdownHarness(t)
		change(h)
		h.tick(0)
		if h.tick(time.Hour) || h.stops != 0 {
			t.Errorf("%s: shut down", name)
		}
	}
}

// What changes between the minute's last check and the shutdown still stops it.
func TestShutdownChecksAgainRightBefore(t *testing.T) {
	for name, change := range map[string]func(*shutdownHarness){
		"a box starts":   func(h *shutdownHarness) { h.ins = []mode.Instance{{Name: "b", Status: "Running"}} },
		"a switch":       func(h *shutdownHarness) { h.m.SetChosen(mode.Full) },
		"a tray appears": func(h *shutdownHarness) { h.w.aside = func() bool { return true } },
	} {
		h := newShutdownHarness(t)
		h.tick(0)
		h.onList = func() { h.onList = nil; change(h) } // at the end of the tick's own checks
		if h.tick(time.Minute) || h.stops != 0 || h.m.Releasing() {
			t.Errorf("%s: %d shutdowns, releasing %v", name, h.stops, h.m.Releasing())
		}
	}
}

func TestShutdownLeavesARunningReleaseAlone(t *testing.T) {
	h := newShutdownHarness(t)
	h.tick(0)
	if !h.m.BeginRelease(context.Background()) {
		t.Fatal("BeginRelease")
	}
	if h.tick(time.Minute) || h.stops != 0 || !h.m.Releasing() {
		t.Fatal("the shutdown ran into a Release memory")
	}
}

// With the shutdown on, a distro that is down in My PC stays down, whatever
// stopped it, and the update check, which would start it, is skipped. A
// switch starts it at once, even within a minute of the last start.
func TestRunKeepsTheDistroOffInMyPCUntilASwitch(t *testing.T) {
	s := &fakeSensors{}
	m := mode.New(&noIncus{}, mode.Full)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wake := make(chan struct{})
	results := make(chan mode.Status, 8)
	active := make(chan bool, 8)
	go run(ctx, loopCfg{
		Manager:  func() *mode.Manager { return m },
		KeepOff:  func(m *mode.Manager) bool { return m.Chosen() == mode.MyPC },
		Maintain: func(_ context.Context, a bool) { active <- a },
	}, s, time.Hour, wake, func(st mode.Status) { results <- st })

	step := func(wantOff bool, wantStarts int) {
		t.Helper()
		st := <-results
		if st.Off != wantOff || st.Starting == wantOff || !st.Down || s.started() != wantStarts {
			t.Fatalf("status %+v with %d starts, want off %v and %d starts", st, s.started(), wantOff, wantStarts)
		}
		if a := <-active; a == wantOff {
			t.Fatalf("maintain active = %v with off = %v", a, wantOff)
		}
	}
	step(false, 1)
	m.SetChosen(mode.MyPC)
	wake <- struct{}{}
	step(true, 1)
	m.SetChosen(mode.Full)
	wake <- struct{}{}
	step(false, 2)
}

// The tick that shuts WSL down skips the update check too.
func TestRunSkipsTheUpdateCheckRightAfterAShutdown(t *testing.T) {
	s := &fakeSensors{up: true}
	m := mode.New(&noIncus{}, mode.MyPC)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	active := make(chan bool, 1)
	go run(ctx, loopCfg{
		Manager:  func() *mode.Manager { return m },
		Shutdown: func(context.Context, *mode.Manager, mode.Status, time.Time) bool { return true },
		Maintain: func(_ context.Context, a bool) { active <- a },
	}, s, time.Hour, nil, func(mode.Status) {})
	if <-active {
		t.Fatal("the update check ran right after a shutdown")
	}
}

func TestOnlyAgents(t *testing.T) {
	for _, c := range []struct {
		names []string
		err   error
		ok    bool
	}{
		{[]string{"agents"}, nil, true},
		{nil, nil, true},
		{[]string{"agents", "Ubuntu"}, nil, false},
		{nil, errors.New("wsl failed"), false},
	} {
		err := onlyAgents(context.Background(), func(context.Context) ([]string, error) { return c.names, c.err })
		if (err == nil) != c.ok {
			t.Errorf("%v, %v: %v", c.names, c.err, err)
		}
	}
}

func TestHostFileKeepsTheSettingAndTheNewerPick(t *testing.T) {
	h := &hostFile{path: filepath.Join(t.TempDir(), "sub", "host.json")}
	if s := h.load(); s != (hostState{}) {
		t.Fatalf("missing file: %+v", s)
	}
	if err := os.MkdirAll(filepath.Dir(h.path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.path, []byte(`{"wsl_shutdown":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 30, 12, 0, 0, 5, time.UTC)
	for _, p := range []struct {
		m  mode.Mode
		at time.Time
	}{{mode.MyPC, t0}, {mode.Full, t0.Add(-time.Second)}} { // the older pick is dropped
		if err := h.save(p.m, p.at); err != nil {
			t.Fatal(err)
		}
	}
	if s := h.load(); s.Mode != mode.MyPC || !s.At.Equal(t0) || !s.WSLShutdown {
		t.Fatalf("got %+v", s)
	}
	for _, raw := range []string{"not json", `{"mode":"turbo","at":"2026-11-30T12:00:00Z"}`} {
		if err := os.WriteFile(h.path, []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		if s := h.load(); s != (hostState{}) {
			t.Fatalf("%s: %+v", raw, s)
		}
	}
}

func TestStatusLogSaysWSLIsOffOnce(t *testing.T) {
	var lines []string
	s := &statusLog{logf: func(f string, _ ...any) { lines = append(lines, f) }}
	off := mode.Status{Chosen: mode.MyPC, Down: true, Off: true}
	s.observe(mode.Status{Chosen: mode.MyPC})
	s.observe(off)
	s.observe(off)
	if got := strings.Join(lines, "|"); strings.Count(got, "stays off") != 1 || strings.Contains(got, "nothing applied") {
		t.Fatalf("logged %q", lines)
	}
}
