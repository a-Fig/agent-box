package main

// boxwake updates itself (#571), with the steps box and the tray take (docs/releasing.md). Once an
// hour it asks GitHub for its channel's release and, when that is newer, installs it with
// internal/update: checked against SHA256SUMS, probed with --version, swapped in with the old one
// kept as boxwake.old.exe. Then, or when someone put another release there by hand
// (`boxwake -update <tag>`), it starts the one on disk in its own place.
//
// It does that only while it has no runtime to look after (wake.Server.HandOver): a waker doesn't
// know a runtime another one started as its own, and would never shut it down.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/a-Fig/agent-box/internal/update"
)

const (
	updateCheckEvery = time.Hour
	updateLookEvery  = time.Minute // a look at the file on disk, and nothing else
	wakeAsset        = "boxwake-windows-amd64.exe"
)

// selfUpdater is this process's updater. Its fields are what tests replace.
type selfUpdater struct {
	Exe    string // boxwake.exe on disk
	Tag    string // this process's release
	GitHub interface {
		update.Lister
		ByTag(context.Context, string) (update.Release, error)
		Asset(context.Context, update.Release, string) ([]byte, error)
	}
	Run update.Run
	Now func() time.Time
	// Restart starts the boxwake on disk in this process's place, and then doesn't return. It
	// returns nil when now isn't the time, and an error when the new one didn't run.
	Restart func() error
	Logf    func(format string, args ...any)

	next    time.Time   // when to ask GitHub next
	seen    os.FileInfo // boxwake.exe as last probed
	disk    string      // and its release; "" for a dev build
	restart time.Time   // not before this, after one that failed
}

func (u *selfUpdater) watch(ctx context.Context) {
	for t := time.NewTicker(updateLookEvery); ; {
		u.look(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// look probes boxwake.exe when the file has changed, or hourly while it says no release, asks GitHub
// when an hour has passed, and restarts into the file when it is another release than this process,
// older too: that is a rollback. It can't loop, since the pin keeps the hourly check off the release
// rolled back from.
func (u *selfUpdater) look(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	due := !u.Now().Before(u.next)
	fi, err := os.Stat(u.Exe)
	if err == nil && (u.seen == nil || !fi.ModTime().Equal(u.seen.ModTime()) || fi.Size() != u.seen.Size() || due && u.disk == "") {
		u.seen, u.disk = fi, u.onDisk(ctx)
	}
	if due {
		u.next = u.Now().Add(updateCheckEvery)
		if u.disk != "" {
			u.check(ctx)
		}
	}
	if u.disk == "" || u.disk == u.Tag || u.Now().Before(u.restart) {
		return
	}
	if err := u.Restart(); err != nil {
		u.Logf("boxwake: can't start the %s on disk (%v): carrying on as %s", u.disk, err, u.Tag)
		u.restart = u.Now().Add(updateCheckEvery)
	}
}

// check installs the channel's release when it is newer than the one on disk.
func (u *selfUpdater) check(ctx context.Context) {
	channel, err := u.channel()
	if err != nil {
		// Unread, the choice isn't taken for stable, as Off would install.
		u.Logf("boxwake: update: can't read the channel (%v): not checking this hour", err)
		return
	}
	rel, ok, err := update.Target(ctx, u.GitHub, channel, u.disk, "")
	if err != nil {
		u.Logf("boxwake: update: no %s release (%v)", update.Channel(channel), err)
		return
	}
	if !ok || rel.Tag == u.skip() {
		return
	}
	if err := u.install(ctx, rel); err != nil {
		u.Logf("boxwake: update to %s: %v", rel.Tag, err)
		return
	}
	u.Logf("boxwake: installed %s over %s (the old one is %s); it takes over once no runtime is up that this one started", rel.Tag, u.disk, update.OldPath(u.Exe))
	u.disk = rel.Tag
	u.seen, _ = os.Stat(u.Exe)
}

// channel is box's own on this machine, from the update.json it keeps beside boxwake.exe: one
// choice covers both. A machine without box has none, which is stable. The host's own choice, in
// its Incus project, can't be read without starting the distro.
func (u *selfUpdater) channel() (string, error) {
	var s struct {
		Channel string `json:"channel"`
	}
	b, err := os.ReadFile(filepath.Join(filepath.Dir(u.Exe), "update.json"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err == nil {
		err = json.Unmarshal(b, &s)
	}
	return s.Channel, err
}

// Install is `boxwake -update <tag>`: that release, put in place by hand. The running waker
// restarts into it. One older than the channel's latest pins, as the tray's does: the hourly
// check skips that release until a newer one comes out.
func (u *selfUpdater) Install(ctx context.Context, tag string) error {
	rel, err := u.GitHub.ByTag(ctx, tag)
	if err != nil {
		return err
	}
	// The pin goes first: the running waker may look as soon as the file has changed.
	channel, _ := u.channel()
	latest, err := update.ChannelRelease(ctx, u.GitHub, channel)
	if err != nil && !errors.Is(err, update.ErrNoStable) {
		return fmt.Errorf("can't tell whether the hourly check would undo it, so nothing was installed: %w", err)
	}
	was, skip := u.skip(), ""
	if update.After(latest.Tag, rel.Tag) {
		skip = latest.Tag
	}
	if err := u.pin(skip); err != nil {
		return err
	}
	if err := u.install(ctx, rel); err != nil {
		u.pin(was)
		return err
	}
	u.Logf("installed %s (the old one is %s). A waker from a release, with updates on, restarts into it within a minute, or once the runtime it started is down; any other needs restarting by hand", rel.Tag, update.OldPath(u.Exe))
	if skip != "" {
		u.Logf("the hourly check won't install %s; a newer release, or -update %s, will", skip, skip)
	}
	return nil
}

func (u *selfUpdater) pin(skip string) error {
	b, _ := json.Marshal(map[string]string{"skip": skip})
	return os.WriteFile(u.pinPath(), b, 0o644)
}

func (u *selfUpdater) pinPath() string {
	return filepath.Join(filepath.Dir(u.Exe), "boxwake-update.json")
}

func (u *selfUpdater) skip() string {
	var p struct{ Skip string }
	if b, err := os.ReadFile(u.pinPath()); err == nil {
		json.Unmarshal(b, &p)
	}
	return p.Skip
}

func (u *selfUpdater) install(ctx context.Context, rel update.Release) error {
	data, err := u.GitHub.Asset(ctx, rel, wakeAsset)
	if err != nil {
		return err
	}
	return update.Install(ctx, u.Exe, rel.Tag, data, u.Run, u.Now())
}

// onDisk is the release tag of boxwake.exe on disk; "" for a dev build, or one that can't run.
func (u *selfUpdater) onDisk(ctx context.Context) string {
	out, err := u.Run(ctx, u.Exe, "--version")
	if err != nil {
		return ""
	}
	return update.VersionTag(out)
}

// newSelfUpdater updates the file this process runs from.
func newSelfUpdater(tag string, logf func(string, ...any)) (*selfUpdater, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	return &selfUpdater{Exe: exe, Tag: tag, GitHub: update.Client{}, Run: runVersion, Now: time.Now, Logf: logf}, nil
}

func runVersion(ctx context.Context, exe string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	noWindow(cmd)
	out, err := cmd.Output()
	return string(out), err
}

// startGrace is how long the old waker watches the new one before it leaves. The new one reads its
// config and the machine first, so one that can't run has ended by then.
const startGrace = 2 * time.Second

// startInPlace starts exe with args, and returns once it has run for startGrace.
func startInPlace(exe string, args []string) error {
	cmd, err := startDetached(exe, args)
	if err != nil {
		return err
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	select {
	case err := <-ended:
		return fmt.Errorf("it ended at once: %v", err)
	case <-time.After(startGrace):
		return nil
	}
}
