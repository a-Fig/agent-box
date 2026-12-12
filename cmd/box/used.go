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
	if u == nil || (u.CPUSeconds == 0 && u.MemSeconds == 0 && u.OOMKills == 0) {
		return ""
	}
	var parts []string
	if u.CPUSeconds > 0 {
		cpus := "CPUs"
		if u.CPUs == 1 {
			cpus = "CPU"
		}
		parts = append(parts, fmt.Sprintf("CPU avg %.0f%% of %d %s", u.CPUPct, u.CPUs, cpus))
	}
	if u.MemSeconds > 0 {
		parts = append(parts, "memory peak "+memSize(u.MemMax)+" of "+memSize(u.MemLimit))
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

// memSize is b in GiB to one place, or in whole MiB under 1 GiB.
func memSize(b int64) string {
	if b < 1<<30 {
		return fmt.Sprintf("%d MiB", b>>20)
	}
	return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30))
}
