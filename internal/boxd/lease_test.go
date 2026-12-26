package boxd

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
)

// #371: a start on a repo box ends its reservation once its job has started, so the box can stop
// soon after it. One it took over from a run that may still be uploading is put back instead.
func TestQueueStartEndsItsReservation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		other time.Duration // how long another run's reservation still has when the job starts
	}{{"alone", 0}, {"another run is uploading", 7 * time.Minute}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB", "limits.instances": "10"})
			spec := small("widget", "quiet-otter")
			spec.New = false
			r.f.set(func() { r.f.ins = []Instance{inst("widget", "Running", "small", r.c.now())} })
			code, rep, eb := r.enqueue(spec, "B")
			if code != 201 {
				t.Fatalf("enqueue: %d %+v", code, eb)
			}
			box, _, _ := strings.Cut(rep.Job, ".")
			r.c.add(PollEvery)
			start := r.c.now()
			var during string
			r.f.set(func() {
				if tc.other != 0 {
					r.f.ins[0].Config[jobrun.SetupKey] = jobrun.SetupUntil("widget.other", start.Add(tc.other))
				}
				r.f.cliErr = func(args []string) error {
					if strings.HasPrefix(strings.Join(args, " "), "file push") {
						during = r.f.ins[0].Config[jobrun.SetupKey]
					}
					return nil
				}
			})
			r.poll()
			r.wantRuns(box, 1, 0)
			if during != jobrun.SetupValue(rep.Job, start) {
				t.Fatalf("reserved %q during the upload, want %s for %s", during, jobrun.SetupTTL, rep.Job)
			}
			var after map[string]string
			r.f.set(func() { after = r.f.ins[0].Config })
			owner, until := jobrun.SetupOwner(after)
			if owner != rep.Job || (tc.other == 0 && until.After(start)) || (tc.other != 0 && !until.Equal(start.Add(tc.other))) {
				t.Fatalf("after the start: %q", after[jobrun.SetupKey])
			}
		})
	}
}

// A run that reserved the box after this one keeps its reservation.
func TestEndSetupLeavesANewerReservation(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	in := inst("widget", "Running", "small", t0)
	newer := jobrun.SetupValue("widget.newer", r.c.now())
	in.Config[jobrun.SetupKey] = newer
	r.f.set(func() { r.f.ins = []Instance{in} })
	r.w.endSetup(context.Background(), "widget", "widget.a", time.Time{})
	r.f.set(func() {
		if got := r.f.ins[0].Config[jobrun.SetupKey]; got != newer {
			t.Errorf("key = %q, want %q", got, newer)
		}
	})
}

// A box replaced under its name during the upload runs nothing: the job stays
// queued, is set up again and runs once.
func TestQueueStartOnAReplacedBoxRunsNothing(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB", "limits.instances": "10"})
	r.f.set(func() { r.f.ins = []Instance{inst("widget", "Running", "small", r.c.now())} })
	spec := small("widget", "quiet-otter")
	spec.New = false
	code, rep, eb := r.enqueue(spec, "B")
	if code != 201 {
		t.Fatalf("enqueue: %d %+v", code, eb)
	}
	box, _, _ := strings.Cut(rep.Job, ".")
	replaced := false
	r.f.set(func() {
		r.f.cliErr = func(args []string) error {
			if !replaced && strings.HasPrefix(strings.Join(args, " "), "file push") {
				replaced = true
				r.f.ins = []Instance{inst(box, "Running", "small", r.c.now().Add(time.Hour))}
			}
			return nil
		}
	})
	r.c.add(PollEvery)
	r.poll()
	if !replaced {
		t.Fatalf("no upload: %v", r.f.cli)
	}
	r.wantRuns(box, 0, 1)
	r.polls(2) // set up again on the new box, and run once
	r.wantRuns(box, 1, 0)
}
