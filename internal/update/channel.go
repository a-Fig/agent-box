package update

// A host's or a laptop's choice of what installs on its own (#329, from Tyler, 2026-11-28), as in
// Murmur's internal/update/setting.go: Off, On (stable releases, the default) or On, nightly. Going
// back to stable from a nightly holds that nightly, as Murmur's murmur.updateSkip does (#1045
// there): no nightly installs again until one is newer than the one held. A part running the held
// nightly, or an older one, leaves it at its next check: on the nightly channel for a nightly newer
// than the hold when one is out (#354), else for the latest stable release, even though it is older.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

// Channels: what an updater installs on its own.
const (
	ChannelOff     = "off"     // nothing; a release installs only by hand
	ChannelStable  = "stable"  // the default: stable releases
	ChannelNightly = "nightly" // nightlies too, and stable releases newer than them
)

// The project keys that hold a host's choice for its boxd and tray. boxd writes them from the page;
// the tray's updater and update-boxd.sh read them at each hourly check. Unset is stable.
const (
	ChannelKey = "user.agent-box.updates"
	// HoldKey is the nightly a host went back to stable from. A part running it, or an older
	// prerelease, leaves it (Held); the nightly channel takes no prerelease that isn't newer than it.
	HoldKey = "user.agent-box.update-hold"
)

// NoUpdateEnv turns a part's own checks off, whatever the channel: it may mean something else
// manages the binary. The page says when it overrides a host's choice.
const NoUpdateEnv = "AGENT_BOX_NO_UPDATE"

// EnvOff says a value of AGENT_BOX_NO_UPDATE turns updates off: anything but "" and "0".
func EnvOff(v string) bool {
	v = strings.TrimSpace(v)
	return v != "" && v != "0"
}

// ValidChannel says c is one of the three channels.
func ValidChannel(c string) bool {
	return c == ChannelOff || c == ChannelStable || c == ChannelNightly
}

// Channel is c as an updater reads it: an unset or unknown value is stable.
func Channel(c string) string {
	if ValidChannel(c) {
		return c
	}
	return ChannelStable
}

// ChannelRelease is the channel's newest release, newer or not: the newest by tag on nightly, else
// the latest stable release (Off's too, for a by-hand update and what is out). A by-hand install
// that leaves it pins it, so the hourly check doesn't undo the install.
func ChannelRelease(ctx context.Context, gh Lister, channel string) (Release, error) {
	if Channel(channel) == ChannelNightly {
		return gh.Newest(ctx)
	}
	return gh.Latest(ctx)
}

// Nightly says tag is a nightly's: what Go back to stable holds. A test prerelease isn't one.
func Nightly(tag string) bool { return ValidTag(tag) && strings.Contains(tag, "-nightly.") }

// Prerelease says tag is a release tag with a prerelease part: a nightly or a test prerelease.
func Prerelease(tag string) bool { return ValidTag(tag) && strings.Contains(tag, "-") }

// Held says a part running running runs the nightly held by Go back to stable, or an older
// prerelease, so it leaves it at its next check (Target says for which release).
func Held(running, hold string) bool {
	return Prerelease(running) && ValidTag(hold) && !After(running, hold)
}

// GoingBack says a part running running that installs target goes back to stable from hold: it
// is held, and target is no newer than it.
func GoingBack(running, target, hold string) bool {
	return Held(running, hold) && !After(target, running)
}

// PinSkips says a rollback pin on skip (box update --rollback, boxtray --update) keeps a part
// running running from installing target. A held part leaves its nightly anyway: Go back to stable
// was asked for after the pin, and boxd, which has no pin, leaves it too.
func PinSkips(target, skip, running, hold string) bool {
	return target == skip && !Held(running, hold)
}

// Lister is what Target asks GitHub.
type Lister interface {
	Latest(context.Context) (Release, error)
	Newest(context.Context) (Release, error)
}

// Target is the release a part running running installs on its own, on channel with hold (the
// nightly gone back from, or ""), and whether it installs one at all. A dev build ("") installs
// nothing, and nor does Off. Otherwise only a newer release installs, except for a held part
// (Held), which takes the latest stable release, older or not. On the nightly channel the newest
// release comes first: one newer than the hold installs, so a held part goes forward to it rather
// than back to a stable release that may be too old to follow nightly again (#354); the hold is
// only passed, never lowered.
func Target(ctx context.Context, gh Lister, channel, running, hold string) (Release, bool, error) {
	channel = Channel(channel)
	if running == "" || channel == ChannelOff {
		return Release{}, false, nil
	}
	if channel == ChannelNightly {
		rel, err := gh.Newest(ctx)
		if errors.Is(err, ErrNoStable) {
			return Release{}, false, nil
		}
		if err != nil {
			return Release{}, false, err
		}
		if !ValidTag(hold) || After(rel.Tag, hold) {
			return rel, After(rel.Tag, running), nil
		}
		// Nothing newer than the hold: stable, as on the stable channel.
	}
	rel, err := gh.Latest(ctx)
	if errors.Is(err, ErrNoStable) {
		return Release{}, false, nil
	}
	if err != nil {
		return Release{}, false, err
	}
	if Held(running, hold) {
		return rel, rel.Tag != running, nil
	}
	return rel, After(rel.Tag, running), nil
}

// Newest is the newest release, stable or nightly, by tag order (After): the nightly channel. Test
// prereleases (vX.Y.Z-test.N) and drafts are left out; they install only by hand. GitHub lists
// newest first, and pruning keeps seven nightlies, so the first page holds it.
func (c Client) Newest(ctx context.Context) (Release, error) {
	api := c.API
	if api == "" {
		api = "https://api.github.com"
	}
	resp, err := c.doGet(ctx, api+"/repos/"+Repo+"/releases?per_page=50")
	if err != nil {
		return Release{}, err
	}
	defer resp.Body.Close()
	var list []struct {
		TagName string `json:"tag_name"`
		Draft   bool   `json:"draft"`
		Assets  []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&list); err != nil {
		return Release{}, err
	}
	var best Release
	for _, r := range list {
		if r.Draft || !ValidTag(r.TagName) || strings.Contains(r.TagName, "-test.") || !After(r.TagName, best.Tag) {
			continue
		}
		best = Release{Tag: r.TagName, Assets: map[string]string{}}
		for _, a := range r.Assets {
			best.Assets[a.Name] = a.URL
		}
	}
	if best.Tag == "" {
		return Release{}, ErrNoStable
	}
	return best, nil
}
