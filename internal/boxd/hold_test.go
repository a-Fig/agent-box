package boxd

import (
	"net/http"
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

func TestQueueHoldsRoomForALongWait(t *testing.T) {
	r := holdRig(t, "4", "small", "small")
	medium := r.add(sized("med", "a", "medium"))
	r.c.add(dash.QueueHold - time.Minute)
	early := r.add(sized("early", "b", "small"))
	r.end("busy-0")
	r.poll()
	if got := r.launched(); got != "early" {
		t.Fatalf("before the hold a small job may go ahead: launched %q", got)
	}

	// Its box ends after the hold began: the room is the medium job's now.
	r.c.add(2 * time.Minute)
	box, _, _ := strings.Cut(early.Job, ".")
	r.end(box)
	r.poll()
	late := r.add(sized("late", "c", "small"))
	if late.Why != dash.RefusedFull {
		t.Fatalf("a job queued behind the hold waits for %q, want full", late.Why)
	}
	r.poll()
	r.poll()
	if got := r.launched(); got != "early" {
		t.Fatalf("a small job took room held for the medium one: %q", got)
	}
	if m, l := r.waiting(medium.Job), r.waiting(late.Job); !m.Holding || l.Holding || l.Why != dash.RefusedFull {
		t.Fatalf("medium %+v\nlate %+v", m, l)
	}
	r.end("busy-1")
	r.poll()
	if got := r.launched(); got != "early med" {
		t.Fatalf("the medium job gets the next room: %q", got)
	}
}

// With room for either, the job that waited goes first though its session runs more jobs.
func TestQueueHoldComesBeforeFairness(t *testing.T) {
	r := holdRig(t, "4", "medium")
	req := sized("med", "other", "medium") // busy-0 runs a job of this session
	r.add(req)
	r.c.add(dash.QueueHold)
	r.add(sized("late", "fresh", "small"))
	r.f.set(func() { r.f.cfg["limits.cpu"] = "8" })
	r.poll()
	if got := r.launched(); got != "med" {
		t.Fatalf("launched %q, want the medium job first", got)
	}
}

func TestQueueHoldsForOneJobAtATime(t *testing.T) {
	r := holdRig(t, "4", "small", "small")
	first, second := r.add(sized("one", "a", "medium")), r.add(sized("two", "b", "medium"))
	r.add(sized("tiny", "c", "small"))
	r.c.add(dash.QueueHold)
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
	r.add(sized("med", "a", "medium"))
	r.c.add(dash.QueueHold)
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
	r.add(sized("med", "a", "medium"))
	r.c.add(dash.QueueHold)
	rep := r.add(sized("vip", "b", "small"))
	req, _ := http.NewRequest("POST", r.srv.URL+"/api/queue/"+rep.Job+"/front", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(dash.ControlHeader, "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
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
			r.w.noRoom[rep.Job] = r.c.now().Add(dash.QueueHold + noRoomBackoff)
			r.w.mu.Unlock()
			return r, rep
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, rep := tc.setup(t)
			r.c.add(dash.QueueHold)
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
	r.c.add(dash.QueueHold)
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
