package boxd

import (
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
