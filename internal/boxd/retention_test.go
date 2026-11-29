package boxd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

func TestHistoryDaysSetting(t *testing.T) {
	for v, want := range map[string]int{"": 180, "30": 30, "365": 365, "45": 365, "0": 365, "-1": 365, "x": 365} {
		if got := historyDays(map[string]string{historyDaysKey: v}); got != want {
			t.Errorf("%q keeps %d days, want %d", v, got, want)
		}
	}

	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	if d := r.w.State().Machines[0].HistoryDays; d != 180 {
		t.Fatalf("unset reads %d", d)
	}
	ran := len(r.f.cli)
	if code, b := r.post("/api/machine/history", `{"days":7}`); code != 400 || len(r.f.cli) != ran {
		t.Fatalf("7 days: %d %s", code, b)
	}
	code, b := r.post("/api/machine/history", `{"days":365}`)
	var m dash.Machine
	json.Unmarshal(b, &m)
	if code != 200 || m.HistoryDays != 365 {
		t.Fatalf("365 days: %d %s", code, b)
	}
	if last := r.f.cli[len(r.f.cli)-1]; last != "project set agents "+historyDaysKey+"=365" {
		t.Fatalf("365 days ran %s", last)
	}
	if code, b := r.post("/api/machine/history", `{"days":180}`); code != 200 {
		t.Fatalf("180 days: %d %s", code, b)
	}
	if last := r.f.cli[len(r.f.cli)-1]; last != "project unset agents "+historyDaysKey {
		t.Fatalf("180 days ran %s", last)
	}
}

// A restart mustn't prune to the default before it has read a longer setting. A shorter one
// deletes the files and the jobs, and a box that still has an old job's files doesn't bring it
// back, even after another restart.
func TestPruneWaitsForTheSettingAndStaysPruned(t *testing.T) {
	dir := t.TempDir()
	c := &clock{t: t0}
	old := t0.Add(-200 * 24 * time.Hour)
	name := "widget." + old.Format("20060102-150405") + "-ab12"
	key := dash.JobKey("widget", name[len("widget."):], old)
	f := &fakeIncus{
		ins:  []Instance{inst("widget", "Running", "medium", old.Add(-time.Hour))},
		cfg:  map[string]string{historyDaysKey: "365"},
		jobs: map[string][]fakeJob{"widget": {{name: name, state: "done", exit: "0", meta: metaJSON, endedAt: old.Add(time.Minute).Unix()}}},
	}
	ctx := context.Background()
	file := filepath.Join(dir, "events-"+old.Format("2006-01-02")+".jsonl")
	// One pass of Run's loop.
	pass := func(w *Watcher) {
		t.Helper()
		w.Poll(ctx)
		if w.Hist.takePruneDue() {
			if err := w.Hist.Prune(); err != nil {
				t.Fatal(err)
			}
		}
	}
	has := func(w *Watcher) bool {
		_, ok := w.Hist.Job(key)
		_, err := os.Stat(file)
		if ok != (err == nil) {
			t.Fatalf("job kept: %v, its file: %v", ok, err)
		}
		return ok
	}

	pass(newWatcher(t, dir, f, c)) // records it
	w := newWatcher(t, dir, f, c)  // a restart
	f.set(func() { f.err = os.ErrDeadlineExceeded })
	pass(w) // Incus isn't up yet
	if err := w.Hist.Prune(); err != nil || !has(w) {
		t.Fatalf("pruned before the setting was read (%v)", err)
	}
	f.set(func() { f.err = nil })
	pass(w)
	if !has(w) {
		t.Fatal("pruned at 365 days")
	}
	f.set(func() { f.cfg = map[string]string{historyDaysKey: "30"} })
	pass(w)
	if has(w) {
		t.Fatal("kept at 30 days")
	}
	c.add(3 * time.Second)
	pass(w)
	if has(w) {
		t.Fatal("the next scan brought it back")
	}
	w = newWatcher(t, dir, f, c)
	pass(w)
	if has(w) {
		t.Fatal("a scan after a restart brought it back")
	}
}

// Box data that covers the range, or none at all, needs no note.
func TestBoxTimeSinceOnlyForPartOfTheRange(t *testing.T) {
	h, err := OpenHistory(t.TempDir(), func() time.Time { return t0 })
	if err != nil {
		t.Fatal(err)
	}
	// Written before the first Range, which caches the days before today.
	start, _, _, _ := dash.Window(dash.RangeDay, t0)
	h.Samples([]sample{{At: start.Add(time.Minute), Kind: "use", Use: &boxUse{Size: "small", Idle: 60}}})
	if r := h.Range(dash.RangeDay, Live{}); r.BoxTimeSince != nil || r.BoxTime["small"].Idle != 60 {
		t.Fatalf("from the start: %+v since %v", r.BoxTime, r.BoxTimeSince)
	}
	none, err := OpenHistory(t.TempDir(), func() time.Time { return t0 })
	if err != nil {
		t.Fatal(err)
	}
	if r := none.Range(dash.RangeDay, Live{}); r.BoxTimeSince != nil {
		t.Fatalf("no data: since %v", r.BoxTimeSince)
	}
}

func TestBoxTimeFromSamples(t *testing.T) {
	dir := t.TempDir()
	now := t0
	h, err := OpenHistory(dir, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	minute := func(at time.Time, queued int, uses ...boxUse) {
		ss := []sample{{At: at, Kind: "machine", MemUsed: 1 << 30, Queued: queued}}
		for _, u := range uses {
			ss = append(ss, sample{At: at, Kind: "use", Use: &u})
		}
		if err := h.Samples(ss); err != nil {
			t.Fatal(err)
		}
	}
	minute(t0.Add(-30*time.Hour), 1, boxUse{Size: "small", Idle: 60}) // out of the day's range
	minute(t0.Add(-20*time.Hour), 0, boxUse{Size: "medium", Idle: 60})
	minute(t0.Add(-10*time.Minute), 2, boxUse{Size: "medium", Idle: 20, Stopped: 10, Working: 30}, boxUse{Size: "large", Frozen: 60})
	minute(t0.Add(-9*time.Minute), 0, boxUse{Size: "medium", Idle: 40, Low: 20})
	for range 2 { // the second time, yesterday's samples come from the cache
		r := h.Range(dash.RangeDay, Live{})
		if len(r.BoxTime) != 2 || r.BoxTime["medium"] != (dash.BoxTime{Working: 30, Low: 20, Idle: 120, Stopped: 10, WhileQueued: 30}) ||
			r.BoxTime["large"] != (dash.BoxTime{Frozen: 60}) {
			t.Fatalf("box time: %+v", r.BoxTime)
		}
		if want := t0.Add(-20 * time.Hour); r.BoxTimeSince == nil || !r.BoxTimeSince.Equal(want) {
			t.Fatalf("box time since %v, want %v", r.BoxTimeSince, want)
		}
		if b := r.Buckets[len(r.Buckets)-2]; b.MemSamples != 2 || b.MemUsed != 1<<30 {
			t.Fatalf("memory: %+v", b)
		}
	}
}
