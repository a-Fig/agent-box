package boxd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

const idleRepoKey = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestIdleStopReadsPendingIncusOperations(t *testing.T) {
	s := &Socket{Proj: "agents", client: &http.Client{Transport: fileRangeTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/1.0/operations" || r.URL.Query().Get("project") != "agents" || r.URL.Query().Get("recursion") != "1" {
			t.Fatalf("operations request: %s", r.URL)
		}
		rec := httptest.NewRecorder()
		rec.WriteString(`{"metadata":{"running":[{"resources":{"instances":["/1.0/instances/active?project=agents"]}}],"failure":[{"resources":{"instances":["/1.0/instances/failed"]}}]}}`)
		return rec.Result(), nil
	})}}
	for name, want := range map[string]bool{"active": true, "failed": false, "other": false} {
		if got, err := s.InstanceBusy(context.Background(), name); err != nil || got != want {
			t.Fatalf("operations for %s = %t, %v", name, got, err)
		}
	}
}

func idleFinished(t *testing.T, r *queueRig, name string, ended time.Time, pooled bool) Instance {
	t.Helper()
	started, expiry, exit := ended.Add(-time.Minute), r.c.now().Add(20*time.Minute), 0
	in := inst(name, "Running", "small", started)
	in.Config["volatile.uuid"] = "uid-" + name
	in.Config[jobrun.ThrowawayKey] = "true"
	in.Config[jobrun.ExpiresKey] = expiry.Format(time.RFC3339)
	id := started.UTC().Format("20060102-150405") + "-a001"
	job := name + "." + id
	if pooled {
		in.Config[jobrun.ThrowawayRepoKey] = idleRepoKey
		in.Config[jobrun.ThrowawayOwnerKey] = job
	}
	j := dash.Job{Key: dash.JobKey(name, id, started), ID: id, Box: name, BoxUID: boxUID(in), Machine: "pc",
		State: dash.JobDone, Exit: &exit, StartedAt: started, EndedAt: &ended}
	if err := r.w.Hist.Record(record{Type: recJobEnd, At: ended, Job: &j}); err != nil {
		t.Fatal(err)
	}
	r.f.set(func() {
		r.f.ins = append(r.f.ins, in)
		r.f.jobs[name] = []fakeJob{{name: job, state: "done", exit: "0", log: "original full log\n"}}
	})
	return in
}

func TestIdleStopPreservesFilesAndExpiry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pooled bool
	}{{"pool disabled", false}, {"pool enabled", true}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
			now := r.c.now()
			newest := idleFinished(t, r, "newest", now.Add(-idleStopAfter-time.Second), tc.pooled)
			second := idleFinished(t, r, "second", now.Add(-idleStopAfter-2*time.Second), tc.pooled)
			unpooled := idleFinished(t, r, "unpooled", now.Add(-idleStopAfter-3*time.Second), false)
			repo := idleFinished(t, r, "repo", now.Add(-idleStopAfter-3*time.Second), false)
			held := idleFinished(t, r, "held", now.Add(-idleStopAfter-3*time.Second), tc.pooled)
			protected := []string{"recent", "frozen", "gpu", "unknown", "starting", "active"}
			for _, name := range protected {
				ended := now.Add(-idleStopAfter - 4*time.Second)
				if name == "recent" {
					ended = now.Add(-idleStopAfter + time.Second)
				}
				idleFinished(t, r, name, ended, tc.pooled)
			}
			r.f.set(func() {
				for i := range r.f.ins {
					in := &r.f.ins[i]
					switch in.Name {
					case "repo":
						delete(in.Config, jobrun.ThrowawayKey)
					case "held":
						in.Config[mode.HoldKey] = now.Add(time.Hour).Format(time.RFC3339)
					case "frozen":
						in.Status = "Frozen"
					case "gpu":
						in.Config[mode.SizeKey] = mode.GPUSize
					case "unknown":
						delete(in.Config, mode.SizeKey)
					case "starting", "active":
						state := "starting"
						if in.Name == "active" {
							state = "running"
						}
						id := now.UTC().Format("20060102-150405") + "-b002"
						r.f.jobs[in.Name] = append(r.f.jobs[in.Name], fakeJob{name: in.Name + "." + id, state: state})
					}
				}
			})
			ctx := context.Background()
			for range 8 {
				r.poll()
				r.w.coolIdleBoxes(ctx)
			}
			for _, initial := range []Instance{newest, second, unpooled, repo, held} {
				in, ok := r.f.instance(initial.Name)
				if !ok || in.Config[jobrun.ExpiresKey] != initial.Config[jobrun.ExpiresKey] ||
					in.Config[jobrun.ThrowawayOwnerKey] != initial.Config[jobrun.ThrowawayOwnerKey] {
					t.Fatalf("idle stop changed retention or ownership for %s: %+v", initial.Name, in)
				}
				if in.Status != "Stopped" || in.Config[jobrun.ThrowawayStopKey] != jobrun.ThrowawayStopped {
					t.Fatalf("idle box was not marked stopped: %+v", in)
				}
				j, ok := r.w.Hist.LastEnded(in)
				chunk, err := readStoppedLog(ctx, r.f, j, 0, 64, true)
				if !ok || err != nil || chunk.Data != "original full log\n" || !chunk.EOF {
					t.Fatalf("stopped log for %s = %+v, %v", in.Name, chunk, err)
				}
			}
			for _, name := range protected {
				in, _ := r.f.instance(name)
				if in.Status == "Stopped" || in.Config[jobrun.ThrowawayStopKey] != "" {
					t.Fatalf("protected box %s was retired: %+v", name, in)
				}
			}
		})
	}
}

func TestIdleStopSkipsARepoBoxWithAJobSettingUp(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	in := idleFinished(t, r, "repo", r.c.now().Add(-idleStopAfter-time.Second), false)
	r.f.set(func() {
		delete(r.f.ins[0].Config, jobrun.ThrowawayKey)
		r.f.ins[0].Config[jobrun.SetupKey] = jobrun.SetupValue("repo.20261124-180000-cccc", r.c.now())
	})
	r.poll()
	r.w.coolIdleBoxes(context.Background())
	if got, _ := r.f.instance(in.Name); got.Status != "Running" || len(r.f.cli) != 0 {
		t.Fatalf("a box with a job in setup was stopped: %+v, calls=%v", got, r.f.cli)
	}
}

func TestIdleStopLosesToConcurrentPoolClaim(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	in := idleFinished(t, r, "reused", r.c.now().Add(-idleStopAfter-time.Second), true)
	r.poll()
	newOwner := in.Name + ".20261124-180000-bbbb"
	r.f.set(func() {
		r.f.between = func(cfg map[string]string) {
			cfg[jobrun.ThrowawayOwnerKey] = newOwner
			cfg[jobrun.ThrowawayClaimKey] = r.c.now().Add(jobrun.ThrowawayClaimTTL).Format(time.RFC3339)
		}
	})
	r.w.coolIdleBoxes(context.Background())
	current, _ := r.f.instance(in.Name)
	if current.Status != "Running" || current.Config[jobrun.ThrowawayOwnerKey] != newOwner ||
		current.Config[jobrun.ThrowawayStopKey] != "" || len(r.f.cli) != 0 {
		t.Fatalf("new owner did not keep the box: %+v, calls=%v", current, r.f.cli)
	}
}

func TestIdleStopRechecksAfterFileProof(t *testing.T) {
	for _, scenario := range []string{"new setup", "new job", "marked service", "name replacement", "file read failed"} {
		t.Run(scenario, func(t *testing.T) {
			r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
			in := idleFinished(t, r, "candidate", r.c.now().Add(-idleStopAfter-time.Second), false)
			r.poll()
			intercept := interceptFileRange{Incus: r.f}
			if scenario == "file read failed" {
				intercept.err = errors.New("no ranged file access")
			}
			intercept.afterRead = func() {
				r.f.set(func() {
					switch scenario {
					case "new setup": // a run reserved the box for its job
						r.f.ins[0].Config[jobrun.ExpiresKey] = jobrun.ProtectedExpiry
						r.f.ins[0].Config[jobrun.SetupKey] = jobrun.SetupValue(in.Name+".20261124-180000-bbbb", r.c.now())
					case "new job":
						r.f.jobs[in.Name] = append(r.f.jobs[in.Name], fakeJob{name: in.Name + ".20261124-180000-bbbb", state: "starting"})
					case "marked service":
						r.f.ins[0].Config[jobrun.ServiceKey] = "true"
					case "name replacement":
						r.f.ins[0].Config["volatile.uuid"] = "replacement"
						r.f.ins[0].Config[jobrun.ThrowawayStopKey] = "another reservation"
					}
				})
			}
			r.w.Incus = intercept
			r.w.coolIdleBoxes(context.Background())
			current, _ := r.f.instance(in.Name)
			want := ""
			if scenario == "name replacement" {
				want = "another reservation"
			}
			if current.Status != "Running" || current.Config[jobrun.ThrowawayStopKey] != want || len(r.f.cli) != 0 {
				t.Fatalf("unproven box stop: %+v, calls=%v", current, r.f.cli)
			}
		})
	}
}

func TestIdleStopKeepsReservationUntilAmbiguousStopIsVerified(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	in := idleFinished(t, r, "candidate", r.c.now().Add(-idleStopAfter-time.Second), true)
	r.poll()
	r.f.set(func() {
		r.f.cliErr = func(args []string) error {
			r.f.busyOperation = true
			return context.DeadlineExceeded
		}
	})
	ctx := context.Background()
	r.w.coolIdleBoxes(ctx)
	current, _ := r.f.instance(in.Name)
	token := current.Config[jobrun.ThrowawayStopKey]
	if current.Status != "Running" || !jobrun.IdleStopReserved(current.Config) || current.Config[jobrun.ExpiresKey] != in.Config[jobrun.ExpiresKey] {
		t.Fatalf("ambiguous stop released the reservation or changed expiry: %+v", current)
	}
	if claimed, err := r.w.claimThrowaway(ctx, in.Name, idleRepoKey, "small", in.Name+".20261124-180000-bbbb", true); err != nil || claimed {
		t.Fatalf("claim during an ambiguous stop = %t, %v", claimed, err)
	}
	if _, err := r.w.ExtendBox(ctx, in.Name, in.CreatedAt, 1, "fixture"); err == nil {
		t.Fatal("dashboard extended a box while an idle stop was outstanding")
	} else if e := new(controlError); !errors.As(err, &e) || e.code != dash.CodeStopping {
		t.Fatalf("extension during an ambiguous stop: %v", err)
	}
	r.c.add(jobrun.ThrowawayClaimTTL + time.Second)
	r.poll()
	r.w.coolIdleBoxes(ctx)
	current, _ = r.f.instance(in.Name)
	if current.Config[jobrun.ThrowawayStopKey] != token || len(r.f.cli) != 1 {
		t.Fatalf("ambiguous stop was retried or unfenced after a claim TTL: %+v, calls=%v", current, r.f.cli)
	}
	r.f.set(func() {
		r.f.cliErr = nil
		r.f.busyOperation = false
		r.f.ins[0].Status = "Stopped"
	})
	r.poll()
	r.w.coolIdleBoxes(ctx)
	current, _ = r.f.instance(in.Name)
	if current.Config[jobrun.ThrowawayStopKey] != jobrun.ThrowawayStopped ||
		current.Config[jobrun.ExpiresKey] != in.Config[jobrun.ExpiresKey] ||
		!strings.HasPrefix(r.f.cli[0], "stop candidate ") {
		t.Fatalf("verified stop wasn't settled: %+v, calls=%v", current, r.f.cli)
	}
}

func TestIdleStopReleasesStaleReservationWithNoOperation(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	in := idleFinished(t, r, "candidate", r.c.now().Add(-idleStopAfter-time.Second), false)
	r.f.set(func() {
		r.f.ins[0].Config[jobrun.ThrowawayStopKey] = boxUID(in) + " " + r.c.now().UTC().Format(time.RFC3339Nano) + " nonce"
	})
	r.poll()
	r.w.reconcileIdleStops(context.Background())
	got, _ := r.f.instance(in.Name)
	if !jobrun.IdleStopReserved(got.Config) {
		t.Fatal("released a recent stop before Incus could report it")
	}
	r.c.add(idleStopSettleAfter)
	r.poll()
	r.w.reconcileIdleStops(context.Background())
	got, _ = r.f.instance(in.Name)
	if got.Config[jobrun.ThrowawayStopKey] != "" || got.Status != "Running" {
		t.Fatalf("abandoned reservation = %+v", got)
	}
}

func TestClaimTakesAStoppedThrowawayOnlyForClientsThatStartIt(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	in := idleFinished(t, r, "cooled", r.c.now().Add(-idleStopAfter-time.Second), true)
	r.poll()
	ctx := context.Background()
	r.w.coolIdleBoxes(ctx)
	if got, _ := r.f.instance(in.Name); got.Status != "Stopped" {
		t.Fatalf("fixture did not stop: %+v", got)
	}
	r.poll()
	job := in.Name + ".20261124-180000-bbbb"
	if claimed, err := r.w.claimThrowaway(ctx, in.Name, idleRepoKey, "small", job, false); err != nil || claimed {
		t.Fatalf("older client claimed a stopped box: %t, %v", claimed, err)
	}
	if claimed, err := r.w.claimThrowaway(ctx, in.Name, idleRepoKey, "small", job, true); err != nil || !claimed {
		t.Fatalf("claim of a cooled box = %t, %v", claimed, err)
	}
	got, _ := r.f.instance(in.Name)
	if got.Config[jobrun.ThrowawayOwnerKey] != job || got.Config[jobrun.ThrowawayStopKey] != "" {
		t.Fatalf("claim left the box unowned or marked stopped: %+v", got)
	}
}

func TestIdleStopProtectsAnUnresolvedQueueStart(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "mypc"})
	_, rep, _ := r.enqueue(small("protected", "fixture"), "B")
	box, _, _ := strings.Cut(rep.Job, ".")
	in := idleFinished(t, r, box, r.c.now().Add(-idleStopAfter-time.Second), false)
	it, _ := r.w.Queue.get(rep.Job)
	if err := r.w.Queue.markStarting(it, r.c.now()); err != nil {
		t.Fatal(err)
	}
	q, err := OpenQueue(r.w.Queue.dir)
	if err != nil {
		t.Fatal(err)
	}
	r.w.Queue = q
	r.f.set(func() { r.f.cfg["user.agent-box.mode"] = "full" })
	// The scheduler's one slot is occupied by a different queue item.
	r.w.starting = "different.20261124-180000-a001"
	r.w.Poll(context.Background())
	r.w.coolIdleBoxes(context.Background())
	got, _ := r.f.instance(in.Name)
	if got.Status != "Running" || len(r.f.cli) != 0 {
		t.Fatalf("unresolved queue start was cooled: %+v, CLI %v", got, r.f.cli)
	}
}

func TestIdleStopAndUnpooledEvictionShareReservation(t *testing.T) {
	for _, key := range []string{jobrun.ThrowawayClaimKey, jobrun.DirectEvictKey} {
		t.Run(key, func(t *testing.T) {
			r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
			in := idleFinished(t, r, "candidate", r.c.now().Add(-idleStopAfter-time.Second), false)
			r.poll()
			ctx := context.Background()
			r.f.set(func() {
				// Simulate pressure eviction winning the conditional write.
				r.f.between = func(cfg map[string]string) {
					cfg[key] = r.c.now().Add(jobrun.EvictTTL).Format(time.RFC3339)
				}
			})
			r.w.coolIdleBoxes(ctx)
			got, _ := r.f.instance(in.Name)
			if got.Status != "Running" || len(r.f.cli) != 0 {
				t.Fatalf("stop raced an eviction: %+v", got)
			}
			r.f.set(func() {
				delete(r.f.ins[0].Config, key)
				r.f.ins[0].Config[jobrun.ThrowawayStopKey] = boxUID(in) + " pending"
			})
			if evicted, err := r.w.evictThrowaway(ctx, in.Name, boxUID(in), false); evicted || err != nil || len(r.f.cli) != 0 {
				t.Fatalf("unpooled eviction passed a stop reservation: %t, %v, %v", evicted, err, r.f.cli)
			}
		})
	}
}

func TestQueueEvictsCooledBoxWhenOnlyMemoryIsFull(t *testing.T) {
	for _, repo := range []bool{false, true} {
		t.Run(map[bool]string{false: "throwaway", true: "repo box"}[repo], func(t *testing.T) {
			testQueueEvictsCooledBox(t, repo)
		})
	}
}

func testQueueEvictsCooledBox(t *testing.T, repo bool) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.instances": "10", "limits.memory": "2GiB"})
	in := idleFinished(t, r, "candidate", r.c.now().Add(-idleStopAfter-time.Second), false)
	r.f.set(func() {
		r.f.ins[0].Config["limits.memory"] = "2GiB"
		if repo {
			delete(r.f.ins[0].Config, jobrun.ThrowawayKey)
		}
	})
	r.poll()
	r.w.coolIdleBoxes(context.Background())
	current, _ := r.f.instance(in.Name)
	if current.Status != "Stopped" {
		t.Fatalf("fixture did not stop: %+v", current)
	}
	r.poll()
	if room := r.w.State().Machines[0].Room; room.Small != 0 {
		t.Fatalf("stopped allocation is missing from room: %+v", room)
	}
	_, rep, _ := r.enqueue(small("next", "fixture"), "B")
	r.poll()
	if _, exists := r.f.instance(in.Name); exists || len(r.w.Queued()) != 0 {
		t.Fatalf("queue did not make room for %s: %v", rep.Job, r.f.cli)
	}
	del := "delete candidate --force\nlaunch"
	if repo { // a repo box, or a session's machine, that was started again meanwhile is refused
		del = "delete candidate\nlaunch"
	}
	if prev := strings.Join(r.f.cli, "\n"); !strings.Contains(prev, del) {
		t.Fatalf("expected eviction before launch: %s", prev)
	}
}

// After a switch to Shared the caps still hold what Full's boxes did; a queued job that
// deletes idle boxes is judged under the caps the enforcer sets for the boxes left (#597).
func TestCapsAfterFollowTheEnforcersBudget(t *testing.T) {
	boxes := func(size string, n int) []Instance {
		var out []Instance
		for i := range n {
			out = append(out, Instance{Name: fmt.Sprint(size, i), Config: map[string]string{mode.SizeKey: size}})
		}
		return out
	}
	cfg := map[string]string{"limits.cpu": "24", "limits.memory": "24GiB"}
	w := &Watcher{}
	w.machine.Mode, w.machine.Enforcer = "shared", dash.EnforcerTray
	for name, c := range map[string]struct {
		rest     []Instance
		cpu, mem string
	}{
		"three medium left: Shared's budget": {boxes("medium", 3), "12", fmt.Sprint(12 << 30)},
		"one small left: still the budget":   {boxes("small", 1), "12", fmt.Sprint(12 << 30)},
		"two large left: what they hold":     {boxes("large", 2), "16", fmt.Sprint(16 << 30)},
	} {
		got := w.capsAfter(cfg, Project{}, c.rest)
		if got["limits.cpu"] != c.cpu || got["limits.memory"] != c.mem {
			t.Errorf("%s: caps %s CPUs, %s bytes; want %s, %s", name, got["limits.cpu"], got["limits.memory"], c.cpu, c.mem)
		}
	}
	w.machine.Enforcer = "" // no tray: the caps stay as they are
	if got := w.capsAfter(cfg, Project{}, boxes("small", 1)); got["limits.cpu"] != "24" {
		t.Errorf("no enforcer: caps %v", got)
	}
}

// After a switch to Shared, a box that goes away without the queue deleting it (reaped,
// box rm) leaves room under Full's cap until the tray's next tick. The queue judges that
// room under the caps the tray is about to set, so it doesn't refill Full's share (#597).
func TestWaitsForJudgesRoomUnderTheEnforcersCaps(t *testing.T) {
	var ins []Instance
	for i := range 3 {
		ins = append(ins, Instance{Name: fmt.Sprint("busy", i), Status: "Running", Config: map[string]string{mode.SizeKey: "medium"}})
	}
	w := &Watcher{Now: time.Now}
	w.lastIns = ins
	w.lastProj = Project{Config: map[string]string{"limits.cpu": "24", "limits.memory": "24GiB"}}
	w.machine.Mode, w.machine.Enforcer = "shared", dash.EnforcerTray
	_, _, w.machine.Room = allot(w.lastProj.Config, w.lastProj, ins) // Full's cap, as polled
	if w.machine.Room.Medium == 0 {
		t.Fatalf("setup: Full's caps should fit another medium: %+v", w.machine.Room)
	}
	it := &queued{Box: "fresh", New: true, Size: "medium"}
	if why := w.waitsFor(it, map[string]Instance{}); why == "" {
		t.Fatalf("a medium started under Full's cap in Shared")
	}
	w.machine.Enforcer = "" // no tray: the caps as they stand are the truth
	if why := w.waitsFor(it, map[string]Instance{}); why != "" {
		t.Fatalf("no enforcer: waits for %q", why)
	}
}

// stopMeetsEviction holds an eviction at its look for running jobs until the idle stop is under way,
// and the stop until the eviction is settled. The idle stop's own look is another script.
type stopMeetsEviction struct {
	Incus
	evict   func() // lets the eviction go on
	gate    chan struct{}
	settled func()
}

func (f stopMeetsEviction) Exec(ctx context.Context, box, script string, args ...string) ([]byte, error) {
	if script == jobrun.KeptScript(workRoot) || script == jobrun.RunningScript(workRoot) {
		<-f.gate
	}
	return f.Incus.Exec(ctx, box, script, args...)
}

func (f stopMeetsEviction) CLI(ctx context.Context, stdin string, args ...string) ([]byte, error) {
	if args[0] == "stop" {
		f.evict()
		f.settled()
	}
	return f.Incus.CLI(ctx, stdin, args...)
}

// The poll that sees a box finish picks it for the first job's room, and the idle stop that
// follows the poll finds it too. The job keeps its turn (#644).
func TestIdleStopLeavesABoxAQueuedJobTakes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		repo   bool
		waited time.Duration
	}{
		{"a job that holds the room", false, dash.QueueHold},
		{"a job that just came", false, 0},
		{"a repo box", true, dash.QueueHold},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newQueueRig(t, map[string]string{"user.agent-box.mode": "mypc", "limits.instances": "10", "limits.memory": "2GiB"})
			r.add(small("first", "a"))
			r.c.add(time.Second)
			r.add(small("second", "b"))
			r.c.add(tc.waited)
			idleFinished(t, r, "candidate", r.c.now().Add(-idleStopAfter-time.Second), false)
			r.f.set(func() {
				r.f.cfg["user.agent-box.mode"] = "full"
				r.f.ins[0].Config["limits.memory"] = "2GiB"
				if tc.repo {
					delete(r.f.ins[0].Config, jobrun.ThrowawayKey)
				}
			})
			gate := make(chan struct{})
			evict := sync.OnceFunc(func() { close(gate) })
			r.w.Incus = stopMeetsEviction{r.f, evict, gate, r.settled}
			ctx := context.Background()
			r.w.Poll(ctx) // Run's order: the poll starts the job, then the idle stop looks
			r.w.coolIdleBoxes(ctx)
			evict() // no stop let it go on
			r.settled()
			r.poll()
			if got := r.launched(); got != "first" {
				t.Fatalf("launched %q, want the first in line", got)
			}
		})
	}
}

// A box a run claimed as the queue took it isn't deleted, and the job waits out its backoff. The
// idle stop can have the box once the claim is gone.
func TestIdleStopTakesABoxAQueuedJobDidNotGet(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.instances": "10", "limits.memory": "2GiB"})
	idleFinished(t, r, "candidate", r.c.now().Add(-idleStopAfter-time.Second), false)
	r.f.set(func() {
		r.f.ins[0].Config["limits.memory"] = "2GiB"
		r.f.between = func(cfg map[string]string) {
			cfg[jobrun.ThrowawayClaimKey] = r.c.now().Add(time.Second).Format(time.RFC3339)
		}
	})
	r.add(small("next", "a"))
	r.poll()
	r.c.add(2 * time.Second)
	r.poll()
	if len(r.f.cli) != 0 || len(r.w.Queued()) != 1 {
		t.Fatalf("the claimed box was taken, or the job didn't back off: %v", r.f.cli)
	}
	r.w.coolIdleBoxes(context.Background())
	if got, _ := r.f.instance("candidate"); got.Status != "Stopped" {
		t.Fatalf("the box stays %s: %v", got.Status, got.Config)
	}
}
