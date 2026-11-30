package boxd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

// cutShort queues a job, for the repo's box or a throwaway, and starts it. As
// the start's first command that begins with at runs, it copies the queue as it
// is on disk: what a boxd stopped right then leaves for the next one.
func cutShort(t *testing.T, throwaway bool, at string) (r *queueRig, job, box, dir string) {
	t.Helper()
	r = newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB", "limits.instances": "10"})
	spec := small("widget", "quiet-otter")
	spec.New = throwaway
	if !throwaway {
		r.f.set(func() { r.f.ins = []Instance{inst("widget", "Running", "small", r.c.now())} })
	}
	code, rep, eb := r.enqueue(spec, "B")
	if code != 201 {
		t.Fatalf("enqueue: %d %+v", code, eb)
	}
	box, _, _ = strings.Cut(rep.Job, ".")
	dir = filepath.Join(t.TempDir(), "queue")
	copied := false
	r.f.set(func() {
		r.f.cliErr = func(args []string) error {
			if copied || !strings.HasPrefix(strings.Join(args, " "), at) {
				return nil
			}
			copied = true
			return os.CopyFS(dir, os.DirFS(filepath.Join(r.dir, "queue")))
		}
	})
	r.c.add(PollEvery)
	r.poll()
	if !copied {
		t.Fatalf("the start ran no %q: %v", at, r.f.cli)
	}
	return r, rep.Job, box, dir
}

// restartFrom is a boxd started on the queue in dir, with no history of its
// jobs. r.poll and r.polls poll it from then on.
func (r *queueRig) restartFrom(dir string) {
	r.t.Helper()
	q, err := OpenQueue(dir)
	if err != nil {
		r.t.Fatal(err)
	}
	r.w = newWatcher(r.t, r.t.TempDir(), r.f, r.c)
	r.w.Queue = q
	r.f.set(func() { r.f.cli, r.f.cliErr = nil, nil })
}

// polls polls n times, each past the wait after a start or look that must be
// tried again.
func (r *queueRig) polls(n int) {
	r.t.Helper()
	for range n {
		r.c.add(noRoomBackoff + time.Second)
		r.poll()
	}
}

// scripts is how many start scripts ran in box since the restart.
func (r *queueRig) scripts(box string) (n int) {
	r.f.set(func() {
		for _, c := range r.f.cli {
			if strings.HasPrefix(c, "exec "+box+" -- bash -lc ") {
				n++
			}
		}
	})
	return n
}

// #373: boxd stopped after a job's start script ran and before it took the
// job off the queue, and the job died with its box. The next boxd ran it again.
func TestQueueStartCutShortThenBoxStoppedOrDeleted(t *testing.T) {
	for _, throwaway := range []bool{false, true} {
		name := "stopped repo box"
		if throwaway {
			name = "deleted throwaway"
		}
		t.Run(name, func(t *testing.T) {
			r, job, box, dir := cutShort(t, throwaway, "exec ")
			r.f.set(func() {
				if throwaway {
					r.f.ins = nil // stopped, then reaped
				} else {
					r.f.ins[0].Status = "Stopped"
					r.f.jobs[box] = []fakeJob{{name: job, state: "died", log: "published\n"}}
				}
			})
			r.restartFrom(dir)
			r.polls(3)
			if n := r.scripts(box); n != 0 {
				t.Errorf("ran the job again: %v", r.f.cli)
			}
			_, id, _ := strings.Cut(job, ".")
			if j, ok := r.w.JobByID(box, id); !ok || j.State != dash.JobLost {
				t.Errorf("job %+v, known %v; want it lost", j, ok)
			}
		})
	}
}
