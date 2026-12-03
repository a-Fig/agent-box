package boxd

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
)

// #371: a start on a repo box holds a short lease while it sets up. When the
// lease runs out before the script, the box may have been stopped or made
// again, so nothing runs: the job stays queued and is set up again, once.
func TestQueueStartWhoseLeaseRanOutRunsOnceLater(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB", "limits.instances": "10"})
	r.f.set(func() { r.f.ins = []Instance{inst("widget", "Running", "small", r.c.now())} })
	spec := small("widget", "quiet-otter")
	spec.New = false
	code, rep, eb := r.enqueue(spec, "B")
	if code != 201 {
		t.Fatalf("enqueue: %d %+v", code, eb)
	}
	box, _, _ := strings.Cut(rep.Job, ".")
	slow := true
	var lease string
	r.f.set(func() {
		r.f.cliErr = func(args []string) error {
			if slow && strings.HasPrefix(strings.Join(args, " "), "file push") {
				slow = false
				for _, in := range r.f.ins {
					if in.Name == box {
						lease = in.Config[jobrun.SetupKey]
					}
				}
				r.c.add(jobrun.RepoLease + time.Second) // the upload outlasts the lease
			}
			return nil
		}
	})
	r.c.add(PollEvery)
	start := r.c.now()
	r.poll()
	if owner, until := jobrun.SetupOwner(map[string]string{jobrun.SetupKey: lease}); owner != rep.Job || !until.Equal(start.Add(jobrun.RepoLease)) {
		t.Fatalf("the start reserved %q, want a %s lease for %s", lease, jobrun.RepoLease, rep.Job)
	}
	r.wantRuns(box, 0, 1)
	r.polls(2)
	r.wantRuns(box, 1, 0)
}

// A start's renewal keeps the later end and takes the key back after another
// run took it, but never renews a box made since under the same name.
func TestStartRenewsItsLeaseOnlyOnItsBox(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	in := inst("widget", "Running", "small", t0)
	in.Config[jobrun.SetupKey] = jobrun.SetupUntil("widget.other", r.c.now().Add(time.Minute))
	r.f.set(func() { r.f.ins = []Instance{in} })
	uid := boxUID(in)
	key := func() (v string) {
		r.f.set(func() { v = r.f.ins[0].Config[jobrun.SetupKey] })
		return v
	}

	until, err := r.w.renewLease(context.Background(), "widget", uid, "widget.a")
	if want := r.c.now().Add(jobrun.RepoLease); err != nil || !until.Equal(want) || key() != jobrun.SetupUntil("widget.a", want) {
		t.Fatalf("renewLease = %v, %v; key %q", until, err, key())
	}
	r.f.set(func() { r.f.ins[0].Config[jobrun.SetupKey] = jobrun.SetupValue("widget.old", r.c.now()) })
	if until, err := r.w.renewLease(context.Background(), "widget", uid, "widget.a"); err != nil || !until.Equal(r.c.now().Add(jobrun.SetupTTL)) {
		t.Fatalf("over an older client's 10 minutes: %v, %v", until, err)
	}

	r.f.set(func() { r.f.ins = []Instance{inst("widget", "Running", "small", t0.Add(time.Hour))} })
	if _, err := r.w.renewLease(context.Background(), "widget", uid, "widget.a"); err == nil || key() != "" {
		t.Fatalf("renewed a box made since: %v; key %q", err, key())
	}
}

// A box replaced under its name during the upload runs nothing, even when the
// upload is too short for a timed renewal: the last renewal checks the UID.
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
