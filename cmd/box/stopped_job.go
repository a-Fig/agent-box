package main

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// stoppedEnd is box job's answer for a job whose box is stopped, where
// attach can't follow it: boxd stops a throwaway once its job's files are
// saved, and any other box 3 minutes after its last job, a
// job that died without an exit file included (#384). Nothing runs in a
// stopped box, so the job has ended, and the box's disk, which Incus reads
// on a stopped box, holds its log and its .exit if it wrote one (#389).
// ok is false unless incus lists the box as stopped and its log is there:
// a running, frozen or gone box, or a PC out of reach, keeps attach's
// answer. A GPU box the tray stopped never gets here: attach reports it.
// printed is how much of the log a follow already printed, so a follow
// that broke before the box stopped isn't repeated.
func (a *App) stoppedEnd(ctx context.Context, id jobID, r JobResult, printed int64) (JobResult, error, bool) {
	look, cancel := context.WithTimeout(ctx, probeTimeout)
	insts, err := a.list(look)
	cancel()
	if err != nil {
		return r, nil, false
	}
	if in := find(insts, id.Box); in == nil || in.Status != "Stopped" {
		return r, nil, false
	}
	exit, exited := a.onDisk(ctx, id, ".exit")
	code, cerr := strconv.Atoi(strings.TrimSpace(exit))
	exited = exited && cerr == nil
	log, err := a.incusOK(ctx, "file", "pull", a.target(id.Box)+workRoot+"/.box/"+id.Bare+".log", "-")
	if err != nil {
		return r, nil, false
	}
	if !exited {
		fmt.Fprintf(a.Err, "box: %s is stopped, and job %s left no exit code; this is its log\n", id.Box, id.ID)
		io.WriteString(a.Out, log[min(printed, int64(len(log))):])
		r.State, r.Code = jobDied, 1
		return r, fmt.Errorf("job %s died without an exit code", id.ID), true
	}
	completion := completionExited
	if _, cancelled := a.onDisk(ctx, id, ".cancelled"); cancelled {
		completion = completionCancelled
	}
	fmt.Fprintf(a.Err, "box: %s is stopped; job %s ended before it stopped, and this is its log\n", id.Box, id.ID)
	io.WriteString(a.Out, log[min(printed, int64(len(log))):])
	// A watcher that reads the end after boxd stopped the box lands here:
	// boxd's record says when it ended (#315), and has its digest and timing.
	var took int64
	if j, found, err := a.queuedJob(ctx, id.Bare); err == nil && found {
		r.ended, took = boxdEnd(j, id.Bare, a.Now())
		r.Digest, r.Timing = a.jobReport(ctx, j.Key)
		r.Used = usedLine(j.Usage)
	}
	a.recordEnd(id.ID, jobEnd{Host: a.jobHostName, Code: code, Took: took, Tail: keepTail(log), Completion: completion, Source: r.Source,
		Digest: r.Digest, Timing: r.Timing, Used: r.Used,
		Locator: &jobLocator{Remote: a.Remote, Project: a.Project}})
	r.State, r.Code = stateDone, code
	return r, nil, true
}
