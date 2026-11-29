package update

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

type fakeLister struct{ latest, newest string }

func (f fakeLister) Latest(context.Context) (Release, error) {
	if f.latest == "" {
		return Release{}, ErrNoStable
	}
	return Release{Tag: f.latest}, nil
}

func (f fakeLister) Newest(context.Context) (Release, error) {
	if f.newest == "" {
		return f.Latest(context.Background())
	}
	return Release{Tag: f.newest}, nil
}

func TestTarget(t *testing.T) {
	const (
		stable  = "v0.2.0"
		nightly = "v0.2.1-nightly.20261128.1"
		later   = "v0.2.1-nightly.20261129.1"
	)
	gh := fakeLister{latest: stable, newest: nightly}
	for _, c := range []struct {
		name, channel, running, hold string
		gh                           fakeLister
		want                         string // "" installs nothing
	}{
		{"stable takes a newer stable", "stable", "v0.1.9", "", gh, stable},
		{"unset is stable", "", "v0.1.9", "", gh, stable},
		{"stable never takes a nightly", "stable", stable, "", gh, ""},
		{"stable leaves a nightly be", "stable", nightly, "", gh, ""},
		{"off installs nothing", "off", "v0.1.9", "", gh, ""},
		{"a dev build installs nothing", "nightly", "", "", gh, ""},
		{"nightly takes the newest", "nightly", stable, "", gh, nightly},
		{"nightly takes a stable newer than its nightly", "nightly", nightly, "", fakeLister{latest: "v0.2.1", newest: "v0.2.1"}, "v0.2.1"},
		// Go back to stable: the held nightly goes back to the older stable release...
		{"going back installs an older stable", "nightly", nightly, nightly, gh, stable},
		{"going back on the stable channel too", "stable", nightly, nightly, gh, stable},
		{"an older nightly goes back too", "nightly", "v0.2.1-nightly.20261127.3", nightly, gh, stable},
		// ...and stays there: the same nightly doesn't come back (Murmur's #1197 loop)...
		{"the held nightly doesn't come back", "nightly", stable, nightly, gh, ""},
		// ...until a newer one is out.
		{"a newer nightly ends the hold", "nightly", stable, nightly, fakeLister{latest: stable, newest: later}, later},
		{"a newer nightly running isn't held", "nightly", later, nightly, fakeLister{latest: stable, newest: later}, ""},
		{"off doesn't go back", "off", nightly, nightly, gh, ""},
		{"no stable release: nowhere to go back to", "nightly", nightly, nightly, fakeLister{newest: nightly}, ""},
		// On the nightly channel, a held part goes forward to a nightly newer than the hold rather
		// than back to a stable release that may be too old to follow nightly again (#354).
		{"held on nightly goes forward to a newer nightly", "nightly", nightly, nightly, fakeLister{latest: stable, newest: later}, later},
		{"an older nightly goes forward too", "nightly", "v0.2.1-nightly.20261127.3", nightly, fakeLister{latest: stable, newest: later}, later},
		{"held on nightly takes a stable newer than the hold", "nightly", nightly, nightly, fakeLister{latest: "v0.2.1", newest: "v0.2.1"}, "v0.2.1"},
		{"held on stable still goes back, newer nightly or not", "stable", nightly, nightly, fakeLister{latest: stable, newest: later}, stable},
		{"held off still does nothing", "off", nightly, nightly, fakeLister{latest: stable, newest: later}, ""},
		// The hold against the part's own nightly: at it or below it leaves it, above it doesn't.
		{"running above the hold isn't held", "nightly", later, nightly, gh, ""},
		{"running above the hold on stable stays", "stable", later, nightly, gh, ""},
		{"a stable below the hold isn't held", "stable", "v0.1.9", nightly, gh, stable},
	} {
		rel, ok, err := Target(context.Background(), c.gh, c.channel, c.running, c.hold)
		got := ""
		if ok {
			got = rel.Tag
		}
		if err != nil || got != c.want {
			t.Errorf("%s: Target(%q, %q, %q) = %q, %v; want %q", c.name, c.channel, c.running, c.hold, got, err, c.want)
		}
	}
}

func TestHeld(t *testing.T) {
	const hold = "v0.2.1-nightly.20261128.1"
	for _, c := range []struct {
		running, hold string
		want          bool
	}{
		{hold, hold, true},                         // equal
		{"v0.2.1-nightly.20261127.3", hold, true},  // below
		{"v0.2.1-nightly.20261129.1", hold, false}, // above
		{"v0.2.0", hold, false},                    // a stable release is never held
		{"v0.0.0-test.1", hold, true},              // an older test prerelease is
		{hold, "", false},                          // no hold
	} {
		if got := Held(c.running, c.hold); got != c.want {
			t.Errorf("Held(%q, %q) = %t", c.running, c.hold, got)
		}
	}
}

func TestGoingBack(t *testing.T) {
	const hold, later = "v0.2.1-nightly.20261128.1", "v0.2.1-nightly.20261129.1"
	if !GoingBack(hold, "v0.2.0", hold) {
		t.Error("held, to an older stable: not going back")
	}
	if GoingBack(hold, later, hold) {
		t.Error("held, to a newer nightly: going back")
	}
	if GoingBack(later, "v0.2.0", hold) {
		t.Error("not held: going back")
	}
}

// A rollback pin keeps the hourly check off the release it skips, unless the part is held: Go back
// to stable leaves the held nightly, back or forward (#354), as boxd, which has no pin, does.
func TestPinSkips(t *testing.T) {
	const hold, later = "v0.2.1-nightly.20261128.1", "v0.2.1-nightly.20261129.1"
	for _, c := range []struct {
		name, target, skip, running, hold string
		want                              bool
	}{
		{"the pinned release", later, later, hold, "", true},
		{"another release", "v0.2.2", later, hold, "", false},
		{"no pin", later, "", hold, "", false},
		{"held, forward to the pinned nightly", later, later, hold, hold, false},
		{"held, back to the pinned stable", "v0.2.0", "v0.2.0", hold, hold, false},
		{"above the hold, the pin holds", "v0.2.2-nightly.20261130.1", "v0.2.2-nightly.20261130.1", later, hold, true},
	} {
		if got := PinSkips(c.target, c.skip, c.running, c.hold); got != c.want {
			t.Errorf("%s: PinSkips(%q, %q, %q, %q) = %t", c.name, c.target, c.skip, c.running, c.hold, got)
		}
	}
}

func TestEnvOff(t *testing.T) {
	for v, want := range map[string]bool{"": false, "0": false, " ": false, "1": true, "true": true} {
		if EnvOff(v) != want {
			t.Errorf("EnvOff(%q) = %t", v, !want)
		}
	}
}

func TestNewest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/"+Repo+"/releases" {
			http.NotFound(w, r)
			return
		}
		// GitHub's order is by date, not by tag: the newest tag can come anywhere.
		fmt.Fprint(w, `[
			{"tag_name":"v0.0.0-test.9","assets":[]},
			{"tag_name":"v0.2.1-nightly.20261128.1","assets":[{"name":"SHA256SUMS","browser_download_url":"u"}]},
			{"tag_name":"v0.3.0-nightly.20261129.1","draft":true,"assets":[]},
			{"tag_name":"v0.2.0","assets":[]},
			{"tag_name":"not-a-tag","assets":[]}
		]`)
	}))
	defer srv.Close()
	rel, err := Client{API: srv.URL}.Newest(context.Background())
	if err != nil || rel.Tag != "v0.2.1-nightly.20261128.1" || rel.Assets["SHA256SUMS"] != "u" {
		t.Fatalf("Newest = %+v, %v", rel, err)
	}
}
