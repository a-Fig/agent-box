package boxd

import (
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

// A job belongs to the box it ran on by that box's UID: a box made seconds later under the same
// name doesn't hold it (the reaper would skip its scan or shorten its expiry for a job that isn't
// its own), while a job recorded before jobs had a UID still falls back to the time rule.
func TestJobHeldByUID(t *testing.T) {
	withUUID := func(in Instance, u string) Instance { in.Config["volatile.uuid"] = u; return in }
	first := withUUID(inst("w", "Running", "small", t0), "u1")
	repl := withUUID(inst("w", "Running", "small", t0.Add(40*time.Second)), "u2")
	ended := t0.Add(30 * time.Second)
	job := dash.Job{ID: "a", Box: "w", Machine: "pc", BoxUID: "u1", State: dash.JobDone, StartedAt: t0.Add(10 * time.Second), EndedAt: &ended}
	old := job
	old.ID, old.BoxUID = "b", "" // recorded before BoxUID: the time rule decides
	h, err := OpenHistory(t.TempDir(), func() time.Time { return t0 })
	if err != nil {
		t.Fatal(err)
	}
	for key, j := range map[string]dash.Job{"a": job, "b": old} {
		j.Key = key
		h.Record(record{Type: recJobEnd, At: ended, Job: &j})
	}

	if got := h.EndedOn(first); !got["w.a"] || !got["w.b"] {
		t.Errorf("first box holds %v", got)
	}
	if got := h.EndedOn(repl); got["w.a"] {
		t.Errorf("the replacement holds the first box's job: %v", got)
	}
	if j, ok := h.LastEnded(repl); ok && j.ID == "a" {
		t.Error("the replacement's last job is the first box's")
	}
	if j, ok := h.LastEnded(first); !ok || j.StartedAt.IsZero() {
		t.Error("the first box has no last job")
	}
}
