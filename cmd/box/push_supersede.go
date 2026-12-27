package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"slices"
	"strings"
)

// Superseding (#516): an agent that reruns a command without cancelling the
// earlier run, after fixing a script, say, used to get the earlier run's end
// as a turn of its own, spent saying "stale". Now a pushed box_run marks each
// earlier job of the same thread, T3 profile, worktree, command, env and GPU
// whose end is still owed with <job>.superseded, holding the new job. Its
// watcher still records the end, but the newer job's push tells it in one
// line, and marks it delivered. A chain (A, then B, then C) points every owed
// job at C. Only the newer job's own push, hook message or held call (hold.go)
// carries that line, so anything else that ends its push (a cancel, a box_job read)
// releases the earlier end, to be pushed as before: a duplicate at worst. An
// earlier run whose own call is still held isn't marked: that call tells it.

// envKey is a hash of a run's env, so the record keeps no values.
func envKey(env map[string]string) string {
	if len(env) == 0 {
		return ""
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	h := sha256.New()
	for _, k := range keys {
		fmt.Fprintf(h, "%s=%s\x00", k, env[k])
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// supersede marks the owed earlier runs of rec's command as superseded by
// rec's job. A failure to mark one only costs a turn, so it is dropped.
func (a *App) supersede(rec jobRecord) {
	if rec.Thread == "" || rec.Command == "" || a.StateDir == "" {
		return // without a command, nothing says it is a rerun
	}
	ents, err := os.ReadDir(a.StateDir)
	if err != nil {
		return
	}
	done := notifiedJobs(ents)
	for _, e := range ents {
		job, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() || job == rec.Job || done[job] {
			continue
		}
		if _, err := parseJobID(job); err != nil {
			continue
		}
		old, err := a.readWatchRecord(job)
		if err != nil || old.Thread != rec.Thread || old.T3BaseDir != rec.T3BaseDir ||
			old.Worktree != rec.Worktree || old.Command != rec.Command || old.Env != rec.Env || old.GPU != rec.GPU ||
			a.exists(job, ".notified") || a.attached(job) {
			continue
		}
		writeFile(a.statePath(job, ".superseded"), []byte(rec.Job))
	}
}

// supersededBy is the newer job whose push tells job's end, or "" if none
// does: its record is gone (its watcher never started, or it was pruned), or
// it reached the agent some way that doesn't carry the line (#516 review).
func (a *App) supersededBy(job string) string {
	if a.StateDir == "" {
		return ""
	}
	b, err := os.ReadFile(a.statePath(job, ".superseded"))
	if err != nil {
		return ""
	}
	newer := strings.TrimSpace(string(b))
	if next := a.movedTo(newer); next != "" {
		newer = next
	}
	if newer == "" || !a.exists(newer, ".json") {
		return ""
	}
	switch a.notifiedBy(newer) {
	case "", "watcher", "hook", "box_run":
		return newer
	}
	return ""
}

// heldBySupersede says whether job's end is left to a newer job's push. An
// end that comes after that push has gone, which named the job as not ended,
// is marked delivered without a turn.
func (a *App) heldBySupersede(job string) bool {
	newer := a.supersededBy(job)
	if newer == "" {
		return false
	}
	if a.exists(newer, ".notified") && a.exists(job, ".ended") {
		a.claimBy(job, ".notified", "superseded by "+newer)
	}
	return true
}

// pushMessage is what the agent is told of rec's end, with a line for each
// earlier run it supersedes. folded are the ones that ended, which the caller
// marks delivered once the message reaches the agent; one still running is
// named, and marked quietly when it ends (heldBySupersede).
func (a *App) pushMessage(rec jobRecord, end jobEnd) (msg string, folded []string) {
	lines, folded := a.earlierRuns(rec.Job)
	if hint := a.tellHint(tellByMCP); hint != "" && (end.Lost || end.Dropped) {
		lines = append(lines, hint)
	}
	return strings.Join(append([]string{endMessage(rec, a.withPauses(rec.Job, end))}, lines...), "\n"), folded
}

// earlierRuns is pushMessage's line for each earlier run newest supersedes.
func (a *App) earlierRuns(newest string) (lines, folded []string) {
	ents, err := os.ReadDir(a.StateDir)
	if err != nil {
		return nil, nil
	}
	for _, e := range ents {
		job, ok := strings.CutSuffix(e.Name(), ".superseded")
		if !ok || a.exists(job, ".notified") || a.supersededBy(job) != newest {
			continue
		}
		var old jobEnd
		switch {
		case readJSON(a.statePath(job, ".ended"), &old) != nil:
			lines = append(lines, fmt.Sprintf("(also: %s, an earlier run of this command, hasn't ended; its end won't be pushed)", job))
		case old.Dropped:
			lines = append(lines, fmt.Sprintf("(also ended: %s left the queue without running, superseded by %s)", job, newest))
			folded = append(folded, job)
		case old.Lost:
			lines = append(lines, fmt.Sprintf("(also ended: %s lost, exit 75, superseded by %s)", job, newest))
			folded = append(folded, job)
		default:
			lines = append(lines, fmt.Sprintf("(also ended: %s exit %d, superseded by %s)", job, old.Code, newest))
			folded = append(folded, job)
		}
	}
	return lines, folded
}

// markFolded marks the earlier runs a delivered push told as delivered.
func (a *App) markFolded(newer string, folded []string) {
	for _, job := range folded {
		a.claimBy(job, ".notified", "superseded by "+newer)
	}
}
