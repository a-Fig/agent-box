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
