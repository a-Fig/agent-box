package boxd

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
)

const (
	nowBox  = "w-0001"
	nowJob  = nowBox + ".20261124-180000-ab12"
	nextJob = nowBox + ".20261124-180200-cd34"
)

// nowThrowaway is a pooled throwaway in the middle of its job's setup: its
// expiry is still the protected one setup wrote (#266).
func nowThrowaway() Instance {
	in := inst(nowBox, "Running", "small", t0)
	in.Config["volatile.uuid"] = "u1"
	in.Config[jobrun.ThrowawayKey] = "true"
	in.Config[jobrun.ThrowawayRepoKey] = "repo"
	in.Config[jobrun.ExpiresKey] = jobrun.ProtectedExpiry
	in.Config[jobrun.SetupKey] = jobrun.SetupValue(nowJob, t0)
	return in
}

// A throwaway whose job boxd sees end gets its kept expiry, and is back in the
// pool, within the poll that saw it: no reaper timer pass runs here (#346).
func TestEndedThrowawayReusableWithoutTimer(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB"})
	r.f.set(func() {
		r.f.ins = []Instance{nowThrowaway()}
		r.f.jobs[nowBox] = []fakeJob{{name: nowJob, state: "running", log: "x", meta: metaJSON}}
	})
	r.poll()
	r.c.add(time.Minute)
	end := r.c.now().UTC()
	r.f.set(func() {
		j := &r.f.jobs[nowBox][0]
		j.state, j.exit, j.endedAt = "done", "0", end.Unix()
	})
	r.poll()
	want := end.Add(jobrun.EndedKeep).Format(time.RFC3339)
	var got Instance
	for i := 0; i < 200; i++ {
		got, _ = r.f.instance(nowBox)
		if got.Config[jobrun.ExpiresKey] == want {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got.Config[jobrun.ExpiresKey] != want {
		t.Fatalf("expiry %s, want %s", got.Config[jobrun.ExpiresKey], want)
	}
	if !keptThrowaway(got, r.c.now()) || !claimable(got, r.c.now(), false) {
		t.Fatalf("not reusable: %v", got.Config)
	}
}

// The immediate check guards what the timer guards: another job running or
// starting there, a job boxd is starting there, and a new job that claimed the
// box or began its setup before boxd saw the first one end. Only a box with
// nothing of the kind gets its kept expiry.
func TestReapNowKeepsOtherJobsProtected(t *testing.T) {
	now := t0.Add(2 * time.Minute)
	end := t0.Add(time.Minute)
	for _, tc := range []string{"alone", "another running", "another starting", "boxd starting one",
		"new claim", "new setup", "claim between read and write"} {
		t.Run(tc, func(t *testing.T) {
			in := nowThrowaway()
			f := &fakeIncus{ins: []Instance{in}, jobs: map[string][]fakeJob{
				nowBox: {{name: nowJob, state: "done", exit: "0", endedAt: end.Unix()}},
			}}
			w := &Watcher{Incus: f, Now: func() time.Time { return now }, MachineID: "pc", Logf: t.Logf}
			switch tc {
			case "another running", "another starting":
				state := "running"
				if tc == "another starting" {
					state = "starting"
				}
				f.jobs[nowBox] = append(f.jobs[nowBox], fakeJob{name: nextJob, state: state})
			case "boxd starting one":
				w.starting = nextJob
			case "new claim":
				f.ins[0].Config[jobrun.ThrowawayClaimKey] = now.Add(jobrun.ThrowawayClaimTTL).Format(time.RFC3339)
				f.ins[0].Config[jobrun.ThrowawayOwnerKey] = nextJob
			case "new setup":
				f.ins[0].Config[jobrun.SetupKey] = jobrun.SetupValue(nextJob, now)
			case "claim between read and write":
				f.between = func(c map[string]string) {
					c[jobrun.ThrowawayClaimKey] = now.Add(jobrun.ThrowawayClaimTTL).Format(time.RFC3339)
					c[jobrun.ThrowawayOwnerKey] = nextJob
				}
			}
			job := dash.Job{ID: "20261124-180000-ab12", Box: nowBox, Machine: "pc", BoxUID: "u1", StartedAt: t0}
			if err := w.reapNow(context.Background(), job); err != nil {
				t.Fatal(err)
			}
			got, _ := f.instance(nowBox)
			if tc == "alone" {
				if want := end.Add(jobrun.EndedKeep).Format(time.RFC3339); got.Config[jobrun.ExpiresKey] != want {
					t.Fatalf("expiry %s, want %s", got.Config[jobrun.ExpiresKey], want)
				}
				return
			}
			if got.Config[jobrun.ExpiresKey] != jobrun.ProtectedExpiry || len(f.expirySets) != 0 || len(f.cli) != 0 {
				t.Fatalf("expired early: %v, writes %v, cli %v", got.Config, f.expirySets, f.cli)
			}
		})
	}
}

// The reaper timer and boxd's immediate check can run at once: one of them
// writes the kept expiry, and the other finds it changed and leaves it.
func TestReapNowAndTimerWriteOnce(t *testing.T) {
	now := t0.Add(2 * time.Minute)
	end := t0.Add(time.Minute)
	for i := 0; i < 20; i++ {
		f := &fakeIncus{ins: []Instance{nowThrowaway()}, jobs: map[string][]fakeJob{
			nowBox: {{name: nowJob, state: "done", exit: "0", endedAt: end.Unix()}},
		}}
		boxd := &Watcher{Incus: f, Now: func() time.Time { return now }, MachineID: "pc", Logf: t.Logf}
		timer := &Watcher{Incus: f, Now: func() time.Time { return now }, Logf: t.Logf}
		job := dash.Job{ID: "20261124-180000-ab12", Box: nowBox, Machine: "pc", BoxUID: "u1", StartedAt: t0}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := boxd.reapNow(context.Background(), job); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			if err := timer.ReapExpired(context.Background(), false); err != nil {
				t.Error(err)
			}
		}()
		wg.Wait()
		got, _ := f.instance(nowBox)
		want := end.Add(jobrun.EndedKeep).Format(time.RFC3339)
		if len(f.expirySets) != 1 || got.Config[jobrun.ExpiresKey] != want || len(f.cli) != 0 {
			t.Fatalf("writes %v, expiry %s (want %s), cli %v", f.expirySets, got.Config[jobrun.ExpiresKey], want, f.cli)
		}
	}
}

// boxd often sees a job end while box's follow exec is still open on the box,
// which makes the check defer (#346 review). It tries again until the exec
// closes and writes the kept expiry then.
func TestReapNowWaitsOutFollowExec(t *testing.T) {
	now := t0.Add(2 * time.Minute)
	end := t0.Add(time.Minute)
	f := &fakeIncus{busyFirst: 1, ins: []Instance{nowThrowaway()}, jobs: map[string][]fakeJob{
		nowBox: {{name: nowJob, state: "done", exit: "0", endedAt: end.Unix()}},
	}}
	w := &Watcher{Incus: f, Now: func() time.Time { return now }, MachineID: "pc", Logf: t.Logf, reapRetry: time.Millisecond}
	job := dash.Job{ID: "20261124-180000-ab12", Box: nowBox, Machine: "pc", BoxUID: "u1", StartedAt: t0}
	if err := w.reapNow(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	got, _ := f.instance(nowBox)
	if want := end.Add(jobrun.EndedKeep).Format(time.RFC3339); got.Config[jobrun.ExpiresKey] != want || len(f.expirySets) != 1 {
		t.Fatalf("expiry %s (want %s), writes %v", got.Config[jobrun.ExpiresKey], want, f.expirySets)
	}
	if f.busyChecks != 2 {
		t.Fatalf("%d busy checks, want 2", f.busyChecks)
	}
}

// An Incus operation that stays open past the retries leaves the box to the
// timer: no write, and the timer's next pass, once it closes, writes it.
func TestReapNowGivesUpToTimer(t *testing.T) {
	now := t0.Add(2 * time.Minute)
	end := t0.Add(time.Minute)
	f := &fakeIncus{busyOperation: true, ins: []Instance{nowThrowaway()}, jobs: map[string][]fakeJob{
		nowBox: {{name: nowJob, state: "done", exit: "0", endedAt: end.Unix()}},
	}}
	w := &Watcher{Incus: f, Now: func() time.Time { return now }, MachineID: "pc", Logf: t.Logf, reapRetry: time.Millisecond}
	job := dash.Job{ID: "20261124-180000-ab12", Box: nowBox, Machine: "pc", BoxUID: "u1", StartedAt: t0}
	if err := w.reapNow(context.Background(), job); !errors.Is(err, errIncusBusy) {
		t.Fatalf("err %v, want %v", err, errIncusBusy)
	}
	got, _ := f.instance(nowBox)
	if got.Config[jobrun.ExpiresKey] != jobrun.ProtectedExpiry || len(f.expirySets) != 0 || len(f.cli) != 0 {
		t.Fatalf("wrote while busy: %v, writes %v, cli %v", got.Config, f.expirySets, f.cli)
	}
	if f.busyChecks != reapNowTries {
		t.Fatalf("%d busy checks, want %d", f.busyChecks, reapNowTries)
	}
	f.set(func() { f.busyOperation = false })
	timer := &Watcher{Incus: f, Now: func() time.Time { return now }, Logf: t.Logf}
	if err := timer.ReapExpired(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	got, _ = f.instance(nowBox)
	if want := end.Add(jobrun.EndedKeep).Format(time.RFC3339); got.Config[jobrun.ExpiresKey] != want {
		t.Fatalf("timer: expiry %s, want %s", got.Config[jobrun.ExpiresKey], want)
	}
}
