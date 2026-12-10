package main

import (
	"fmt"
	"os"
	"strings"
)

// Superseding (#516): an agent that reruns a command without cancelling the
// earlier run, after fixing a script, say, used to get the earlier run's end
// as a turn of its own, spent saying "stale". Now a pushed box_run marks each
// earlier job of the same thread, T3 profile, worktree and command whose end
// is still owed with <job>.superseded, holding the new job. Its watcher still
// records the end, but the newer job's push tells it in one line, and marks
// it delivered. A chain (A, then B, then C) points every owed job at C.
// Cancelling the newer job undoes it: a cancel tells the agent nothing, so
// the earlier end is pushed as before.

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
	for _, e := range ents {
		job, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() || job == rec.Job {
			continue
		}
		if _, err := parseJobID(job); err != nil {
			continue
		}
		old, err := a.readWatchRecord(job)
		if err != nil || old.Thread != rec.Thread || old.T3BaseDir != rec.T3BaseDir ||
			old.Worktree != rec.Worktree || old.Command != rec.Command || a.exists(job, ".notified") {
			continue
		}
		writeFile(a.statePath(job, ".superseded"), []byte(rec.Job))
	}
}

// supersededBy is the newer job whose push tells job's end, or "" if none
// does: none was started, or it was cancelled.
func (a *App) supersededBy(job string) string {
	if a.StateDir == "" {
		return ""
	}
	b, err := os.ReadFile(a.statePath(job, ".superseded"))
	if err != nil {
		return ""
	}
	newer := strings.TrimSpace(string(b))
	if newer == "" || a.notifiedBy(newer) == "cancel" {
		return ""
	}
	return newer
}

// heldBySupersede says whether job's end is left to a newer job's push. Once
// that push has gone (or the agent read the newer job some other way), job is
// marked delivered quietly: it ended after the push, or the agent rerun it
// and has the newer result.
func (a *App) heldBySupersede(job string) bool {
	newer := a.supersededBy(job)
	if newer == "" {
		return false
	}
	if a.exists(newer, ".notified") {
		a.claimBy(job, ".notified", "superseded by "+newer)
	}
	return true
}

// pushMessage is what the agent is told of rec's end, with a line for each
// earlier run it supersedes. folded are the ones that ended, which the caller
// marks delivered once the message reaches the agent; one still running is
// named, and marked quietly when it ends (heldBySupersede).
func (a *App) pushMessage(rec jobRecord, end jobEnd) (msg string, folded []string) {
	msg = endMessage(rec, a.withPauses(rec.Job, end))
	ents, err := os.ReadDir(a.StateDir)
	if err != nil {
		return msg, nil
	}
	var lines []string
	for _, e := range ents {
		job, ok := strings.CutSuffix(e.Name(), ".superseded")
		if !ok || a.exists(job, ".notified") || a.supersededBy(job) != rec.Job {
			continue
		}
		var old jobEnd
		switch {
		case readJSON(a.statePath(job, ".ended"), &old) != nil:
			lines = append(lines, fmt.Sprintf("(also superseded by %s: %s, still running; its end won't be pushed)", rec.Job, job))
		case old.Dropped:
			lines = append(lines, fmt.Sprintf("(also ended: %s left the queue without running, superseded by %s)", job, rec.Job))
			folded = append(folded, job)
		case old.Lost:
			lines = append(lines, fmt.Sprintf("(also ended: %s lost, exit 75, superseded by %s)", job, rec.Job))
			folded = append(folded, job)
		default:
			lines = append(lines, fmt.Sprintf("(also ended: %s exit %d, superseded by %s)", job, old.Code, rec.Job))
			folded = append(folded, job)
		}
	}
	if len(lines) > 0 {
		msg += "\n" + strings.Join(lines, "\n")
	}
	return msg, folded
}

// markFolded marks the earlier runs a delivered push told as delivered.
func (a *App) markFolded(newer string, folded []string) {
	for _, job := range folded {
		a.claimBy(job, ".notified", "superseded by "+newer)
	}
}
