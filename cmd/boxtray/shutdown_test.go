package main

import (
	"context"
	"errors"
	"maps"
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
	err     error // what every Incus read returns
	reads   int   // Incus reads
	onRead  func(context.Context)
	onList  func() // runs on each distro listing, the last check
	stops   int
	now     time.Time
}

// read is one Incus read. Like wsl.exe, it fails once its context has ended.
func (h *shutdownHarness) read(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	h.reads++
	if h.onRead != nil {
		h.onRead(ctx)
	}
	return errors.Join(h.err, ctx.Err())
}

func (h *shutdownHarness) ProjectConfigs(ctx context.Context) (map[string]string, error) {
	return h.project, h.read(ctx)
}
func (h *shutdownHarness) ListAll(ctx context.Context) ([]mode.Instance, error) {
	return h.ins, h.read(ctx)
}
func (h *shutdownHarness) OpenOperations(ctx context.Context) ([]mode.Operation, error) {
	return h.ops, h.read(ctx)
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
	if !h.m.BeginRelease() {
		t.Fatal("BeginRelease")
	}
	reads := h.reads
	if h.tick(time.Minute) || h.stops != 0 || !h.m.Releasing() || h.reads != reads {
		t.Fatalf("the shutdown ran into a Release memory, with %d reads", h.reads-reads)
	}
	// The minute starts again after it.
	h.m.EndRelease()
	if h.tick(time.Minute) || h.tick(59*time.Second) || !h.tick(time.Second) {
		t.Fatal("the minute didn't start again after the release")
	}
}

// A Release memory that begins during a tick's checks cancels the read in
// flight and waits for it, and no other read starts the distro again.
func TestReleaseCutsTheShutdownsChecksShort(t *testing.T) {
	h := newShutdownHarness(t)
	entered := make(chan struct{})
	ended := false
	h.onRead = func(ctx context.Context) {
		close(entered) // a second read would panic
		<-ctx.Done()
		ended = true
	}
	ticked := make(chan bool, 1)
	go func() { ticked <- h.tick(0) }()
	<-entered
	if !h.m.BeginRelease() {
		t.Fatal("BeginRelease")
	}
	if !ended {
		t.Fatal("BeginRelease returned while a read ran")
	}
	if <-ticked || h.reads != 1 || !h.w.since.IsZero() {
		t.Fatalf("%d reads, since %s", h.reads, h.w.since)
	}
}

// A Release memory that begins during a heartbeat cancels it and waits for
// it (#376). TestGuardAndReleaseNeverOverlap covers one that comes later.
func TestReleaseCutsTheHeartbeatShort(t *testing.T) {
	s := &fakeSensors{up: true}
	m := mode.New(&noIncus{}, mode.MyPC)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{}, 1)
	ended := false
	beats := 0
	wake := make(chan struct{})
	results := make(chan mode.Status, 8)
	go run(ctx, loopCfg{
		Manager: func() *mode.Manager { return m },
		Beat: func(ctx context.Context, _ time.Time) {
			beats++
			entered <- struct{}{}
			<-ctx.Done()
			ended = true
		},
	}, s, time.Hour, wake, func(st mode.Status) { results <- st })
	<-entered
	if !m.BeginRelease() {
		t.Fatal("BeginRelease")
	}
	if !ended {
		t.Fatal("BeginRelease returned while a heartbeat ran")
	}
	<-results
	wake <- struct{}{} // a tick during the release
	<-results
	if beats != 1 {
		t.Fatalf("%d heartbeats, want none during the release", beats-1)
	}
}

// cutList is an Incus whose List waits for its context to end, like a
// wsl.exe call in flight when Release memory starts.
type cutList struct {
	noIncus
	entered chan struct{}
}

func (c *cutList) List(ctx context.Context) ([]mode.Instance, error) {
	close(c.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}

// A tick cancelled by Release memory isn't an error: not in the status, and
// not to the shutdown check (#394).
func TestReleaseCuttingATickShortIsNoError(t *testing.T) {
	h := newShutdownHarness(t)
	inc := &cutList{entered: make(chan struct{})}
	h.m = mode.New(inc, mode.MyPC)
	ticked := make(chan mode.Status, 1)
	go func() { ticked <- h.m.Tick(context.Background(), h.now) }()
	<-inc.entered
	if !h.m.BeginRelease() {
		t.Fatal("BeginRelease")
	}
	st := <-ticked
	if got := statusText(st); got != "My PC chosen, WSL not running" {
		t.Errorf("status %q", got)
	}
	if h.w.observe(context.Background(), h.m, st, h.now) || h.w.why != "" {
		t.Errorf("the shutdown check refused: %q", h.w.why)
	}
}

// startTray is a manager as the tray starts one: from host.json and the project.
func startTray(t *testing.T, inc mode.Incus, host *hostFile) *mode.Manager {
	m := mode.New(inc, mode.MyPC)
	m.SetSaved(host.load().startPick())
	m.Handshake = true
	m.Persist = func(c mode.Mode, at time.Time) {
		if err := host.save(c, at); err != nil {
			t.Error(err)
		}
	}
	return m
}

// A tray with no pick, or one an older tray saved without a time, takes the
// project's or a waiting request over it, and still does after a restart.
func TestTrayStartsFromTheOldestPickWithoutATimedOne(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	at := now.Add(-time.Minute).Format(time.RFC3339)
	for name, c := range map[string]struct {
		file, key, val string
		want           mode.Mode
	}{
		"nothing saved anywhere":        {`{"wsl_shutdown":true}`, "", "", mode.MyPC},
		"the project's pick":            {`{"wsl_shutdown":true}`, mode.ProjectChosenKey, `{"mode":"full","at":"` + at + `"}`, mode.Full},
		"a request":                     {`{}`, mode.ProjectModeRequestKey, `{"mode":"shared","at":"` + at + `","by":"phone"}`, mode.Shared},
		"a request over a pick untimed": {`{"mode":"full","at":"0001-01-01T00:00:00Z"}`, mode.ProjectModeRequestKey, `{"mode":"shared","at":"` + at + `","by":"phone"}`, mode.Shared},
		"a pick untimed":                {`{"mode":"full","at":"0001-01-01T00:00:00Z"}`, "", "", mode.Full},
	} {
		t.Run(name, func(t *testing.T) {
			inc := &keyIncus{keys: map[string]string{}}
			if c.key != "" {
				inc.keys[c.key] = c.val
			}
			host := &hostFile{path: filepath.Join(t.TempDir(), "host.json")}
			if err := os.WriteFile(host.path, []byte(c.file), 0o644); err != nil {
				t.Fatal(err)
			}
			for i := range 2 {
				m := startTray(t, inc, host)
				if hs := host.load(); hs.Mode == "" && keepOff(hs, m) {
					t.Fatal("WSL stays off on the default, so the project's pick is never read")
				}
				if st := m.Tick(context.Background(), now.Add(time.Duration(i)*time.Minute)); st.Chosen != c.want {
					t.Fatalf("start %d: %+v", i+1, st)
				}
				if hs := host.load(); hs.Mode != c.want || hs.At.IsZero() {
					t.Fatalf("start %d: host.json has %+v", i+1, hs)
				}
			}
		})
	}
}

// A click no tick stored before the tray went is in host.json, and the
// headless enforcer applies and stores it, over the project's older one.
func TestHeadlessTakesOverAPickTheTrayNeverPublished(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	inc := &keyIncus{keys: map[string]string{mode.ProjectChosenKey: `{"mode":"full","at":"` + now.Add(-time.Hour).Format(time.RFC3339) + `"}`}}
	host := &hostFile{path: filepath.Join(t.TempDir(), "host.json")}
	tray := startTray(t, inc, host)
	tray.Tick(context.Background(), now)
	tray.SetChosenAt(mode.MyPC, now.Add(time.Second)) // the menu's pick
	tray.Persist(mode.MyPC, now.Add(time.Second))

	headless := mode.New(inc, mode.Full)
	hs := host.load()
	headless.SetSaved(hs.Mode, hs.At)
	headless.Handshake = true
	if st := headless.Tick(context.Background(), now.Add(time.Minute)); st.Chosen != mode.MyPC {
		t.Fatalf("headless: %+v", st)
	}
	if got := inc.keys[mode.ProjectChosenKey]; got != `{"mode":"mypc","at":"2026-11-30T12:00:01Z"}` {
		t.Fatalf("the project has %s", got)
	}
}

// keyIncus keeps the project keys written to it.
type keyIncus struct {
	noIncus
	keys map[string]string
}

func (k *keyIncus) ProjectConfig(_ context.Context, key string) (string, error) {
	return k.keys[key], nil
}
func (k *keyIncus) ProjectConfigs(context.Context) (map[string]string, error) {
	return maps.Clone(k.keys), nil
}
func (k *keyIncus) SetProjectConfig(_ context.Context, key, v string) error {
	k.keys[key] = v
	return nil
}
func (k *keyIncus) SetProjectConfigs(_ context.Context, kv map[string]string) error {
	maps.Copy(k.keys, kv)
	return nil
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
