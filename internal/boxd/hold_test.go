package boxd

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

// holdRig is a Full PC with room for cpus CPUs, all of it held by busy boxes of the given sizes:
// busy-0, busy-1 and so on, each running a job.
func holdRig(t *testing.T, cpus string, sizes ...string) *queueRig {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.cpu": cpus, "limits.memory": "24GiB", "limits.instances": "10"})
	r.f.set(func() {
		for i, size := range sizes {
			name := "busy-" + string(rune('0'+i))
			sz, _ := mode.LookupSize(size)
			in := inst(name, "Running", sz.Name, t0)
			if sz.GPU {
				in.Config[mode.GPUKey] = "true"
			}
			in.Config["limits.cpu"], in.Config["limits.memory"] = "1", sz.Memory // allot counts the size's CPUs
			r.f.ins = append(r.f.ins, in)
			r.f.jobs[name] = []fakeJob{{name: name + ".20261124-180000-0001", state: "running", log: "x", meta: string(queueMeta("other"))}}
		}
	})
	r.poll()
	return r
}

func sized(box, session, size string) dash.QueueRequest {
	req := small(box, session)
	sz, _ := mode.LookupSize(size)
	req.Size, req.GPU = sz.Name, sz.GPU
	return req
}

// end takes a busy box away, as its job's end does.
func (r *queueRig) end(box string) {
	r.f.set(func() {
		r.f.ins = slices.DeleteFunc(r.f.ins, func(in Instance) bool { return in.Name == box })
		delete(r.f.jobs, box)
	})
}

// launched is the boxes launched so far, without their random suffix, in order.
func (r *queueRig) launched() string {
	var out []string
	r.f.set(func() {
		for _, c := range r.f.cli {
			if rest, ok := strings.CutPrefix(c, "launch agent-base "); ok {
				name, _, _ := strings.Cut(rest, " ")
				out = append(out, name[:strings.LastIndex(name, "-")])
			}
		}
	})
	return strings.Join(out, " ")
}

func (r *queueRig) waiting(job string) dash.Job {
	r.t.Helper()
	for _, j := range r.w.State().Jobs {
		if j.Box+"."+j.ID == job {
			return j
		}
	}
	r.t.Fatalf("%s isn't in the state", job)
	return dash.Job{}
}

func (r *queueRig) add(req dash.QueueRequest) dash.QueueReply {
	r.t.Helper()
	code, rep, eb := r.enqueue(req, "B")
	if code != 201 {
		r.t.Fatalf("enqueue %s: %d %+v", req.Box, code, eb)
	}
	return rep
}

func TestQueueHoldsRoomAfterPassedCPUs(t *testing.T) {
	r := holdRig(t, "4", "small", "small")
	medium := r.add(sized("med", "a", "medium"))
	r.poll()

	// Two small runs (2 + 2 CPUs) may pass the 4-CPU medium job.
	first := r.add(sized("first", "b", "small"))
	r.end("busy-0")
	r.poll()
	if got := r.launched(); got != "first" {
		t.Fatalf("first small run should pass: launched %q", got)
	}
	if r.waiting(medium.Job).Holding {
		t.Fatalf("medium should not hold after only 2 of 4 passed CPUs")
	}

	box1, _, _ := strings.Cut(first.Job, ".")
	r.end(box1)
	second := r.add(sized("second", "c", "small"))
	r.poll()
	if got := r.launched(); got != "first second" {
		t.Fatalf("second small run should still pass: launched %q", got)
	}

	// Now 4 CPUs of smaller runs have passed medium: it holds the next room.
	box2, _, _ := strings.Cut(second.Job, ".")
	r.end(box2)
	r.poll()
	late := r.add(sized("late", "d", "small"))
	if late.Why != dash.RefusedFull {
		t.Fatalf("a job queued behind the hold waits for %q, want full", late.Why)
	}
	r.poll()
	r.poll()
	if got := r.launched(); got != "first second" {
		t.Fatalf("a small job took room held for the medium one: %q", got)
	}
	if m, l := r.waiting(medium.Job), r.waiting(late.Job); !m.Holding || l.Holding || l.Why != dash.RefusedFull {
		t.Fatalf("medium %+v\nlate %+v", m, l)
	}
	r.end("busy-1")
	r.poll()
	if got := r.launched(); got != "first second med" {
		t.Fatalf("the medium job gets the next room: %q", got)
	}
}

// Once a job has earned a hold by being passed by its own CPUs of smaller runs, it gets the next
// room even if its session already runs more jobs.
func TestQueueHoldComesBeforeFairness(t *testing.T) {
	r := holdRig(t, "4", "medium")
	req := sized("med", "other", "medium") // busy-0 runs a job of this session
	med := r.add(req)
	r.w.Queue.AddPassed([]string{med.Job}, 4)
	r.add(sized("late", "fresh", "small"))
	r.f.set(func() { r.f.cfg["limits.cpu"] = "8" })
	r.poll()
	if got := r.launched(); got != "med" {
		t.Fatalf("launched %q, want the medium job first", got)
	}
}

// Waiting a long time behind same-size runs never triggers a hold or overrides fairness (#847).
func TestQueueSameSizeWaitDoesNotOverrideFairness(t *testing.T) {
	r := holdRig(t, "4", "medium")
	med := r.add(sized("busy", "other", "medium")) // busy-0 already runs for "other"
	r.c.add(30 * time.Minute)
	r.add(sized("fresh", "fresh", "medium"))
	r.poll()
	if r.waiting(med.Job).Holding {
		t.Fatalf("a same-size job waiting behind fairness must not hold")
	}
	r.f.set(func() { r.f.cfg["limits.cpu"] = "8" })
	r.poll()
	if got := r.launched(); got != "fresh" {
		t.Fatalf("launched %q, want the fairer session's medium job", got)
	}
}

// A busy session's larger job still gets pass credit when fairer sessions' smaller jobs start
// ahead of it (H1), so it cannot starve forever.
func TestQueueBusySessionGetsPassCreditFromFairerSmalls(t *testing.T) {
	r := holdRig(t, "4", "small", "small")
	med := r.add(sized("med", "other", "medium")) // busy-0/1 already run for "other"
	r.poll()

	// Two fresh sessions' small runs go ahead of med by fairness and credit med (2 + 2 = 4).
	s1 := r.add(sized("s1", "fresh1", "small"))
	r.end("busy-0")
	r.poll()
	if got := r.launched(); got != "s1" {
		t.Fatalf("launched %q, want s1", got)
	}
	b1, _, _ := strings.Cut(s1.Job, ".")
	r.end(b1)
	s2 := r.add(sized("s2", "fresh2", "small"))
	r.poll()
	if got := r.launched(); got != "s1 s2" {
		t.Fatalf("launched %q, want s1 s2", got)
	}
	b2, _, _ := strings.Cut(s2.Job, ".")
	r.end(b2)
	r.add(sized("s3", "fresh3", "small"))
	r.poll()
	if got := r.launched(); got != "s1 s2" || !r.waiting(med.Job).Holding {
		t.Fatalf("med should now hold against s3: launched %q, holding=%v", got, r.waiting(med.Job).Holding)
	}
	r.end("busy-1")
	r.poll()
	if got := r.launched(); got != "s1 s2 med" {
		t.Fatalf("launched %q, want med next", got)
	}
}

// One session's backlog of larger jobs earns credit on at most one job per pass (M1), so only the
// first job jumps ahead of a fairer session's same-size run.
func TestQueuePassCreditsAtMostOneJobPerSession(t *testing.T) {
	r := holdRig(t, "4", "small", "small")
	b1 := r.add(sized("b1", "other", "medium"))
	b2 := r.add(sized("b2", "other", "medium"))
	b3 := r.add(sized("b3", "other", "medium"))
	r.poll()

	// Two small runs pass the backlog: only b1 gets 2 + 2 = 4 CPUs; b2 and b3 stay at 0.
	s1 := r.add(sized("s1", "f1", "small"))
	r.end("busy-0")
	r.poll()
	box1, _, _ := strings.Cut(s1.Job, ".")
	r.end(box1)
	s2 := r.add(sized("s2", "f2", "small"))
	r.poll()
	box2, _, _ := strings.Cut(s2.Job, ".")
	r.end(box2)
	r.add(sized("fresh", "f3", "medium"))
	r.poll()
	if !r.waiting(b1.Job).Holding || r.waiting(b2.Job).Holding || r.waiting(b3.Job).Holding {
		t.Fatalf("only b1 should hold: b1=%v b2=%v b3=%v", r.waiting(b1.Job).Holding, r.waiting(b2.Job).Holding, r.waiting(b3.Job).Holding)
	}
	// Open room for two mediums: b1 goes first (holding), then fresh goes ahead of b2/b3!
	r.f.set(func() { r.f.cfg["limits.cpu"] = "12" })
	r.poll()
	r.poll()
	if got := r.launched(); got != "s1 s2 b1 fresh" {
		t.Fatalf("launched %q, want s1 s2 b1 fresh (not b2/b3 ahead of fresh)", got)
	}
}

// A cut-short queued start (errMayHaveRun) persists its Passing list across reload and credits
// waiting jobs once settleRun, lookQueued, or a retry after lookQueued (!found) confirms it ran (M2).
func TestQueueCutShortStartStillCreditsPass(t *testing.T) {
	for _, how := range []string{"settleRun", "lookQueued", "notFoundRetry"} {
		t.Run(how, func(t *testing.T) {
			r := holdRig(t, "4", "small", "small")
			med := r.add(sized("med", "a", "medium"))
			r.poll()

			// Simulate a smaller start that was cut short after launch (phaseScript) and later seen running.
			s1 := r.add(sized("s1", "b", "small"))
			s1Box, s1ID, _ := strings.Cut(s1.Job, ".")
			r.end("busy-0")
			// Fail the exec so startQueued hits errMayHaveRun, keeping s1 queued at phaseScript.
			failed := false
			r.f.set(func() {
				r.f.cliErr = func(args []string) error {
					if failed || !strings.HasPrefix(strings.Join(args, " "), "exec "+s1Box+" -- bash -lc ") {
						return nil
					}
					failed = true
					return errors.New("broken pipe")
				}
			})
			r.poll()
			if !failed {
				t.Fatalf("expected s1 exec to fail")
			}
			if r.waiting(med.Job).Holding {
				t.Fatalf("med should not hold yet")
			}
			// Reload the queue from disk to verify Passing survived a restart.
			reloaded, err := OpenQueue(r.w.Queue.dir)
			if err != nil {
				t.Fatal(err)
			}
			reloaded.setMachine(r.w.MachineID)
			r.w.mu.Lock()
			r.w.Queue = reloaded
			r.w.mu.Unlock()
			in, ok := r.f.instance(s1Box)
			if !ok {
				t.Fatalf("expected %s to exist after cut-short start", s1Box)
			}
			r.f.set(func() {
				r.f.cliErr = nil
				switch how {
				case "settleRun":
					meta := strings.Replace(string(queueMeta("b")), "{",
						`{"queuedAt":"`+t0.Format(time.RFC3339)+`","startedAt":"`+in.CreatedAt.UTC().Format(time.RFC3339)+`",`, 1)
					r.f.jobs[s1Box] = []fakeJob{{name: s1Box + "." + s1ID, state: "running", log: "x", meta: meta}}
				case "lookQueued":
					for i := range r.f.ins {
						if r.f.ins[i].Name == s1Box {
							r.f.ins[i].Status = "Stopped"
						}
					}
					r.f.files = map[string]string{s1Box + jobDir + "/" + s1.Job + ".log": "x"}
				case "notFoundRetry":
					// No files on s1Box: lookQueued sees !found and clears phaseScript, then the next
					// poll retries on the existing box (reuse=true) and must still credit Passing.
				}
			})
			if how != "settleRun" {
				r.c.add(noRoomBackoff + time.Second)
			}
			r.poll()
			if how == "notFoundRetry" {
				r.c.add(PollEvery)
				r.poll()
			}
			if j, ok := r.w.QueuedView(s1.Job); ok && j.State == dash.JobQueued {
				t.Fatalf("s1 should have left the queue via %s: %+v", how, j)
			}
			// Now med has 2 passed CPUs (persisted from s1's cut-short start). One more small finishes its 4-CPU budget.
			r.end(s1Box)
			s2 := r.add(sized("s2", "c", "small"))
			r.poll()
			s2Box, _, _ := strings.Cut(s2.Job, ".")
			r.end(s2Box)
			r.add(sized("late", "d", "small"))
			r.poll()
			if !r.waiting(med.Job).Holding {
				t.Fatalf("med should hold after cut-short s1 (2) + s2 (2) = 4 passed CPUs")
			}
		})
	}
}

// A queue-launched smaller box isn't also counted as a direct run by creditDirectBox.
func TestQueueLaunchedBoxNotDoubleCountedAsDirect(t *testing.T) {
	r := holdRig(t, "4", "small", "small")
	med := r.add(sized("med", "a", "medium"))
	r.poll()
	s1 := r.add(sized("s1", "b", "small"))
	r.end("busy-0")
	r.poll()
	// s1's box appears in Incus on the next poll with CreatedAt >= med.QueuedAt.
	s1Box, _, _ := strings.Cut(s1.Job, ".")
	r.f.set(func() {
		for i := range r.f.ins {
			if r.f.ins[i].Name == s1Box {
				r.f.ins[i].CreatedAt = r.c.now()
			}
		}
	})
	r.poll()
	if r.waiting(med.Job).Holding {
		t.Fatalf("med should have only 2 passed CPUs from s1, not 4 from double-counting")
	}
}

// A fronted big job that doesn't fit holds immediately, and FrontAt + PassedCPUs survive reload.
func TestQueueFrontedBigJobHoldsAndReloads(t *testing.T) {
	r := holdRig(t, "4", "small", "small")
	med := r.add(sized("med", "a", "medium"))
	r.post("/api/queue/"+med.Job+"/front", "{}")
	r.add(sized("sm", "b", "small"))
	r.end("busy-0")
	r.poll()
	if got := r.launched(); got != "" || !r.waiting(med.Job).Holding {
		t.Fatalf("fronted med should hold immediately: launched %q, holding=%v", got, r.waiting(med.Job).Holding)
	}
	// Reload queue from disk and confirm med still holds.
	reloaded, err := OpenQueue(r.w.Queue.dir)
	if err != nil {
		t.Fatal(err)
	}
	reloaded.setMachine(r.w.MachineID)
	r.w.mu.Lock()
	r.w.Queue = reloaded
	r.w.mu.Unlock()
	r.poll()
	if got := r.launched(); got != "" || !r.waiting(med.Job).Holding {
		t.Fatalf("after reload fronted med should still hold: launched %q, holding=%v", got, r.waiting(med.Job).Holding)
	}
}

// Direct runs that launch a smaller box outside boxd's queue count toward waiting jobs' passed CPUs.
func TestQueueDirectSmallerBoxCountsTowardPassBudget(t *testing.T) {
	r := holdRig(t, "4", "small", "small")
	med := r.add(sized("med", "a", "medium"))
	r.poll()
	r.c.add(time.Minute)
	// Two direct small boxes appear on Incus in sequence while med waits.
	r.end("busy-0")
	r.f.set(func() {
		r.f.ins = append(r.f.ins, inst("direct-1", "Running", "small", r.c.now()))
	})
	r.poll()
	if r.waiting(med.Job).Holding {
		t.Fatalf("holding after only 2 of 4 direct CPUs")
	}
	r.c.add(time.Minute)
	r.end("direct-1")
	r.f.set(func() {
		r.f.ins = append(r.f.ins, inst("direct-2", "Running", "small", r.c.now()))
	})
	r.poll()
	if !r.waiting(med.Job).Holding {
		t.Fatalf("med should hold after 4 CPUs of direct smaller boxes passed it")
	}
}

func TestQueueHoldsForOneJobAtATime(t *testing.T) {
	r := holdRig(t, "4", "small", "small")
	first, second := r.add(sized("one", "a", "medium")), r.add(sized("two", "b", "medium"))
	r.add(sized("tiny", "c", "small"))
	r.w.Queue.AddPassed([]string{first.Job, second.Job}, 4)
	r.poll()
	if a, b := r.waiting(first.Job), r.waiting(second.Job); !a.Holding || b.Holding {
		t.Fatalf("holding: first %t, second %t", a.Holding, b.Holding)
	}
	r.end("busy-0")
	r.end("busy-1")
	r.poll()
	r.poll()
	if got := r.launched(); got != "one" || !r.waiting(second.Job).Holding {
		t.Fatalf("launched %q; the second job should hold next", got)
	}
}

func TestQueueHoldLetsRunsWithoutNewRoomGo(t *testing.T) {
	r := holdRig(t, "4", "small", "small")
	med := r.add(sized("med", "a", "medium"))
	r.w.Queue.AddPassed([]string{med.Job}, 4)
	own := sized("busy-0", "b", "small")
	own.New = false
	r.add(own)
	r.poll()
	r.f.set(func() {
		if !slices.ContainsFunc(r.f.cli, func(c string) bool { return strings.HasPrefix(c, "exec busy-0 ") }) {
			t.Errorf("a job on its repo's own box should start: %v", r.f.cli)
		}
	})
}

func TestQueueFrontGoesAheadOfTheHold(t *testing.T) {
	r := holdRig(t, "4", "small", "small")
	med := r.add(sized("med", "a", "medium"))
	r.w.Queue.AddPassed([]string{med.Job}, 4)
	rep := r.add(sized("vip", "b", "small"))
	r.post("/api/queue/"+rep.Job+"/front", "{}")
	r.end("busy-0")
	r.poll()
	if got := r.launched(); got != "vip" {
		t.Fatalf("launched %q, want the job moved to the front", got)
	}
}

// A job that more room wouldn't start leaves the line moving.
func TestQueueHoldSkipsJobsRoomWontStart(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) (*queueRig, dash.QueueReply)
	}{
		{"two boxes have the GPU", func(t *testing.T) (*queueRig, dash.QueueReply) {
			r := holdRig(t, "14", "gpu", "small", "gpu")
			return r, r.add(sized("gpujob", "a", "gpu"))
		}},
		{"no room beside the GPU box that runs", func(t *testing.T) (*queueRig, dash.QueueReply) { // as in Shared
			r := holdRig(t, "10", "gpu", "small")
			rep := r.add(sized("gpujob", "a", "gpu"))
			if rep.Why != dash.RefusedFull {
				t.Fatalf("it waits for %q", rep.Why)
			}
			return r, rep
		}},
		{"too big for the caps", func(t *testing.T) (*queueRig, dash.QueueReply) {
			r := holdRig(t, "6", "medium", "small")
			return r, r.add(sized("big", "a", "large"))
		}},
		{"too big beside a service box", func(t *testing.T) (*queueRig, dash.QueueReply) {
			r := holdRig(t, "8", "medium", "small", "small")
			r.f.set(func() { r.f.ins[0].Config[jobrun.ServiceKey] = "true" })
			r.poll()
			return r, r.add(sized("big", "a", "large"))
		}},
		{"Incus just refused its launch", func(t *testing.T) (*queueRig, dash.QueueReply) {
			r := holdRig(t, "4", "small", "small")
			rep := r.add(sized("med", "a", "medium"))
			r.w.mu.Lock()
			r.w.noRoom[rep.Job] = r.c.now().Add(noRoomBackoff)
			r.w.mu.Unlock()
			return r, rep
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, rep := tc.setup(t)
			r.w.Queue.AddPassed([]string{rep.Job}, 8)
			r.add(sized("little", "b", "small"))
			r.end("busy-1")
			r.poll()
			if r.waiting(rep.Job).Holding {
				t.Error("it holds the room")
			}
			if got := r.launched(); got != "little" {
				t.Fatalf("launched %q, want the small job", got)
			}
		})
	}
}

// The GPU is in use only while two boxes have it; a GPU job short of room says so (#632).
func TestQueueSaysWhyAGPUJobWaits(t *testing.T) {
	r := holdRig(t, "12", "gpu", "gpu")
	rep := r.add(sized("gpujob", "a", "gpu"))
	if rep.Why != dash.RefusedGPUBusy {
		t.Fatalf("with two GPU boxes running it waits for %q", rep.Why)
	}
	r.f.set(func() { r.f.ins[0].Status = "Stopped" }) // it gives up the GPU, and keeps its CPUs
	r.poll()
	if why := r.waiting(rep.Job).Why; why != dash.RefusedFull {
		t.Errorf("with a place on the GPU and no room it waits for %q, want full", why)
	}
	r.end("busy-0")
	r.poll()
	if got := r.launched(); got != "gpujob" {
		t.Errorf("launched %q, want the GPU job once it fits", got)
	}
}

// A second GPU job starts beside the first when it fits, and a third waits for the GPU (#745).
func TestQueueSharesTheGPU(t *testing.T) {
	r := holdRig(t, "32", "gpu")
	r.f.set(func() { r.f.cfg["limits.memory"] = "32GiB" })
	r.poll()
	if got := r.w.Machine().Room.GPU; got != 1 {
		t.Fatalf("room for %d GPU boxes beside one, want 1", got)
	}
	r.add(sized("second", "a", "gpu"))
	r.poll()
	third := r.add(sized("third", "b", "gpu"))
	r.poll()
	if got := r.launched(); got != "second" {
		t.Fatalf("launched %q, want the second GPU job only", got)
	}
	if why := r.waiting(third.Job).Why; why != dash.RefusedGPUBusy {
		t.Errorf("the third waits for %q", why)
	}
}

// Where two boxes of the gpu size don't fit, a small one with the GPU still starts beside one,
// as a small box, and it counts as a GPU box (#748).
func TestQueueStartsASmallGPUJobInShared(t *testing.T) {
	r := holdRig(t, "12", "medium+gpu", "medium")
	if room := r.w.Machine().Room; room.GPU != 0 || room.GPUAny != 1 {
		t.Fatalf("room = %+v, want none of the gpu size and one GPU place", room)
	}
	big := r.add(sized("big", "a", "gpu"))
	if big.Why != dash.RefusedFull {
		t.Errorf("the gpu size waits for %q, want full", big.Why)
	}
	r.add(sized("web", "b", "small+gpu"))
	r.poll()
	if got := r.launched(); got != "web" {
		t.Fatalf("launched %q, want the small GPU job", got)
	}
	r.f.set(func() {
		for _, c := range r.f.cli {
			if strings.HasPrefix(c, "launch ") && (!strings.Contains(c, "user.box.size=small ") || !strings.Contains(c, "user.box.gpu=true") || !strings.Contains(c, "limits.cpu=2 ")) {
				t.Errorf("launch: %s", c)
			}
		}
	})
	third := r.add(sized("third", "c", "mini+gpu"))
	r.poll()
	if got := r.launched(); got != "web" {
		t.Fatalf("launched %q beside two GPU boxes", got)
	}
	if why := r.waiting(third.Job).Why; why != dash.RefusedGPUBusy {
		t.Errorf("a third GPU job waits for %q, want the GPU", why)
	}
}

// A size label and an old box's request without one both come out as a size and the GPU.
func TestQueueRequestSizeAndGPU(t *testing.T) {
	for _, tc := range []struct {
		size    string
		gpu     bool
		want    string
		wantGPU bool
	}{{"small", true, "small", true}, {"small+gpu", false, "small", true}, {"", true, "gpu", true}, {"gpu", false, "gpu", true}, {"small", false, "small", false}} {
		req := small("job", "a")
		req.Size, req.GPU, req.New = tc.size, tc.gpu, false
		if err := check(&req); err != nil || req.Size != tc.want || req.GPU != tc.wantGPU || req.New != tc.wantGPU {
			t.Errorf("%q gpu=%v: size %q gpu=%v new=%v, %v", tc.size, tc.gpu, req.Size, req.GPU, req.New, err)
		}
	}
}

// While the GPU can take one more, a GPU job waits for room like any other and holds it.
func TestQueueHoldsRoomForAGPUJob(t *testing.T) {
	t.Run("no GPU box", func(t *testing.T) { testHoldsRoomForAGPUJob(t, holdRig(t, "6", "small", "medium")) })
	t.Run("beside one", func(t *testing.T) { testHoldsRoomForAGPUJob(t, holdRig(t, "12", "small", "medium", "gpu")) })
}

func testHoldsRoomForAGPUJob(t *testing.T, r *queueRig) {
	rep := r.add(sized("gpujob", "a", "gpu"))
	r.w.Queue.AddPassed([]string{rep.Job}, 6)
	r.add(sized("little", "b", "small"))
	r.end("busy-0")
	r.poll()
	if got := r.launched(); got != "" || !r.waiting(rep.Job).Holding {
		t.Fatalf("launched %q with a GPU job waiting for room", got)
	}
	r.end("busy-1")
	r.poll()
	if got := r.launched(); got != "gpujob" {
		t.Fatalf("launched %q, want the GPU job", got)
	}
}

// A job short of only the GPU takes the finished GPU box, not the idle CPU box that would go first
// for room (#751).
func TestQueueForTheGPUKeepsIdleCPUBoxes(t *testing.T) {
	r := holdRig(t, "32", "small", "small+gpu", "small+gpu") // busy-0 to busy-2
	r.f.set(func() {
		for _, in := range r.f.ins[:2] {
			in.Config[jobrun.ThrowawayKey] = "true"
			r.f.jobs[in.Name][0].state, r.f.jobs[in.Name][0].exit = "done", "0"
		}
	})
	r.c.add(3 * time.Second)
	r.poll() // sees both jobs end
	r.c.add(10 * time.Minute)
	r.f.set(func() {
		for i, in := range r.f.ins[:2] { // the CPU box expires first
			in.Config[jobrun.ExpiresKey] = r.c.now().Add(time.Duration(10+i) * time.Minute).Format(time.RFC3339)
		}
	})
	r.poll()
	r.add(sized("job", "s", "small+gpu"))
	r.poll()
	var deleted []string
	r.f.set(func() {
		for _, c := range r.f.cli {
			if strings.HasPrefix(c, "delete ") {
				deleted = append(deleted, c)
			}
		}
	})
	if got := r.launched(); got != "job" || !slices.Equal(deleted, []string{"delete busy-1 --force"}) {
		t.Fatalf("launched %q after %v, want only the finished GPU box deleted", got, deleted)
	}
}

// Enqueued returns the job's turn-order position immediately, matching the next poll.
func TestQueueEnqueuedPositionMatchesTurnOrder(t *testing.T) {
	r := holdRig(t, "4", "small", "small") // busy-0 and busy-1 run as session "other"
	r.add(sized("b1", "other", "small"))
	r.add(sized("b2", "other", "small"))
	r.add(sized("b3", "other", "small"))
	r.poll()
	fresh := r.add(sized("fresh", "idle", "small"))
	if fresh.Position != 1 {
		t.Fatalf("fresh session enqueued at position %d, want 1", fresh.Position)
	}
	r.poll()
	if got := r.waiting(fresh.Job).Position; got != 1 {
		t.Fatalf("after poll fresh is at position %d, want 1", got)
	}
}
