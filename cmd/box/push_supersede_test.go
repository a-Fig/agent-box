package main

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
)

// The reruns from #506: three runs of one measurement, none cancelled.
const (
	runA = "repo.20261210-060008-2bf3"
	runB = "repo.20261210-060103-a9fc"
	runC = "repo.20261210-060152-49fd"
)

func saveRun(t *testing.T, a *App, job, command string) jobRecord {
	t.Helper()
	rec := jobRecord{Job: job, Thread: "thread-1", Command: command, Worktree: "/w/repo", Reason: "Measure the sync."}
	if err := writeJSON(a.statePath(job, ".json"), rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

func endRun(t *testing.T, a *App, job string, code int) jobEnd {
	t.Helper()
	end := jobEnd{Code: code, Tail: "measured\n", Locator: here(a)}
	if err := writeJSON(a.statePath(job, ".ended"), end); err != nil {
		t.Fatal(err)
	}
	return end
}

func TestRerunFoldsTheEarlierEndIntoTheNewerPush(t *testing.T) {
	e := newPushEnv(t, &fakePC{t: t}, "thread-1")
	ctx := context.Background()
	a := saveRun(t, e.a, runA, "./measure.sh")
	b := saveRun(t, e.a, runB, "./measure.sh")
	other := saveRun(t, e.a, "repo.20261210-060200-0d0d", "go test ./...")
	e.a.supersede(b) // B was started while A ran: A points at B
	c := saveRun(t, e.a, runC, "./measure.sh")
	e.a.supersede(c) // then C: every owed run points at C
	for _, job := range []string{runA, runB} {
		if got := e.a.supersededBy(job); got != runC {
			t.Fatalf("%s superseded by %q, want %s", job, got, runC)
		}
	}
	if e.a.exists(other.Job, ".superseded") {
		t.Fatal("another command's run was superseded")
	}

	if err := e.a.deliver(ctx, a, endRun(t, e.a, runA, 1)); err != nil || e.push.count() != 0 || e.a.exists(runA, ".notified") {
		t.Fatalf("a superseded end was pushed or dropped: %v, %d", err, e.push.count())
	}
	if line := e.a.safetyNet(""); strings.Contains(line, runA) {
		t.Errorf("the safety net offered a superseded end: %q", line)
	}
	if err := e.a.deliver(ctx, other, endRun(t, e.a, other.Job, 0)); err != nil || e.push.count() != 1 {
		t.Fatalf("another command's end wasn't pushed: %v, %d", err, e.push.count())
	}

	if err := e.a.deliver(ctx, c, endRun(t, e.a, runC, 0)); err != nil || e.push.count() != 2 {
		t.Fatalf("the newest run wasn't pushed: %v, %d", err, e.push.count())
	}
	msg := e.push.sent[1].msg
	t.Log("\n" + msg)
	for _, want := range []string{
		"(also ended: " + runA + " exit 1, superseded by " + runC + ")",
		"(also: " + runB + ", an earlier run of this command, hasn't ended; its end won't be pushed)",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("the push lacks %q:\n%s", want, msg)
		}
	}
	if got := e.a.notifiedBy(runA); got != "superseded by "+runC {
		t.Errorf("A's .notified = %q", got)
	}
	if e.a.exists(runB, ".notified") {
		t.Fatal("a still-running run was marked delivered before it ended")
	}

	// B ends after C's push: it is marked delivered without a turn.
	if err := e.a.deliver(ctx, b, endRun(t, e.a, runB, 0)); err != nil || e.push.count() != 2 {
		t.Fatalf("B's end was pushed after C's push told it: %v, %d", err, e.push.count())
	}
	if got := e.a.notifiedBy(runB); got != "superseded by "+runC {
		t.Errorf("B's .notified = %q", got)
	}
}

// Only the newer run's own push or hook message tells the earlier end. When
// anything else ends the newer push (a cancel, a box_job read, its record
// gone), the earlier end is pushed as before.
func TestEarlierEndPushesWhenTheRerunDoesntTellIt(t *testing.T) {
	for _, who := range []string{"cancel", "box_job", "box_job in thread thread-2", "no record"} {
		e := newPushEnv(t, &fakePC{t: t}, "thread-1")
		a := saveRun(t, e.a, runA, "./measure.sh")
		e.a.supersede(saveRun(t, e.a, runB, "./measure.sh"))
		if who == "no record" {
			os.Remove(e.a.statePath(runB, ".json"))
		} else {
			e.a.markNotified(runB, who)
		}
		if err := e.a.deliver(context.Background(), a, endRun(t, e.a, runA, 1)); err != nil || e.push.count() != 1 {
			t.Fatalf("%s: the earlier end wasn't pushed: %v, %d", who, err, e.push.count())
		}
		if strings.Contains(e.push.sent[0].msg, "superseded") {
			t.Errorf("%s: the push names the rerun:\n%s", who, e.push.sent[0].msg)
		}
	}
}

// A run with other env or on the GPU isn't a rerun.
func TestOtherEnvIsNotARerun(t *testing.T) {
	e := newPushEnv(t, &fakePC{t: t}, "thread-1")
	saveRun(t, e.a, runA, "go test ./...")
	b := jobRecord{Job: runB, Thread: "thread-1", Command: "go test ./...", Worktree: "/w/repo", Env: envKey(map[string]string{"GOARCH": "386"})}
	e.a.supersede(b)
	b.Env, b.GPU = "", true
	e.a.supersede(b)
	if e.a.exists(runA, ".superseded") {
		t.Fatal("a run with other env or on the GPU superseded an earlier one")
	}
	if envKey(map[string]string{"A": "1", "B": "2"}) != envKey(map[string]string{"B": "2", "A": "1"}) || envKey(map[string]string{"A": "1"}) == envKey(map[string]string{"A": "2"}) {
		t.Fatal("envKey isn't a function of the env")
	}
}

// The hook tells the newer end with the earlier one folded in, and marks both.
func TestHookFoldsTheEarlierEnd(t *testing.T) {
	e := newPushEnv(t, &fakePC{t: t}, "thread-1")
	saveRun(t, e.a, runA, "./measure.sh")
	e.a.supersede(saveRun(t, e.a, runB, "./measure.sh"))
	endRun(t, e.a, runA, 1)
	endRun(t, e.a, runB, 0)
	var out bytes.Buffer
	e.a.Hook(strings.NewReader(`{"session_id":"s"}`), &out)
	if strings.Contains(out.String(), "box: job "+runA) || !strings.Contains(out.String(), "box: job "+runB) ||
		!strings.Contains(out.String(), "(also ended: "+runA+" exit 1, superseded by "+runB+")") {
		t.Fatalf("hook output:\n%s", out.String())
	}
	for _, job := range []string{runA, runB} {
		if !e.a.exists(job, ".notified") {
			t.Errorf("%s wasn't marked delivered", job)
		}
	}
	if _, err := os.Stat(e.a.statePath(runA, ".superseded")); err != nil {
		t.Errorf("the .superseded file: %v", err)
	}
}
