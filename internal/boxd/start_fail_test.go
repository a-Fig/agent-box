package boxd

import (
	"errors"
	"strings"
	"testing"

	"github.com/a-Fig/agent-box/internal/dash"
)

// #377: a start whose script was sent but failed, with no .pid or .exit found
// right after, may have run. It stays queued until a scan of its box settles
// it. It isn't started again, nor reported as never run.
func TestQueueStartFailedAfterScriptIsSettledByAScan(t *testing.T) {
	for _, tc := range []struct {
		name   string
		after  func(r *queueRig, job, box string) // under the fake's lock, after the failed start
		queued int
		state  string // how the job ended, or "" while it waits
	}{
		// The fake's .pid check never finds a job (it matches .log), so each
		// case reaches the poll after the failure.
		{"found", func(r *queueRig, job, box string) {
			r.f.jobs[box] = []fakeJob{{name: job, state: "running", log: "x"}}
		}, 0, dash.JobRunning},
		{"absent", func(*queueRig, string, string) {}, 0, dash.JobLost},
		{"unreadable", func(r *queueRig, _, _ string) {
			r.f.scanErr = errors.New("exec failed")
		}, 1, ""},
		{"box gone", func(r *queueRig, _, _ string) { r.f.ins = nil }, 0, dash.JobLost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB", "limits.instances": "10"})
			r.f.set(func() { r.f.ins = []Instance{inst("widget", "Running", "small", r.c.now())} })
			spec := small("widget", "quiet-otter")
			spec.New = false
			code, rep, eb := r.enqueue(spec, "B")
			if code != 201 {
				t.Fatalf("enqueue: %d %+v", code, eb)
			}
			job := rep.Job
			box, _, _ := strings.Cut(job, ".")
			failed := false
			r.f.set(func() {
				r.f.cliErr = func(args []string) error {
					if failed || !strings.HasPrefix(strings.Join(args, " "), "exec "+box+" -- bash -lc ") {
						return nil
					}
					failed = true
					tc.after(r, job, box)
					return errors.New("connection reset by peer")
				}
			})
			r.c.add(PollEvery)
			r.poll()
			if !failed {
				t.Fatalf("no start script was sent: %v", r.f.cli)
			}
			if v, ok := r.w.QueuedView(job); !ok || v.State != dash.JobQueued {
				t.Fatalf("after the failed start the job is %+v, queued %v; want it still queued", v, ok)
			}
			r.polls(3)
			r.wantRuns(box, 1, tc.queued)
			if tc.state == dash.JobLost {
				r.wantState(job, tc.state) // lost, not never run
			} else if tc.state != "" {
				if j, ok := r.w.JobByID(box, strings.TrimPrefix(job, box+".")); !ok || j.State != tc.state {
					t.Fatalf("job %+v, known %v; want it %s", j, ok, tc.state)
				}
			}
		})
	}
}
