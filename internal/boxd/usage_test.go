package boxd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

func TestParseCounters(t *testing.T) {
	// The file cache and reclaimable kernel memory are left out, and tmpfs, which the kernel
	// counts in the cache, is put back. Swap leaves out pages that are in RAM too.
	c, ok := parseCounters([]byte("U 1000 700 200 100 300 50 5 -1 2\nJ a b\n"))
	if want := (counters{mem: 400, swap: 250, cpuWait: 5, memWait: -1, oom: 2}); !ok || c != want {
		t.Fatalf("counters %+v, %v", c, ok)
	}
	for _, s := range []string{"", "U 1000 700 200 300 5 -1 2\n", "U x 700 200 100 300 50 5 5 2\n"} {
		if c, ok := parseCounters([]byte(s)); ok {
			t.Errorf("%q gave %+v", s, c)
		}
	}
	for _, s := range []string{"U 1000 0 0 0 -1 0 5 5 0\n", "U 1000 0 0 0 300 -1 5 5 0\n"} {
		if c, ok := parseCounters([]byte(s)); !ok || c.swap != -1 {
			t.Errorf("%q gave %+v, %v", s, c, ok)
		}
	}
}

// The script's line parses where the cgroup files are there, as in a box. Where they aren't, it
// must not stop the job scan that follows.
func TestUsageScriptRuns(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs Linux's bash")
	}
	out, err := exec.Command("bash", "-c", usageScript+"echo after").Output()
	if err != nil || !strings.HasSuffix(string(out), "after\n") {
		t.Fatalf("%q, %v", out, err)
	}
	if _, err := os.Stat("/sys/fs/cgroup/memory.current"); err == nil {
		if c, ok := parseCounters(out); !ok || c.mem <= 0 {
			t.Fatalf("%q gave %+v, %v", out, c, ok)
		}
	}
}

func useLines(t *testing.T, dir string) []boxUse {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, "samples-*.jsonl"))
	var out []boxUse
	for _, f := range files {
		eachLine(f, func(b []byte) {
			var s sample
			if err := json.Unmarshal(b, &s); err != nil {
				t.Fatal(err)
			}
			if s.Kind == "use" {
				out = append(out, *s.Use)
			}
		})
	}
	return out
}

// useBox drives one box with 2 CPUs and 4GiB through polls.
type useBox struct {
	f   *fakeIncus
	c   *clock
	w   *Watcher
	dir string
	in  Instance
	cur counters
}

func newUseBox(t *testing.T, jobs ...fakeJob) *useBox {
	u := &useBox{c: &clock{t: t0}, dir: t.TempDir(), in: inst("widget", "Running", "medium", t0.Add(-time.Hour))}
	u.in.State.CPU.Usage = 1e9
	u.f = &fakeIncus{ins: []Instance{u.in}, cfg: map[string]string{}, jobs: map[string][]fakeJob{"widget": jobs}}
	u.w = newWatcher(t, u.dir, u.f, u.c)
	return u
}

// step moves the clock on by d, with the box at pct of its CPUs and mem bytes.
func (u *useBox) step(d time.Duration, pct float64, mem int64) {
	u.c.add(d)
	u.f.set(func() {
		state := *u.in.State
		state.CPU.Usage += int64(pct / 100 * 2 * float64(d))
		u.in.State = &state
		u.f.ins = []Instance{u.in}
		u.f.counters = fmt.Sprintf("U %d 0 0 0 %d 0 %d %d %d\n", mem, u.cur.swap, u.cur.cpuWait, u.cur.memWait, u.cur.oom)
	})
}

func TestJobUsageIsRecordedWhenItEnds(t *testing.T) {
	u := newUseBox(t, fakeJob{name: "widget.20261124-175900-ab12", state: "running", meta: metaJSON})
	ctx := context.Background()
	u.step(0, 0, 1<<30)
	u.w.Poll(ctx) // finds the job
	u.step(3*time.Second, 50, 1<<30)
	u.w.Poll(ctx)
	u.cur.cpuWait += 3e6 // stalled for the whole interval
	u.cur.swap = 1 << 30
	u.step(3*time.Second, 100, 15<<28)
	u.w.Poll(ctx)
	// An out-of-memory kill after the last poll, then box's report.
	u.cur.oom, u.cur.swap = 1, 0
	u.step(2*time.Second, 100, 1<<30)
	if !u.w.EndJob(ctx, dash.JobEndedBody{Box: "widget", ID: "20261124-175900-ab12", Exit: 137, EndedAt: u.c.now()}) {
		t.Fatal("the end wasn't taken")
	}
	got := u.w.Hist.Finished(Filter{Limit: 1}).Jobs[0].Usage
	if got == nil {
		t.Fatal("no usage")
	}
	if got.CPUs != 2 || got.CPUSeconds != 8 || got.CPUPct != 81.25 || got.CPUMaxPct != 100 || got.CPUHighSeconds != 5 {
		t.Errorf("CPU: %+v", got)
	}
	if got.MemLimit != 4<<30 || got.MemMax != 15<<28 || got.MemHighSeconds != 3 || got.OOMKills != 1 || got.Shared {
		t.Errorf("memory: %+v", got)
	}
	if got.SwapMax == nil || *got.SwapMax != 1<<30 || got.SwapAvg == nil || *got.SwapAvg != 3<<30/8 {
		t.Errorf("swap: %+v", got)
	}
	if got.CPUWaitPct == nil || *got.CPUWaitPct != 37.5 || got.MemWaitPct == nil || *got.MemWaitPct != 0 {
		t.Errorf("waits: %+v", got)
	}
	if len(u.w.jobAggs) != 0 {
		t.Errorf("left %d totals behind", len(u.w.jobAggs))
	}
}

// The kernel's count still holds a kill from a stretch that isn't counted, whether a scan failed,
// the box was frozen or the gap was long. A kill from before the job isn't the job's.
func TestOOMKillsOutliveSkippedReadings(t *testing.T) {
	ctx := context.Background()
	for name, skipped := range map[string]func(u *useBox){
		"failed scan": func(u *useBox) {
			u.step(3*time.Second, 50, 1<<30)
			u.f.set(func() { u.f.counters = "" })
			u.w.Poll(ctx)
			u.step(3*time.Second, 50, 1<<30)
		},
		"freeze": func(u *useBox) {
			u.in.Status = "Frozen"
			u.step(3*time.Second, 0, 1<<30)
			u.w.Poll(ctx)
			u.in.Status = "Running"
			u.step(3*time.Second, 50, 1<<30)
		},
		"long gap": func(u *useBox) { u.step(2*time.Minute, 50, 1<<30) },
	} {
		t.Run(name, func(t *testing.T) {
			u := newUseBox(t, fakeJob{name: "widget.20261124-175900-ab12", state: "running", meta: metaJSON})
			u.cur.oom = 4 // from before the job
			u.step(0, 0, 1<<30)
			u.w.Poll(ctx)
			u.cur.oom = 5
			skipped(u)
			if !u.w.EndJob(ctx, dash.JobEndedBody{Box: "widget", ID: "20261124-175900-ab12", Exit: 137, EndedAt: u.c.now()}) {
				t.Fatal("the end wasn't taken")
			}
			if got := u.w.Hist.Finished(Filter{Limit: 1}).Jobs[0].Usage; got == nil || got.OOMKills != 1 {
				t.Errorf("job: %+v", got)
			}
			var box int64
			for _, l := range useLines(t, u.dir) {
				if l.Usage != nil {
					box += l.Usage.OOMKills
				}
			}
			for _, b := range u.w.boxAggs {
				box += b.agg.oom
			}
			if box != 1 {
				t.Errorf("the box's lines have %d kills", box)
			}
		})
	}
}

// My PC can move a job's memory to swap: its highest RAM and its highest swap are then the same
// memory at different times.
func TestMemSwapMaxIsFromOneReading(t *testing.T) {
	u := newUseBox(t, fakeJob{name: "widget.20261124-175900-ab12", state: "running", meta: metaJSON})
	ctx := context.Background()
	u.step(0, 0, 1<<30)
	u.w.Poll(ctx)
	u.step(3*time.Second, 50, 3<<30)
	u.w.Poll(ctx)
	u.cur.swap = 5 << 29
	u.step(3*time.Second, 50, 1<<29)
	if !u.w.EndJob(ctx, dash.JobEndedBody{Box: "widget", ID: "20261124-175900-ab12", EndedAt: u.c.now()}) {
		t.Fatal("the end wasn't taken")
	}
	got := u.w.Hist.Finished(Filter{Limit: 1}).Jobs[0].Usage
	if got == nil || got.MemMax != 3<<30 || got.SwapMax == nil || *got.SwapMax != 5<<29 || got.MemSwapMax == nil || *got.MemSwapMax != 3<<30 {
		t.Fatalf("usage: %+v", got)
	}
}

// Two jobs given the same kill are shared, even if they only overlapped where no time is counted.
func TestJobsAreSharedAcrossASkippedInterval(t *testing.T) {
	u := newUseBox(t, fakeJob{name: "widget.20261124-175900-ab12", state: "running", meta: metaJSON},
		fakeJob{name: "widget.20261124-175901-cd34", state: "running", meta: metaJSON})
	ctx := context.Background()
	u.step(0, 0, 1<<30)
	u.w.Poll(ctx)
	u.cur.oom = 1
	u.step(2*time.Minute, 50, 1<<30)
	u.f.set(func() {
		for i := range u.f.jobs["widget"] {
			j := &u.f.jobs["widget"][i]
			j.state, j.exit, j.endedAt = "done", "137", u.c.now().Unix()
		}
	})
	u.w.Poll(ctx)
	jobs := u.w.Hist.Finished(Filter{Limit: 5}).Jobs
	if len(jobs) != 2 {
		t.Fatalf("%d jobs", len(jobs))
	}
	for _, j := range jobs {
		if j.Usage == nil || j.Usage.OOMKills != 1 || !j.Usage.Shared {
			t.Errorf("%s: %+v", j.ID, j.Usage)
		}
	}
}

func TestOOMCount(t *testing.T) {
	var o oomCount
	for i, s := range []struct {
		c    *counters
		want int64
	}{{nil, 0}, {&counters{oom: 3}, 0}, {nil, 0}, {&counters{oom: 5}, 2}, {&counters{oom: 1}, 0}, {&counters{oom: 2}, 1}} {
		if got := o.since(s.c); got != s.want {
			t.Errorf("reading %d: %d kills, want %d", i, got, s.want)
		}
	}
}

func TestOverlappingJobsAreMarkedShared(t *testing.T) {
	u := newUseBox(t, fakeJob{name: "widget.20261124-175900-ab12", state: "running", meta: metaJSON},
		fakeJob{name: "widget.20261124-175901-cd34", state: "running", meta: metaJSON})
	ctx := context.Background()
	u.step(0, 0, 1<<30)
	u.w.Poll(ctx)
	u.step(3*time.Second, 50, 1<<30)
	u.f.set(func() {
		for i := range u.f.jobs["widget"] {
			j := &u.f.jobs["widget"][i]
			j.state, j.exit, j.endedAt = "done", "0", u.c.now().Unix()
		}
	})
	u.w.Poll(ctx) // both ended; the interval up to here is still theirs
	jobs := u.w.Hist.Finished(Filter{Limit: 5}).Jobs
	if len(jobs) != 2 {
		t.Fatalf("%d jobs", len(jobs))
	}
	for _, j := range jobs {
		if j.Usage == nil || !j.Usage.Shared || j.Usage.CPUPct != 50 {
			t.Errorf("%s: %+v", j.ID, j.Usage)
		}
	}
}

func TestBoxMinutesSplitByState(t *testing.T) {
	u := newUseBox(t)
	ctx := context.Background()
	poll := func(d time.Duration, pct float64) {
		u.step(d, pct, 1<<30)
		u.w.Poll(ctx)
	}
	poll(0, 0) // the first sample, with no box line yet
	poll(10*time.Second, 1)
	u.f.set(func() {
		u.f.jobs["widget"] = []fakeJob{{name: "widget.20261124-180010-ab12", state: "running", meta: metaJSON}}
	})
	poll(10*time.Second, 50) // the job is first seen here, so this interval had none
	poll(10*time.Second, 50)
	poll(10*time.Second, 2)
	u.in.Status = "Frozen"
	poll(5*time.Second, 0) // across the change: not counted
	poll(10*time.Second, 0)
	poll(5*time.Second, 0)
	lines := useLines(t, u.dir)
	if len(lines) != 1 {
		t.Fatalf("lines: %+v", lines)
	}
	l := lines[0]
	if l.Box != "widget" || l.Size != "medium" || l.Idle != 20 || l.Working != 10 || l.Low != 10 || l.Frozen != 15 || l.Stopped != 0 {
		t.Errorf("line: %+v", l)
	}
	if l.Usage == nil || l.Usage.CPUSeconds != 40 {
		t.Errorf("usage: %+v", l.Usage)
	}
}

func TestUseSkipsGapsRestartsAndNewBoxes(t *testing.T) {
	u := newUseBox(t)
	ctx := context.Background()
	u.step(0, 0, 1<<30)
	u.w.Poll(ctx)
	u.step(2*time.Minute, 100, 1<<30) // too long a gap
	u.w.Poll(ctx)
	u.in.Config = map[string]string{"user.box.size": "large", "limits.cpu": "2", "volatile.uuid": "new"}
	u.step(3*time.Second, 100, 1<<30) // another box by the same name
	u.w.Poll(ctx)
	if len(u.w.boxAggs) != 0 {
		t.Fatalf("counted: %+v", u.w.boxAggs)
	}
	u.step(3*time.Second, 0, 1<<30)
	u.f.set(func() { // it restarted between two polls, so its CPU time starts again
		state := *u.in.State
		state.CPU.Usage = 5
		u.in.State = &state
		u.f.ins = []Instance{u.in}
	})
	u.w.Poll(ctx)
	if b := u.w.boxAggs["new"]; b == nil || b.agg.cpuSecs != 0 || b.agg.memSecs != 3 {
		t.Fatalf("after a restart: %+v", b)
	}
}
