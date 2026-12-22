package main

// box updates itself on its channel (docs/releasing.md): stable releases by default, nightlies too
// with `box update --channel nightly`, or nothing on its own with `--channel off`. box mcp and box app
// check at start and then hourly; one check an hour runs for all of them, under a lock file and a stamp beside
// the jobs folder. An update downloads the release's box, checks it against SHA256SUMS, runs it
// with --version, and swaps it in: box.exe becomes box.old.exe and the new file takes its name.
// Windows allows that rename while box.exe runs, and box mcp runs each call through the file on
// disk (mcpexe.go), so running sessions get the new code at their next call. The skill is
// updated with it wherever it is still the old release's. `box update --rollback` swaps back.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/update"
	"github.com/a-Fig/agent-box/internal/version"
	"github.com/a-Fig/agent-box/skills"
)

const (
	checkEvery = time.Hour
)

// updater updates one box binary. Its fields are what tests replace.
type updater struct {
	Exe    string // the box binary to update
	Dir    string // where the lock and stamp live
	GitHub interface {
		update.Lister
		ByTag(context.Context, string) (update.Release, error)
		Asset(context.Context, update.Release, string) ([]byte, error)
	}
	Asset string // this platform's asset name
	Now   func() time.Time
	// Run runs a box binary and returns its stdout: --version, and skill-sync.
	Run update.Run
	Out io.Writer
	// Host reads the host's channel and hold (update.ChannelKey, update.HoldKey) when this
	// machine is a host (it runs the tray); nil elsewhere. box follows them while its own
	// channel isn't set (#553).
	Host func(context.Context) (channel, hold string, err error)
}

func newUpdater(a *App, out io.Writer) (*updater, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	u := &updater{Exe: exe, Dir: filepath.Dir(a.StateDir), GitHub: update.Client{}, Asset: assetName(runtime.GOOS, runtime.GOARCH),
		Now: time.Now, Run: runBox, Out: out}
	if onHostMachine(u.Dir) {
		u.Host = func(ctx context.Context) (string, string, error) {
			// WSL off on purpose doesn't answer: don't hold update.lock or Settings on it.
			ctx, cancel := context.WithTimeout(ctx, hostReadTimeout)
			defer cancel()
			channel, err := a.incusOK(ctx, "project", "get", a.target(a.Project), update.ChannelKey)
			if err != nil {
				return "", "", err
			}
			hold, err := a.incusOK(ctx, "project", "get", a.target(a.Project), update.HoldKey)
			return strings.TrimSpace(channel), strings.TrimSpace(hold), err
		}
	}
	return u, nil
}

// hostReadTimeout bounds one read of the host's update choice.
const hostReadTimeout = 10 * time.Second

// onHostMachine says this machine is a host: the tray, or its headless enforcer, keeps host.json
// beside update.json (both in %LOCALAPPDATA%\agent-box). A laptop that only reaches hosts has
// none, and keeps its own channel.
func onHostMachine(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "host.json"))
	return err == nil
}

// channel is the channel box installs from and the hold it leaves (the nightly the host went back
// to stable from): box's own channel when set, else the host's on a host (#553), else stable.
// An error is the host's choice unread: like the tray, box doesn't take it for stable then, as
// Off would install and a held nightly come back.
func (u *updater) channel(ctx context.Context, s stamp) (channel, hold string, err error) {
	if s.Channel != "" || u.Host == nil {
		return s.Channel, "", nil
	}
	return u.Host(ctx)
}

func assetName(goos, arch string) string {
	if goos == "windows" {
		return "box-" + goos + "-" + arch + ".exe"
	}
	return "box-" + goos + "-" + arch
}

func runBox(ctx context.Context, exe string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, exe, args...).Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
	}
	return string(out), err
}

// stamp is update.json: when GitHub was last asked, what it said, a release not to install until
// a newer one comes out (rolled back from, or left by hand), the SHA-256 of every skill an
// update replaced, and the channel (update.Channel*; "" is stable).
type stamp struct {
	Checked time.Time `json:"checked"`
	Channel string    `json:"channel,omitempty"`
	Latest  string    `json:"latest,omitempty"`
	Skip    string    `json:"skip,omitempty"`
	Skills  []string  `json:"skills,omitempty"`
}

// rememberSkill adds the SHA-256 of a skill an update replaced to the stamp.
func (u *updater) rememberSkill(sum string) {
	s := u.readStamp()
	if !slices.Contains(s.Skills, sum) {
		s.Skills = append(s.Skills, sum)
		u.writeStamp(s)
	}
}

func (u *updater) stampPath() string { return filepath.Join(u.Dir, "update.json") }

func (u *updater) readStamp() stamp {
	var s stamp
	if b, err := os.ReadFile(u.stampPath()); err == nil {
		json.Unmarshal(b, &s)
	}
	return s
}

func (u *updater) writeStamp(s stamp) {
	b, _ := json.Marshal(s)
	os.MkdirAll(u.Dir, 0o755)
	tmp := u.stampPath() + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		os.Rename(tmp, u.stampPath())
	}
}

// lock takes update.lock, or reports false if another update holds it.
func (u *updater) lock() (unlock func(), ok bool) {
	return update.Lock(filepath.Join(u.Dir, "update.lock"), u.Now())
}

// installed is the release tag of the box binary on disk ("" for a dev build), read from its
// --version, since another session may have updated it since this process started.
func (u *updater) installed(ctx context.Context) string {
	out, err := u.Run(ctx, u.Exe, "--version")
	if err != nil {
		return ""
	}
	return update.VersionTag(out)
}

// auto is box mcp's and box app's check: at most hourly across sessions, the channel's releases
// only (Off still looks, for box status, and installs nothing), never older unless the host's page
// asked to go back to stable, never a release rolled back from, and never a dev build.
func (u *updater) auto(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute) // a stalled download mustn't hold the lock
	defer cancel()
	unlock, ok := u.lock()
	if !ok {
		return
	}
	defer unlock()
	s := u.readStamp()
	if u.Now().Sub(s.Checked) < checkEvery {
		return
	}
	cur := u.installed(ctx)
	if cur == "" {
		return
	}
	channel, hold, err := u.channel(ctx, s)
	if err != nil {
		// WSL off, say: the next check tries again. Said, so the tray's log tells it from
		// "up to date".
		fmt.Fprintf(u.Out, "box: can't read the host's update channel (%v); not checking this hour\n", err)
		return
	}
	// Off still looks, for box status; Target says what installs, as for the tray and boxd.
	var rel update.Release
	ok = false
	if update.Channel(channel) == update.ChannelOff {
		rel, err = u.release(ctx, channel)
	} else {
		rel, ok, err = update.Target(ctx, u.GitHub, channel, cur, hold)
	}
	if err != nil || rel.Tag == "" {
		return // offline, or GitHub is down: the next check tries again
	}
	s.Checked, s.Latest = u.Now(), rel.Tag
	u.writeStamp(s)
	if !ok || update.PinSkips(rel.Tag, s.Skip, cur, hold) {
		return
	}
	if update.GoingBack(cur, rel.Tag, hold) {
		fmt.Fprintf(u.Out, "box: going back to stable from %s, as asked on the host's page\n", cur)
	}
	if err := u.install(ctx, rel, cur); err != nil {
		fmt.Fprintf(u.Out, "box: update to %s: %v\n", rel.Tag, err)
	}
}

// Update is `box update [--version tag]`: the latest stable release, or tag (a nightly, or an
// older release by hand).
func (u *updater) Update(ctx context.Context, tag string) error {
	unlock, ok := u.lock()
	if !ok {
		return errors.New("another box is updating; try again in a minute")
	}
	defer unlock()
	cur := u.installed(ctx)
	var rel update.Release
	var err error
	hold := "" // the host's, when box follows it (#553)
	if tag == "" {
		if cur == "" {
			return fmt.Errorf("%s is a dev build, which doesn't update itself; pass --version <tag> to install a release", u.Exe)
		}
		var channel string
		channel, hold = u.handChannel(ctx)
		rel, err = u.target(ctx, channel, cur, hold)
	} else {
		rel, err = u.GitHub.ByTag(ctx, tag)
	}
	if err != nil {
		return err
	}
	s := u.readStamp()
	if tag == "" {
		s.Checked, s.Latest = u.Now(), rel.Tag
		u.writeStamp(s)
		if update.GoingBack(cur, rel.Tag, hold) {
			fmt.Fprintf(u.Out, "box: going back to stable from %s, as asked on the host's page\n", cur)
		} else if update.After(cur, rel.Tag) {
			fmt.Fprintf(u.Out, "box %s is newer than %s, the latest release on its channel; it stays until a newer one (box update --version %s goes back now)\n", cur, rel.Tag, rel.Tag)
			return nil
		}
		if !update.After(rel.Tag, cur) && !update.GoingBack(cur, rel.Tag, hold) {
			fmt.Fprintf(u.Out, "box %s is up to date (latest release %s)\n", cur, rel.Tag)
			return nil
		}
	} else if rel.Tag == cur {
		fmt.Fprintf(u.Out, "box %s is already installed\n", cur)
		return nil
	}
	if err := u.install(ctx, rel, cur); err != nil {
		return err
	}
	// Installing by hand ends a rollback's pin, and makes one of its own when it leaves the
	// latest stable release, so the hourly check doesn't undo it.
	latest := rel.Tag
	if tag != "" {
		// What the hourly check would take after this install, hold and all.
		s := u.readStamp()
		ch, h, err := u.channel(ctx, s)
		if err != nil {
			ch, h = s.Channel, ""
			fmt.Fprintf(u.Out, "box: can't read the host's channel (%v); the hourly check may replace %s\n", err, rel.Tag)
		} else if update.Held(rel.Tag, h) {
			fmt.Fprintf(u.Out, "box: the host's page went back to stable from %s; the hourly check will too\n", h)
		}
		if l, err := u.target(ctx, ch, rel.Tag, h); err == nil {
			latest = l.Tag
		}
	}
	s = u.readStamp()
	s.Skip = ""
	if update.After(latest, rel.Tag) {
		s.Skip = latest
		fmt.Fprintf(u.Out, "box: %s won't be installed by the hourly check; box update installs it\n", latest)
	}
	u.writeStamp(s)
	return nil
}

// handChannel is the channel and hold box update installs from by hand: as the hourly check's, but
// box's own when the host's can't be read, since someone asked for this one.
func (u *updater) handChannel(ctx context.Context) (channel, hold string) {
	s := u.readStamp()
	channel, hold, err := u.channel(ctx, s)
	if err != nil {
		return s.Channel, ""
	}
	return channel, hold
}

// target is the release box takes by hand on channel with hold, running running: the hourly
// check's (update.Target), except that Off, by hand, takes the latest stable release.
func (u *updater) target(ctx context.Context, channel, running, hold string) (update.Release, error) {
	if update.Channel(channel) == update.ChannelOff {
		return u.release(ctx, channel)
	}
	rel, _, err := update.Target(ctx, u.GitHub, channel, running, hold)
	if err == nil && rel.Tag == "" {
		err = update.ErrNoStable
	}
	return rel, err
}

// checkNow is the check box update --channel runs once the channel is set: none where the channel
// box now reads is Off (its own, or the host's it follows), or the host's can't be read.
func (u *updater) checkNow(ctx context.Context) error {
	channel, _, err := u.channel(ctx, u.readStamp())
	if err != nil {
		fmt.Fprintf(u.Out, "box: can't read the host's channel (%v); the hourly check tries again\n", err)
		return nil
	}
	if update.Channel(channel) == update.ChannelOff {
		return nil
	}
	return u.Update(ctx, "")
}

// channelHost is box update --channel host: follow the host's channel again (#553).
const channelHost = "host"

// release is the channel's latest release: the newest nightly or stable release on the nightly
// channel, else the latest stable one (Off's too, for box update and box status).
func (u *updater) release(ctx context.Context, channel string) (update.Release, error) {
	return update.ChannelRelease(ctx, u.GitHub, channel)
}

// SetChannel is `box update --channel off|stable|nightly`, saved in update.json for every session.
// Leaving nightly doesn't go back to an older stable release, as in Murmur: a nightly stays until
// a stable release passes it, or box update --version <tag> installs one by hand.
func (u *updater) SetChannel(channel string) error {
	follow := channel == channelHost
	if follow && u.Host == nil {
		return errors.New("--channel host is for a host's own machine, where the tray runs")
	}
	if !follow && !update.ValidChannel(channel) {
		if u.Host != nil {
			return fmt.Errorf("--channel is off, stable, nightly or host, not %q", channel)
		}
		return fmt.Errorf("--channel is off, stable or nightly, not %q", channel)
	}
	if follow {
		channel = "" // unset: the host's, as on a host that never set one
	}
	unlock, ok := u.lock()
	if !ok {
		return errors.New("another box is updating; try again in a minute")
	}
	s := u.readStamp()
	s.Channel = channel
	s.Checked = time.Time{} // the next check looks at the new channel at once
	u.writeStamp(s)
	unlock()
	switch channel {
	case "":
		fmt.Fprintln(u.Out, "box: on the host's channel, as its page sets it")
	case update.ChannelOff:
		fmt.Fprintln(u.Out, "box: updates are off; box update installs the latest stable release when you ask")
	case update.ChannelStable:
		fmt.Fprintln(u.Out, "box: on stable releases; box mcp and box app check hourly")
	default:
		fmt.Fprintln(u.Out, "box: on nightlies and stable releases; box mcp and box app check hourly")
	}
	return nil
}

func (u *updater) oldPath() string { return update.OldPath(u.Exe) }

// install downloads rel's box, checks it, swaps it in and updates the skill.
func (u *updater) install(ctx context.Context, rel update.Release, from string) error {
	var staged string
	var data []byte
	if dl, ok := u.GitHub.(update.AssetDownloader); ok {
		staged = update.StagedPath(u.Exe, rel.Tag)
		if err := dl.DownloadAsset(ctx, rel, u.Asset, staged); err != nil {
			return err
		}
	} else {
		var err error
		data, err = u.GitHub.Asset(ctx, rel, u.Asset)
		if err != nil {
			return err
		}
	}
	was := u.skillSum(ctx)
	var err error
	if staged != "" {
		err = update.InstallFromFile(ctx, u.Exe, rel.Tag, staged, u.Run, u.Now())
	} else {
		err = update.Install(ctx, u.Exe, rel.Tag, data, u.Run, u.Now())
	}
	if err != nil {
		return err
	}
	u.rememberSkill(was)
	u.syncSkill(ctx)
	if from == "" {
		from = "a dev build"
	}
	fmt.Fprintf(u.Out, "box: updated %s from %s to %s (the old one is %s; box update --rollback)\n", u.Exe, from, rel.Tag, filepath.Base(u.oldPath()))
	return nil
}

// Rollback is `box update --rollback`: box.old and box trade places, and the release rolled back
// from isn't installed again by the hourly check.
func (u *updater) Rollback(ctx context.Context) error {
	unlock, ok := u.lock()
	if !ok {
		return errors.New("another box is updating; try again in a minute")
	}
	defer unlock()
	old := u.oldPath()
	if _, err := os.Stat(old); err != nil {
		return fmt.Errorf("no %s to roll back to", filepath.Base(old))
	}
	from, was := u.installed(ctx), u.skillSum(ctx)
	tmp := filepath.Join(filepath.Dir(u.Exe), ".box-rollback"+filepath.Ext(u.Exe))
	os.Remove(tmp)
	if err := os.Rename(u.Exe, tmp); err != nil {
		return err
	}
	if err := os.Rename(old, u.Exe); err != nil {
		os.Rename(tmp, u.Exe)
		return err
	}
	if err := os.Rename(tmp, old); err != nil {
		return err
	}
	u.rememberSkill(was)
	s := u.readStamp()
	s.Skip = from
	u.writeStamp(s)
	u.syncSkill(ctx)
	to := u.installed(ctx)
	if to == "" {
		to = "a dev build"
	}
	fmt.Fprintf(u.Out, "box: rolled back to %s; %s won't be installed again until a newer release\n", to, from)
	return nil
}

// skillSum is the SHA-256 of the skill in the box on disk, which `box skill-sync` prints. A box
// from before skill-sync can't say, and its skill is taken to be this process's.
func (u *updater) skillSum(ctx context.Context) string {
	if out, err := u.Run(ctx, u.Exe, "skill-sync"); err == nil {
		if s := strings.TrimSpace(out); len(s) == 64 {
			return s
		}
	}
	return skillSHA()
}

func skillSHA() string {
	sum := sha256.Sum256([]byte(skills.Box))
	return hex.EncodeToString(sum[:])
}

// syncSkill has the box now on disk install its skill wherever the installed skill is one an
// update replaced; an edited skill matches none and is left alone. It runs after each update and
// hourly in every box mcp, since each session sees only its own configs ($CLAUDE_CONFIG_DIR).
func (u *updater) syncSkill(ctx context.Context) {
	known := u.readStamp().Skills
	if len(known) == 0 {
		return
	}
	if out, err := u.Run(ctx, u.Exe, append([]string{"skill-sync"}, known...)...); err != nil {
		fmt.Fprintf(u.Out, "box: skill not updated: %v\n", err)
	} else if out = strings.TrimSpace(out); out != "" {
		fmt.Fprintln(u.Out, out)
	}
}

// skillSync is `box skill-sync <sha256>...`: writes this binary's skill over each installed copy
// whose SHA-256 is one of the given ones.
func skillSync(c joinConfig, was ...string) error {
	var errs []error
	for _, p := range c.skillPaths() {
		b, err := os.ReadFile(p)
		if err != nil {
			continue // not installed there
		}
		sum := sha256.Sum256(b)
		if !slices.Contains(was, hex.EncodeToString(sum[:])) || string(b) == skills.Box {
			continue
		}
		tmp := p + ".tmp"
		err = os.WriteFile(tmp, []byte(skills.Box), 0o644)
		if err == nil {
			err = os.Rename(tmp, p)
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		fmt.Fprintf(c.Out, "skill: updated %s\n", p)
	}
	return errors.Join(errs...)
}

// autoUpdate runs box mcp's and box app's hourly checks until ctx ends, unless AGENT_BOX_NO_UPDATE is set or this is
// a dev build.
func autoUpdate(ctx context.Context, a *App) {
	if update.EnvOff(os.Getenv(update.NoUpdateEnv)) || version.Tag == "" {
		return
	}
	u, err := newUpdater(a, os.Stderr) // stdout is the MCP stream
	if err != nil {
		return
	}
	for {
		u.auto(ctx)
		u.syncSkill(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(checkEvery):
		}
	}
}

// appCheckWait bounds box app's check before it opens the window: a slow download shouldn't keep
// the window shut. A check it cuts off is left to the window's (see appCheck).
var appCheckWait = 30 * time.Second

// appCheck is box app's check before it starts the window (#551): auto, so it does nothing within
// the hour of another box's check.
func appCheck(ctx context.Context, a *App) {
	if update.EnvOff(os.Getenv(update.NoUpdateEnv)) {
		return
	}
	u, err := makeUpdater(a, a.Err)
	if err != nil {
		return
	}
	before := u.readStamp().Checked
	cctx, cancel := context.WithTimeout(ctx, appCheckWait)
	defer cancel()
	u.auto(cctx)
	if cctx.Err() == nil {
		return
	}
	// Cut off, most likely mid-download on a slow link (or by Ctrl-C, after which the window
	// still opens). auto wrote the stamp before the download,
	// so the window's first check would skip for an hour and the next launch would be cut off
	// again: put the check time back, and the window's check, with auto's own longer limit,
	// downloads it now.
	if unlock, ok := u.lock(); ok {
		s := u.readStamp()
		s.Checked = before
		u.writeStamp(s)
		unlock()
	}
}

// autoCheck is box update --auto: one round of box mcp's check, under the same lock and stamp, for
// the tray to run hourly where no box mcp or box app does (#552). It says what it did, and when
// it couldn't read the host's channel.
func autoCheck(ctx context.Context, a *App) {
	if update.EnvOff(os.Getenv(update.NoUpdateEnv)) {
		return
	}
	u, err := makeUpdater(a, a.Out)
	if err != nil {
		return
	}
	u.auto(ctx)
	u.syncSkill(ctx)
}

// behind is box status's line when a newer release is out on box's channel than this box, as the
// last check saw it.
func behind(stateDir, tag string) string {
	b, err := os.ReadFile(filepath.Join(filepath.Dir(stateDir), "update.json"))
	if err != nil || tag == "" {
		return ""
	}
	var s stamp
	if json.Unmarshal(b, &s) != nil || !update.After(s.Latest, tag) || s.Latest == s.Skip {
		return ""
	}
	return fmt.Sprintf("box %s is behind %s: box update", tag, s.Latest)
}
