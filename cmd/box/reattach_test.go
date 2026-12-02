package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runningRepoBox(t *testing.T) *fakePC {
	return &fakePC{t: t, insts: []instance{{Name: "my-repo", Status: "Running"}}}
}

// A follow whose connection drops is followed again from where the log
// stopped, and the run reports the job's real end (#360). Before, a drop on
// the repo's box failed the run while the job ran on.
func TestRunFollowsAgainAfterADroppedConnection(t *testing.T) {
	for name, drop := range map[string]func(*fakePC){
		"the exec fails":        func(f *fakePC) { f.followErr = 2 },
		"the stream ends early": func(f *fakePC) { f.followEarly = 2 },
	} {
		t.Run(name, func(t *testing.T) {
			f := runningRepoBox(t)
			f.log, f.exit = "one\ntwo\n", "3\n"
			drop(f)
			a, out := testApp(f)
			a.WatchPoll = time.Millisecond
			r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"make"}})
			if err != nil || r.State != stateDone || r.Code != 3 {
				t.Fatalf("Run = %+v, %v\n%s", r, err, out)
			}
			if n := strings.Count(out.String(), "one\ntwo\n"); n != 1 {
				t.Errorf("the log was printed %d times, want once:\n%s", n, out)
			}
			if n := strings.Count(out.String(), "box: lost the connection to job "+r.Job+"; following it again"); n != 2 {
				t.Errorf("said it followed again %d times, want 2:\n%s", n, out)
			}
		})
	}
}

// Incus reports a dropped exec as its own exit 1 ("Error: unexpected EOF"),
// with part of the log delivered. The next follow prints only the rest.
func TestRunFollowsAgainFromTheMiddleOfTheLog(t *testing.T) {
	f := runningRepoBox(t)
	f.log, f.exit = "one\ntwo\nthree\n", "0\n"
	a, out := testApp(f)
	a.WatchPoll = time.Millisecond
	var log bytes.Buffer
	a.Out = &log // the job's log alone, apart from box's own lines
	dropped := false
	a.R = lookupRunner(func(ctx context.Context, cmd Cmd) (Result, error) {
		if isScript(cmd, "# follow") && !dropped {
			dropped = true
			io.WriteString(cmd.Stdout, "one\ntw")
			io.WriteString(cmd.Stderr, "Error: unexpected EOF\n")
			return Result{Code: 1}, nil
		}
		return f.Run(ctx, cmd)
	})
	r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"make"}})
	if err != nil || r.State != stateDone || r.Code != 0 || !dropped {
		t.Fatalf("Run = %+v, %v\n%s", r, err, out)
	}
	// Exactly the log: an offset a byte short or long would repeat or lose one.
	if log.String() != "one\ntwo\nthree\n" {
		t.Errorf("the log wasn't continued where it stopped: %q\n%s", log.String(), out)
	}
}

// A throwaway whose start failed with no job in the box: the start's error,
// and one line saying the box is kept.
func TestRunKeepsAThrowawayWhoseStartFailedOnce(t *testing.T) {
	f := &fakePC{t: t, startErr: true}
	a, out := testApp(f)
	a.WatchPoll = time.Millisecond
	r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"make"}, New: true})
	if err == nil || !strings.Contains(err.Error(), "connection reset") || r.Job == "" {
		t.Fatalf("Run = %+v, %v\n%s", r, err, out)
	}
	if n := strings.Count(out.String(), "box: keeping "+r.Box); n != 1 {
		t.Errorf("said it keeps the box %d times, want once:\n%s", n, out)
	}
}

// Ctrl-C during a start that then fails ends with the start's error. A follow
// there could only say the job "is still running", which nobody knows.
func TestRunCancelledDuringAFailedStartDoesNotFollow(t *testing.T) {
	f := runningRepoBox(t)
	f.startErr, f.log, f.exit = true, "built\n", "0\n"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, out := testApp(f)
	a.R = lookupRunner(func(c context.Context, cmd Cmd) (Result, error) {
		if len(cmd.Args) > 0 && strings.Contains(cmd.Args[len(cmd.Args)-1], "setsid nohup") {
			cancel() // the person gives up while the start is under way
		}
		return f.Run(c, cmd)
	})
	r, err := a.Run(ctx, RunOpts{Dir: newRepo(t), Cmd: []string{"make"}})
	if err == nil || r.Job == "" || strings.Contains(out.String(), "is still running") || strings.Contains(out.String(), "built") {
		t.Fatalf("Run = %+v, %v\n%s", r, err, out)
	}
}

// A start that failed and a follow that can't say either way: the result
// keeps the start's error in view, since the job may never have started.
func TestRunKeepsTheStartErrorWhenItCannotFollow(t *testing.T) {
	f := runningRepoBox(t)
	f.startErr, f.exit, f.followErr = true, "0\n", 1000
	a, out := testApp(f)
	a.WatchPoll = time.Millisecond
	r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"make"}})
	if err != nil || r.State != stateDetached || r.Job == "" {
		t.Fatalf("Run = %+v, %v\n%s", r, err, out)
	}
	if want := "box: starting job " + r.Job + " reported an error (connection reset), so it may not have started"; !strings.Contains(out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, out)
	}
}

// box job follows again too.
func TestJobFollowsAgainAfterADroppedConnection(t *testing.T) {
	f := runningRepoBox(t)
	f.log, f.exit, f.followErr = "one\n", "0\n", 1
	a, out := testApp(f)
	a.WatchPoll = time.Millisecond
	r, err := a.Job(context.Background(), pauseTestJob, 0)
	if err != nil || r.State != stateDone || r.Code != 0 || strings.Count(out.String(), "one\n") != 1 {
		t.Fatalf("Job = %+v, %v\n%s", r, err, out)
	}
}

// When no follow gets through but the box still runs, the job may be running:
// the run says so and names the job, with no error that reads as a failed
// command. It follows once and then once more per wait.
func TestRunThatCannotFollowSaysTheJobMayStillRun(t *testing.T) {
	f := runningRepoBox(t)
	f.log, f.followErr = "one\n", 1000
	a, out := testApp(f)
	a.WatchPoll = time.Millisecond
	r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"make"}})
	if err != nil || r.State != stateDetached || r.Code != exitDetached || r.Job == "" {
		t.Fatalf("Run = %+v, %v\n%s", r, err, out)
	}
	for _, want := range []string{"The job may still be running", "box: follow job " + r.Job + " with: box job " + r.Job, "connection reset"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if follows := 1000 - f.followErr; follows != 1+len(reattachWaits) {
		t.Errorf("followed %d times, want %d", follows, 1+len(reattachWaits))
	}
}

// When the PC stops answering too, the run ends as for a PC out of reach:
// paused, exit 75, with the job to reattach to.
func TestRunThatCannotFollowAnUnreachablePC(t *testing.T) {
	f := runningRepoBox(t)
	f.followErr = 1000
	f.onStart = func() { f.listErr = true }
	a, out := testApp(f)
	a.WatchPoll = time.Millisecond
	r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"make"}})
	if err != nil || r.State != statePaused || r.Code != exitPaused || r.Job == "" {
		t.Fatalf("Run = %+v, %v\n%s", r, err, out)
	}
	if want := "stopped following job " + r.Job + ", reattach with: box job " + r.Job; !strings.Contains(out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, out)
	}
}

// A job that isn't there, or died, answered: nothing is followed again.
func TestRunDoesNotFollowAgainWhenTheBoxAnswered(t *testing.T) {
	f := runningRepoBox(t)
	f.startErr = true // the start never reached the box: the follow finds no job
	a, out := testApp(f)
	a.WatchPoll = time.Millisecond
	r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"make"}})
	if err == nil || !strings.Contains(err.Error(), "connection reset") || r.Job == "" {
		t.Fatalf("Run = %+v, %v\n%s", r, err, out)
	}
	if strings.Contains(out.String(), "following it again") {
		t.Errorf("followed a job that isn't there again:\n%s", out)
	}
}

// The start's connection can drop after its script started the job. On
// 2026-11-30 such a run failed with "incus exec: Error: unexpected EOF" while
// its job ended with exit 0 (#360). The box says whether the job is there.
func TestRunFollowsAJobWhoseStartLostItsConnection(t *testing.T) {
	f := runningRepoBox(t)
	f.startErr, f.log, f.exit = true, "built\n", "0\n"
	a, out := testApp(f)
	r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"make"}})
	if err != nil || r.State != stateDone || r.Code != 0 {
		t.Fatalf("Run = %+v, %v\n%s", r, err, out)
	}
	for _, want := range []string{"built\n", "box: starting job " + r.Job + " reported an error (connection reset), but the job ran"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// box_run on a connection that keeps dropping returns the job as running and
// starts its watcher, as for a job that outlasts the inline wait: the agent is
// never told the run failed while the job may be running.
func TestBoxRunWatchesAJobItCannotFollow(t *testing.T) {
	f := runningRepoBox(t)
	f.log, f.followErr = "one\n", 1000
	e := newPushEnv(t, f, "thread-1")
	e.a.InlineWait = time.Minute // the follows give up first
	text, st := e.run(t, "make test")
	job, _ := st["job"].(string)
	if st["state"] != "running" || st["exitCode"] != nil || st["push"] != true || job == "" || st["error"] != nil {
		t.Fatalf("structured = %v\n%s", st, text)
	}
	if len(*e.spawns) != 1 || (*e.spawns)[0] != job {
		t.Errorf("watchers started = %v, want one for %s", *e.spawns, job)
	}
	// The watcher brings the result, so the result doesn't also say to follow it by hand.
	if !strings.Contains(text, "The job may still be running") || strings.Contains(text, "with: box job ") {
		t.Errorf("the result should say the job may still be running, and not to follow it by hand:\n%s", text)
	}

	// With push off nobody follows it, and the result says so.
	f = runningRepoBox(t)
	f.log, f.followErr = "one\n", 1000
	e = newPushEnv(t, f, "thread-1")
	e.a.InlineWait = time.Minute
	text, st = e.call(t, "box_run", e.runArgs(map[string]any{"push": false}, "make test"))
	if st["state"] != "running" || st["push"] != false || len(*e.spawns) != 0 || !strings.Contains(text, " with: box job ") {
		t.Fatalf("push off: structured = %v, watchers %v\n%s", st, *e.spawns, text)
	}
}

// The real follow script starts at the offset it is given.
func TestFollowScriptStartsAtItsOffset(t *testing.T) {
	bash := gitBash(t)
	old := workRoot
	workRoot = filepath.ToSlash(t.TempDir())
	defer func() { workRoot = old }()
	if err := os.Mkdir(filepath.Join(workRoot, ".box"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := workRoot + "/.box/" + pauseTestJob
	write(t, file+".log", "one\ntwo\nthree\n")
	write(t, file+".exit", "0\n")
	for off, want := range map[int64]string{0: "one\ntwo\nthree\n", 4: "two\nthree\n", 14: "", 99: ""} {
		var out, stderr bytes.Buffer
		ef := &exitFilter{w: &stderr}
		res, err := (execRunner{}).Run(context.Background(), Cmd{Name: bash, Args: []string{"-c", followScript(pauseTestJob, off)}, Stdout: &out, Stderr: ef})
		if _, ended := ef.exit(); err != nil || res.Code != 0 || out.String() != want || !ended {
			t.Errorf("follow from %d = %+v, %v, %q (want %q), end read: %v", off, res, err, out.String(), want, ended)
		}
	}
}
