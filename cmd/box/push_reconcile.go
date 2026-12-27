package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const pushReconcileInterval = 30 * time.Second

// t3BaseDir is the profile selected by the local T3 CLI. A relative setting
// cannot identify the same profile from a different working directory.
func (a *App) t3BaseDir() string {
	dir := a.getenv("T3CODE_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".t3")
	}
	if !filepath.IsAbs(dir) {
		return ""
	}
	return filepath.Clean(dir)
}

func (rec jobRecord) inProfile(baseDir string) bool {
	return rec.T3BaseDir == "" || rec.T3BaseDir == baseDir
}

// reconcilePushes runs alongside MCP. Retrying after startup lets an expired
// watcher or send lease be recovered without another tool call.
func (a *App) reconcilePushes(ctx context.Context, interval time.Duration) {
	if a.StateDir == "" || a.Push == nil {
		return
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		a.reconcileProfile(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// notifiedJobs is the jobs in a listing of StateDir that have a .notified. A job has nothing
// left to send once it has one, and the file is removed only with its record, so the scans
// below skip its .json without reading it: most of StateDir is such jobs, read on every tool
// call and every 30 s per MCP server otherwise (#610).
func notifiedJobs(ents []os.DirEntry) map[string]bool {
	m := map[string]bool{}
	for _, e := range ents {
		if job, ok := strings.CutSuffix(e.Name(), ".notified"); ok && !e.IsDir() {
			m[job] = true
		}
	}
	return m
}

// reconcileProfile takes over this T3 profile's owed jobs that no watcher follows (a laptop
// sleep or reboot kills watchers). A session with a relative T3CODE_HOME has no profile, and
// takes over the records without one.
func (a *App) reconcileProfile(ctx context.Context) {
	baseDir := a.t3BaseDir()
	entries, err := os.ReadDir(a.StateDir)
	if err != nil {
		return
	}
	done := notifiedJobs(entries)
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		job, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || entry.IsDir() || done[job] {
			continue
		}
		if _, err := parseJobID(job); err != nil {
			continue
		}
		rec, err := a.readWatchRecord(job)
		if err != nil || rec.Thread == "" || rec.T3BaseDir != baseDir || a.exists(job, ".notified") || a.heldBySupersede(job) && a.exists(job, ".ended") {
			continue
		}
		if a.leaseHeld(job, ".watch") || a.leaseHeld(job, ".sending") {
			continue
		}
		if a.Updated != nil && a.Updated() {
			a.handOver(ctx, job)
			continue
		}
		// Watch claims the lease again so a detached watcher or a second MCP
		// process can race this scan safely. Failures remain owed for the next tick.
		go a.Watch(ctx, job)
	}
}

// handOver starts job's watcher from the box.exe on disk, which isn't the one this server runs any
// more: following here would use the old code for as long as the job lasts (#865). While the two are
// the same the server follows in process, which saves about 60 MB. The next tick retries a failure.
func (a *App) handOver(ctx context.Context, job string) {
	token, err := a.handOffWatch(ctx, job)
	if err != nil {
		return
	}
	if err := a.Spawn(a.StateDir, job); err != nil && !errors.Is(err, errWatcherInJob) {
		a.releaseLease(job, ".watch", token)
	}
}
