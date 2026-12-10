package boxd

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

// overflowBoxes puts one box of each kind on r, each with a job that ended a
// minute ago unless its name says otherwise, and returns them as first read.
// shortened are the ones an overflow host cuts down; the rest it leaves alone.
func overflowBoxes(t *testing.T, r *queueRig) (boxes map[string]Instance, shortened []string) {
	t.Helper()
	now := r.c.now()
	shortened = []string{"throwaway", "pooled", "repo", "stopped", "long-ended"}
	for _, name := range append([]string{"held", "active", "service", "claimed", "setup", "short"}, shortened...) {
		ended := now.Add(-time.Minute)
		if name == "long-ended" {
			ended = now.Add(-10 * time.Minute)
		}
		idleFinished(t, r, name, ended, name == "pooled" || name == "claimed")
	}
	r.f.set(func() {
		for i := range r.f.ins {
			in := &r.f.ins[i]
			switch in.Name {
			case "repo":
				delete(in.Config, jobrun.ThrowawayKey)
				in.Config[jobrun.ExpiresKey] = now.Add(idleTTL - time.Minute).Format(time.RFC3339)
			case "stopped":
				in.Status = "Stopped"
				in.Config[jobrun.ThrowawayStopKey] = jobrun.ThrowawayStopped
			case "held":
				in.Config[mode.HoldKey] = now.Add(time.Hour).Format(time.RFC3339)
			case "active":
				id := now.UTC().Format("20060102-150405") + "-b002"
				r.f.jobs[in.Name] = append(r.f.jobs[in.Name], fakeJob{name: in.Name + "." + id, state: "running"})
			case "service":
				in.Config[jobrun.ServiceKey] = "true"
			case "claimed":
				in.Config[jobrun.ThrowawayClaimKey] = now.Add(time.Minute).Format(time.RFC3339)
			case "setup":
				in.Config[jobrun.SetupKey] = jobrun.SetupValue("setup.20261124-180000-cafe", now.Add(time.Minute))
			case "short":
				in.Config[jobrun.ExpiresKey] = now.Add(2 * time.Minute).Format(time.RFC3339)
			}
		}
	})
	boxes = map[string]Instance{}
	for _, in := range r.f.ins {
		in.Config = cloneConfig(in.Config)
		boxes[in.Name] = in
	}
	return boxes, shortened
}

func cloneConfig(c map[string]string) map[string]string {
	out := make(map[string]string, len(c))
	for k, v := range c {
		out[k] = v
	}
	return out
}

func TestOverflowHostShortensFinishedBoxes(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	r.w.Overflow = true
	now := r.c.now()
	boxes, shortened := overflowBoxes(t, r)
	ctx := context.Background()
	for range 3 {
		r.poll()
		r.w.capOverflowExpiries(ctx)
	}
	for name, first := range boxes {
		in, ok := r.f.instance(name)
		if !ok {
			t.Fatalf("%s is gone", name)
		}
		want := first.Config[jobrun.ExpiresKey]
		if slices.Contains(shortened, name) {
			ended := now.Add(-time.Minute)
			if name == "long-ended" {
				ended = now.Add(-10 * time.Minute)
			}
			want = ended.Add(overflowKeep).UTC().Format(time.RFC3339)
		}
		if got := in.Config[jobrun.ExpiresKey]; got != want {
			t.Errorf("%s expires %s, want %s", name, got, want)
		}
		// Only the expiry moves: the box, its owner and its stop marker stay.
		in.Config[jobrun.ExpiresKey] = first.Config[jobrun.ExpiresKey]
		if in.Status != first.Status || !reflect.DeepEqual(in.Config, first.Config) {
			t.Errorf("%s changed beyond its expiry: %+v, was %+v", name, in, first)
		}
	}
	if n := len(r.f.expirySets); n != len(shortened) {
		t.Errorf("%d expiry writes for %d boxes: %v", n, len(shortened), r.f.expirySets)
	}
	if c := r.w.hostConfig(false); c.KeptAfterJob != 300 || c.IdleExpiry != int(idleTTL/time.Second) {
		t.Errorf("overflow host reports keeping a box %ds and %ds", c.KeptAfterJob, c.IdleExpiry)
	}
}

// The PC and every other always-on host have no role. Nothing about how long
// they keep a box may change: not the expiry box or reapEnded wrote, not what
// the host reports, not a single write.
func TestAlwaysOnHostKeepsItsExpiries(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	boxes, _ := overflowBoxes(t, r)
	ctx := context.Background()
	for range 3 {
		r.poll()
		r.w.capOverflowExpiries(ctx)
	}
	for name, first := range boxes {
		in, ok := r.f.instance(name)
		if !ok || in.Status != first.Status || !reflect.DeepEqual(in.Config, first.Config) {
			t.Errorf("%s changed on an always-on host: %+v, was %+v", name, in, first)
		}
	}
	if len(r.f.expirySets) != 0 {
		t.Errorf("an always-on host wrote expiries: %v", r.f.expirySets)
	}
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

// The watcher's cap and the reaper agree, so a box the watcher shortened is
// deleted at that expiry, not given the always-on time back.
func TestReaperDeletesABoxTheOverflowHostShortened(t *testing.T) {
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
		t.Fatalf("shortened box kept: %+v", got)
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

// A run can take the box between the watcher's read and its write. The write
// is decided again on the fresh read, so the new run's expiry stands.
func TestOverflowCapLosesToARunTakingTheBox(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	r.w.Overflow = true
	now := r.c.now()
	idleFinished(t, r, "taken", now.Add(-time.Minute), false)
	r.poll()
	next := now.Add(jobTTL).Format(time.RFC3339)
	r.f.set(func() { r.f.between = func(c map[string]string) { c[jobrun.ExpiresKey] = next } })
	r.w.capOverflowExpiries(context.Background())
	if in, _ := r.f.instance("taken"); in.Config[jobrun.ExpiresKey] != next || len(r.f.expirySets) != 0 {
		t.Fatalf("the new run's expiry was overwritten: %+v, writes %v", in.Config, r.f.expirySets)
	}
}

// Two jobs on one box: the one that started first ends last. The keep counts
// from that end, which is the one the reaper reads from the exit files.
func TestOverflowCapCountsFromTheLastEnd(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	r.w.Overflow = true
	now := r.c.now()
	in := idleFinished(t, r, "two", now.Add(-4*time.Minute), false) // started 5 minutes ago
	started, ended, exit := now.Add(-10*time.Minute), now.Add(-time.Minute), 0
	id := started.UTC().Format("20060102-150405") + "-a000"
	first := dash.Job{Key: dash.JobKey("two", id, started), ID: id, Box: "two", BoxUID: boxUID(in), Machine: "pc",
		State: dash.JobDone, Exit: &exit, StartedAt: started, EndedAt: &ended}
	if err := r.w.Hist.Record(record{Type: recJobEnd, At: ended, Job: &first}); err != nil {
		t.Fatal(err)
	}
	r.f.set(func() {
		r.f.jobs["two"] = append(r.f.jobs["two"], fakeJob{name: "two." + id, state: "done", exit: "0"})
	})
	r.poll()
	r.w.capOverflowExpiries(context.Background())
	got, _ := r.f.instance("two")
	if want := ended.Add(overflowKeep).UTC().Format(time.RFC3339); got.Config[jobrun.ExpiresKey] != want {
		t.Fatalf("expires %s, want %s (5 minutes after the last end)", got.Config[jobrun.ExpiresKey], want)
	}
}

// Run is what calls the pass. One turn of its loop (the context is already
// done, so it returns after the first) shortens a finished box on an overflow
// host, and writes nothing on a host with no role.
func TestRunCapsOnlyOnAnOverflowHost(t *testing.T) {
	for _, overflow := range []bool{true, false} {
		r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
		r.w.Overflow = overflow
		first := idleFinished(t, r, "done", r.c.now().Add(-time.Minute), false)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r.w.Run(ctx, false)
		in, _ := r.f.instance("done")
		if changed := in.Config[jobrun.ExpiresKey] != first.Config[jobrun.ExpiresKey]; changed != overflow {
			t.Fatalf("overflow %v: expiry %s, was %s", overflow, in.Config[jobrun.ExpiresKey], first.Config[jobrun.ExpiresKey])
		}
		if !overflow && len(r.f.expirySets) != 0 {
			t.Fatalf("a host with no role wrote expiries: %v", r.f.expirySets)
		}
	}
}
