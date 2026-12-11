package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/update"
	"github.com/a-Fig/agent-box/internal/version"
	"github.com/a-Fig/agent-box/skills"
)

// fakeReleases serves releases whose box asset is a fake binary: a file holding its --version
// line, which fakeRun prints.
type fakeReleases struct {
	latest string
	newest string // the nightly channel's; "" is latest
	asks   int
	body   map[string]string // tag -> the asset's content, if not the usual
	stall  bool              // Asset waits until ctx ends, as a slow download does
}

func (f *fakeReleases) Latest(ctx context.Context) (update.Release, error) {
	f.asks++
	if f.latest == "" {
		return update.Release{}, errors.New("offline")
	}
	return update.Release{Tag: f.latest}, nil
}

func (f *fakeReleases) Newest(ctx context.Context) (update.Release, error) {
	if f.newest == "" {
		return f.Latest(ctx)
	}
	f.asks++
	return update.Release{Tag: f.newest}, nil
}

func (f *fakeReleases) ByTag(ctx context.Context, tag string) (update.Release, error) {
	return update.Release{Tag: tag}, nil
}

func (f *fakeReleases) Asset(ctx context.Context, rel update.Release, name string) ([]byte, error) {
	if f.stall {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if b, ok := f.body[rel.Tag]; ok {
		return []byte(b), nil
	}
	return []byte("box " + rel.Tag + " (abc1234)\n"), nil
}

type fakeBox struct {
	t     *testing.T
	calls []string
}

// run is updater.Run: --version prints the file; skill-sync prints the skill's sum or records.
func (b *fakeBox) run(ctx context.Context, exe string, args ...string) (string, error) {
	b.calls = append(b.calls, filepath.Base(exe)+" "+strings.Join(args, " "))
	content, err := os.ReadFile(exe)
	if err != nil {
		return "", err
	}
	switch {
	case args[0] == "--version":
		return string(content), nil
	case args[0] == "skill-sync" && len(args) == 1:
		sum := sha256.Sum256(content) // stands in for that binary's skill
		return hex.EncodeToString(sum[:]) + "\n", nil
	}
	return "", nil
}

func newTestUpdater(t *testing.T, installed string, gh *fakeReleases) (*updater, *fakeBox, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	exe := filepath.Join(dir, "bin", "box.exe")
	os.MkdirAll(filepath.Dir(exe), 0o755)
	os.WriteFile(exe, []byte(installed), 0o755)
	fb := &fakeBox{t: t}
	var out bytes.Buffer
	now := time.Now() // the lock compares it with a real file time
	return &updater{Exe: exe, Dir: filepath.Join(dir, "state"), GitHub: gh, Asset: "box-windows-amd64.exe",
		Now: func() time.Time { return now }, Run: fb.run, Out: &out}, fb, &out
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUpdateSwapsInTheLatestAndKeepsOld(t *testing.T) {
	gh := &fakeReleases{latest: "v0.3.1"}
	u, fb, out := newTestUpdater(t, "box v0.3.0 (e823842)\n", gh)
	if err := u.Update(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if got := read(t, u.Exe); !strings.HasPrefix(got, "box v0.3.1") {
		t.Fatalf("box.exe = %q", got)
	}
	if got := read(t, u.oldPath()); !strings.HasPrefix(got, "box v0.3.0") || filepath.Base(u.oldPath()) != "box.old.exe" {
		t.Fatalf("%s = %q", u.oldPath(), got)
	}
	// The skill is synced by the new box, from the old box's skill.
	oldSum := sha256.Sum256([]byte("box v0.3.0 (e823842)\n"))
	if last := fb.calls[len(fb.calls)-1]; last != "box.exe skill-sync "+hex.EncodeToString(oldSum[:]) {
		t.Fatalf("calls %v", fb.calls)
	}
	if !strings.Contains(out.String(), "from v0.3.0 to v0.3.1") {
		t.Fatalf("out %q", out)
	}
	if entries, _ := os.ReadDir(filepath.Dir(u.Exe)); len(entries) != 2 {
		t.Fatalf("left behind: %v", entries)
	}
	// Again: up to date, nothing swapped.
	out.Reset()
	if err := u.Update(context.Background(), ""); err != nil || !strings.Contains(out.String(), "up to date") {
		t.Fatalf("%v %q", err, out)
	}
}

func TestUpdateRefusesABinaryThatIsntTheRelease(t *testing.T) {
	gh := &fakeReleases{latest: "v0.3.1", body: map[string]string{"v0.3.1": "box v0.3.0 (oops)\n"}}
	u, _, _ := newTestUpdater(t, "box v0.3.0 (e823842)\n", gh)
	if err := u.Update(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "not v0.3.1") {
		t.Fatalf("err %v", err)
	}
	if got := read(t, u.Exe); got != "box v0.3.0 (e823842)\n" {
		t.Fatalf("box.exe changed: %q", got)
	}
	if entries, _ := os.ReadDir(filepath.Dir(u.Exe)); len(entries) != 1 {
		t.Fatalf("left behind: %v", entries)
	}
}

func TestUpdateByTagAndDevBuilds(t *testing.T) {
	gh := &fakeReleases{latest: "v0.3.1"}
	u, _, _ := newTestUpdater(t, "box e823842 (2026-11-25 07:12 UTC)\n", gh)
	if err := u.Update(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "dev build") {
		t.Fatalf("a dev build updated itself: %v", err)
	}
	if err := u.Update(context.Background(), "v0.3.2-nightly.20261125.1"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, u.Exe); !strings.HasPrefix(got, "box v0.3.2-nightly.20261125.1") {
		t.Fatalf("box.exe = %q", got)
	}
}

func TestAutoChecksHourlyAndOnlyMovesForward(t *testing.T) {
	gh := &fakeReleases{latest: "v0.3.1"}
	u, _, _ := newTestUpdater(t, "box v0.3.0 (e823842)\n", gh)
	u.auto(context.Background())
	if gh.asks != 1 || !strings.HasPrefix(read(t, u.Exe), "box v0.3.1") {
		t.Fatalf("asks %d, box %q", gh.asks, read(t, u.Exe))
	}
	gh.latest = "v0.3.2"
	u.auto(context.Background()) // within the hour: GitHub isn't asked
	if gh.asks != 1 {
		t.Fatalf("asked again within the hour")
	}
	start := u.Now()
	u.Now = func() time.Time { return start.Add(checkEvery) }
	gh.latest = "v0.3.0" // older than what is installed
	u.auto(context.Background())
	if gh.asks != 2 || !strings.HasPrefix(read(t, u.Exe), "box v0.3.1") {
		t.Fatalf("moved back: %q", read(t, u.Exe))
	}
	if s := u.readStamp(); s.Latest != "v0.3.0" || !s.Checked.Equal(start.Add(checkEvery)) {
		t.Fatalf("stamp %+v", s)
	}
}

func TestAutoWaitsForTheLock(t *testing.T) {
	gh := &fakeReleases{latest: "v0.3.1"}
	u, _, _ := newTestUpdater(t, "box v0.3.0 (e823842)\n", gh)
	unlock, ok := u.lock()
	if !ok {
		t.Fatal("no lock")
	}
	u.auto(context.Background())
	if gh.asks != 0 {
		t.Fatal("checked while another update held the lock")
	}
	unlock()
	// A lock left by a killed update is taken once it is stale.
	p := filepath.Join(u.Dir, "update.lock")
	os.WriteFile(p, nil, 0o644)
	old := u.Now().Add(-update.LockStale - time.Minute)
	os.Chtimes(p, old, old)
	u.auto(context.Background())
	if gh.asks != 1 {
		t.Fatal("a stale lock blocked the check")
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("the lock wasn't released")
	}
}

func TestRollbackSwapsBackAndSkipsThatRelease(t *testing.T) {
	gh := &fakeReleases{latest: "v0.3.1"}
	u, _, out := newTestUpdater(t, "box v0.3.0 (e823842)\n", gh)
	if err := u.Update(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if err := u.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(read(t, u.Exe), "box v0.3.0") || !strings.HasPrefix(read(t, u.oldPath()), "box v0.3.1") {
		t.Fatalf("box %q, old %q", read(t, u.Exe), read(t, u.oldPath()))
	}
	if !strings.Contains(out.String(), "rolled back to v0.3.0; v0.3.1 won't be installed again") {
		t.Fatalf("out %q", out)
	}
	start := u.Now()
	u.Now = func() time.Time { return start.Add(2 * checkEvery) }
	u.auto(context.Background()) // v0.3.1 is still the latest: skipped
	if !strings.HasPrefix(read(t, u.Exe), "box v0.3.0") {
		t.Fatal("the hourly check put back the release rolled back from")
	}
	gh.latest = "v0.3.2"
	u.Now = func() time.Time { return start.Add(4 * checkEvery) }
	u.auto(context.Background()) // a newer one is installed
	if !strings.HasPrefix(read(t, u.Exe), "box v0.3.2") {
		t.Fatalf("box %q", read(t, u.Exe))
	}
}

func TestSkillSyncLeavesEditedSkillsAlone(t *testing.T) {
	home := t.TempDir()
	ag := filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "inst1")
	os.MkdirAll(filepath.Join(ag, "config"), 0o755)
	var out bytes.Buffer
	c := joinConfig{Home: home, Out: &out}
	paths := c.skillPaths()
	if len(paths) != 3 {
		t.Fatalf("skillPaths = %v, want 3 (claude, codex, antigravity)", paths)
	}
	old := "old skill\n"
	os.MkdirAll(filepath.Dir(paths[0]), 0o755)
	os.WriteFile(paths[0], []byte(old), 0o644) // the old release's: updated
	os.MkdirAll(filepath.Dir(paths[1]), 0o755)
	os.WriteFile(paths[1], []byte("old skill, edited\n"), 0o644) // edited: left alone
	os.MkdirAll(filepath.Dir(paths[2]), 0o755)
	os.WriteFile(paths[2], []byte(old), 0o644) // antigravity old release's: updated
	sum := sha256.Sum256([]byte(old))
	if err := skillSync(c, "1111", hex.EncodeToString(sum[:])); err != nil { // any remembered skill
		t.Fatal(err)
	}
	if read(t, paths[0]) != skills.Box || read(t, paths[1]) != "old skill, edited\n" || read(t, paths[2]) != skills.Box {
		t.Fatalf("skills: %q / %q / %q", read(t, paths[0])[:20], read(t, paths[1]), read(t, paths[2])[:20])
	}
	if !strings.Contains(out.String(), "skill: updated "+paths[0]) || strings.Contains(out.String(), paths[1]) || !strings.Contains(out.String(), "skill: updated "+paths[2]) {
		t.Fatalf("out %q", out.String())
	}
}

func TestBehind(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "jobs")
	u := &updater{Dir: filepath.Dir(stateDir)}
	u.writeStamp(stamp{Latest: "v0.3.1"})
	if got := behind(stateDir, "v0.3.0"); got != "box v0.3.0 is behind v0.3.1: box update" {
		t.Fatalf("behind = %q", got)
	}
	for _, tag := range []string{"v0.3.1", "v0.4.0", ""} {
		if got := behind(stateDir, tag); got != "" {
			t.Errorf("%q: %q", tag, got)
		}
	}
	u.writeStamp(stamp{Latest: "v0.3.1", Skip: "v0.3.1"}) // rolled back from: not nagged about
	if got := behind(stateDir, "v0.3.0"); got != "" {
		t.Errorf("skipped: %q", got)
	}
}

// Installing an older release by hand pins it: the hourly check leaves it until a newer release.
func TestUpdateByHandToAnOlderReleaseStays(t *testing.T) {
	gh := &fakeReleases{latest: "v0.3.1"}
	u, _, out := newTestUpdater(t, "box v0.3.1 (e823842)\n", gh)
	if err := u.Update(context.Background(), "v0.3.0"); err != nil {
		t.Fatal(err)
	}
	if s := u.readStamp(); s.Skip != "v0.3.1" || !strings.Contains(out.String(), "v0.3.1 won't be installed by the hourly check") {
		t.Fatalf("stamp %+v, out %q", s, out)
	}
	start := u.Now()
	u.Now = func() time.Time { return start.Add(2 * checkEvery) }
	u.auto(context.Background())
	if !strings.HasPrefix(read(t, u.Exe), "box v0.3.0") {
		t.Fatalf("the hourly check undid it: %q", read(t, u.Exe))
	}
	if err := u.Update(context.Background(), ""); err != nil || !strings.HasPrefix(read(t, u.Exe), "box v0.3.1") {
		t.Fatalf("box update didn't take the latest: %v %q", err, read(t, u.Exe))
	}
	if s := u.readStamp(); s.Skip != "" {
		t.Fatalf("pin left after box update: %+v", s)
	}
}

// Each update remembers the skill it replaced, and every sync passes all of them, so a config
// that one session can't see is caught up by a session that can.
func TestSkillSyncPassesEveryReplacedSkill(t *testing.T) {
	gh := &fakeReleases{latest: "v0.3.1"}
	u, fb, _ := newTestUpdater(t, "box v0.3.0 (e823842)\n", gh)
	u.Update(context.Background(), "")
	gh.latest = "v0.3.2"
	u.Update(context.Background(), "")
	s := u.readStamp()
	if len(s.Skills) != 2 {
		t.Fatalf("skills %v", s.Skills)
	}
	fb.calls = nil
	u.syncSkill(context.Background())
	if len(fb.calls) != 1 || fb.calls[0] != "box.exe skill-sync "+strings.Join(s.Skills, " ") {
		t.Fatalf("calls %v", fb.calls)
	}
}

// --channel is saved for every session: nightly takes nightlies, Off installs nothing on its own
// but still looks (for box status), and leaving nightly keeps the nightly until stable passes it.
func TestUpdateChannel(t *testing.T) {
	const nightly = "v0.3.2-nightly.20261128.1"
	gh := &fakeReleases{latest: "v0.3.1", newest: nightly}
	u, _, out := newTestUpdater(t, "box v0.3.1 (e823842)\n", gh)
	if err := u.SetChannel("weekly"); err == nil {
		t.Fatal("weekly accepted")
	}
	u.auto(context.Background())
	if got := read(t, u.Exe); !strings.HasPrefix(got, "box v0.3.1") {
		t.Fatalf("stable took %q", got)
	}
	if err := u.SetChannel("nightly"); err != nil {
		t.Fatal(err)
	}
	u.auto(context.Background()) // SetChannel let the next check run at once
	if got := read(t, u.Exe); !strings.HasPrefix(got, "box "+nightly) {
		t.Fatalf("nightly: box.exe = %q", got)
	}
	if err := u.SetChannel("stable"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := u.Update(context.Background(), ""); err != nil || !strings.Contains(out.String(), "is newer than v0.3.1") {
		t.Fatalf("%v %q", err, out)
	}
	if got := read(t, u.Exe); !strings.HasPrefix(got, "box "+nightly) {
		t.Fatalf("stable went back by itself: %q", got)
	}
	// By hand on nightly: the older release pins the nightly, so the hour doesn't undo it.
	u.SetChannel("nightly")
	if err := u.Update(context.Background(), "v0.3.1"); err != nil {
		t.Fatal(err)
	}
	u.writeStamp(func() stamp { s := u.readStamp(); s.Checked = time.Time{}; return s }())
	u.auto(context.Background())
	if got := read(t, u.Exe); !strings.HasPrefix(got, "box v0.3.1") {
		t.Fatalf("the hour undid a by-hand install: %q", got)
	}
	u.SetChannel("off")
	gh.latest, gh.newest = "v0.4.0", ""
	u.auto(context.Background())
	if got := read(t, u.Exe); !strings.HasPrefix(got, "box v0.3.1") {
		t.Fatalf("off installed: %q", got)
	}
	if s := u.readStamp(); s.Latest != "v0.4.0" || s.Channel != "off" {
		t.Fatalf("stamp %+v", s)
	}
}

// Settings' row for this laptop's box (#465) asks box app's binding what is installed, then
// updates, rolls back and changes the channel through it, as box update does.
func TestConnectionsSelfUpdate(t *testing.T) {
	gh := &fakeReleases{latest: "v0.3.1"}
	u, _, _ := newTestUpdater(t, "box v0.3.0 (e823842)\n", gh)
	prev := makeUpdater
	makeUpdater = func(_ *App, out io.Writer) (*updater, error) {
		c := *u
		c.Out = out
		return &c, nil
	}
	t.Cleanup(func() { makeUpdater = prev })
	prevTag := version.Tag
	version.Tag = "v0.3.0" // the build box app runs
	t.Cleanup(func() { version.Tag = prevTag })
	call := (&App{}).connectionsCall(context.Background())
	self := func() selfState {
		t.Helper()
		got, err := call("self", "")
		if err != nil {
			t.Fatal(err)
		}
		return got.(selfState)
	}
	if s := self(); s.Version != "v0.3.0" || s.Channel != "stable" || s.Rollback {
		t.Fatalf("before: %+v", s)
	}
	got, _ := call("update", "")
	if res := got.(connResult); !res.OK || !strings.Contains(res.Log, "from v0.3.0 to v0.3.1") {
		t.Fatalf("update: %+v", res)
	}
	// The window keeps running the build it started with; the page says to reopen it.
	if s := self(); s.Version != "v0.3.1" || s.Running != "v0.3.0" || s.Latest != "v0.3.1" || s.Checked.IsZero() || !s.Rollback {
		t.Fatalf("after update: %+v", s)
	}
	got, _ = call("rollback", "")
	if res := got.(connResult); !res.OK || !strings.Contains(res.Log, "rolled back to v0.3.0") {
		t.Fatalf("rollback: %+v", res)
	}
	// The hourly check passes over the release rolled back from, and the row has to know.
	if s := self(); s.Version != "v0.3.0" || s.Skip != "v0.3.1" {
		t.Fatalf("after rollback: %+v", s)
	}
	got, _ = call("channel", `{"values":{"channel":"off"}}`)
	// The last channel's latest goes with its check time: off may never install it.
	if res, s := got.(connResult), self(); !res.OK || s.Channel != "off" || s.Latest != "" {
		t.Fatalf("channel off: %+v %+v", res, s)
	}
	// A channel set while GitHub can't be reached is set; the failed check is only said.
	gh.latest = ""
	got, _ = call("channel", `{"values":{"channel":"stable"}}`)
	if res := got.(connResult); !res.OK || !strings.Contains(res.Log, "checking for a release failed") || self().Channel != "stable" {
		t.Fatalf("channel stable, offline: %+v", res)
	}
	got, _ = call("channel", `{"values":{"channel":"weekly"}}`)
	if res := got.(connResult); res.OK || !strings.Contains(res.Error, "off, stable or nightly") {
		t.Fatalf("a bad channel: %+v", res)
	}
}

// box app checks before it opens the window (#551), so the window starts from the new box.
func TestAppCheckInstallsBeforeTheWindow(t *testing.T) {
	gh := &fakeReleases{latest: "v0.3.1"}
	u, _, _ := newTestUpdater(t, "box v0.3.0 (e823842)\n", gh)
	prev := makeUpdater
	makeUpdater = func(*App, io.Writer) (*updater, error) { return u, nil }
	t.Cleanup(func() { makeUpdater = prev })

	t.Setenv(update.NoUpdateEnv, "1")
	appCheck(context.Background(), &App{})
	if got := read(t, u.Exe); !strings.HasPrefix(got, "box v0.3.0") {
		t.Fatalf("with %s set, box.exe = %q", update.NoUpdateEnv, got)
	}
	t.Setenv(update.NoUpdateEnv, "")
	appCheck(context.Background(), &App{})
	if got := read(t, u.Exe); !strings.HasPrefix(got, "box v0.3.1") {
		t.Fatalf("box.exe = %q", got)
	}
}

// A check cut off before the window opens leaves the check time as it was, so the window's
// first check, with auto's longer limit, downloads the release.
func TestAppCheckCutOffLeavesItToTheWindow(t *testing.T) {
	gh := &fakeReleases{latest: "v0.3.1", stall: true}
	u, _, _ := newTestUpdater(t, "box v0.3.0 (e823842)\n", gh)
	prev, prevWait := makeUpdater, appCheckWait
	makeUpdater = func(*App, io.Writer) (*updater, error) { return u, nil }
	appCheckWait = 50 * time.Millisecond
	t.Cleanup(func() { makeUpdater, appCheckWait = prev, prevWait })

	appCheck(context.Background(), &App{})
	if s := u.readStamp(); !s.Checked.IsZero() {
		t.Fatalf("stamp after a cut-off check: %+v", s)
	}
	gh.stall = false
	u.auto(context.Background()) // the window's first check
	if got := read(t, u.Exe); !strings.HasPrefix(got, "box v0.3.1") {
		t.Fatalf("box.exe = %q", got)
	}
}

// On a host, box follows the host's channel and hold while its own is unset (#553).
func TestAutoFollowsTheHost(t *testing.T) {
	const nightly = "v0.3.2-nightly.20261210.1"
	host := func(channel, hold string, err error) func(context.Context) (string, string, error) {
		return func(context.Context) (string, string, error) { return channel, hold, err }
	}
	cases := []struct {
		name, own, running string
		host               func(context.Context) (string, string, error)
		want               string // box on disk afterwards
		checked            bool   // the stamp says GitHub was asked
	}{
		{"the host's nightly", "", "v0.3.0", host("nightly", "", nil), nightly, true},
		{"box's own channel wins", "stable", "v0.3.0", host("nightly", "", nil), "v0.3.1", true},
		{"the host's off", "", "v0.3.0", host("off", "", nil), "v0.3.0", true},
		{"unread: no check this hour", "", "v0.3.0", host("", "", errors.New("WSL is off")), "v0.3.0", false},
		{"the host went back to stable", "", nightly, host("stable", nightly, nil), "v0.3.1", true},
		{"not a host: stable", "", "v0.3.0", nil, "v0.3.1", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			u, _, out := newTestUpdater(t, "box "+c.running+" (e823842)\n", &fakeReleases{latest: "v0.3.1", newest: nightly})
			u.Host = c.host
			u.writeStamp(stamp{Channel: c.own})
			u.auto(context.Background())
			if got := read(t, u.Exe); !strings.HasPrefix(got, "box "+c.want+" ") {
				t.Errorf("box.exe = %q, want %s", got, c.want)
			}
			if s := u.readStamp(); s.Checked.IsZero() == c.checked {
				t.Errorf("stamp %+v, checked want %v", s, c.checked)
			}
			if !c.checked && !strings.Contains(out.String(), "can't read the host's update channel") {
				t.Errorf("said %q", out.String())
			}
		})
	}
}

// box update --channel host clears box's own channel, and only on a host.
func TestSetChannelHost(t *testing.T) {
	u, _, out := newTestUpdater(t, "box v0.3.0 (e823842)\n", &fakeReleases{latest: "v0.3.1"})
	if err := u.SetChannel("host"); err == nil || !strings.Contains(err.Error(), "where the tray runs") {
		t.Fatalf("not a host: %v", err)
	}
	u.Host = func(context.Context) (string, string, error) { return "nightly", "", nil }
	u.SetChannel("stable")
	if err := u.SetChannel("host"); err != nil {
		t.Fatal(err)
	}
	if s := u.readStamp(); s.Channel != "" {
		t.Fatalf("channel = %q", s.Channel)
	}
	if !strings.Contains(out.String(), "on the host's channel") {
		t.Fatalf("said %q", out.String())
	}
}

// By hand, box follows the host's hold as the hourly check does, so the two don't undo each other,
// and --channel host checks only when the host's channel isn't Off.
func TestUpdateByHandFollowsTheHost(t *testing.T) {
	const nightly = "v0.3.2-nightly.20261210.1"
	ctx := context.Background()
	host := func(channel, hold string) func(context.Context) (string, string, error) {
		return func(context.Context) (string, string, error) { return channel, hold, nil }
	}
	cases := []struct {
		name, running, channel, hold, want, says string
	}{
		// The nightly gone back from is still the newest: by hand doesn't take it again.
		{"nightly, held", "v0.3.1", "nightly", nightly, "v0.3.1", "up to date"},
		{"back to stable", nightly, "stable", nightly, "v0.3.1", "going back to stable"},
		{"nightly", "v0.3.1", "nightly", "", nightly, "from v0.3.1 to " + nightly},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			u, _, out := newTestUpdater(t, "box "+c.running+" (e823842)\n", &fakeReleases{latest: "v0.3.1", newest: nightly})
			u.Host = host(c.channel, c.hold)
			if err := u.Update(ctx, ""); err != nil {
				t.Fatal(err)
			}
			if got := read(t, u.Exe); !strings.HasPrefix(got, "box "+c.want+" ") {
				t.Errorf("box.exe = %q, want %s", got, c.want)
			}
			if !strings.Contains(out.String(), c.says) {
				t.Errorf("said %q, want %q", out.String(), c.says)
			}
		})
	}
	t.Run("--channel host, the host Off", func(t *testing.T) {
		u, _, _ := newTestUpdater(t, "box v0.3.0 (e823842)\n", &fakeReleases{latest: "v0.3.1"})
		u.Host = host("off", "")
		u.SetChannel("stable")
		if err := u.SetChannel("host"); err != nil {
			t.Fatal(err)
		}
		if err := u.checkNow(ctx); err != nil {
			t.Fatal(err)
		}
		if got := read(t, u.Exe); !strings.HasPrefix(got, "box v0.3.0") {
			t.Errorf("box.exe = %q: the host said Off", got)
		}
	})
}

// A host's hold counts for the pin box update --version leaves, and an unread host makes
// --channel host check nothing; only host.json makes a host.
func TestHostHoldPinAndUnread(t *testing.T) {
	const nightly = "v0.3.2-nightly.20261210.1"
	ctx := context.Background()
	t.Run("--version under a hold", func(t *testing.T) {
		u, _, out := newTestUpdater(t, "box v0.3.1 (e823842)\n", &fakeReleases{latest: "v0.3.1", newest: nightly})
		u.Host = func(context.Context) (string, string, error) { return "nightly", nightly, nil }
		if err := u.Update(ctx, "v0.3.0"); err != nil {
			t.Fatal(err)
		}
		// Nothing is newer than the hold, so the hourly check would take v0.3.1, not the nightly.
		if s := u.readStamp(); s.Skip != "v0.3.1" {
			t.Fatalf("skip = %q, said %q", s.Skip, out.String())
		}
	})
	t.Run("--version of the held nightly says it won't stay", func(t *testing.T) {
		u, _, out := newTestUpdater(t, "box v0.3.1 (e823842)\n", &fakeReleases{latest: "v0.3.1", newest: nightly})
		u.Host = func(context.Context) (string, string, error) { return "stable", nightly, nil }
		if err := u.Update(ctx, nightly); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "the hourly check will too") {
			t.Fatalf("said %q", out.String())
		}
	})
	t.Run("--channel host, the host unread", func(t *testing.T) {
		u, _, out := newTestUpdater(t, "box v0.3.0 (e823842)\n", &fakeReleases{latest: "v0.3.1"})
		u.Host = func(context.Context) (string, string, error) { return "", "", errors.New("WSL is off") }
		u.SetChannel("host")
		if err := u.checkNow(ctx); err != nil {
			t.Fatal(err)
		}
		if got := read(t, u.Exe); !strings.HasPrefix(got, "box v0.3.0") || !strings.Contains(out.String(), "can't read the host's channel") {
			t.Fatalf("box.exe = %q, said %q", got, out.String())
		}
	})
	t.Run("host.json", func(t *testing.T) {
		dir := t.TempDir()
		if onHostMachine(dir) {
			t.Fatal("a host without host.json")
		}
		os.WriteFile(filepath.Join(dir, "host.json"), []byte("{}"), 0o644)
		if !onHostMachine(dir) {
			t.Fatal("not a host with host.json")
		}
	})
}

// box update --auto is one round of box mcp's check, for the tray to run (#552).
func TestAutoCheck(t *testing.T) {
	gh := &fakeReleases{latest: "v0.3.1"}
	u, _, _ := newTestUpdater(t, "box v0.3.0 (e823842)\n", gh)
	prev := makeUpdater
	makeUpdater = func(*App, io.Writer) (*updater, error) { return u, nil }
	t.Cleanup(func() { makeUpdater = prev })

	t.Setenv(update.NoUpdateEnv, "1")
	autoCheck(context.Background(), &App{})
	if got := read(t, u.Exe); !strings.HasPrefix(got, "box v0.3.0") {
		t.Fatalf("with %s set, box.exe = %q", update.NoUpdateEnv, got)
	}
	t.Setenv(update.NoUpdateEnv, "")
	autoCheck(context.Background(), &App{})
	if got := read(t, u.Exe); !strings.HasPrefix(got, "box v0.3.1") {
		t.Fatalf("box.exe = %q", got)
	}
}
