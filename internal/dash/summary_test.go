package dash_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

var sizes = []dash.SizeSpec{
	{Name: "small", CPUs: 2, Memory: 2 << 30},
	{Name: "medium", CPUs: 4, Memory: 4 << 30},
	{Name: "gpu", CPUs: 6, Memory: 8 << 30, GPU: true},
}

func ran(i int, exit int, took time.Duration, u *dash.Usage) dash.Job {
	start := goldenNow.Add(-time.Hour)
	end := start.Add(took)
	return dash.Job{Key: fmt.Sprint(i), State: dash.JobDone, Exit: &exit, StartedAt: start, EndedAt: &end,
		Size: "medium", Kind: "go-test", Repo: "https://x/acme/widget.git", Usage: u}
}

func TestRunTimesOf(t *testing.T) {
	var jobs []dash.Job
	for i := 100; i >= 1; i-- { // 1 to 100 seconds, out of order
		exit := 0
		if i <= 10 {
			exit = 1
		}
		jobs = append(jobs, ran(i, exit, time.Duration(i)*time.Second, nil))
	}
	lost := ran(101, 0, time.Hour, nil)
	lost.State, lost.Exit = dash.JobLost, nil
	old := ran(102, 0, time.Hour, nil)
	old.StartedAt = goldenNow.Add(-48 * time.Hour)
	jobs = append(jobs, lost, old, ran(103, 130, time.Hour, nil)) // none of these count
	rt := dash.RunTimesOf(jobs, goldenNow.Add(-24*time.Hour), goldenNow)
	if want := (dash.RunTimes{Jobs: 100, Mean: 51, Min: 1, P1: 1, P10: 10, P25: 25, P50: 50, P75: 75, P90: 90, P99: 99, Max: 100}); rt.All != want {
		t.Errorf("all: %+v, want %+v", rt.All, want)
	}
	if f := rt.ByResult["fail"]; f.Jobs != 10 || f.P25 != 3 || f.P50 != 5 || f.P75 != 8 || f.P99 != 10 {
		t.Errorf("failed: %+v", f)
	}
	if rt.ByRepo["widget"].Jobs != 100 || rt.BySize["medium"].Jobs != 100 || rt.ByKind["go-test"].Jobs != 100 {
		t.Errorf("splits: %+v", rt)
	}
	if one := dash.RunTimesOf(jobs[:1], goldenNow.Add(-24*time.Hour), goldenNow).All; one.Min != 100 || one.P1 != 100 || one.P10 != 100 || one.P25 != 100 || one.P75 != 100 || one.P99 != 100 {
		t.Errorf("one job: %+v", one)
	}
	if none := dash.RunTimesOf(nil, goldenNow, goldenNow); none.All != (dash.RunTimes{}) || none.ByRepo == nil {
		t.Errorf("no jobs: %+v", none)
	}
}

func TestSizeUseOf(t *testing.T) {
	use := func(change func(u *dash.Usage)) *dash.Usage {
		both := int64(1 << 30)
		u := &dash.Usage{CPUs: 4, CPUSeconds: 97, CPUPct: 20, CPUMaxPct: 40, MemLimit: 4 << 30, MemSeconds: 97, MemMax: 1 << 30, MemSwapMax: &both}
		change(u)
		return u
	}
	took := 100 * time.Second
	jobs := []dash.Job{
		ran(1, 0, took, use(func(u *dash.Usage) {})), // fits a small box in both
		ran(2, 0, took, use(func(u *dash.Usage) { // needs its CPUs, and its swap wasn't read
			u.CPUPct, u.CPUMaxPct, u.CPUHighSeconds, u.MemSwapMax = 80, 100, 30, nil
		})),
		ran(3, 0, took, use(func(u *dash.Usage) { // full CPUs, but not for long enough; needs its memory
			both := int64(5 << 30)
			u.CPUMaxPct, u.CPUHighSeconds, u.MemMax, u.MemHighSeconds, u.MemSwapMax = 95, 29, 39<<30/10, 3, &both
		})),
		ran(4, 137, took, use(func(u *dash.Usage) { u.OOMKills = 1 })), // a kill never fits a smaller one
		ran(5, 0, took, use(func(u *dash.Usage) { u.Shared = true })),
		ran(6, 0, took, use(func(u *dash.Usage) { u.CPUSeconds = 50 })), // half of it wasn't read
		ran(7, 130, took, use(func(u *dash.Usage) {})),                  // cancelled
		ran(8, 0, took, nil), // from before usage
	}
	got := dash.SizeUseOf(jobs, sizes, goldenNow.Add(-24*time.Hour), goldenNow)
	want := dash.SizeUse{Size: "medium", Jobs: 4, Shared: 1, Unread: 1, CPUP50: 20, CPUP90: 80, CPUFull: 1, MemP50: 25, MemP90: 97,
		MemFull: 1, OOM: 1, Smaller: "small", CPUFits: 2, MemFits: 1, MemKnown: 3}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}

	// The GPU size has no smaller one, and a short job with all but its first poll read counts.
	short := ran(9, 0, 10*time.Second, use(func(u *dash.Usage) { u.CPUSeconds, u.MemSeconds = 5, 5 }))
	short.Size = "gpu"
	got = dash.SizeUseOf([]dash.Job{short}, sizes, goldenNow.Add(-24*time.Hour), goldenNow)
	if len(got) != 1 || got[0].Jobs != 1 || got[0].Smaller != "" || got[0].MemKnown != 0 {
		t.Fatalf("gpu: %+v", got)
	}
}

func TestPhaseTimesOf(t *testing.T) {
	ms := func(n int64) *int64 { return &n }
	queued := ran(1, 0, time.Minute, nil)
	at := queued.StartedAt.Add(-90 * time.Second)
	queued.QueuedAt = &at
	queued.Phases = &dash.Phases{Box: "new", BoxMs: ms(30000), SendMs: ms(1000), LockMs: ms(3), CheckoutMs: ms(2000), CommandMs: ms(50000)}
	waited := ran(2, 1, time.Minute, nil)
	waited.Phases = &dash.Phases{Box: "ready", BoxMs: ms(200), SendMs: ms(3000), LockMs: ms(20000), CheckoutMs: ms(1000), CommandMs: ms(10000)}
	noSetup := ran(3, 0, time.Minute, nil) // an older box: only the wrapper measured
	noSetup.Phases = &dash.Phases{LockMs: ms(0), CheckoutMs: ms(1500), CommandMs: ms(30000)}
	cancelled := ran(4, 130, time.Minute, nil)
	cancelled.Phases = queued.Phases
	got := dash.PhaseTimesOf([]dash.Job{queued, waited, noSetup, cancelled, ran(5, 0, time.Hour, nil)}, goldenNow.Add(-24*time.Hour), goldenNow)
	want := []dash.PhaseTime{
		{Phase: "queue", Jobs: 1, P50: 90, P90: 90, Total: 90},
		{Phase: "box-new", Jobs: 1, P50: 30, P90: 30, Total: 30},
		{Phase: "box-ready", Jobs: 1, P50: 0.2, P90: 0.2, Total: 0.2},
		{Phase: "send", Jobs: 2, P50: 1, P90: 3, Total: 4},
		{Phase: "lock", Jobs: 1, P50: 20, P90: 20, Total: 20},
		{Phase: "checkout", Jobs: 3, P50: 1.5, P90: 2, Total: 4.5},
		{Phase: "command", Jobs: 3, P50: 30, P90: 50, Total: 90},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}
