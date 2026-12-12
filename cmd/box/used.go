package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
)

// usedTimeout bounds asking boxd what an ended job used: the result waits for it.
const usedTimeout = 2 * time.Second

// cpuWaitNote is how much of the time some task in the box waited for a core before the used
// line says so: the box was short of CPU, or other boxes on its cores were busy (#177).
const cpuWaitNote = 25

// jobUsed is the used line for a job that just ended, from boxd's readings of its box while it
// ran (#177), or "" when boxd has none.
func (a *App) jobUsed(ctx context.Context, job string) string {
	if a.Project != mode.Project || a.boxdDisabled {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), usedTimeout)
	defer cancel()
	j, found, err := a.queuedJob(ctx, job)
	if err != nil || !found {
		return ""
	}
	return usedLine(j.Usage)
}

// usedLine says in one line what a job used: its box's mean CPU and peak memory (without the
// file cache) against the box's limits, and whether it ran out of memory or waited for CPU.
func usedLine(u *dash.Usage) string {
	if u == nil || (u.CPUSeconds == 0 && u.MemSeconds == 0) {
		return ""
	}
	var parts []string
	if u.CPUSeconds > 0 {
		parts = append(parts, fmt.Sprintf("CPU avg %.0f%% of %d CPUs", u.CPUPct, u.CPUs))
	}
	if u.MemSeconds > 0 {
		parts = append(parts, fmt.Sprintf("memory peak %.1f of %.1f GiB", inGiB(u.MemMax), inGiB(u.MemLimit)))
	}
	if u.OOMKills > 0 {
		parts = append(parts, fmt.Sprintf("out of memory (%d killed)", u.OOMKills))
	}
	if u.CPUWaitPct != nil && *u.CPUWaitPct >= cpuWaitNote {
		parts = append(parts, fmt.Sprintf("waited for CPU %.0f%% of the time", *u.CPUWaitPct))
	}
	line := "used: " + strings.Join(parts, ", ")
	if u.Shared {
		line += " (shared with another job on the box)"
	}
	return line
}

func inGiB(b int64) float64 { return float64(b) / (1 << 30) }
