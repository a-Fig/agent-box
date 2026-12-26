package boxd

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
)

// An overflow host keeps a finished box 5 minutes. The PC and every other
// always-on host have no role, and keep theirs as long as they did.
func TestHostsKeepOfAFinishedBox(t *testing.T) {
	r := newQueueRig(t, nil)
	if got, want := r.w.hostConfig(true), HostConfig(true); !reflect.DeepEqual(got, want) {
		t.Errorf("always-on host config = %+v, want %+v", got, want)
	}
	for _, throwaway := range []string{"true", ""} {
		want := idleTTL
		if throwaway == "true" {
			want = jobrun.EndedKeep
		}
		if got := r.w.endedKeep(map[string]string{jobrun.ThrowawayKey: throwaway}); got != want {
			t.Errorf("always-on keep (throwaway %q) = %s, want %s", throwaway, got, want)
		}
	}
	r.w.Overflow = true
	if c := r.w.hostConfig(false); c.KeptAfterJob != 300 || c.IdleExpiry != int(idleTTL/time.Second) {
		t.Errorf("overflow host reports keeping a box %ds and %ds", c.KeptAfterJob, c.IdleExpiry)
	}
}

// A job that goes on past the expiry leaves the box expired when it ends, and
// the reaper then gives the box the time it is owed from that end. That time
// is the host's own.
func TestReaperKeepsAnEndedBoxTheHostsTime(t *testing.T) {
	end := t0.Add(25 * time.Hour)
	for _, tc := range []struct {
		name      string
		overflow  bool
		throwaway bool
		keep      time.Duration
	}{
		{"always-on throwaway", false, true, jobrun.EndedKeep},
		{"always-on repo box", false, false, idleTTL},
		{"overflow throwaway", true, true, overflowKeep},
		{"overflow repo box", true, false, overflowKeep},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := expiryBox("Running", t0.Add(jobTTL).Format(time.RFC3339))
			if tc.throwaway {
				in.Config[jobrun.ThrowawayKey] = "true"
			}
			f := &fakeIncus{ins: []Instance{in}, jobs: map[string][]fakeJob{
				in.Name: {{name: expiryJob, state: "done", endedAt: end.Unix()}},
			}}
			reap := func(now time.Time) {
				t.Helper()
				w := Watcher{Incus: f, Now: func() time.Time { return now }, Logf: t.Logf, Overflow: tc.overflow}
				if err := w.ReapExpired(context.Background(), false); err != nil {
					t.Fatal(err)
				}
			}
			reap(end.Add(time.Minute))
			got, ok := f.instance(in.Name)
			if want := end.Add(tc.keep).Format(time.RFC3339); !ok || got.Config[jobrun.ExpiresKey] != want {
				t.Fatalf("expiry after the late end = %+v, want %s", got, want)
			}
			reap(end.Add(tc.keep - time.Second))
			if _, ok := f.instance(in.Name); !ok {
				t.Fatal("deleted before its time was up")
			}
			reap(end.Add(tc.keep + time.Second))
			if _, ok := f.instance(in.Name); ok {
				t.Fatal("still there after its time was up")
			}
		})
	}
}

// A box at the end of an overflow host's 5 minutes is deleted then, not given
// the always-on time back.
func TestReaperDeletesABoxAtTheOverflowHostsTime(t *testing.T) {
	end := t0.Add(time.Hour)
	in := expiryBox("Running", end.Add(overflowKeep).Format(time.RFC3339))
	in.Config[jobrun.ThrowawayKey] = "true"
	f := &fakeIncus{ins: []Instance{in}, jobs: map[string][]fakeJob{
		in.Name: {{name: expiryJob, state: "done", endedAt: end.Unix()}},
	}}
	now := end.Add(overflowKeep + time.Second)
	w := Watcher{Incus: f, Now: func() time.Time { return now }, Logf: t.Logf, Overflow: true}
	if err := w.ReapExpired(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if got, ok := f.instance(in.Name); ok {
		t.Fatalf("box kept: %+v", got)
	}
}

func TestLoadConfigRole(t *testing.T) {
	p := filepath.Join(t.TempDir(), "boxd.json")
	// Turned off by hand, cooling stays off whatever the role.
	for _, c := range []Config{{Role: RoleOverflow}, {}, {CoolIdleThrowaways: true, Role: RoleOverflow}} {
		if c.CoolIdle() {
			t.Errorf("%+v cools idle boxes", c)
		}
	}
	if !(Config{CoolIdleThrowaways: true}).CoolIdle() {
		t.Error("an always-on host with cooling on doesn't cool")
	}
	for body, want := range map[string]string{
		`{}`:                       "",
		`{"role":"always-on"}`:     "",
		`{"role":"overflow"}`:      RoleOverflow,
		`{"role":"sometimes"}`:     "error",
		`{"role":"Overflow"}`:      "error",
		`{"role":"overflow "}`:     "error",
		`{"priority":3,"role":""}`: "",
	} {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		c, err := LoadConfig(p)
		if (want == "error") != (err != nil) || (err == nil && c.Role != want) {
			t.Errorf("%s: role %q, err %v", body, c.Role, err)
		}
		// Idle cooling is on by default, and off only on an overflow host.
		if err == nil && c.CoolIdle() != (want != RoleOverflow) {
			t.Errorf("%s: cools idle boxes: %v", body, c.CoolIdle())
		}
	}
}
