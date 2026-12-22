package main

// boxtray updates itself on the host's update channel (docs/releasing.md): Off, stable (the
// default) or nightly, which boxd writes from the page (internal/update/channel.go). Once an hour
// the active enforcer, tray or headless, reads the channel, asks GitHub for that channel's release
// and, when it is newer (or the stable release a return to stable goes back to), installs
// boxtray-windows-amd64.exe with internal/update: checked against SHA256SUMS, probed with
// --version, swapped in with the old one kept as boxtray.old.exe. Every boxtray process, active
// or standing aside, stats boxtray.exe on each tick; when the file has changed and is a newer
// release than the process, it starts the new one in its place and exits, so the tray and the
// headless enforcer both run the new code within seconds of a swap, by update or by hand
// (`boxtray.exe --update <tag>`).
//
// The scheduled tasks don't do the restart: Task Scheduler's restart-on-failure doesn't restart a
// program that exits with an error (#97), so the old process starts the new one itself.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/mode"
	"github.com/a-Fig/agent-box/internal/update"
)

const trayCheckEvery = time.Hour

// trayUpdater is one boxtray process's updater. Its fields are what tests replace.
type trayUpdater struct {
	Exe    string // boxtray.exe on disk
	Pin    string // boxtray-update.json: a release the hourly check doesn't install
	Tag    string // this process's release tag; "" (a dev build) never updates
	GitHub interface {
		update.Lister
		ByTag(context.Context, string) (update.Release, error)
		Asset(context.Context, update.Release, string) ([]byte, error)
	}
	// Setting reads the host's channel and hold (update.ChannelKey, update.HoldKey); nil is stable.
	Setting func(context.Context) (channel, hold string, err error)
	Run     update.Run
	Now     func() time.Time
	Restart func() // start the boxtray on disk in this process's place, and exit
	Logf    func(format string, args ...any)
	// Box runs the box.exe on PATH with args and returns what it printed; nil where there is
	// none. The active enforcer runs `box update --auto` at its hourly check, so box stays current
	// on a machine where nobody runs box mcp or box app (#552).
	Box func(ctx context.Context, args ...string) (string, error)
	// BoxStamp is box's update.json, which says whether its own channel is Off or a rollback
	// pinned a release.
	BoxStamp string
	next     time.Time   // when to ask GitHub next
	seen     os.FileInfo // boxtray.exe as last probed
}

const trayAsset = "boxtray-windows-amd64.exe"

// projectConfigReader is an optional batched project config reader satisfied by
// mode.Incus implementations that fetch all project keys in one call.
type projectConfigReader interface {
	ProjectConfigs(context.Context) (map[string]string, error)
}

// projectSetting reads the host's update choice from the project.
func projectSetting(inc mode.Incus) func(context.Context) (string, string, error) {
	return func(ctx context.Context) (string, string, error) {
		if r, ok := inc.(projectConfigReader); ok {
			cfg, err := r.ProjectConfigs(ctx)
			if err != nil {
				return "", "", err
			}
			return cfg[update.ChannelKey], cfg[update.HoldKey], nil
		}
		channel, err := inc.ProjectConfig(ctx, update.ChannelKey)
		if err != nil {
			return "", "", err
		}
		hold, err := inc.ProjectConfig(ctx, update.HoldKey)
		return channel, hold, err
	}
}

// Only the project reads need the guard. The restart stores the pending mode
// using the same manager lock.
func guardedProjectSetting(m *mode.Manager) func(context.Context) (string, string, error) {
	read := projectSetting(m.Incus)
	return func(ctx context.Context) (string, string, error) {
		var channel, hold string
		ran, err := m.Guard(ctx, func(ctx context.Context) error {
			// Release memory may have finished since the mode loop saw WSL up.
			if m.HostOff != nil && m.HostOff(ctx) {
				return errors.New("WSL is off on purpose")
			}
			var err error
			channel, hold, err = read(ctx)
			return err
		})
		if !ran && err == nil {
			return "", "", errors.New("Release memory blocked the read")
		}
		return channel, hold, err
	}
}

// maintain runs on every tick of the mode loop. The active enforcer asks GitHub at most hourly;
// every process probes boxtray.exe only when the file has changed. active says whether this
// process is the enforcer (the headless one standing aside isn't).
func (u *trayUpdater) maintain(ctx context.Context, active bool) {
	if u == nil || u.Tag == "" {
		return
	}
	fi, err := os.Stat(u.Exe)
	// Not os.SameFile: on Windows a path's os.Stat may load the file ID later, from the new file.
	changed := err == nil && (u.seen == nil || !fi.ModTime().Equal(u.seen.ModTime()) || fi.Size() != u.seen.Size())
	ask := active && !u.Now().Before(u.next)
	if !changed && !ask {
		return
	}
	u.seen = fi
	if ask {
		u.next = u.Now().Add(trayCheckEvery) // before the probe: a dev build on disk probes "" every time
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	disk := u.onDisk(ctx)
	hostOn := false // the host's channel was read, and isn't Off: an old box may update by hand
	if ask && disk != "" {
		channel, hold := update.ChannelStable, ""
		var err error
		if u.Setting != nil {
			channel, hold, err = u.Setting(ctx)
		}
		hostOn = err == nil && update.Channel(channel) != update.ChannelOff
		// Unread, the choice isn't taken for stable: Off would install, and a held nightly come back.
		if err != nil {
			u.Logf("update: can't read the host's update choice (%v): not checking this hour", err)
		} else if rel, ok, err := update.Target(ctx, u.GitHub, channel, disk, hold); err != nil {
			u.Logf("update: no %s release (%v)", update.Channel(channel), err)
		} else if ok && !update.PinSkips(rel.Tag, u.skip(), disk, hold) {
			if update.GoingBack(disk, rel.Tag, hold) {
				u.Logf("update: going back to stable from %s, as asked on the page", disk)
			}
			if err := u.install(ctx, rel); err != nil {
				u.Logf("update to %s: %v", rel.Tag, err)
			} else {
				u.Logf("update: installed %s over %s (the old one is %s)", rel.Tag, disk, update.OldPath(u.Exe))
				disk = rel.Tag
				u.seen, _ = os.Stat(u.Exe)
			}
		}
	}
	// Any other release on disk, older too: --update <older tag> is the rollback, and it rolls back
	// the running processes. It can't loop: the pin keeps the hourly check off the skipped release.
	if disk != "" && disk != u.Tag {
		u.Logf("update: %s is %s, not this process's %s: restarting into it", u.Exe, disk, u.Tag)
		u.Restart()
	}
	// After the restart: one that started the new boxtray has cancelled the mode loop's context
	// (the tray) or exited (the headless enforcer), and the new one runs box's check at its first
	// tick, rather than this one leaving a box half way through an install. Beside the mode loop,
	// not in it, so a download can't hold up the mode, and not cancelled with it; box's own
	// update.lock keeps two from overlapping.
	if ask && u.Box != nil && parent.Err() == nil {
		go u.updateBox(context.WithoutCancel(parent), hostOn)
	}
}

// Install is `boxtray.exe --update <tag>`: that release, a nightly, a test prerelease or an older
// one, put in place by hand. The running tray and headless enforcer restart into it within a tick.
// One older than the channel's latest release pins: the hourly check
// skips that release until a newer one comes out, as box update --rollback does.
func (u *trayUpdater) Install(ctx context.Context, tag string) error {
	rel, err := u.GitHub.ByTag(ctx, tag)
	if err != nil {
		return err
	}
	if err := u.install(ctx, rel); err != nil {
		return err
	}
	skip := ""
	channel := update.ChannelStable
	if u.Setting != nil {
		channel, _, _ = u.Setting(ctx)
	}
	if latest, err := update.ChannelRelease(ctx, u.GitHub, channel); err == nil && update.After(latest.Tag, rel.Tag) {
		skip = latest.Tag
		u.Logf("--update: the hourly check won't install %s; a newer release or --update %s will", skip, skip)
	}
	b, _ := json.Marshal(map[string]string{"skip": skip})
	return os.WriteFile(u.Pin, b, 0o644)
}

// updateBox runs box update --auto and logs what it said. A box from before --auto (every release
// until one with it is out) refuses the flag: it gets a plain box update instead, the by-hand
// update, which installs its channel's release, unless that would undo what holds it back
// (oldBoxHeld).
func (u *trayUpdater) updateBox(ctx context.Context, hostOn bool) {
	if u.boxRecentlyChecked() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, boxUpdateTimeout)
	defer cancel()
	cmd := "box update --auto"
	out, err := u.Box(ctx, "update", "--auto")
	if err != nil && strings.Contains(out, "flag provided but not defined: -auto") {
		if why := u.oldBoxHeld(hostOn); why != "" {
			u.Logf("box update --auto: this box is from before --auto, and %s: leaving it to box update by hand", why)
			return
		}
		u.Logf("box update --auto: this box is from before --auto; running box update instead")
		cmd = "box update"
		out, err = u.Box(ctx, "update")
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) > maxBoxLines { // a usage text, say: the start says what went wrong
		lines = append(lines[:maxBoxLines], fmt.Sprintf("(%d more lines)", len(lines)-maxBoxLines))
	}
	for _, line := range lines {
		if line != "" {
			u.Logf("%s: %s", cmd, line)
		}
	}
	if err != nil {
		u.Logf("%s: %v", cmd, err)
	}
}

// oldBoxHeld says why a box from before --auto mustn't get the plain box update, or "". That
// update knows neither Off nor a rollback's pin (and clears the pin), so it runs only where box's
// own update.json (BoxStamp) has neither, and box's channel is its own stable or nightly, or the
// host's, read and not Off (hostOn). Any pin holds: the stamp's latest may be another channel's,
// so it can't tell a pin that's passed from one the plain update would undo; a pinned old box
// waits for a box update by hand.
func (u *trayUpdater) oldBoxHeld(hostOn bool) string {
	var s struct{ Channel, Skip string }
	if b, err := os.ReadFile(u.BoxStamp); err == nil {
		json.Unmarshal(b, &s)
	}
	switch {
	case s.Channel == update.ChannelOff:
		return "its updates are off"
	case s.Skip != "":
		return "a rollback holds it"
	case s.Channel == "" && !hostOn:
		return "the host's channel is Off or can't be read"
	}
	return ""
}

// maxBoxLines is how much of what box said the log keeps: box's own lines are a few at most.
const maxBoxLines = 8

// boxUpdateTimeout is a little over box's own worst case: 5 minutes for the check, then a minute
// for the skill sync.
const boxUpdateTimeout = 7 * time.Minute

func (u *trayUpdater) skip() string {
	var p struct{ Skip string }
	if b, err := os.ReadFile(u.Pin); err == nil {
		json.Unmarshal(b, &p)
	}
	return p.Skip
}

func (u *trayUpdater) boxRecentlyChecked() bool {
	if u.BoxStamp == "" {
		return false
	}
	var s struct {
		Checked time.Time `json:"checked"`
	}
	if b, err := os.ReadFile(u.BoxStamp); err != nil || json.Unmarshal(b, &s) != nil || s.Checked.IsZero() {
		return false
	}
	return u.Now().Sub(s.Checked) < trayCheckEvery
}

func (u *trayUpdater) install(ctx context.Context, rel update.Release) error {
	if dl, ok := u.GitHub.(update.AssetDownloader); ok {
		staged := update.StagedPath(u.Exe, rel.Tag)
		if err := dl.DownloadAsset(ctx, rel, trayAsset, staged); err != nil {
			return err
		}
		return update.InstallFromFile(ctx, u.Exe, rel.Tag, staged, u.Run, u.Now())
	}
	data, err := u.GitHub.Asset(ctx, rel, trayAsset)
	if err != nil {
		return err
	}
	return update.Install(ctx, u.Exe, rel.Tag, data, u.Run, u.Now())
}

// onDisk is the release tag of boxtray.exe on disk, from its --version; "" for a dev build or if
// it can't run.
func (u *trayUpdater) onDisk(ctx context.Context) string {
	out, err := u.Run(ctx, u.Exe, "--version")
	if err != nil {
		return ""
	}
	return update.VersionTag(out)
}
