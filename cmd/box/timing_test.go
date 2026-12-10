package main

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/a-Fig/agent-box/internal/dash"
)

func metaB64(t *testing.T, m jobMeta) string {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// The timing line explains a run's time without counting a phase twice, and
// marks what wasn't measured (#255).
func TestTimingLine(t *testing.T) {
	newBox := metaB64(t, jobMeta{Setup: &dash.RunSetup{BoxMs: 31000, Box: "new", SyncMs: 9000}})
	reused := metaB64(t, jobMeta{Setup: &dash.RunSetup{BoxMs: 400, Box: "reused", SyncMs: 1200}})
	queued := metaB64(t, jobMeta{QueuedAt: "2026-12-10T05:00:00Z", StartedAt: "2026-12-10T05:02:30Z", Setup: &dash.RunSetup{BoxMs: 2000, Box: "ready", SyncMs: 1000}})
	for _, tc := range []struct {
		name, meta, times, want string
	}{
		{"a new box", newBox, "0 3000 44000", "took 1m27s: box 31s (new) · sync 12s · command 44s"},
		{"a reused box that waited for its checkout", reused, "5000 300 15000", "took 22s: box 0s (reused) · wait 5s · sync 2s · command 15s"},
		{"a queued run", queued, "0 1000 10000", "took 2m44s: queue 2m30s · box 2s (ready) · sync 2s · command 10s"},
		{"an older box with no .times", newBox, "", "took at least 31s: box 31s (new) · sync ? · command ?"},
		{"an older client with no setup", "", "0 3000 44000", "took at least 44s: box ? · sync ? · command 44s"},
		{"a .times that isn't three numbers", newBox, "1 2", "took at least 31s: box 31s (new) · sync ? · command ?"},
		{"nothing measured", "", "", ""},
	} {
		if got := timingLine(tc.meta, tc.times); got != tc.want {
			t.Errorf("%s: timingLine = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A run's result carries the timing line, from the setup box recorded in the
// .meta it pushed and the wrapper's .times (#255).
func TestRunResultCarriesTheTimingLine(t *testing.T) {
	e := newPushEnv(t, &fakePC{t: t, log: "ok\n", exit: "0\n", times: "0 1000 4000"}, "thread-1")
	text, st := e.run(t, "go test ./...")
	timing, _ := st["timing"].(string)
	if !strings.HasPrefix(timing, "took ") || !strings.Contains(timing, "command 4s") || !strings.Contains(timing, "box ") || strings.Contains(timing, "?") || !strings.Contains(text, timing) {
		t.Fatalf("timing = %q\n%s", timing, text)
	}
	var meta jobMeta
	for target, m := range e.f.files {
		if strings.HasSuffix(target, ".meta") {
			json.Unmarshal([]byte(m), &meta)
		}
	}
	if meta.Setup == nil || meta.Setup.Box == "" {
		t.Fatalf("pushed meta = %+v", meta)
	}
	// It is kept with the recorded end, so box_job gives it after the box is gone.
	if end, ok := e.a.recordedEnd(st["job"].(string)); !ok || end.Timing != timing {
		t.Errorf("recorded end timing = %q, want %q", end.Timing, timing)
	}
}
