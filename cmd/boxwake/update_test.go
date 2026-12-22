package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/update"
)

// wakeReleases serves fake boxwake builds: files holding their --version line.
type wakeReleases struct {
	latest, newest string
	asks           int
}

func (f *wakeReleases) Latest(context.Context) (update.Release, error) {
	f.asks++
	if f.latest == "" {
		return update.Release{}, errors.New("offline")
	}
	return update.Release{Tag: f.latest}, nil
}

func (f *wakeReleases) Newest(context.Context) (update.Release, error) {
	f.asks++
	return update.Release{Tag: f.newest}, nil
}

func (f *wakeReleases) ByTag(_ context.Context, tag string) (update.Release, error) {
	return update.Release{Tag: tag}, nil
}

func (f *wakeReleases) Asset(_ context.Context, rel update.Release, name string) ([]byte, error) {
	if name != "boxwake-windows-amd64.exe" {
		return nil, fmt.Errorf("asked for %s", name)
	}
	return []byte("boxwake " + rel.Tag + " (abc1234)\n"), nil
}

type updateRig struct {
	*selfUpdater
	now      time.Time
	restarts int
	fail     error // what Restart returns
	logs     []string
}

func newUpdateRig(t *testing.T, running string, gh *wakeReleases) *updateRig {
	t.Helper()
	r := &updateRig{now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	r.selfUpdater = &selfUpdater{
		Exe: filepath.Join(t.TempDir(), "boxwake.exe"), Tag: running, GitHub: gh,
		Run: func(_ context.Context, exe string, _ ...string) (string, error) {
			b, err := os.ReadFile(exe)
			return string(b), err
		},
		Now:     func() time.Time { return r.now },
		Restart: func() error { r.restarts++; return r.fail },
		Logf:    func(f string, a ...any) { r.logs = append(r.logs, fmt.Sprintf(f, a...)) },
	}
	r.put(t, running)
	return r
}

// put is a release on disk, as if copied there by hand.
func (r *updateRig) put(t *testing.T, tag string) {
	t.Helper()
	if err := os.WriteFile(r.Exe, []byte("boxwake "+tag+" (e823842)\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func (r *updateRig) file(t *testing.T, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(filepath.Dir(r.Exe), name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (r *updateRig) at() string {
	b, _ := os.ReadFile(r.Exe)
	return strings.Fields(string(b))[1]
}

func TestUpdateInstallsANewerReleaseAndKeepsTheOldOne(t *testing.T) {
	gh := &wakeReleases{latest: "v0.4.0"}
	r := newUpdateRig(t, "v0.3.0", gh)
	ctx := context.Background()
	r.look(ctx)
	old, _ := os.ReadFile(update.OldPath(r.Exe))
	if r.at() != "v0.4.0" || !strings.HasPrefix(string(old), "boxwake v0.3.0") || r.restarts != 1 {
		t.Fatalf("on disk %s, old %q, %d restarts", r.at(), old, r.restarts)
	}
	// The waker was busy, so it is still this process: it tries again at each look, and asks
	// GitHub only once an hour.
	r.look(ctx)
	if r.restarts != 2 || gh.asks != 1 {
		t.Fatalf("%d restarts, %d asks", r.restarts, gh.asks)
	}
	r.now = r.now.Add(time.Hour)
	r.look(ctx)
	if gh.asks != 2 || r.at() != "v0.4.0" {
		t.Fatalf("%d asks, %s on disk", gh.asks, r.at())
	}
}

// A new build that doesn't run leaves this one serving, and isn't tried again every minute.
func TestUpdateThatDoesNotRunIsTriedAgainInAnHour(t *testing.T) {
	r := newUpdateRig(t, "v0.3.0", &wakeReleases{latest: "v0.4.0"})
	r.fail = errors.New("it ended at once")
	for range 3 {
		r.look(context.Background())
	}
	if r.restarts != 1 || !strings.Contains(strings.Join(r.logs, "\n"), "carrying on as v0.3.0") {
		t.Fatalf("%d restarts, logs %q", r.restarts, r.logs)
	}
	r.now = r.now.Add(time.Hour)
	r.look(context.Background())
	if r.restarts != 2 {
		t.Fatalf("%d restarts after an hour", r.restarts)
	}
}

// The channel is box's on the same machine, in the update.json beside boxwake.exe.
func TestUpdateFollowsBoxsChannel(t *testing.T) {
	const nightly = "v0.4.1-nightly.20261210.2"
	for name, c := range map[string]struct {
		file, want string
		asks       int
	}{
		"no box here":     {"", "v0.4.0", 1},
		"box on stable":   {`{"checked":"2026-12-10T11:00:00Z","latest":"v0.4.0"}`, "v0.4.0", 1},
		"box on nightly":  {`{"channel":"nightly"}`, nightly, 1},
		"updates off":     {`{"channel":"off"}`, "v0.3.0", 0},
		"can't be read":   {`{"channel":`, "v0.3.0", 0},
		"not one we know": {`{"channel":"weekly"}`, "v0.4.0", 1},
	} {
		t.Run(name, func(t *testing.T) {
			gh := &wakeReleases{latest: "v0.4.0", newest: nightly}
			r := newUpdateRig(t, "v0.3.0", gh)
			if c.file != "" {
				r.file(t, "update.json", c.file)
			}
			r.look(context.Background())
			if r.at() != c.want || gh.asks != c.asks {
				t.Errorf("on disk %s after %d asks, want %s after %d", r.at(), gh.asks, c.want, c.asks)
			}
		})
	}
}

// An older release put in place by hand is a rollback: the waker restarts into it, and the hourly
// check leaves it there until something newer comes out.
func TestUpdateByHandPinsAnOlderRelease(t *testing.T) {
	gh := &wakeReleases{latest: "v0.4.0"}
	r := newUpdateRig(t, "v0.4.0", gh)
	ctx := context.Background()
	r.look(ctx)
	if r.restarts != 0 {
		t.Fatal("restarted into the release it is")
	}
	if err := r.Install(ctx, "v0.3.0"); err != nil {
		t.Fatal(err)
	}
	// The fake releases are the same size, and Windows can give two quick writes the same time, so
	// look could miss the change. Real installs are minutes apart.
	if err := os.Chtimes(r.Exe, time.Time{}, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	r.look(ctx)
	if r.at() != "v0.3.0" || r.restarts != 1 {
		t.Fatalf("%s on disk, %d restarts", r.at(), r.restarts)
	}
	r.now = r.now.Add(time.Hour)
	r.look(ctx)
	if r.at() != "v0.3.0" {
		t.Fatalf("the hourly check put %s back", r.at())
	}
	gh.latest = "v0.4.1"
	r.now = r.now.Add(time.Hour)
	r.look(ctx)
	if r.at() != "v0.4.1" {
		t.Fatalf("%s on disk, want the newer v0.4.1", r.at())
	}
}

// A dev build on disk isn't a release: nothing installs over it, and nothing restarts into it.
func TestUpdateLeavesADevBuildAlone(t *testing.T) {
	gh := &wakeReleases{latest: "v0.4.0"}
	r := newUpdateRig(t, "v0.3.0", gh)
	r.put(t, "abc1234")
	r.look(context.Background())
	if r.at() != "abc1234" || r.restarts != 0 || gh.asks != 0 {
		t.Fatalf("%s on disk, %d restarts, %d asks", r.at(), r.restarts, gh.asks)
	}
}

// A rollback that couldn't be pinned would be undone within the hour, so it isn't made; one that
// fails leaves the pin as it was.
func TestUpdateByHandChangesNothingWhenItFails(t *testing.T) {
	gh := &wakeReleases{} // offline
	r := newUpdateRig(t, "v0.4.0", gh)
	r.file(t, "boxwake-update.json", `{"skip":"v0.4.1"}`)
	if err := r.Install(context.Background(), "v0.3.0"); err == nil || r.at() != "v0.4.0" || r.skip() != "v0.4.1" {
		t.Errorf("unpinned: %v, %s on disk, skipping %q", err, r.at(), r.skip())
	}
	gh.latest = "v0.4.2"
	r.Run = func(context.Context, string, ...string) (string, error) { return "", errors.New("won't run") }
	if err := r.Install(context.Background(), "v0.3.0"); err == nil || r.at() != "v0.4.0" || r.skip() != "v0.4.1" {
		t.Errorf("a build that won't run: %v, %s on disk, skipping %q", err, r.at(), r.skip())
	}
}

// A probe that fails once, on a machine busy at logon, doesn't end updates until the next restart.
func TestUpdateProbesAgainAfterAFailedProbe(t *testing.T) {
	r := newUpdateRig(t, "v0.3.0", &wakeReleases{latest: "v0.4.0"})
	run, probes := r.Run, 0
	r.Run = func(ctx context.Context, exe string, args ...string) (string, error) {
		if probes++; probes == 1 {
			return "", context.DeadlineExceeded
		}
		return run(ctx, exe, args...)
	}
	r.look(context.Background())
	r.look(context.Background())
	if probes != 1 || r.at() != "v0.3.0" {
		t.Fatalf("%d probes within the hour, %s on disk", probes, r.at())
	}
	r.now = r.now.Add(time.Hour)
	r.look(context.Background())
	if r.at() != "v0.4.0" {
		t.Fatalf("%s on disk an hour later", r.at())
	}
}
