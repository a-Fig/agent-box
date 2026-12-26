package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/mode"
	"github.com/a-Fig/agent-box/internal/update"
)

// trayReleases serves fake boxtray builds: files holding their --version line.
type trayReleases struct {
	latest string
	newest string // the nightly channel's release; "" is latest
	asks   int
	body   string // the asset, if not the release's own --version line
}

func (f *trayReleases) Latest(context.Context) (update.Release, error) {
	f.asks++
	if f.latest == "" {
		return update.Release{}, errors.New("offline")
	}
	return update.Release{Tag: f.latest}, nil
}

func (f *trayReleases) Newest(ctx context.Context) (update.Release, error) {
	if f.newest == "" {
		return f.Latest(ctx)
	}
	f.asks++
	return update.Release{Tag: f.newest}, nil
}

func (f *trayReleases) ByTag(_ context.Context, tag string) (update.Release, error) {
	return update.Release{Tag: tag}, nil
}

func (f *trayReleases) Asset(_ context.Context, rel update.Release, name string) ([]byte, error) {
	if name != trayAsset {
		return nil, fmt.Errorf("asked for %s", name)
	}
	if f.body != "" {
		return []byte(f.body), nil
	}
	return []byte("boxtray " + rel.Tag + " (abc1234)\n"), nil
}

func readVersion(_ context.Context, exe string, args ...string) (string, error) {
	b, err := os.ReadFile(exe)
	return string(b), err
}

func newTestTrayUpdater(t *testing.T, running, onDisk string, gh *trayReleases) (*trayUpdater, *int, *[]string) {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "boxtray.exe")
	os.WriteFile(exe, []byte("boxtray "+onDisk+" (e823842)\n"), 0o755)
	restarts := 0
	var logs []string
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	return &trayUpdater{Exe: exe, Pin: filepath.Join(filepath.Dir(exe), "boxtray-update.json"), Tag: running, GitHub: gh, Run: readVersion,
		Now:     func() time.Time { return now },
		Restart: func() { restarts++ },
		Logf:    func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) },
	}, &restarts, &logs
}

func TestTrayInstallsANewerReleaseAndRestarts(t *testing.T) {
	gh := &trayReleases{latest: "v0.4.0"}
	u, restarts, _ := newTestTrayUpdater(t, "v0.3.0", "v0.3.0", gh)
	u.maintain(context.Background(), true)
	if b, _ := os.ReadFile(u.Exe); !strings.HasPrefix(string(b), "boxtray v0.4.0") {
		t.Fatalf("boxtray.exe = %q", b)
	}
	if b, _ := os.ReadFile(update.OldPath(u.Exe)); !strings.HasPrefix(string(b), "boxtray v0.3.0") {
		t.Fatalf("boxtray.old.exe = %q", b)
	}
	if *restarts != 1 {
		t.Fatalf("restarts %d", *restarts)
	}
	// Within the hour: nothing, not even a look at GitHub.
	u.maintain(context.Background(), true)
	if gh.asks != 1 || *restarts != 1 {
		t.Fatalf("asks %d restarts %d", gh.asks, *restarts)
	}
}

func TestTrayLeavesTheSameOrAnOlderReleaseAlone(t *testing.T) {
	for _, latest := range []string{"v0.3.0", "v0.2.9", "v0.3.1-nightly.20261125.1"} {
		gh := &trayReleases{latest: latest}
		u, restarts, _ := newTestTrayUpdater(t, "v0.3.1", "v0.3.1", gh)
		u.maintain(context.Background(), true)
		if b, _ := os.ReadFile(u.Exe); !strings.HasPrefix(string(b), "boxtray v0.3.1") || *restarts != 0 {
			t.Errorf("latest %s: boxtray.exe %q, restarts %d", latest, b, *restarts)
		}
	}
}

// The enforcer standing aside doesn't ask GitHub, but restarts into a newer boxtray on disk
// that the active one installed.
func TestTrayStandingAsideRestartsIntoANewerBinary(t *testing.T) {
	gh := &trayReleases{latest: "v0.4.0"}
	u, restarts, _ := newTestTrayUpdater(t, "v0.3.0", "v0.4.0", gh)
	u.maintain(context.Background(), false)
	if gh.asks != 0 || *restarts != 1 {
		t.Fatalf("asks %d restarts %d", gh.asks, *restarts)
	}
	u2, restarts2, _ := newTestTrayUpdater(t, "v0.3.0", "v0.3.0", gh)
	u2.maintain(context.Background(), false)
	if *restarts2 != 0 {
		t.Fatal("restarted with nothing newer on disk")
	}
}

func TestTrayRefusesABadDownloadAndDevBuilds(t *testing.T) {
	gh := &trayReleases{latest: "v0.4.0", body: "boxtray v0.3.0 (oops)\n"}
	u, restarts, logs := newTestTrayUpdater(t, "v0.3.0", "v0.3.0", gh)
	u.maintain(context.Background(), true)
	if b, _ := os.ReadFile(u.Exe); !strings.HasPrefix(string(b), "boxtray v0.3.0") || *restarts != 0 {
		t.Fatalf("boxtray.exe %q, restarts %d", b, *restarts)
	}
	if len(*logs) != 1 || !strings.Contains((*logs)[0], "not v0.4.0") {
		t.Fatalf("logs %v", *logs)
	}
	dev, devRestarts, _ := newTestTrayUpdater(t, "", "v0.3.0", &trayReleases{latest: "v0.4.0"})
	dev.maintain(context.Background(), true)
	if *devRestarts != 0 || dev.GitHub.(*trayReleases).asks != 0 {
		t.Fatal("a dev build updated itself")
	}
	var nilUpdater *trayUpdater // AGENT_BOX_NO_UPDATE
	nilUpdater.maintain(context.Background(), true)
}

// A swap by hand (boxtray --update) is noticed on the next tick, not the next hour; an unchanged
// file isn't probed again.
func TestTrayNoticesASwappedFileAtOnce(t *testing.T) {
	gh := &trayReleases{latest: "v0.3.0"}
	u, restarts, _ := newTestTrayUpdater(t, "v0.3.0", "v0.3.0", gh)
	probes := 0
	u.Run = func(ctx context.Context, exe string, args ...string) (string, error) {
		probes++
		return readVersion(ctx, exe, args...)
	}
	u.maintain(context.Background(), false) // the first tick probes
	u.maintain(context.Background(), false)
	if probes != 1 {
		t.Fatalf("probes %d", probes)
	}
	os.WriteFile(u.Exe, []byte("boxtray v0.3.1 (new)\n"), 0o755)
	later := time.Now().Add(time.Minute)
	os.Chtimes(u.Exe, later, later)
	u.maintain(context.Background(), false)
	if probes != 2 || *restarts != 1 || gh.asks != 0 {
		t.Fatalf("probes %d restarts %d asks %d", probes, *restarts, gh.asks)
	}
}

// --update to an older release pins it: the hourly check leaves it until a newer release.
func TestTrayUpdateByHandToAnOlderReleaseStays(t *testing.T) {
	gh := &trayReleases{latest: "v0.4.0"}
	u, restarts, _ := newTestTrayUpdater(t, "v0.4.0", "v0.4.0", gh)
	if err := u.Install(context.Background(), "v0.3.0"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(u.Exe); !strings.HasPrefix(string(b), "boxtray v0.3.0") {
		t.Fatalf("boxtray.exe = %q", b)
	}
	u.maintain(context.Background(), true) // the running v0.4.0 rolls back too
	if *restarts != 1 {
		t.Fatalf("the running process didn't restart into the rollback: restarts %d", *restarts)
	}
	u.Tag = "v0.3.0" // the restarted process
	u.next = time.Time{}
	u.maintain(context.Background(), true)
	if b, _ := os.ReadFile(u.Exe); !strings.HasPrefix(string(b), "boxtray v0.3.0") || *restarts != 1 {
		t.Fatalf("the hourly check undid it: %q, restarts %d", b, *restarts)
	}
	gh.latest = "v0.4.1"
	u.next = time.Time{}
	u.maintain(context.Background(), true)
	if b, _ := os.ReadFile(u.Exe); !strings.HasPrefix(string(b), "boxtray v0.4.1") || *restarts != 2 {
		t.Fatalf("a newer release wasn't installed: %q, restarts %d", b, *restarts)
	}
}

// A rollback that couldn't be pinned would be undone within the hour, so it isn't made; one that
// fails leaves the pin as it was.
func TestTrayUpdateByHandChangesNothingWhenItFails(t *testing.T) {
	gh := &trayReleases{} // the lookup of the latest release fails
	u, _, _ := newTestTrayUpdater(t, "v0.4.0", "v0.4.0", gh)
	os.WriteFile(u.Pin, []byte(`{"skip":"v0.4.1"}`), 0o644)
	unchanged := func(why string) {
		t.Helper()
		err := u.Install(t.Context(), "v0.3.0")
		b, _ := os.ReadFile(u.Exe)
		if err == nil || !strings.HasPrefix(string(b), "boxtray v0.4.0") || u.skip() != "v0.4.1" {
			t.Errorf("%s: %v, boxtray.exe %q, skipping %q", why, err, b, u.skip())
		}
	}
	unchanged("GitHub can't say what the latest release is")
	gh.latest = "v0.4.2"
	gh.body = "boxtray v0.2.0 (oops)\n"
	unchanged("a bad download")
	os.Remove(u.Pin)
	os.Mkdir(u.Pin, 0o755) // the pin can't be written
	if err := u.Install(t.Context(), "v0.3.0"); err == nil || !strings.HasPrefix(err.Error(), "can't write the pin, so nothing was installed: ") {
		t.Errorf("no pin written: %v", err)
	}
}

// On nightly, a host held at the newest nightly gets the latest stable release from the hourly
// check, so that is what a rollback pins. A nightly at or below the hold is replaced, pin or not,
// and the log says so.
func TestTrayUpdateByHandOnAHeldNightlyHost(t *testing.T) {
	const held = "v0.5.0-nightly.20261201.1"
	for tag, after := range map[string]string{"v0.3.0": "v0.3.0", "v0.5.0-nightly.20261130.1": "v0.4.0"} {
		u, _, logs := newTestTrayUpdater(t, "v0.4.0", "v0.4.0", &trayReleases{latest: "v0.4.0", newest: held})
		u.Setting = func(context.Context) (string, string, error) { return update.ChannelNightly, held, nil }
		if err := u.Install(t.Context(), tag); err != nil {
			t.Fatal(err)
		}
		warned := strings.Contains(strings.Join(*logs, "\n"), "unless updates are Off, the hourly check replaces it with v0.4.0")
		u.maintain(t.Context(), true)
		if b, _ := os.ReadFile(u.Exe); !strings.HasPrefix(string(b), "boxtray "+after+" ") || warned != (after != tag) {
			t.Errorf("--update %s: boxtray.exe %q after the hourly check, want %s; logs %q", tag, b, after, *logs)
		}
	}
}

// The running tray may look as soon as the file has changed, so the pin is there before it.
func TestTrayUpdateByHandPinsBeforeItInstalls(t *testing.T) {
	u, _, _ := newTestTrayUpdater(t, "v0.4.0", "v0.4.0", &trayReleases{latest: "v0.4.0"})
	pinned := "never ran"
	u.Run = func(ctx context.Context, exe string, args ...string) (string, error) {
		pinned = u.skip() // the download's --version probe, just before the swap
		return readVersion(ctx, exe, args...)
	}
	if err := u.Install(t.Context(), "v0.3.0"); err != nil {
		t.Fatal(err)
	}
	if pinned != "v0.4.0" {
		t.Fatalf("skipping %q at the swap, want v0.4.0", pinned)
	}
}

// A dev build on disk (its --version names no tag) is probed once an hour, not every tick.
func TestTrayDevBuildOnDiskIsProbedHourly(t *testing.T) {
	gh := &trayReleases{latest: "v0.4.0"}
	u, restarts, _ := newTestTrayUpdater(t, "v0.4.0", "v0.4.0", gh)
	os.WriteFile(u.Exe, []byte("boxtray (e823842)\n"), 0o755)
	probes := 0
	u.Run = func(ctx context.Context, exe string, args ...string) (string, error) {
		probes++
		return readVersion(ctx, exe, args...)
	}
	for range 3 {
		u.maintain(context.Background(), true)
	}
	if probes != 1 || *restarts != 0 {
		t.Fatalf("probes %d restarts %d", probes, *restarts)
	}
}

// The host's channel, read at the hourly check: a nightly installs only on the nightly channel, and
// Go back to stable on the page takes the tray back to the older stable release and keeps it there.
// A rollback pin (from --update) doesn't stop Go back to stable.
func TestTrayGoesBackPastItsPin(t *testing.T) {
	const nightly = "v0.4.1-nightly.20261128.1"
	gh := &trayReleases{latest: "v0.4.0", newest: nightly}
	u, _, _ := newTestTrayUpdater(t, nightly, nightly, gh)
	os.WriteFile(u.Pin, []byte(`{"skip":"v0.4.0"}`), 0o644)
	u.Setting = func(context.Context) (string, string, error) { return "nightly", nightly, nil }
	u.maintain(context.Background(), true)
	if b, _ := os.ReadFile(u.Exe); !strings.HasPrefix(string(b), "boxtray v0.4.0") {
		t.Fatalf("boxtray.exe = %q", b)
	}
}

// On the nightly channel, a held tray goes forward to a nightly newer than the hold, past its pin
// (the held nightly reinstalled by hand pins the newer one), as boxd does (#354).
func TestTrayHeldGoesForwardPastItsPin(t *testing.T) {
	const nightly, later = "v0.4.1-nightly.20261128.1", "v0.4.1-nightly.20261129.1"
	gh := &trayReleases{latest: "v0.4.0", newest: later}
	u, _, _ := newTestTrayUpdater(t, nightly, nightly, gh)
	os.WriteFile(u.Pin, []byte(`{"skip":"`+later+`"}`), 0o644)
	u.Setting = func(context.Context) (string, string, error) { return "nightly", nightly, nil }
	u.maintain(context.Background(), true)
	if b, _ := os.ReadFile(u.Exe); !strings.HasPrefix(string(b), "boxtray "+later) {
		t.Fatalf("boxtray.exe = %q", b)
	}
}

// By hand on the nightly channel, an older release pins the nightly, so the hour doesn't undo it.
func TestTrayByHandPinsTheChannelsRelease(t *testing.T) {
	const nightly = "v0.4.1-nightly.20261128.1"
	gh := &trayReleases{latest: "v0.4.0", newest: nightly}
	u, _, _ := newTestTrayUpdater(t, nightly, nightly, gh)
	u.Setting = func(context.Context) (string, string, error) { return "nightly", "", nil }
	if err := u.Install(context.Background(), "v0.4.0"); err != nil {
		t.Fatal(err)
	}
	if u.skip() != nightly {
		t.Fatalf("pinned %q", u.skip())
	}
}

func TestTrayFollowsTheHostsChannel(t *testing.T) {
	const nightly = "v0.4.1-nightly.20261128.1"
	gh := &trayReleases{latest: "v0.4.0", newest: nightly}
	u, restarts, _ := newTestTrayUpdater(t, "v0.4.0", "v0.4.0", gh)
	channel, hold := "stable", ""
	var readErr error
	u.Setting = func(context.Context) (string, string, error) { return channel, hold, readErr }
	hour := func() {
		u.next = time.Time{}
		u.maintain(context.Background(), true)
	}
	disk := func() string { b, _ := os.ReadFile(u.Exe); return strings.Fields(string(b))[1] }

	hour()
	if disk() != "v0.4.0" || *restarts != 0 {
		t.Fatalf("stable took %s", disk())
	}
	channel = "nightly"
	hour()
	if disk() != nightly || *restarts != 1 {
		t.Fatalf("nightly: on disk %s, restarts %d", disk(), *restarts)
	}
	u.Tag = nightly // the restarted process
	hold = nightly  // Go back to stable
	hour()
	if disk() != "v0.4.0" || *restarts != 2 {
		t.Fatalf("going back: on disk %s, restarts %d", disk(), *restarts)
	}
	u.Tag = "v0.4.0"
	hour()
	if disk() != "v0.4.0" || *restarts != 2 {
		t.Fatalf("the held nightly came back: on disk %s", disk())
	}
	// A failed read isn't stable with no hold: the held nightly doesn't come back.
	readErr = errors.New("wsl isn't up")
	hour()
	if disk() != "v0.4.0" {
		t.Fatalf("an unread hold let %s in", disk())
	}
	readErr = nil
	channel = "off"
	gh.latest = "v0.5.0"
	hour()
	if disk() != "v0.4.0" {
		t.Fatalf("off took %s", disk())
	}
}

func TestTraySkipsUpdateDuringRelease(t *testing.T) {
	inc := &noIncus{}
	m := mode.New(inc, mode.MyPC)
	if !m.BeginRelease(t.Context()) {
		t.Fatal("could not begin Release memory")
	}
	defer m.EndRelease()
	gh := &trayReleases{latest: "v0.4.0"}
	u, restarts, _ := newTestTrayUpdater(t, "v0.3.0", "v0.3.0", gh)
	u.Setting = guardedProjectSetting(m)
	u.maintain(t.Context(), true)
	if inc.calls != 0 || gh.asks != 0 || *restarts != 0 {
		t.Fatalf("during release: Incus calls %d, GitHub checks %d, restarts %d", inc.calls, gh.asks, *restarts)
	}
}

func TestReleaseCutsShortTrayUpdateRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entered, ended := make(chan struct{}), make(chan struct{})
	var readErr error
	inc := mode.CLI{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if args[1] == "list" { // incus project list
			close(entered)
			<-ctx.Done()
			readErr = ctx.Err()
			close(ended)
		}
		return []byte(`[{"name":"agents"}]`), nil // no channel and no error would allow a stable update
	}}
	m := mode.New(inc, mode.MyPC)
	gh := &trayReleases{latest: "v0.4.0"}
	u, restarts, _ := newTestTrayUpdater(t, "v0.3.0", "v0.3.0", gh)
	u.Setting = guardedProjectSetting(m)

	updateDone := make(chan struct{})
	go func() {
		defer close(updateDone)
		u.maintain(ctx, true)
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		<-updateDone
		t.Fatal("update never started reading its setting")
	}
	if !m.BeginRelease(ctx) {
		t.Fatal("could not begin Release memory")
	}
	defer m.EndRelease()
	select {
	case <-ended:
		if readErr != context.Canceled {
			t.Errorf("the read ended with %v, want cancellation from Release memory", readErr)
		}
	default:
		t.Error("Release memory did not wait for the read")
	}
	<-updateDone
	if gh.asks != 0 || *restarts != 0 {
		t.Fatalf("after interrupted read: GitHub checks %d, restarts %d", gh.asks, *restarts)
	}
}

func TestTraySkipsUpdateWhenReleaseFinishesDuringVersionProbe(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	inc := &noIncus{}
	s := &fakeSensors{up: true}
	m := mode.New(inc, mode.MyPC)
	host := hostState{Mode: mode.MyPC, WSLShutdown: true}
	m.HostOff = func(ctx context.Context) bool { return keepOff(host, m) && !s.HostUp(ctx) }
	gh := &trayReleases{latest: "v0.4.0"}
	u, restarts, _ := newTestTrayUpdater(t, "v0.3.0", "v0.3.0", gh)
	u.Setting = guardedProjectSetting(m)
	callsAtRelease := 0
	u.Run = func(ctx context.Context, exe string, args ...string) (string, error) {
		if s.up {
			if !m.BeginRelease(ctx) {
				t.Fatal("could not begin Release memory")
			}
			s.up = false
			m.EndRelease()
			callsAtRelease = inc.calls
		}
		return readVersion(ctx, exe, args...)
	}
	run(ctx, loopCfg{
		Manager: func() *mode.Manager { return m },
		KeepOff: func(m *mode.Manager) bool { return keepOff(host, m) },
		Maintain: func(ctx context.Context, active bool) {
			if !active {
				t.Fatal("expected a due update check after a tick with WSL up")
			}
			u.maintain(ctx, active)
			cancel()
		},
	}, s, time.Hour, nil, func(mode.Status) {})
	if s.up || m.Releasing() {
		t.Fatal("Release memory did not finish during the version probe")
	}
	if inc.calls != callsAtRelease || gh.asks != 0 || *restarts != 0 {
		t.Fatalf("after release: Incus calls %d, GitHub checks %d, restarts %d", inc.calls-callsAtRelease, gh.asks, *restarts)
	}
}

// The active enforcer runs box update --auto at its hourly check, beside the mode loop, and logs
// what it said; one standing aside doesn't (#552).
func TestTrayRunsBoxUpdateHourly(t *testing.T) {
	gh := &trayReleases{latest: "v0.3.0"}
	u, _, _ := newTestTrayUpdater(t, "v0.3.0", "v0.3.0", gh)
	ran := make(chan struct{}, 4)
	logged := make(chan string, 16)
	u.Logf = func(f string, a ...any) { logged <- fmt.Sprintf(f, a...) }
	u.Box = func(context.Context, ...string) (string, error) {
		ran <- struct{}{}
		return "box: updated box.exe from v0.2.0 to v0.3.0\n", nil
	}
	u.maintain(context.Background(), false)
	u.maintain(context.Background(), true)
	u.maintain(context.Background(), true) // within the hour
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("box update --auto didn't run")
	}
	for {
		select {
		case l := <-logged:
			if strings.Contains(l, "box update --auto: box: updated") {
				if n := len(ran); n != 0 {
					t.Fatalf("box update --auto ran %d more times", n)
				}
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatal("box update --auto's output wasn't logged")
		}
	}
}

// A tray that installs itself and restarts leaves box's check to the new tray, so its exit can't
// cut a box install short; one whose restart failed carries on and runs it, on a context the mode
// loop's end (a Quit) doesn't cancel.
func TestTrayBoxUpdateAndItsRestart(t *testing.T) {
	for _, started := range []bool{true, false} {
		gh := &trayReleases{latest: "v0.4.0"}
		u, _, _ := newTestTrayUpdater(t, "v0.3.0", "v0.3.0", gh)
		ran := make(chan error, 1)
		quit := make(chan struct{})
		u.Box = func(ctx context.Context, _ ...string) (string, error) {
			<-quit // the mode loop has ended by now
			ran <- ctx.Err()
			return "", nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		u.Restart = func() {
			if started {
				cancel() // as the tray's finish does before it exits
			}
		}
		u.maintain(ctx, true)
		cancel()
		close(quit)
		wait := 5 * time.Second
		if started {
			wait = 500 * time.Millisecond // waiting for nothing to happen
		}
		select {
		case err := <-ran:
			if started || err != nil {
				t.Fatalf("restarted %v: box ran, its context %v", started, err)
			}
		case <-time.After(wait):
			if !started {
				t.Fatal("a failed restart: box update --auto didn't run")
			}
		}
	}
}

// A box from before --auto refuses the flag (as nightly .32 did on the PC): it gets a plain box
// update instead, and the log keeps the start of what it said, not a whole usage text.
func TestTrayUpdatesABoxFromBeforeAuto(t *testing.T) {
	u, _, logs := newTestTrayUpdater(t, "v0.3.0", "v0.3.0", &trayReleases{latest: "v0.3.0"})
	var calls []string
	u.Box = func(_ context.Context, args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		if slices.Contains(args, "--auto") {
			return "flag provided but not defined: -auto\nusage:\n" + strings.Repeat("  box ...\n", 100), errors.New("exit status 2")
		}
		return "box: updated box.exe from v0.2.0 to v0.3.0\n", nil
	}
	u.updateBox(context.Background(), true)
	if got := strings.Join(calls, "; "); got != "update --auto; update" {
		t.Fatalf("ran %q", got)
	}
	if !slices.ContainsFunc(*logs, func(l string) bool { return l == "box update: box: updated box.exe from v0.2.0 to v0.3.0" }) ||
		!slices.ContainsFunc(*logs, func(l string) bool { return strings.Contains(l, "running box update instead") }) {
		t.Fatalf("logs %q", *logs)
	}
	u.Box = func(context.Context, ...string) (string, error) {
		return strings.Repeat("line\n", 100), errors.New("exit status 1")
	}
	*logs = nil
	u.updateBox(context.Background(), true)
	if len(*logs) > maxBoxLines+2 || !strings.Contains(strings.Join(*logs, "\n"), "(92 more lines)") {
		t.Fatalf("logged %d lines: %q", len(*logs), *logs)
	}
}

// The plain box update knows neither Off nor a rollback's pin, so an old box held back by either,
// or following a host whose channel is Off or unread, is left alone; box's own stable or nightly
// beats the host's, and only the flag's refusal falls back, not any failure.
func TestTrayOldBoxFallbackGate(t *testing.T) {
	cases := []struct {
		name, stamp string
		hostOn      bool
		falls       bool
	}{
		{"box's channel Off", `{"channel":"off"}`, true, false},
		{"a rollback's pin", `{"skip":"v0.3.1","latest":"v0.3.1"}`, true, false},
		{"a pin, latest from another channel", `{"skip":"v0.3.1","latest":"v0.3.2-nightly.20261210.1"}`, true, false},
		{"the host Off or unread", `{}`, false, false},
		{"box's own nightly, the host Off", `{"channel":"nightly"}`, false, true},
		{"the host on, nothing held", `{}`, true, true},
		{"no update.json", ``, true, true},
	}
	for _, c := range cases {
		u, _, logs := newTestTrayUpdater(t, "v0.3.0", "v0.3.0", &trayReleases{latest: "v0.3.0"})
		u.BoxStamp = filepath.Join(t.TempDir(), "update.json")
		if c.stamp != "" {
			os.WriteFile(u.BoxStamp, []byte(c.stamp), 0o644)
		}
		var calls []string
		u.Box = func(_ context.Context, args ...string) (string, error) {
			calls = append(calls, strings.Join(args, " "))
			return "flag provided but not defined: -auto\n", errors.New("exit status 2")
		}
		u.updateBox(context.Background(), c.hostOn)
		if falls := len(calls) == 2; falls != c.falls {
			t.Errorf("%s: ran %q, logged %q", c.name, calls, *logs)
		}
	}
	u, _, _ := newTestTrayUpdater(t, "v0.3.0", "v0.3.0", &trayReleases{latest: "v0.3.0"})
	var calls []string
	u.Box = func(_ context.Context, args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		return "box: another box is updating; try again in a minute\n", errors.New("exit status 1")
	}
	u.updateBox(context.Background(), true)
	if len(calls) != 1 {
		t.Fatalf("another failure fell back: ran %q", calls)
	}
}

// maintain passes whether the host's channel was read and isn't Off.
func TestTrayHostOnFromItsSetting(t *testing.T) {
	cases := []struct {
		channel string
		err     error
		falls   bool
	}{{"off", nil, false}, {"", errors.New("WSL is off"), false}, {"nightly", nil, true}, {"", nil, true}}
	for _, c := range cases {
		u, _, _ := newTestTrayUpdater(t, "v0.3.0", "v0.3.0", &trayReleases{latest: "v0.3.0"})
		u.BoxStamp = filepath.Join(t.TempDir(), "update.json")
		u.Setting = func(context.Context) (string, string, error) { return c.channel, "", c.err }
		ran := make(chan string, 2)
		u.Box = func(_ context.Context, args ...string) (string, error) {
			ran <- strings.Join(args, " ")
			return "flag provided but not defined: -auto\n", errors.New("exit status 2")
		}
		u.maintain(context.Background(), true)
		select {
		case <-ran:
		case <-time.After(5 * time.Second):
			t.Fatal("box update --auto didn't run")
		}
		select {
		case <-ran:
			if !c.falls {
				t.Errorf("%q %v: fell back", c.channel, c.err)
			}
		case <-time.After(time.Second):
			if c.falls {
				t.Errorf("%q %v: didn't fall back", c.channel, c.err)
			}
		}
	}
}
