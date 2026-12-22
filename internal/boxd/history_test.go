package boxd

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

// A box's jobs come by its UID, and its Last is the job that ended last, which a page ordered by
// start may not hold: jobs on a box overlap.
func TestHistoryBoxJobsAndLast(t *testing.T) {
	h, err := OpenHistory(t.TempDir(), func() time.Time { return t0 })
	if err != nil {
		t.Fatal(err)
	}
	exit0 := 0
	add := func(id, uid string, start, end time.Duration) {
		e := t0.Add(end)
		j := dash.Job{Key: dash.JobKey("a", id, t0.Add(start)), ID: id, Box: "a", BoxUID: uid, Machine: "pc", State: dash.JobDone,
			Exit: &exit0, StartedAt: t0.Add(start), EndedAt: &e}
		h.Record(record{Type: recJobEnd, At: e, Job: &j})
	}
	add("long", "u1", -60*time.Minute, -5*time.Minute)
	add("short", "u1", -30*time.Minute, -25*time.Minute)
	add("other", "u2", -20*time.Minute, -time.Minute) // a later box of the name
	p := h.Finished(Filter{Box: dash.Box{Name: "a", Machine: "pc", UID: "u1", CreatedAt: t0.Add(-2 * time.Hour)}, Limit: 1})
	if len(p.Jobs) != 1 || p.Jobs[0].ID != "short" || !p.More || p.Last == nil || p.Last.ID != "long" {
		t.Fatalf("page %+v, last %+v", p.Jobs, p.Last)
	}
	if p := h.Finished(Filter{Limit: 5}); p.Last != nil || len(p.Jobs) != 3 {
		t.Fatalf("a query without a box: %+v", p)
	}
}

func TestHistoryRangeAndPrune(t *testing.T) {
	dir := t.TempDir()
	now := t0
	h, err := OpenHistory(dir, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	exit0, exit1 := 0, 1
	end := func(d time.Duration) *time.Time { e := t0.Add(d); return &e }
	jobs := []dash.Job{
		{Key: "a/1/x", ID: "1", Box: "a", State: dash.JobDone, Exit: &exit0, StartedAt: t0.Add(-2 * time.Hour), EndedAt: end(-110 * time.Minute), Repo: "https://x/acme/widget.git", Kind: "go-test", Agent: dash.Agent{Session: "s1"}, Tail: "pass"},
		{Key: "a/2/x", ID: "2", Box: "a", State: dash.JobDone, Exit: &exit1, StartedAt: t0.Add(-90 * time.Minute), EndedAt: end(-80 * time.Minute), Repo: "https://x/acme/widget.git", Kind: "go-test", Agent: dash.Agent{Session: "s2"}},
		{Key: "a/3/x", ID: "3", Box: "a", State: dash.JobDone, Exit: &exit0, StartedAt: t0.Add(-40 * 24 * time.Hour), EndedAt: end(-40*24*time.Hour + time.Minute), Tail: "old tail"},
	}
	for _, j := range jobs {
		js := j
		js.State, js.Exit, js.EndedAt = dash.JobRunning, nil, nil
		h.Record(record{Type: recJobStart, At: j.StartedAt, Job: &js})
		h.Record(record{Type: recJobEnd, At: *j.EndedAt, Job: &j})
	}
	h.Record(record{Type: recBoxCreate, At: t0.Add(-3 * time.Hour), Box: &boxRec{Name: "a", Size: "medium", CreatedAt: t0.Add(-3 * time.Hour)}})
	h.Record(record{Type: recMode, At: t0.Add(-30 * time.Hour), Mode: &modeRec{Mode: "full"}})
	h.Record(record{Type: recMode, At: t0.Add(-time.Hour), Mode: &modeRec{Mode: "mypc"}})
	h.Samples([]sample{{At: t0.Add(-30 * time.Minute), Kind: "machine", MemUsed: 4 << 30, MemCap: 24 << 30}})

	r := h.Range(dash.RangeDay, Live{Mode: modeRec{Mode: "mypc"}, MemCap: 12 << 30})
	b := r.Buckets[21] // 16:00, both jobs
	if b.Jobs.ByResult["pass"] != 1 || b.Jobs.ByResult["fail"] != 1 || b.Jobs.ByRepo["widget"] != 2 || b.MedianSeconds.ByRepo["widget"] != 600 {
		t.Fatalf("16:00 bucket: %+v", b)
	}
	if r.Buckets[22].BoxHours.BySize["medium"] != 1 || r.Buckets[22].MemUsed != 4<<30 ||
		r.Buckets[22].MemCap != 24<<30 || r.Buckets[0].MemCap != 12<<30 {
		t.Fatalf("buckets: %+v %+v", r.Buckets[0], r.Buckets[22])
	}
	if len(r.Segments) != 2 || r.Segments[0].Mode != "full" || !r.Segments[0].Start.Equal(r.Buckets[0].Start) ||
		r.Segments[1].Mode != "mypc" || !r.Segments[1].End.Equal(now) {
		t.Fatalf("segments: %+v", r.Segments)
	}
	if p := h.Finished(Filter{Repo: "widget", Limit: 1}); len(p.Jobs) != 1 || p.Jobs[0].ID != "2" || !p.More {
		t.Fatalf("page: %+v", p)
	}
	if p := h.Finished(Filter{Q: "", Result: "fail"}); len(p.Jobs) != 1 {
		t.Fatalf("fail filter: %+v", p)
	}
	// Since and Until keep the jobs that started in [Since, Until): a span History opens.
	if p := h.Finished(Filter{Since: t0.Add(-2 * time.Hour), Until: t0.Add(-90 * time.Minute)}); len(p.Jobs) != 1 || p.Jobs[0].ID != "1" {
		t.Fatalf("since/until: %+v", p)
	}
	if p := h.Finished(Filter{Since: t0.Add(-90 * time.Minute)}); len(p.Jobs) != 1 || p.Jobs[0].ID != "2" {
		t.Fatalf("since: %+v", p)
	}
	// A month is 30 daily buckets; job 3, 40 days back, counts in the month before it.
	if m := h.Range(dash.RangeMonth, Live{MemCap: 12 << 30}); m.Range != dash.RangeMonth || len(m.Buckets) != 30 ||
		m.Previous.ByResult["pass"] != 1 || m.Buckets[29].Jobs.ByResult["pass"] != 1 {
		t.Fatalf("month: %d buckets, previous %+v", len(m.Buckets), m.Previous)
	}
	if r.Previous.ByResult["pass"] != 0 || r.Previous.BoxHours != 0 || dash.Total(r.Buckets).ByResult["fail"] != 1 {
		t.Fatalf("day's previous: %+v", r.Previous)
	}
	// Jobs 1 and 2 were recorded before jobs carried their box's UID: a box asks for them by the
	// time rule, from dash.BoxJobSkew before it was made.
	boxA := dash.Box{Name: "a", UID: "u-a", CreatedAt: t0.Add(-90*time.Minute + time.Minute)}
	if p := h.Finished(Filter{Box: boxA}); len(p.Jobs) != 1 || p.Jobs[0].ID != "2" || p.Last == nil || p.Last.ID != "2" {
		t.Fatalf("legacy jobs by time: %+v", p)
	}
	boxA.CreatedAt = t0.Add(-90*time.Minute + dash.BoxJobSkew + time.Second)
	if p := h.Finished(Filter{Box: boxA}); len(p.Jobs) != 0 || p.Last != nil {
		t.Fatalf("legacy job before the skew listed: %+v", p)
	}
	if p := h.Finished(Filter{Box: dash.Box{Name: "b", UID: "u-b"}}); len(p.Jobs) != 0 {
		t.Fatalf("box filter: %+v", p)
	}
	first := h.Finished(Filter{Limit: 1}).Jobs[0]
	if p := h.Finished(Filter{Before: &first, Limit: 5}); len(p.Jobs) != 2 || p.Jobs[0].ID != "1" || p.More {
		t.Fatalf("second page: %+v", p)
	}

	// Pruning drops the 40-day-old tail from its file, and a reopened
	// history skips a truncated last line.
	h.SetDays(dash.DefaultHistoryDays)
	if err := h.Prune(); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "events-"+t0.Add(-40*24*time.Hour).Format("2006-01-02")+".jsonl")
	if b, _ := os.ReadFile(old); strings.Contains(string(b), "old tail") || len(b) == 0 {
		t.Fatalf("old file: %s", b)
	}
	f, _ := os.OpenFile(filepath.Join(dir, "events-"+t0.Format("2006-01-02")+".jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"v":1,"type":"job-start","job":{"key":"trunc`)
	f.Close()
	h2, _ := OpenHistory(dir, func() time.Time { return now })
	if j, ok := h2.Job("a/1/x"); !ok || j.Tail != "pass" {
		t.Fatalf("reopened: %+v", j)
	}
	if _, ok := h2.Job("trunc"); ok {
		t.Fatal("read a truncated line")
	}
	now = t0.Add(200 * 24 * time.Hour)
	h2.Prune()
	if _, err := os.Stat(old); err != nil {
		t.Fatal("pruned before it knew how long to keep")
	}
	h2.SetDays(dash.DefaultHistoryDays)
	h2.Prune()
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("180-day file kept")
	}
}

// Queued jobs count in the hour they were queued, cancelled ones too; a
// wait counts in the hour its job started. A reopened history says the same.
func TestHistoryCountsQueuedJobsAndWaits(t *testing.T) {
	dir := t.TempDir()
	h, err := OpenHistory(dir, func() time.Time { return t0 })
	if err != nil {
		t.Fatal(err)
	}
	j := &dash.Job{Key: "w/1/x", ID: "1", Box: "w"}
	at := func(d time.Duration) time.Time { return t0.Add(d) }
	for _, d := range []time.Duration{-110 * time.Minute, -100 * time.Minute, -55 * time.Minute} {
		h.Record(record{Type: recQueueAdd, At: at(d), Job: j})
	}
	h.Record(record{Type: recQueueCancel, At: at(-50 * time.Minute), Job: j})
	h.Record(record{Type: recQueueStart, At: at(-80 * time.Minute), Job: j, Seconds: 1800})
	for _, s := range []float64{600, 3000, 1200} {
		h.Record(record{Type: recQueueStart, At: at(-45 * time.Minute), Job: j, Seconds: s})
	}
	check := func(h *History) {
		t.Helper()
		r := h.Range(dash.RangeDay, Live{})
		want := map[int]dash.QueueCounts{21: {Jobs: 2, Started: 1, MedianWaitSeconds: 1800, P90WaitSeconds: 1800}, 22: {Jobs: 1, Started: 3, MedianWaitSeconds: 1200, P90WaitSeconds: 3000}}
		for i, b := range r.Buckets {
			if b.Queued != want[i] {
				t.Fatalf("bucket %d (%s): %+v, want %+v", i, b.Start.Format("15:04"), b.Queued, want[i])
			}
		}
		if w := h.Range(dash.RangeWeek, Live{}).Buckets[6].Queued; w.Jobs != 3 || w.Started != 4 || w.MedianWaitSeconds != 1500 || w.P90WaitSeconds != 3000 {
			t.Fatalf("week: %+v", w)
		}
		// The day's p90 comes from its four waits, not from its buckets' figures.
		if q, want := r.Queued, (dash.QueueCounts{Jobs: 3, Started: 4, MedianWaitSeconds: 1500, P90WaitSeconds: 3000}); q != want {
			t.Fatalf("day total: %+v, want %+v", q, want)
		}
	}
	check(h)
	h2, err := OpenHistory(dir, func() time.Time { return t0 })
	if err != nil {
		t.Fatal(err)
	}
	check(h2)
}

// History written before game detection was removed (2026-11-25) holds mode
// records with a reason. They still read, and a yield joins the My PC
// stretch next to it.
func TestHistoryReadsOldModeRecordsWithAReason(t *testing.T) {
	dir := t.TempDir()
	lines := `{"v":1,"at":"2026-11-24T15:00:00Z","type":"mode","mode":{"mode":"shared","reason":""}}
{"v":1,"at":"2026-11-24T16:00:00Z","type":"mode","mode":{"mode":"mypc","reason":"gaming: steam:570"}}
{"v":1,"at":"2026-11-24T17:00:00Z","type":"mode","mode":{"mode":"mypc","reason":""}}
`
	if err := os.WriteFile(filepath.Join(dir, "events-2026-11-24.jsonl"), []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := OpenHistory(dir, func() time.Time { return t0 })
	if err != nil {
		t.Fatal(err)
	}
	if m := h.LastMode(); m == nil || m.Mode != "mypc" {
		t.Fatalf("last mode %+v", m)
	}
	var segs []string
	for _, s := range h.Range(dash.RangeDay, Live{Mode: modeRec{Mode: "mypc"}}).Segments {
		segs = append(segs, s.Mode+"@"+s.Start.Format("15:04"))
	}
	if got := strings.Join(segs, ","); !strings.HasSuffix(got, "shared@15:00,mypc@16:00") {
		t.Fatalf("segments %s", got)
	}
}

// Existing history files may hold box-create records whose CreatedAt was zero
// or Unix epoch 0 while Incus was still creating the instance. Their span
// starts at the record's At time so they don't add phantom box-hours to every
// earlier hour and day.
func TestHistoryUnsetBoxCreatedAtAndBoxRepo(t *testing.T) {
	dir := t.TempDir()
	lines := `{"v":1,"at":"2026-11-24T16:10:00Z","type":"box-create","box":{"name":"zero","size":"medium","gpu":false,"createdAt":"0001-01-01T00:00:00Z"}}
{"v":1,"at":"2026-11-24T16:40:00Z","type":"box-delete","box":{"name":"zero","size":"medium","gpu":false,"createdAt":"0001-01-01T00:00:00Z"}}
{"v":1,"at":"2026-11-24T16:00:00Z","type":"box-create","box":{"name":"epoch-at","size":"medium","gpu":false,"createdAt":"1970-01-01T00:00:00Z"}}
{"v":1,"at":"2026-11-24T16:30:00Z","type":"box-delete","box":{"name":"epoch-at","size":"medium","gpu":false,"createdAt":"1970-01-01T00:00:00Z"}}
{"v":1,"at":"1970-01-01T00:00:00Z","type":"box-create","box":{"name":"epoch-raw","size":"medium","gpu":false,"createdAt":"1970-01-01T00:00:00Z"}}
{"v":1,"at":"2026-11-24T16:30:00Z","type":"box-delete","box":{"name":"epoch-raw","size":"medium","gpu":false,"createdAt":"1970-01-01T00:00:00Z"}}
`
	if err := os.WriteFile(filepath.Join(dir, "events-2026-11-24.jsonl"), []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := OpenHistory(dir, func() time.Time { return t0 })
	if err != nil {
		t.Fatal(err)
	}
	r := h.Range(dash.RangeDay, Live{})
	if got := r.Buckets[0].BoxHours.BySize["medium"]; got != 0 {
		t.Fatalf("earliest bucket got phantom box-hours: %v", got)
	}
	if got := r.Buckets[21].BoxHours.BySize["medium"]; got != 1 {
		t.Fatalf("16:00 bucket box-hours = %v, want 1 (two 30m spans)", got)
	}
	w := h.Range(dash.RangeWeek, Live{})
	if got := w.Buckets[0].BoxHours.BySize["medium"]; got != 0 {
		t.Fatalf("week's first day got phantom box-hours: %v", got)
	}

	// BoxRepo recovers the newest job's repo for a box generation and ignores
	// jobs from an older generation of the same box name.
	old := dash.Job{Key: "b/1/x", ID: "1", Box: "b", State: dash.JobDone, StartedAt: t0.Add(-2 * time.Hour), Repo: "https://x/old/repo.git"}
	cur := dash.Job{Key: "b/2/x", ID: "2", Box: "b", State: dash.JobDone, StartedAt: t0.Add(-10 * time.Minute), Repo: "https://x/new/repo.git"}
	h.Record(record{Type: recJobEnd, At: old.StartedAt, Job: &old})
	h.Record(record{Type: recJobEnd, At: cur.StartedAt, Job: &cur})
	if got := h.BoxRepo("b", t0.Add(-15*time.Minute)); got != cur.Repo {
		t.Fatalf("BoxRepo current gen = %q, want %q", got, cur.Repo)
	}
	if got := h.BoxRepo("b", t0.Add(30*time.Minute)); got != "" {
		t.Fatalf("BoxRepo newer gen = %q, want empty", got)
	}
}

// The queue's eviction of a kept throwaway is in its jobs' lookup, also after
// boxd reopens the history; a job started later on a reused name isn't (#143).
func TestHistoryEvictedJob(t *testing.T) {
	dir := t.TempDir()
	h, err := OpenHistory(dir, func() time.Time { return t0 })
	if err != nil {
		t.Fatal(err)
	}
	ended := dash.Job{Key: "b/1/x", ID: "1", Box: "b", State: dash.JobDone, StartedAt: t0.Add(-10 * time.Minute)}
	h.Record(record{Type: recJobEnd, At: t0.Add(-5 * time.Minute), Job: &ended})
	h.Record(record{Type: recControl, At: t0, Control: &controlRec{Action: actionEvict, Target: "b", By: "q.20261124-160000-ab12"}})
	later := dash.Job{Key: "b/2/y", ID: "2", Box: "b", State: dash.JobDone, StartedAt: t0.Add(time.Minute)}
	h.Record(record{Type: recJobEnd, At: t0.Add(2 * time.Minute), Job: &later})
	if h, err = OpenHistory(dir, func() time.Time { return t0 }); err != nil {
		t.Fatal(err)
	}
	if j, ok := h.JobByID("b", "1"); !ok || j.Evicted != "q.20261124-160000-ab12" {
		t.Errorf("evicted job = %+v, %v", j, ok)
	}
	if j, _ := h.JobByID("b", "2"); j.Evicted != "" {
		t.Errorf("a later job on the name was marked evicted: %q", j.Evicted)
	}
}

// The span before is cut where now falls in this one (#292): at 18:00 a day's previous span ends at
// 18:00 the day before, so a job at 18:30 then isn't counted against today's 23 hours.
func TestHistoryPreviousIsCutAtNow(t *testing.T) {
	h, err := OpenHistory(t.TempDir(), func() time.Time { return t0 })
	if err != nil {
		t.Fatal(err)
	}
	exit0 := 0
	for i, at := range []time.Time{t0.Add(-24*time.Hour - 30*time.Minute), t0.Add(-24*time.Hour + 30*time.Minute)} {
		end := at.Add(time.Minute)
		j := dash.Job{Key: "a/" + string(rune('1'+i)) + "/x", ID: string(rune('1' + i)), Box: "a", State: dash.JobDone, Exit: &exit0, StartedAt: at, EndedAt: &end}
		h.Record(record{Type: recJobEnd, At: end, Job: &j})
	}
	// The day before runs from 19:00 two days back to 18:00 yesterday: only the first job.
	if p := h.Range(dash.RangeDay, Live{MemCap: 12 << 30}).Previous; p.ByResult["pass"] != 1 {
		t.Fatalf("previous: %+v", p)
	}
}

// Samples written after a day was read count in it, as they do when the file is read afresh, and
// a box's idle minute counts as queued only with its own minute's machine line.
func TestHistorySamplesAfterRead(t *testing.T) {
	dir := t.TempDir()
	h, err := OpenHistory(dir, func() time.Time { return t0 })
	if err != nil {
		t.Fatal(err)
	}
	minute := func(ago time.Duration, mem int64, queued int) {
		t.Helper()
		at := t0.Add(-ago)
		if err := h.Samples([]sample{
			{At: at, Kind: "machine", MemUsed: mem, MemCap: 24 << 30, Queued: queued},
			{At: at, Kind: "use", Use: &boxUse{Size: "medium", Idle: 60}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	minute(30*time.Minute, 2<<30, 1)
	h.Range(dash.RangeDay, Live{}) // reads the day
	minute(20*time.Minute, 4<<30, 0)
	minute(10*time.Minute, 6<<30, 1)

	got := h.Range(dash.RangeDay, Live{})
	reopened, err := OpenHistory(dir, func() time.Time { return t0 })
	if err != nil {
		t.Fatal(err)
	}
	if want := reopened.Range(dash.RangeDay, Live{}); !reflect.DeepEqual(got, want) {
		t.Fatalf("after more samples:\n%+v\nreopened:\n%+v", got, want)
	}
	if b := got.Buckets[22]; b.MemUsed != 4<<30 || b.MemSamples != 3 {
		t.Fatalf("hour: %+v", b)
	}
}

// Pruning forgets everything past the days kept, as reopening would, but for the mode in force
// where they begin.
func TestPruneForgetsWhatItsFilesHeld(t *testing.T) {
	now := t0
	h, err := OpenHistory(t.TempDir(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	add := func(at time.Time, name, m string) {
		j := dash.Job{Key: name + "/1/x", ID: "1", Box: name, State: dash.JobDone, StartedAt: at, EndedAt: &at}
		b := boxRec{Name: name, Size: "small", CreatedAt: at}
		for _, r := range []record{
			{Type: recBoxCreate, Box: &b}, {Type: recJobEnd, Job: &j}, {Type: recBoxDelete, Box: &b},
			{Type: recMode, Mode: &modeRec{Mode: m}}, {Type: recRefusal, Refusal: &dash.RefusalBody{Why: dash.RefusedFull}},
			{Type: recQueueAdd, Job: &j}, {Type: recQueueStart, Job: &j, Seconds: 5},
			{Type: recControl, Control: &controlRec{Action: actionEvict, Target: name, By: "q"}},
		} {
			r.At = at
			if err := h.Record(r); err != nil {
				t.Fatal(err)
			}
		}
	}
	add(t0.Add(-time.Hour), "a", "full")
	add(t0, "b", "shared")
	now = t0.Add(100 * 24 * time.Hour)
	add(now, "c", "mypc")
	h.SetDays(30)
	if err := h.Prune(); err != nil {
		t.Fatal(err)
	}
	if len(h.jobs) != 1 || len(h.byBox) != 1 || len(h.boxes) != 1 || len(h.refusals) != 1 || len(h.queueAdd) != 1 || len(h.waits) != 1 || len(h.evicted) != 1 {
		t.Errorf("kept %d jobs of %d boxes, %d boxes, %d refusals, %d queued, %d waits, %d evictions; want the last of each",
			len(h.jobs), len(h.byBox), len(h.boxes), len(h.refusals), len(h.queueAdd), len(h.waits), len(h.evicted))
	}
	if len(h.modes) != 2 || h.modes[0].Mode != "shared" {
		t.Errorf("modes: %+v", h.modes)
	}
	if _, ok := h.JobByID("c", "1"); !ok {
		t.Error("the kept job isn't found by its box")
	}
	if _, ok := h.JobByID("a", "1"); ok {
		t.Error("a pruned job is still found by its box")
	}
}

// A job recorded into a day Prune has already been through loses its tail at the next one.
func TestPruneStripsATailRecordedLate(t *testing.T) {
	now := t0.Add(60 * 24 * time.Hour)
	h, err := OpenHistory(t.TempDir(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	h.SetDays(180)
	for _, id := range []string{"1", "2"} {
		j := dash.Job{Key: "a/" + id + "/x", ID: id, Box: "a", State: dash.JobDone, StartedAt: t0, EndedAt: &t0, Tail: "late output"}
		if err := h.Record(record{At: t0, Type: recJobEnd, Job: &j}); err != nil {
			t.Fatal(err)
		}
		if err := h.Prune(); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(h.dir, "events-"+t0.UTC().Format("2006-01-02")+".jsonl"))
		if err != nil || strings.Contains(string(b), "late output") {
			t.Fatalf("job %s: %v, file:\n%s", id, err, b)
		}
	}
}
