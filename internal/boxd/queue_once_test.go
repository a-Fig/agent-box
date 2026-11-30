package boxd

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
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
// jobs. The rig is on it from then on.
func (r *queueRig) restartFrom(dir string) {
	r.t.Helper()
	q, err := OpenQueue(dir)
	if err != nil {
		r.t.Fatal(err)
	}
	r.w = newWatcher(r.t, r.t.TempDir(), r.f, r.c)
	r.w.Queue = q
	r.srv = httptest.NewServer((&Server{W: r.w}).Handler())
	r.t.Cleanup(r.srv.Close)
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

// bothBoxes runs a test for a job on the repo's box and for one on a throwaway.
func bothBoxes(t *testing.T, test func(t *testing.T, throwaway bool)) {
	t.Run("repo box", func(t *testing.T) { test(t, false) })
	t.Run("throwaway", func(t *testing.T) { test(t, true) })
}

// wantRuns checks how many start scripts ran in box and whether a job waits.
func (r *queueRig) wantRuns(box string, scripts, queued int) {
	r.t.Helper()
	if n, q := r.scripts(box), r.w.Queued(); n != scripts || len(q) != queued {
		r.t.Fatalf("%d start scripts and %d queued, want %d and %d: %v", n, len(q), scripts, queued, r.f.cli)
	}
}

// wantState checks how the job ended. Its start must be after it was queued:
// box reads one that isn't as a job that never ran, which an agent may rerun.
func (r *queueRig) wantState(job, state string) dash.Job {
	r.t.Helper()
	box, id, _ := strings.Cut(job, ".")
	j, ok := r.w.JobByID(box, id)
	if !ok || j.State != state || j.QueuedAt == nil || !j.StartedAt.After(*j.QueuedAt) {
		r.t.Fatalf("job %+v, known %v; want it %s, and started after it was queued", j, ok, state)
	}
	if v, ok := r.w.QueuedView(job); ok {
		r.t.Fatalf("the queue still answers for it: %+v", v)
	}
	return j
}

// olderBoxd rewrites the job's file in dir as a boxd from before #373 wrote it.
func olderBoxd(t *testing.T, dir, job string) {
	t.Helper()
	p := filepath.Join(dir, job+".json")
	var m map[string]json.RawMessage
	b, err := os.ReadFile(p)
	if err != nil || json.Unmarshal(b, &m) != nil || m["starting"] == nil || m["phase"] == nil {
		t.Fatalf("%s: %v", b, err)
	}
	delete(m, "phase")
	delete(m, "boxUID")
	if b, err = json.Marshal(m); err == nil {
		err = os.WriteFile(p, b, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// Found: any one of the job's files on its stopped box says it started. Its
// exit code is its result. Without one it died with its box.
func TestQueueCutShortJobFoundOnStoppedBox(t *testing.T) {
	bothBoxes(t, func(t *testing.T, throwaway bool) {
		for _, tc := range []struct{ ext, data, state string }{
			{".log", "", dash.JobLost}, {".pid", "123\n", dash.JobLost}, {".exit", "3\n", dash.JobDone},
		} {
			t.Run(tc.ext, func(t *testing.T) {
				r, job, box, dir := cutShort(t, throwaway, "exec ")
				r.f.set(func() {
					r.f.ins[0].Status = "Stopped"
					r.f.files = map[string]string{box + jobDir + "/" + job + tc.ext: tc.data}
				})
				r.restartFrom(dir)
				r.polls(3)
				r.wantRuns(box, 0, 0)
				if j := r.wantState(job, tc.state); tc.state == dash.JobDone && (j.Exit == nil || *j.Exit != 3) {
					t.Fatalf("exit: %+v", j)
				}
			})
		}
	})
}

// Absent on the same stopped box: the script never ran, so the job runs once.
// boxd starts the repo's box. A throwaway's job waits for its name, as before.
func TestQueueCutShortJobAbsentFromStoppedBoxRunsOnce(t *testing.T) {
	bothBoxes(t, func(t *testing.T, throwaway bool) {
		r, _, box, dir := cutShort(t, throwaway, "exec ")
		r.f.set(func() { r.f.ins[0].Status = "Stopped" })
		r.restartFrom(dir)
		r.polls(3)
		if throwaway {
			r.wantRuns(box, 0, 1)
			r.f.set(func() { r.f.ins = nil }) // reaped after the look
			r.polls(3)
		}
		r.wantRuns(box, 1, 0)
	})
}

// Can't tell: the job waits, keeps its place past 24 hours, can't be
// cancelled, and doesn't hold up other jobs. A later look settles it.
func TestQueueCutShortJobWaitsWhenBoxCannotBeRead(t *testing.T) {
	bothBoxes(t, func(t *testing.T, throwaway bool) {
		r, job, box, dir := cutShort(t, throwaway, "exec ")
		r.f.set(func() {
			r.f.ins[0].Status = "Stopped"
			r.f.fileErr = func() error { return errors.New("mount failed") }
		})
		r.restartFrom(dir)
		_, other, _ := r.enqueue(small("other", "quiet-otter"), "B")
		r.polls(1) // looks in the first job's box
		r.c.add(PollEvery)
		r.poll()
		otherBox, _, _ := strings.Cut(other.Job, ".")
		r.wantRuns(otherBox, 1, 1)
		r.c.add(dash.QueueMaxAge)
		r.polls(2)
		r.wantRuns(box, 0, 1)
		if r.w.CancelQueued(job, "tyler") {
			t.Fatal("cancelled a job that may have run")
		}
		r.f.set(func() {
			r.f.fileErr = nil
			r.f.jobs[box] = []fakeJob{{name: job, state: "died", log: "x"}}
		})
		r.polls(3)
		r.wantRuns(box, 0, 0)
		r.wantState(job, dash.JobLost)
	})
}

// Gone or replaced: nothing can say whether the job ran, so it is lost. That
// holds too for a box replaced while boxd looks in it.
func TestQueueCutShortJobIsLostWithItsBox(t *testing.T) {
	bothBoxes(t, func(t *testing.T, throwaway bool) {
		for _, how := range []string{"gone", "replaced", "replaced during the look"} {
			t.Run(how, func(t *testing.T) {
				r, job, box, dir := cutShort(t, throwaway, "exec ")
				replace := func() {
					in := r.f.ins[0]
					in.Config = maps.Clone(in.Config)
					in.Config["volatile.uuid"] = "replacement"
					r.f.ins[0] = in
				}
				r.f.set(func() {
					switch how {
					case "gone":
						r.f.ins = nil
					case "replaced":
						replace()
					default:
						r.f.ins[0].Status = "Stopped"
						r.f.fileErr = func() error { replace(); return nil }
					}
				})
				r.restartFrom(dir)
				r.polls(3)
				r.wantRuns(box, 0, 0)
				r.wantState(job, dash.JobLost)
			})
		}
	})
}

// A job an older boxd was starting may have run, and has no box UID.
func TestQueueCutShortJobFromOlderBoxd(t *testing.T) {
	bothBoxes(t, func(t *testing.T, throwaway bool) {
		for _, tc := range []struct {
			name    string
			change  func(r *queueRig, job, box string) // under the fake's lock
			scripts int
		}{
			{"found", func(r *queueRig, job, box string) {
				r.f.ins[0].Status = "Stopped"
				r.f.jobs[box] = []fakeJob{{name: job, state: "died", log: "x"}}
			}, 0},
			{"absent, set up by its start", func(r *queueRig, _, _ string) {
				r.f.ins[0].CreatedAt = r.c.now().Add(time.Second)
			}, 1},
			{"absent, there before its start", func(r *queueRig, _, _ string) {
				r.f.ins[0].CreatedAt = t0
				delete(r.f.ins[0].Config, jobrun.SetupKey)
			}, 1},
			{"replaced", func(r *queueRig, _, box string) {
				r.f.ins = []Instance{inst(box, "Running", "small", r.c.now().Add(time.Second))}
			}, 0},
			{"gone", func(r *queueRig, _, _ string) { r.f.ins = nil }, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r, job, box, dir := cutShort(t, throwaway, "exec ")
				olderBoxd(t, dir, job)
				r.f.set(func() { tc.change(r, job, box) })
				r.restartFrom(dir)
				r.polls(3)
				r.wantRuns(box, tc.scripts, 0)
				if tc.scripts == 0 {
					r.wantState(job, dash.JobLost)
				}
			})
		}
	})
}

// Cut short before the second mark, the script never ran: the job runs once,
// even when its box has been stopped, deleted or never launched.
func TestQueueStartCutShortBeforeScriptRetries(t *testing.T) {
	for _, tc := range []struct {
		name, at  string
		throwaway bool
	}{
		{"stopped repo box", "file push", false},
		{"deleted throwaway", "file push", true},
		{"throwaway never launched", "launch", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, box, dir := cutShort(t, tc.throwaway, tc.at)
			r.f.set(func() {
				if tc.throwaway {
					r.f.ins = nil
				} else {
					r.f.ins[0].Status = "Stopped"
				}
			})
			r.restartFrom(dir)
			r.polls(3)
			r.wantRuns(box, 1, 0)
		})
	}
}

// When the second mark can't be written, the script doesn't run, and the job
// is dropped as one that never ran. If My PC keeps it queued, it can still
// retry: the first mark stays, in memory as on disk.
func TestQueueScriptWaitsForItsMark(t *testing.T) {
	for _, myPC := range []bool{false, true} {
		name := "dropped"
		if myPC {
			name = "kept in My PC"
		}
		t.Run(name, func(t *testing.T) {
			r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB", "limits.instances": "10"})
			_, rep, _ := r.enqueue(small("widget", "quiet-otter"), "B")
			box, id, _ := strings.Cut(rep.Job, ".")
			block := filepath.Join(r.dir, "queue", rep.Job+".json.tmp") // save writes here first
			r.f.set(func() {
				r.f.cliErr = func(args []string) error {
					if !strings.HasSuffix(args[len(args)-1], ".meta") {
						return nil
					}
					if myPC {
						r.w.mu.Lock()
						r.w.machine.Mode = dash.ModeMyPC
						r.w.mu.Unlock()
					}
					return os.Mkdir(block, 0o700)
				}
			})
			r.c.add(PollEvery)
			r.poll()
			if _, ok := r.f.instance(box); ok {
				t.Fatal("the throwaway launched for it was kept")
			}
			if !myPC {
				r.wantRuns(box, 0, 0)
				if j, ok := r.w.JobByID(box, id); !ok || j.State != dash.JobLost || !j.StartedAt.Equal(*j.QueuedAt) {
					t.Fatalf("job %+v, known %v; want it lost without starting", j, ok)
				}
				return
			}
			r.wantRuns(box, 0, 1)
			if err := os.Remove(block); err != nil {
				t.Fatal(err)
			}
			r.f.set(func() { r.f.cliErr = nil })
			r.polls(2)
			r.wantRuns(box, 1, 0)
		})
	}
}

// Without a restart: My PC froze the box mid-start, so the job stayed queued,
// and then stopped the box. The look settles it while the mode is still My PC,
// as #367's shutdown needs. The job isn't run again.
func TestQueueStartPausedThenBoxStopped(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB", "limits.instances": "10"})
	r.f.set(func() { r.f.ins = []Instance{inst("widget", "Running", "small", r.c.now())} })
	spec := small("widget", "quiet-otter")
	spec.New = false
	_, rep, _ := r.enqueue(spec, "B")
	r.f.set(func() {
		r.f.cliErr = func(args []string) error {
			if args[0] != "exec" {
				return nil
			}
			r.f.ins[0].Status = "Frozen"
			r.f.cfg["user.agent-box.mode"] = "mypc"
			r.w.mu.Lock()
			r.w.machine.Mode = dash.ModeMyPC
			r.w.mu.Unlock()
			return errors.New("timed out")
		}
	})
	r.c.add(PollEvery)
	r.poll()
	r.polls(2)
	r.wantRuns("widget", 1, 1)
	r.f.set(func() {
		r.f.ins[0].Status = "Stopped"
		r.f.jobs["widget"] = []fakeJob{{name: rep.Job, state: "died", log: "x"}}
		r.f.cliErr = nil
	})
	r.polls(3)
	r.wantRuns("widget", 1, 0)
	r.wantState(rep.Job, dash.JobLost)
}

// A scan that sees the job takes it off the queue without a look, and its end
// is the one boxd reports, even after its box is gone.
func TestQueueCutShortJobSeenByAScan(t *testing.T) {
	r, job, box, dir := cutShort(t, false, "exec ")
	meta := strings.TrimSuffix(string(queueMeta("quiet-otter")), "}") + `,"queuedAt":"` + t0.Format(time.RFC3339) +
		`","startedAt":"` + r.c.now().Format(time.RFC3339) + `"}`
	r.f.set(func() {
		r.f.jobs[box] = []fakeJob{{name: job, state: "running", log: "x", meta: meta}}
		r.f.fileErr = func() error { return errors.New("looked in the box") }
	})
	r.restartFrom(dir)
	r.polls(1)
	r.wantRuns(box, 0, 0)
	r.wantState(job, dash.JobRunning)
	r.f.set(func() {
		j := &r.f.jobs[box][0]
		j.state, j.exit, j.endedAt = "done", "0", r.c.now().Unix()
	})
	r.polls(1)
	r.f.set(func() { r.f.ins = nil })
	r.polls(1)
	r.wantState(job, dash.JobDone)
}
