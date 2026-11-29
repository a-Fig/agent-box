package boxd

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/update"
)

// The page's Updates switch and Go back to stable write the project keys the tray's updater and
// update-boxd.sh read (#329).
func TestUpdateChannelAndBackToStable(t *testing.T) {
	const nightly = "v0.2.1-nightly.20261128.1"
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full",
		"user.agent-box.tray-version": `{"commit":"abc1234","tag":"v0.2.1-nightly.20261127.2","channels":true}`})
	r.w.Version = &dash.Version{Commit: "def5678", Tag: nightly, Channels: true}
	r.poll()
	if u := r.w.State().Machines[0].Updates; u == nil || u.Channel != "stable" || u.Hold != "" {
		t.Fatalf("unset reads %+v", u)
	}

	if code, b := r.post("/api/machine/updates", `{"channel":"weekly"}`); code != 400 {
		t.Fatalf("weekly: %d %s", code, b)
	}
	code, b := r.post("/api/machine/updates", `{"channel":"nightly"}`)
	var m dash.Machine
	json.Unmarshal(b, &m)
	if code != 200 || m.Updates == nil || m.Updates.Channel != "nightly" {
		t.Fatalf("nightly: %d %s", code, b)
	}
	if last := r.f.cli[len(r.f.cli)-1]; last != "project set agents "+update.ChannelKey+"=nightly" {
		t.Fatalf("nightly ran %s", last)
	}
	r.f.set(func() { r.f.cfg[update.ChannelKey] = "nightly" })

	// Go back to stable holds the newer of the nightlies boxd and the tray run.
	code, b = r.post("/api/machine/updates/back", `{}`)
	json.Unmarshal(b, &m)
	if code != 200 || m.Updates.Hold != nightly || m.Updates.Channel != "nightly" {
		t.Fatalf("back: %d %s", code, b)
	}
	if last := r.f.cli[len(r.f.cli)-1]; last != "project set agents "+update.HoldKey+"="+nightly {
		t.Fatalf("back ran %s", last)
	}
	r.f.set(func() { r.f.cfg[update.HoldKey] = nightly })
	r.poll()
	// Again, or from a stale page: the hold isn't lowered or rewritten.
	if code, b := r.post("/api/machine/updates/back", `{}`); code != 409 {
		t.Fatalf("back again: %d %s", code, b)
	}
	if u := r.w.State().Machines[0].Updates; u.Hold != nightly || u.Channel != "nightly" {
		t.Fatalf("polled %+v", u)
	}

	// Stable unsets the channel and keeps the hold.
	code, b = r.post("/api/machine/updates", `{"channel":"stable"}`)
	json.Unmarshal(b, &m)
	if code != 200 || m.Updates.Channel != "stable" || m.Updates.Hold != nightly {
		t.Fatalf("stable: %d %s", code, b)
	}
	if last := r.f.cli[len(r.f.cli)-1]; last != "project unset agents "+update.ChannelKey {
		t.Fatalf("stable ran %s", last)
	}

	// Once both run stable releases there is nothing to go back from.
	r.w.Version = &dash.Version{Commit: "def5678", Tag: "v0.2.0", Channels: true}
	r.f.set(func() {
		delete(r.f.cfg, update.ChannelKey)
		r.f.cfg["user.agent-box.tray-version"] = `{"commit":"abc1234","tag":"v0.2.0"}`
	})
	r.poll()
	if code, b := r.post("/api/machine/updates/back", `{}`); code != 409 || !strings.Contains(string(b), "nightly") {
		t.Fatalf("back from stable: %d %s", code, b)
	}
	var acts []string
	for _, rec := range readEvents(t, r.dir+"/history") {
		if rec.Type == recControl {
			acts = append(acts, rec.Control.Action)
		}
	}
	if got := strings.Join(acts, ","); got != "updates nightly,back to stable from "+nightly+",updates stable" {
		t.Fatalf("history %s", got)
	}
}

func TestBackFrom(t *testing.T) {
	v := func(tag string) *dash.Version { return &dash.Version{Commit: "c", Tag: tag, Channels: true} }
	for _, c := range []struct {
		boxd, tray *dash.Version
		want       string
	}{
		{v("v0.2.0"), v("v0.2.0"), ""},
		{v("v0.2.1-nightly.20261128.1"), v("v0.2.0"), "v0.2.1-nightly.20261128.1"},
		{v("v0.2.0"), v("v0.2.1-nightly.20261128.1"), "v0.2.1-nightly.20261128.1"},
		{v("v0.2.1-nightly.20261127.1"), v("v0.2.1-nightly.20261128.1"), "v0.2.1-nightly.20261128.1"},
		{nil, v(""), ""},
		{v("v0.2.0"), &dash.Version{Commit: "c", Tag: "v0.2.1-nightly.20261128.1"}, ""}, // a tray from before #329
		{v("v0.0.0-test.3"), v("v0.2.0"), ""},                                           // a test prerelease isn't held
	} {
		if got := BackFrom(dash.Machine{Boxd: c.boxd, Tray: c.tray}); got != c.want {
			t.Errorf("BackFrom(%v, %v) = %q", c.boxd, c.tray, got)
		}
	}
}
