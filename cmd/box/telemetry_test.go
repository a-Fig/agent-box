package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/mode"
)

func TestTelemetryRecordReadPruneAndOptOut(t *testing.T) {
	now := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "jobs")
	a := &App{
		StateDir: dir,
		Now:      func() time.Time { return now },
		Rand:     func() string { return "abcd" },
		Client:   clientInfo{Name: "claude-code"},
		Thread:   "thread-1",
		Getenv:   func(string) string { return "" },
	}

	// Seed an old file (>30d) and a recent file (<30d) plus a corrupt line.
	tdir := a.telemetryDir()
	if err := os.MkdirAll(tdir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(tdir, "events-2026-11-01.jsonl")
	if err := os.WriteFile(oldPath, []byte(`{"v":1,"at":"2026-11-01T00:00:00Z","type":"tool"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	todayPath := filepath.Join(tdir, "events-2027-01-15.jsonl")
	if err := os.WriteFile(todayPath, []byte("not-json\n{\"v\":99,\"at\":\"2027-01-15T10:00:00Z\",\"type\":\"tool\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	a.recordTelemetry(telemetryEvent{
		Type:      evTool,
		AttemptID: "att-1",
		Tool: &toolTelemetry{
			Name:    "box_run",
			DurMs:   250,
			ErrKind: "TOKEN=ghp_123456789012345678901234567890123456",
		},
	})

	// Old file should have been pruned.
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("old telemetry file was not pruned: err=%v", err)
	}

	evs, err := readTelemetry(tdir, now.Add(-24*time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatalf("readTelemetry: %v", err)
	}
	if len(evs) != 1 {
		t.Fatalf("got %d events, want 1", len(evs))
	}
	if evs[0].Client != "claude-code" || evs[0].Session != "thread-1" || evs[0].AttemptID != "att-1" {
		t.Fatalf("unexpected envelope: %+v", evs[0])
	}
	if strings.Contains(evs[0].Tool.ErrKind, "ghp_") {
		t.Fatalf("secret was not masked: %q", evs[0].Tool.ErrKind)
	}

	// Opt-out via BOX_TELEMETRY=0 skips writes and attempt ID generation.
	a.Getenv = func(k string) string {
		if k == "BOX_TELEMETRY" {
			return "0"
		}
		return ""
	}
	if id := a.newAttemptID(); id != "" {
		t.Fatalf("newAttemptID with BOX_TELEMETRY=0 = %q, want empty", id)
	}
	a.recordTelemetry(telemetryEvent{Type: evTool, Tool: &toolTelemetry{Name: "box_status"}})
	evs, _ = readTelemetry(tdir, now.Add(-24*time.Hour), now.Add(time.Hour))
	if len(evs) != 1 {
		t.Fatalf("opt-out wrote event: got %d, want 1", len(evs))
	}
}

func TestTelemetrySanitizesUnvalidatedMCPInputsAndDedupsDelivery(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	stateDir := filepath.Join(t.TempDir(), "jobs")
	a := &App{
		Remote:   "pc",
		Project:  "agents",
		StateDir: stateDir,
		Now:      func() time.Time { return now },
		Client:   clientInfo{Name: "claude-code"},
		Thread:   "t-sec",
		Getenv:   func(string) string { return "" },
		Out:      &bytes.Buffer{},
		Err:      &bytes.Buffer{},
	}

	// Unknown tool name and raw local path in size/id must never reach JSONL verbatim.
	unknownTool, _ := json.Marshal(map[string]any{
		"name":      `C:\Users\alice\secret-tool`,
		"arguments": map[string]any{},
	})
	callTool(context.Background(), a, unknownTool, func(jobNotice) {})

	badSize, _ := json.Marshal(map[string]any{
		"name":      "box_run",
		"arguments": map[string]any{"dir": "/repo", "command": "true", "reason": "short", "size": "/home/alice/private"},
	})
	callTool(context.Background(), a, badSize, func(jobNotice) {})

	badCancel, _ := json.Marshal(map[string]any{
		"name":      "box_cancel",
		"arguments": map[string]any{"id": "../../etc/passwd"},
	})
	callTool(context.Background(), a, badCancel, func(jobNotice) {})

	// Delivery deduplication: two deliveries for the same job (including via a moved ticket ID
	// and bare vs qualified ID on the default host) record only once.
	ticket := "repo.20270115-120000-1111"
	realJob := "repo.20270115-120010-2222"
	qualReal, err := qualifyJobID(fleetHost{Remote: "pc", Project: "agents"}, realJob)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = writeJSON(a.statePath(ticket, ".json"), jobRecord{Job: ticket, Moved: realJob, AttemptID: "att-1"})
	a.recordDelivery("att-1", qualReal.ID, now.Add(-2*time.Second), deliveryTelemetry{Method: "inline", State: stateDone, ExitCode: telemetryIntPtr(0)})
	a.recordDelivery("att-1", realJob, now.Add(-2*time.Second), deliveryTelemetry{Method: "box_job", State: stateDone, ExitCode: telemetryIntPtr(0)})
	a.recordDelivery("att-1", ticket, now.Add(-2*time.Second), deliveryTelemetry{Method: "push", State: stateDone, ExitCode: telemetryIntPtr(0)})

	// An inline delivery does NOT count as a post-push reread, while a push delivery does.
	if a.wasPushedOrHeld(realJob) || a.wasPushedOrHeld(qualReal.ID) {
		t.Errorf("inline delivery counted as post-push reread")
	}
	pushedJob := "repo.20270115-120020-3333"
	a.recordDelivery("att-2", pushedJob, now.Add(-2*time.Second), deliveryTelemetry{Method: "push", State: stateDone, ExitCode: telemetryIntPtr(0)})
	if !a.wasPushedOrHeld(pushedJob) {
		t.Errorf("push delivery did not count as post-push reread")
	}

	// Fleet retry trace: earlier provisional refusal is cleared when final result succeeds.
	trace := newRunTrace("att-retry", now)
	trace.setup.FailPhase = "route"
	trace.setup.Why = refusedMyPC
	trace.setup.Fallbacks = 1
	a.finishRunTrace(trace, RunOpts{Cmd: []string{"go test ./..."}}, JobResult{Job: realJob, State: stateDone, Code: 0}, nil)

	evs, err := readTelemetry(a.telemetryDir(), now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var toolEvs, delivEvs, setupEvs []telemetryEvent
	for _, ev := range evs {
		switch ev.Type {
		case evTool:
			toolEvs = append(toolEvs, ev)
		case evDelivery:
			delivEvs = append(delivEvs, ev)
		case evRunSetup:
			setupEvs = append(setupEvs, ev)
		}
	}
	if len(toolEvs) != 3 {
		t.Fatalf("got %d tool events, want 3", len(toolEvs))
	}
	if toolEvs[0].Tool.Name != "unknown" {
		t.Errorf("unknown tool logged as %q, want unknown", toolEvs[0].Tool.Name)
	}
	if toolEvs[1].Tool.Size != "invalid" {
		t.Errorf("invalid size logged as %q, want invalid", toolEvs[1].Tool.Size)
	}
	if toolEvs[2].Job != "" {
		t.Errorf("invalid cancel job logged as %q, want empty", toolEvs[2].Job)
	}
	if len(delivEvs) != 2 || delivEvs[0].Delivery.Method != "inline" || delivEvs[0].Job != qualReal.ID || delivEvs[1].Delivery.Method != "push" {
		t.Fatalf("got %d delivery events %+v, want [inline %s, push %s]", len(delivEvs), delivEvs, qualReal.ID, pushedJob)
	}
	if len(setupEvs) != 1 || setupEvs[0].Setup.Outcome != "started" || setupEvs[0].Setup.FailPhase != "" || setupEvs[0].Setup.Why != "" || setupEvs[0].Setup.Fallbacks != 1 {
		t.Fatalf("retry setup event = %+v, want started with fallbacks=1 and cleared failPhase/why", setupEvs)
	}
}

func TestDeliveryClaimsSurviveOldMarkersAndHostChanges(t *testing.T) {
	now := time.Date(2027, 1, 15, 12, 0, 30, 0, time.UTC)
	a := &App{
		Remote:   "pc",
		Project:  "agents",
		StateDir: filepath.Join(t.TempDir(), "jobs"),
		Now:      func() time.Time { return now },
		Getenv:   func(string) string { return "" },
	}
	if err := os.MkdirAll(a.StateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	d := deliveryTelemetry{Method: "box_job", State: stateDone}

	// Pushed before telemetry existed: a read claims the delivery, and later
	// reads are still re-reads of a push.
	pushed := "repo.20270115-120000-1111"
	a.markNotified(pushed, "watcher")
	for range 2 {
		if !a.wasPushedOrHeld(pushed) {
			t.Error("a read of a pushed job isn't counted as a re-read")
		}
		a.recordDelivery("", pushed, time.Time{}, d)
	}

	// The default host changed after the job started: its bare ID still means
	// the host saved with it.
	bare := "repo.20270115-120010-2222"
	old := fleetHost{Remote: "old", Project: "agents"}
	if err := writeJSON(a.statePath(bare, ".json"), jobRecord{Job: bare, Host: &old}); err != nil {
		t.Fatal(err)
	}
	qual, err := qualifyJobID(old, bare)
	if err != nil {
		t.Fatal(err)
	}
	_, bareKey, _ := a.canonicalDeliveryKey(bare)
	_, qualKey, _ := a.canonicalDeliveryKey(qual.ID)
	if bareKey != qualKey {
		t.Errorf("bare key %q, qualified key %q: want the same", bareKey, qualKey)
	}

	// The saved end time is used as is, even for a job under a second long.
	quick := "repo.20270115-120020-3333"
	ended := time.Date(2027, 1, 15, 12, 0, 20, 400e6, time.UTC)
	if err := writeJSON(a.statePath(quick, ".result"), jobEnd{Completion: completionExited, EndedAt: &ended, Locator: &fleetHost{Remote: "pc", Project: "agents"}}); err != nil {
		t.Fatal(err)
	}
	id, _ := parseJobID(quick)
	if end, ok := a.endedElsewhere(context.Background(), id); !ok || !end.endedAt.Equal(ended) {
		t.Errorf("endedElsewhere = (%v, %v), want %v", end.endedAt, ok, ended)
	}
}

func TestStatsQueuedStartAndHookBatchingCountsOnce(t *testing.T) {
	now := time.Date(2027, 1, 15, 18, 0, 0, 0, time.UTC)
	events := []telemetryEvent{
		{
			At: now.Add(-10 * time.Minute), Type: evRunSetup, AttemptID: "a-q", Job: "alpha.20270115-175000-0001",
			Setup: &setupTelemetry{Repo: "alpha", BoxMode: "queued", SnapshotMs: 500, BundleBytes: 10 << 20, Outcome: "queued", Why: "full"},
		},
		{
			At: now.Add(-9 * time.Minute), Type: evRunSetup, AttemptID: "a-q", Job: "alpha.20270115-175100-0002",
			Setup: &setupTelemetry{Repo: "alpha", Host: "pc", HostKind: "incus", BoxMode: "new", QueuedStart: true, IncCheckMs: 100, UploadMs: 300, BundleBytes: 10 << 20, SentBytes: 1 << 20, IncHit: true, Outcome: "started"},
		},
		{
			At: now.Add(-8 * time.Minute), Type: evDelivery, Job: "alpha.20270115-175100-0002",
			Delivery: &deliveryTelemetry{Method: "push", State: stateDone, Batched: 2},
		},
		{
			At: now.Add(-8 * time.Minute), Type: evDelivery, Job: "alpha.20270115-175100-0003",
			Delivery: &deliveryTelemetry{Method: "push", State: stateDone, Batched: 0},
		},
		{
			At: now.Add(-8 * time.Minute), Type: evDelivery, Job: "alpha.20270115-175100-0004",
			Delivery: &deliveryTelemetry{Method: "push", State: stateDone, Batched: 0},
		},
	}
	st := buildStats(events, 7, "", now.Add(-time.Hour), now)
	if st.Runs.Total != 1 || st.Runs.Queued != 1 || st.Runs.Started != 0 {
		t.Fatalf("queuedStart double-counted runs: %+v", st.Runs)
	}
	if st.Runs.BundleBytes != 10<<20 || st.Runs.SentBytes != 1<<20 || st.Runs.SavedBytes != 9<<20 || st.Runs.IncHits != 1 {
		t.Fatalf("unexpected bundle accounting: %+v", st.Runs)
	}
	if st.Delivery.BatchedTotal != 2 {
		t.Fatalf("BatchedTotal = %d, want 2", st.Delivery.BatchedTotal)
	}
}

func TestClassifyToolErrorAndPhases(t *testing.T) {
	cases := []struct {
		msg, state string
		isErr      bool
		want       string
	}{
		{"env API_TOKEN looks like a secret; boxes are shared", "", true, "secret_env"},
		{"reason is required: give reason one or two sentences", "", true, "validation"},
		{"dir and command are required", "", true, "validation"},
		{"refused: pc is in My PC mode; nothing started", stateRefused, false, "mypc"},
		{"the GPU boxes are in use (job foo)", stateRefused, false, "gpu_busy"},
		{"no room for a large box", stateRefused, false, "capacity"},
		{"no job repo.123 on box repo", "", true, "not_found"},
		{"context deadline exceeded", "", true, "timeout"},
		{"dial tcp: connection refused", "", true, "unreachable"},
		{"the job is lost: it stopped before it finished", "", true, "lost"},
		{"", statePaused, false, "paused"},
		{"ok", stateDone, false, ""},
	}
	for _, tc := range cases {
		if got := classifyToolError(tc.msg, tc.state, tc.isErr); got != tc.want {
			t.Errorf("classifyToolError(%q, %q, %v) = %q, want %q", tc.msg, tc.state, tc.isErr, got, tc.want)
		}
	}

	var d deliveryTelemetry
	fillDeliveryPhases(&d, "took 1m36s: queue 5s · box 31s (new) · wait 4s · sync 12s · command 44s")
	if d.QueueMs == nil || *d.QueueMs != 5000 || d.BoxMs == nil || *d.BoxMs != 31000 ||
		d.WaitMs == nil || *d.WaitMs != 4000 || d.SyncMs == nil || *d.SyncMs != 12000 ||
		d.CommandMs == nil || *d.CommandMs != 44000 {
		t.Fatalf("unexpected parsed phases: %+v", d)
	}

	var partial deliveryTelemetry
	fillDeliveryPhases(&partial, "took at least 10s: box ? · sync ? · command 10s")
	if partial.BoxMs != nil || partial.SyncMs != nil || partial.CommandMs == nil || *partial.CommandMs != 10000 {
		t.Fatalf("unexpected partial phases: %+v", partial)
	}
}

func TestMCPToolTelemetryAndAXSignals(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	stateDir := filepath.Join(t.TempDir(), "jobs")
	a := &App{
		Remote:   "pc",
		Project:  "agents",
		StateDir: stateDir,
		Now:      func() time.Time { return now },
		Rand:     func() string { return "1234" },
		Client:   clientInfo{Name: "claude-code"},
		Thread:   "t-ax",
		Getenv:   func(string) string { return "" },
		Out:      &bytes.Buffer{},
		Err:      &bytes.Buffer{},
	}

	// 1. Validation error on box_run records tool event with errKind=validation.
	params, _ := json.Marshal(map[string]any{
		"name":      "box_run",
		"arguments": map[string]any{"dir": "/repo", "command": "go test", "reason": "short"},
	})
	res := callTool(context.Background(), a, params, func(jobNotice) {})
	if isErr, _ := res["isError"].(bool); !isErr {
		t.Fatal("expected validation error")
	}

	// 2. Client-cancelled call records ClientCancelled=true and ErrKind=cancelled.
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(errClientCancelled)
	badParams, _ := json.Marshal(map[string]any{
		"name":      "box_tell",
		"arguments": map[string]any{"text": ""},
	})
	callTool(ctx, a, badParams, func(jobNotice) {})

	// 3. Seed an ended, unnotified job to trigger safetyNet on the next tool call.
	endedJob := "repo.20270115-135000-aaaa"
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(a.statePath(endedJob, ".json"), jobRecord{
		Job:       endedJob,
		Thread:    "t-ax",
		AttemptID: "att-old",
		Host:      &fleetHost{Remote: a.Remote, Project: a.Project},
	}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(a.statePath(endedJob, ".ended"), jobEnd{
		Code:    0,
		Locator: &fleetHost{Remote: a.Remote, Project: a.Project},
	}); err != nil {
		t.Fatal(err)
	}
	tellParams, _ := json.Marshal(map[string]any{
		"name":      "box_tell",
		"arguments": map[string]any{"text": ""},
	})
	callTool(context.Background(), a, tellParams, func(jobNotice) {})

	// 4. Seed a running watched job and a notified job to test RedundantPoll & PostPushReread.
	watchedJob := "repo.20270115-135500-bbbb"
	_ = writeJSON(a.statePath(watchedJob, ".json"), jobRecord{
		Job:       watchedJob,
		Thread:    "t-ax",
		AttemptID: "att-watch",
	})
	if _, err := a.acquireLease(context.Background(), watchedJob, ".watch", watchLease); err != nil {
		t.Fatal(err)
	}
	a.R = &fakePC{t: t}
	pollParams, _ := json.Marshal(map[string]any{
		"name":      "box_job",
		"arguments": map[string]any{"id": watchedJob, "wait": "0"},
	})
	callTool(context.Background(), a, pollParams, func(jobNotice) {})

	notifiedJob := "repo.20270115-135600-cccc"
	_ = writeJSON(a.statePath(notifiedJob, ".json"), jobRecord{
		Job:       notifiedJob,
		Thread:    "t-ax",
		AttemptID: "att-done",
	})
	a.markNotified(notifiedJob, "watcher")
	rereadParams, _ := json.Marshal(map[string]any{
		"name":      "box_job",
		"arguments": map[string]any{"id": notifiedJob, "wait": "0"},
	})
	callTool(context.Background(), a, rereadParams, func(jobNotice) {})

	evs, err := readTelemetry(a.telemetryDir(), now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var toolEvs []telemetryEvent
	for _, ev := range evs {
		if ev.Type == evTool {
			toolEvs = append(toolEvs, ev)
		}
	}
	if len(toolEvs) != 5 {
		t.Fatalf("got %d tool events, want 5: %+v", len(toolEvs), toolEvs)
	}
	if toolEvs[0].Tool.ErrKind != "validation" || !toolEvs[0].Tool.IsError {
		t.Errorf("ev[0] = %+v, want validation error", toolEvs[0].Tool)
	}
	if !toolEvs[1].Tool.ClientCancelled || toolEvs[1].Tool.ErrKind != "cancelled" {
		t.Errorf("ev[1] = %+v, want clientCancelled", toolEvs[1].Tool)
	}
	if !toolEvs[2].Tool.SafetyNet {
		t.Errorf("ev[2] = %+v, want safetyNet=true", toolEvs[2].Tool)
	}
	if !toolEvs[3].Tool.RedundantPoll || !toolEvs[3].Tool.WaitZero || toolEvs[3].AttemptID != "att-watch" {
		t.Errorf("ev[3] = %+v (attempt=%q), want redundantPoll+waitZero+att-watch", toolEvs[3].Tool, toolEvs[3].AttemptID)
	}
	if !toolEvs[4].Tool.PostPushReread || toolEvs[4].AttemptID != "att-done" {
		t.Errorf("ev[4] = %+v (attempt=%q), want postPushReread+att-done", toolEvs[4].Tool, toolEvs[4].AttemptID)
	}
}

func TestDeliveryTelemetryForPushAndHook(t *testing.T) {
	now := time.Date(2027, 1, 15, 15, 0, 0, 0, time.UTC)
	endedAt := now.Add(-12 * time.Second)
	stateDir := filepath.Join(t.TempDir(), "jobs")

	busyLeft := 2
	sendFails := 1
	pusher := &telemetryFakePusher{
		busy: func() (bool, error) {
			if busyLeft > 0 {
				busyLeft--
				return true, nil
			}
			return false, nil
		},
		send: func() error {
			if sendFails > 0 {
				sendFails--
				return errors.New("t3 restarting")
			}
			return nil
		},
	}

	a := &App{
		Remote:     "pc",
		Project:    "agents",
		StateDir:   stateDir,
		Now:        func() time.Time { return now },
		WatchPoll:  time.Millisecond,
		DeliverFor: time.Minute,
		Push:       pusher,
		Thread:     "t-deliv",
		Getenv:     func(string) string { return "" },
		Out:        &bytes.Buffer{},
		Err:        &bytes.Buffer{},
	}

	rec := jobRecord{
		Job:       "repo.20270115-145500-aaaa",
		Thread:    "t-deliv",
		AttemptID: "att-push",
		Reason:    "Run unit tests on box",
		Command:   "go test ./...",
	}
	end := jobEnd{
		Code:      0,
		Took:      45,
		Digest:    "PASS: 12 tests passed (go test)\n",
		Timing:    "took 50s: box 2s (reused) · sync 3s · command 45s",
		Tail:      "ok\n",
		AttemptID: "att-push",
		EndedAt:   &endedAt,
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(a.statePath(rec.Job, ".json"), rec); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(a.statePath(rec.Job, ".ended"), end); err != nil {
		t.Fatal(err)
	}

	if err := a.keepDelivering(context.Background(), rec, end); err != nil {
		t.Fatalf("keepDelivering: %v", err)
	}

	// Also exercise hook delivery.
	loc := &fleetHost{Remote: "pc", Project: "agents"}
	recHook := jobRecord{
		Job:       "repo.20270115-145600-bbbb",
		Host:      loc,
		Thread:    "t-deliv",
		AttemptID: "att-hook",
		Reason:    "Run vitest suite",
		Command:   "npx vitest run",
	}
	endHook := jobEnd{
		Code:      1,
		Took:      20,
		Digest:    "FAIL: 1 of 10 tests failed (vitest)\n",
		Tail:      "failed\n",
		AttemptID: "att-hook",
		EndedAt:   &endedAt,
		Locator:   loc,
	}
	_ = writeJSON(a.statePath(recHook.Job, ".json"), recHook)
	_ = writeJSON(a.statePath(recHook.Job, ".ended"), endHook)
	var hookOut bytes.Buffer
	a.Hook(strings.NewReader(`{"session_id":"s1"}`), &hookOut)
	if hookOut.Len() == 0 {
		t.Fatal("expected hook output")
	}

	evs, err := readTelemetry(a.telemetryDir(), now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var delivs []telemetryEvent
	for _, ev := range evs {
		if ev.Type == evDelivery {
			delivs = append(delivs, ev)
		}
	}
	if len(delivs) != 2 {
		t.Fatalf("got %d delivery events, want 2: %+v", len(delivs), delivs)
	}
	dPush := delivs[0].Delivery
	if delivs[0].AttemptID != "att-push" || dPush.Method != "push" || dPush.BusyPolls != 2 || dPush.SendRetries != 1 || dPush.EndedToDeliveredMs != 12000 || dPush.Digest != "pass" || dPush.CommandMs == nil || *dPush.CommandMs != 45000 {
		t.Fatalf("unexpected push delivery: attempt=%q %+v", delivs[0].AttemptID, dPush)
	}
	dHook := delivs[1].Delivery
	if delivs[1].AttemptID != "att-hook" || dHook.Method != "hook" || dHook.EndedToDeliveredMs != 12000 || dHook.Digest != "fail" {
		t.Fatalf("unexpected hook delivery: attempt=%q %+v", delivs[1].AttemptID, dHook)
	}
}

type telemetryFakePusher struct {
	busy func() (bool, error)
	send func() error
}

func (p *telemetryFakePusher) Busy(context.Context, string) (bool, error) { return p.busy() }
func (p *telemetryFakePusher) Send(context.Context, string, string) error { return p.send() }

func TestBoxStatsReportAndJSON(t *testing.T) {
	now := time.Date(2027, 1, 15, 18, 0, 0, 0, time.UTC)
	stateDir := filepath.Join(t.TempDir(), "jobs")
	var out, errb bytes.Buffer
	a := &App{
		StateDir: stateDir,
		Now:      func() time.Time { return now },
		Getenv:   func(string) string { return "" },
		Out:      &out,
		Err:      &errb,
	}

	// Empty state prints a clear message.
	if code := runStats(a, []string{"--days", "7"}); code != 0 {
		t.Fatalf("empty stats exit %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "No local telemetry events") {
		t.Fatalf("unexpected empty output:\n%s", out.String())
	}

	// Seed representative setup, tool, and delivery events across two repos.
	qMs, wMs, cMs := int64(4000), int64(2000), int64(30000)
	seed := []telemetryEvent{
		{
			At: now.Add(-2 * time.Hour), Type: evRunSetup, AttemptID: "a1", Job: "alpha.1", Client: "claude-code", Session: "s1",
			Setup: &setupTelemetry{
				Repo: "alpha", Kind: "go-test", Host: "pc", HostKind: "incus", Size: "medium", BoxMode: "reused",
				RouteMs: 120, SnapshotMs: 800, IncCheckMs: 150, UploadMs: 400, BoxMs: 900, TotalSetupMs: 2370,
				BundleBytes: 20 << 20, SentBytes: 2 << 20, IncHit: true, Outcome: "started",
			},
		},
		{
			At: now.Add(-90 * time.Minute), Type: evRunSetup, AttemptID: "a2", Job: "", Client: "claude-code", Session: "s1",
			Setup: &setupTelemetry{
				Repo: "beta", Kind: "vitest", Host: "pc", HostKind: "incus", Size: "large",
				RouteMs: 200, TotalSetupMs: 200, Outcome: "refused", FailPhase: "route", Why: "mypc", Fallbacks: 1,
			},
		},
		{
			At: now.Add(-80 * time.Minute), Type: evTool, AttemptID: "a1", Job: "alpha.1", Client: "claude-code", Session: "s1",
			Tool: &toolTelemetry{Name: "box_run", DurMs: 32000, RespBytes: 4096, State: stateDone, Digest: "pass"},
		},
		{
			At: now.Add(-70 * time.Minute), Type: evTool, AttemptID: "a1", Job: "alpha.1", Client: "claude-code", Session: "s1",
			Tool: &toolTelemetry{Name: "box_job", DurMs: 300, RespBytes: 1200, JobMode: "follow", RedundantPoll: true, PostPushReread: true, SafetyNet: true},
		},
		{
			At: now.Add(-60 * time.Minute), Type: evTool, Client: "codex", Session: "s2",
			Tool: &toolTelemetry{Name: "box_run", DurMs: 10, RespBytes: 200, IsError: true, ErrKind: "validation"},
		},
		{
			At: now.Add(-50 * time.Minute), Type: evTool, AttemptID: "a1", Job: "alpha.1", Client: "claude-code", Session: "s1",
			Tool: &toolTelemetry{Name: "box_job", DurMs: 180, RespBytes: 8192, JobMode: "page"},
		},
		{
			At: now.Add(-40 * time.Minute), Type: evDelivery, AttemptID: "a1", Job: "alpha.1", Client: "claude-code", Session: "s1",
			Delivery: &deliveryTelemetry{
				Host: "pc", HostKind: "incus", Method: "push", State: stateDone, ExitCode: telemetryIntPtr(0),
				EndedToDeliveredMs: 7500, BusyPolls: 3, SendRetries: 1, Batched: 1, Superseded: 1, Digest: "pass",
				QueueMs: &qMs, WaitMs: &wMs, CommandMs: &cMs,
			},
		},
	}
	for _, ev := range seed {
		a.recordTelemetry(ev)
	}

	out.Reset()
	if code := runStats(a, []string{"--days", "7"}); code != 0 {
		t.Fatalf("stats exit %d: %s", code, errb.String())
	}
	text := out.String()
	for _, want := range []string{
		"Local box stats (last 7d): 7 events across 2 sessions",
		"Runs & setup (2 attempts: 1 started, 0 queued, 1 refused, 0 errors, 1 host fallbacks)",
		"incremental hit 1/1 (100%)",
		"saved 18.0MiB",
		"refused:route (mypc)=1",
		"Agent experience (4 MCP calls, 1 errors / 25%)",
		"1 validation/secret errors · 1 redundant box_job polls · 1 post-push re-reads · 1 log pages · 1 safety-net fires",
		"Result delivery (1 results)",
		"Async ended->delivered (1): p50 7.5s · p90 7.5s",
		"3 busy-thread polls · 1 send retries · 1 batched · 1 superseded",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("stats output missing %q\nfull output:\n%s", want, text)
		}
	}

	// Repo filter + JSON output.
	out.Reset()
	if code := runStats(a, []string{"--days", "7", "--repo", "alpha", "--json"}); code != 0 {
		t.Fatalf("stats --json exit %d: %s", code, errb.String())
	}
	var got localStats
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	if got.Runs.Total != 1 || got.Runs.Started != 1 || got.AX.TotalCalls != 3 || got.Delivery.Total != 1 {
		t.Fatalf("unexpected repo-filtered stats: %+v", got)
	}

	// Invalid --days exits 2.
	errb.Reset()
	if code := runStats(a, []string{"--days", "0"}); code != 2 {
		t.Fatalf("invalid --days exit = %d, want 2", code)
	}
}

func TestRunSetupTelemetry(t *testing.T) {
	now := time.Date(2027, 1, 15, 19, 0, 0, 0, time.UTC)
	repoDir := newRepo(t)
	f := &fakePC{t: t, mode: "full", log: "ok\n", exit: "0"}
	a, _ := testApp(f)
	a.StateDir = filepath.Join(t.TempDir(), "jobs")
	a.Now = func() time.Time { return now }
	a.Getenv = func(string) string { return "" }

	r, err := a.Run(context.Background(), RunOpts{
		Dir:    repoDir,
		Cmd:    []string{"go test ./..."},
		Reason: "Verify setup telemetry recording",
	})
	if err != nil || r.State != stateDone || r.Code != 0 {
		t.Fatalf("Run = (%+v, %v), want done exit 0", r, err)
	}
	if r.attemptID == "" {
		t.Fatal("expected non-empty attemptID on JobResult")
	}

	// Refusal in My PC mode also emits a run.setup event.
	f.mode = "mypc"
	r2, err := a.Run(context.Background(), RunOpts{
		Dir:    repoDir,
		Cmd:    []string{"go test ./..."},
		Reason: "Verify refusal telemetry recording",
	})
	if err != nil || r2.Code != exitPaused {
		t.Fatalf("My PC Run = (%+v, %v), want exit 75", r2, err)
	}

	evs, err := readTelemetry(a.telemetryDir(), now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var setups []telemetryEvent
	for _, ev := range evs {
		if ev.Type == evRunSetup {
			setups = append(setups, ev)
		}
	}
	if len(setups) != 2 {
		t.Fatalf("got %d run.setup events, want 2: %+v", len(setups), setups)
	}
	s0 := setups[0].Setup
	if setups[0].AttemptID != r.attemptID || setups[0].Job != r.Job {
		t.Errorf("setup[0] ids = (%q, %q), want (%q, %q)", setups[0].AttemptID, setups[0].Job, r.attemptID, r.Job)
	}
	if s0.Outcome != "started" || s0.HostKind != "incus" || s0.BoxMode != "new" || s0.BundleBytes <= 0 || s0.SentBytes <= 0 {
		t.Errorf("unexpected setup[0]: %+v", s0)
	}
	s1 := setups[1].Setup
	if s1.Outcome != "refused" || s1.Why != refusedMyPC {
		t.Errorf("unexpected setup[1]: %+v", s1)
	}
}

// A refusal is recorded with its reason whoever turned the run away: the
// fleet manager's line gets here without routeRun refusing.
func TestRefusedRunTelemetrySaysWhy(t *testing.T) {
	a := &App{Err: io.Discard}
	o := RunOpts{trace: newRunTrace("a-1", time.Now())}
	refused := &fleetRefusal{pick: fleetPick{Action: pickRefuse, Why: refusedFull, Reason: "no room for a mini box"}}
	if _, err := a.refuseRun(context.Background(), o, mode.Size{}, jobMeta{}, refused); err != nil {
		t.Fatal(err)
	}
	if s := o.trace.setup; s.FailPhase != "route" || s.Why != refusedFull {
		t.Errorf("fail phase %q, why %q", s.FailPhase, s.Why)
	}
}

// A push from before telemetry left only .notified: reading its job again is a
// re-read, not a new delivery that took all the time since the push.
func TestReadAfterOldPushIsNoDelivery(t *testing.T) {
	const pushed, unread = "agent-box.20261123-110000-0001", "agent-box.20261123-110000-0002"
	const ticket, started = "agent-box.20261123-110000-0003", "agent-box.20261123-110000-0004"
	f := &fakePC{t: t, insts: []instance{{Name: "agent-box", Status: "Running"}}, log: "ok\n", exit: "0\n"}
	a, _ := testApp(f)
	a.StateDir = filepath.Join(t.TempDir(), "jobs")
	a.Getenv = func(string) string { return "" }
	if err := os.MkdirAll(a.StateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	a.markNotified(pushed, "watcher")
	// A queued run that started, read by the ID it waited under.
	for _, rec := range []jobRecord{{Job: ticket, Moved: started}, {Job: started}} {
		if err := writeJSON(a.statePath(rec.Job, ".json"), rec); err != nil {
			t.Fatal(err)
		}
	}
	a.markNotified(ticket, "moved")
	for _, id := range []string{pushed, pushed, unread, ticket} {
		if _, st := (pushEnv{a: a}).call(t, "box_job", map[string]any{"id": id}); st["state"] != stateDone {
			t.Fatalf("box_job %s = %v", id, st)
		}
	}
	evs, err := readTelemetry(a.telemetryDir(), a.Now().Add(-time.Hour), a.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var delivered []string
	rereads := 0
	for _, ev := range evs {
		if ev.Type == evDelivery {
			delivered = append(delivered, ev.Job)
		}
		if ev.Type == evTool && ev.Tool.PostPushReread {
			rereads++
		}
	}
	if len(delivered) != 2 || !strings.Contains(delivered[0], unread) || !strings.Contains(delivered[1], started) {
		t.Errorf("deliveries = %v, want %s and %s", delivered, unread, started)
	}
	if rereads != 2 {
		t.Errorf("%d re-reads, want 2", rereads)
	}
}

// Losing the host while following a job doesn't make its start a failure.
func TestFollowErrorStillCountsAsStarted(t *testing.T) {
	a := &App{StateDir: filepath.Join(t.TempDir(), "jobs"), Getenv: func(string) string { return "" }}
	began := time.Now()
	for _, accepted := range []bool{true, false} {
		trace := newRunTrace("a-1", began)
		if accepted {
			trace.markSetupDone(began.Add(time.Second))
		}
		a.finishRunTrace(trace, RunOpts{}, JobResult{}, errors.New("connection reset"))
	}
	evs, err := readTelemetry(a.telemetryDir(), began.Add(-time.Hour), began.Add(time.Hour))
	if err != nil || len(evs) != 2 {
		t.Fatalf("events = %+v, %v", evs, err)
	}
	if got := evs[0].Setup.Outcome + " " + evs[1].Setup.Outcome; got != "started error" {
		t.Errorf("outcomes = %q, want \"started error\"", got)
	}
}
