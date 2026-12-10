package boxd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
)

const (
	idleLast = "box.20261130-225416-e3d6"
	idleDied = "box.20261130-224810-768a"
)

// runIdleStop runs the real script on dir, with proc as its /proc unless
// that's "". It returns the exit code and what the script said.
func runIdleStop(t *testing.T, dir, proc, job string) (int, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("guest script runs on Linux")
	}
	script := strings.ReplaceAll(idleStopScript(job), jobDir, dir)
	if proc != "" {
		script = strings.ReplaceAll(script, "/proc/", proc+"/")
	}
	out, err := exec.Command("bash", "-c", script, "boxd").CombinedOutput()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatal(err)
	}
	if ee != nil {
		return ee.ExitCode(), string(out)
	}
	return 0, string(out)
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, data := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// deadPID is a PID whose process has exited.
func deadPID(t *testing.T) string {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Skip(err)
	}
	return fmt.Sprint(cmd.Process.Pid)
}

func TestIdleStopScriptStopsOnlyWhenEveryJobHasEnded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("guest script runs on Linux")
	}
	dead, self := deadPID(t), fmt.Sprint(os.Getpid())
	for _, tc := range []struct {
		name, job string
		files     map[string]string // beside the last job's log and exit
		proc      map[string]string // beside an unrelated process
		oldLog    bool              // idleDied's log is 2 minutes old
		setup     func(t *testing.T, dir, proc string)
		code      int
		says      string
	}{
		{name: "every job done"},
		{name: "died", files: map[string]string{idleDied + ".pid": dead}},
		{name: "died as the last job", job: idleDied, files: map[string]string{idleDied + ".pid": dead}},
		{name: "died before its PID", oldLog: true},
		{name: "starting", code: 4, says: idleDied + " is starting"},
		{name: "slow start", oldLog: true, proc: map[string]string{"71/cmdline": "bash\x00-lc\x00: > /work/.box/" + idleDied + ".log", "71/environ": ""},
			code: 4, says: "and a process is still part of it"},
		{name: "running", files: map[string]string{idleDied + ".pid": self}, code: 4, says: idleDied + " is running"},
		{name: "PID unreadable", files: map[string]string{idleDied + ".pid": "not a pid"}, code: 4, says: idleDied + " is unknown"},
		{name: "wrapper killed, subshell left", files: map[string]string{idleDied + ".pid": dead},
			proc: map[string]string{"72/cmdline": "bash\x00-lc\x00export BOX_JOB_FILES=/work/.box/" + idleDied, "72/environ": "A=1\x00"},
			code: 4, says: "and a process is still part of it"},
		{name: "wrapper killed, command left", files: map[string]string{idleDied + ".pid": dead},
			proc: map[string]string{"73/cmdline": "sleep\x0099", "73/environ": "A=1\x00BOX_JOB_FILES=/work/.box/" + idleDied + "\x00"},
			code: 4, says: "and a process is still part of it"},
		{name: "process that can't be read", files: map[string]string{idleDied + ".pid": dead},
			proc: map[string]string{"74/cmdline": "x"}, // no environ
			code: 4, says: "and a process can't be read"},
		// A zombie's environ can't be read, even by root in a box, but it has ended (#414).
		{name: "zombie", files: map[string]string{idleDied + ".pid": dead},
			proc: map[string]string{"75/cmdline": "", "75/status": "Name:\tsleep\nUmask:\t0022\nState:\tZ (zombie)\nThreads:\t1\n"}}, // no environ
		// A leader that called pthread_exit is a zombie while its threads run on.
		{name: "zombie leader with live threads", files: map[string]string{idleDied + ".pid": dead},
			proc: map[string]string{"75/cmdline": "", "75/status": "Name:\ttool\nState:\tZ (zombie)\nThreads:\t3\n"},
			code: 4, says: "and a process can't be read"},
		{name: "exit file is a link to nothing", files: map[string]string{idleDied + ".pid": dead},
			setup: func(t *testing.T, dir, _ string) {
				if err := os.Symlink(filepath.Join(dir, "gone"), filepath.Join(dir, idleDied+".exit")); err != nil {
					t.Fatal(err)
				}
			}, code: 4, says: "is not a regular file"},
		{name: "last job's log is gone", job: "box.20261130-230000-ffff", code: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, proc := t.TempDir(), t.TempDir()
			writeFiles(t, dir, map[string]string{idleLast + ".log": "", idleLast + ".exit": "0\n"})
			writeFiles(t, proc, map[string]string{"70/cmdline": "/sbin/init\x00", "70/environ": "PATH=/bin\x00"})
			if tc.files != nil || tc.oldLog || tc.name == "starting" {
				writeFiles(t, dir, map[string]string{idleDied + ".log": ""})
			}
			writeFiles(t, dir, tc.files)
			writeFiles(t, proc, tc.proc)
			if tc.oldLog {
				old := time.Now().Add(-2 * time.Minute)
				if err := os.Chtimes(filepath.Join(dir, idleDied+".log"), old, old); err != nil {
					t.Fatal(err)
				}
			}
			if tc.setup != nil {
				tc.setup(t, dir, proc)
			}
			job := tc.job
			if job == "" {
				job = idleLast
			}
			code, out := runIdleStop(t, dir, proc, job)
			if code != tc.code || !strings.Contains(out, tc.says) {
				t.Fatalf("exit %d, want %d saying %q:\n%s", code, tc.code, tc.says, out)
			}
		})
	}
}

// With the real /proc: a killed wrapper's command keeps the box up until it
// ends, and the script doesn't mistake itself for part of the last job.
func TestIdleStopScriptFindsWhatAKilledWrapperLeft(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() != 0 {
		t.Skip("needs root on Linux to read every process, as in a box")
	}
	dir := t.TempDir()
	// Like StartScript's, the wrapper leads a session and runs its command in
	// a subshell. The real one needs a bundle to check out.
	job := filepath.Join(dir, idleDied)
	inner := fmt.Sprintf("export BOX_JOB_FILES=%[1]s; echo $$ > %[1]s.pid; ( while :; do sleep 0.2; done ); true", job)
	writeFiles(t, dir, map[string]string{idleDied + ".log": ""})
	cmd := exec.Command("setsid", "bash", "-c", inner)
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	var pid string
	for range 100 {
		b, _ := os.ReadFile(job + ".pid")
		if pid = strings.TrimSpace(string(b)); pid != "" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if pid == "" {
		t.Fatal("the wrapper didn't write its PID")
	}
	defer exec.Command("pkill", "-KILL", "-s", pid).Run()
	// The wrapper writes its PID before it forks the subshell: wait for that,
	// or killing it may leave nothing behind (#414).
	for i := 0; exec.Command("pgrep", "-P", pid).Run() != nil; i++ {
		if i == 100 {
			t.Fatal("the wrapper didn't start its subshell")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if code, out := runIdleStop(t, dir, "", idleDied); code != 4 || !strings.Contains(out, "is running") {
		t.Fatalf("with the wrapper up: exit %d\n%s", code, out)
	}
	if err := exec.Command("kill", "-KILL", pid).Run(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if code, out := runIdleStop(t, dir, "", idleDied); code != 4 || !strings.Contains(out, "still part of it") {
		t.Fatalf("with the wrapper killed and its command up: exit %d\n%s", code, out)
	}
	_ = exec.Command("pkill", "-KILL", "-s", pid).Run()
	var code int
	var out string
	for range 40 {
		if code, out = runIdleStop(t, dir, "", idleDied); code == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("with nothing left: exit %d\n%s", code, out)
}

func TestIdleStopGoesAheadAfterAJobDied(t *testing.T) {
	for _, last := range []bool{false, true} {
		t.Run(fmt.Sprintf("last job %t", last), func(t *testing.T) {
			r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
			now := r.c.now()
			in := idleFinished(t, r, "repo", now.Add(-idleStopAfter-2*time.Minute), false)
			started := now.Add(-time.Hour)
			if last {
				started = now.Add(-idleStopAfter - time.Minute)
			}
			ended := started.Add(time.Second)
			id := started.UTC().Format("20060102-150405") + "-d1ed"
			j := dash.Job{Key: dash.JobKey(in.Name, id, started), ID: id, Box: in.Name, BoxUID: boxUID(in), Machine: "pc",
				State: dash.JobLost, StartedAt: started, EndedAt: &ended}
			if err := r.w.Hist.Record(record{Type: recJobEnd, At: ended, Job: &j}); err != nil {
				t.Fatal(err)
			}
			r.f.set(func() {
				r.f.jobs[in.Name] = append(r.f.jobs[in.Name], fakeJob{name: in.Name + "." + id, state: "died", log: "why it died\n"})
			})
			for range 3 {
				r.poll()
				r.w.coolIdleBoxes(context.Background())
			}
			if got, _ := r.f.instance(in.Name); got.Status != "Stopped" || got.Config[jobrun.ThrowawayStopKey] != jobrun.ThrowawayStopped {
				t.Fatalf("a job that died kept its box up: %+v", got)
			}
			chunk, err := readStoppedLog(context.Background(), r.f, j, 0, 64, true)
			if err != nil || chunk.Data != "why it died\n" || !chunk.EOF {
				t.Fatalf("the dead job's log on the stopped box = %+v, %v", chunk, err)
			}
		})
	}
}

func TestIdleStopLogsWhyItDidNotGoAheadOncePerReason(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	in := idleFinished(t, r, "repo", r.c.now().Add(-idleStopAfter-time.Second), false)
	r.poll()
	var logged []string
	r.w.Logf = func(format string, args ...any) {
		if s := fmt.Sprintf(format, args...); strings.Contains(s, "not stopping idle box") {
			logged = append(logged, s)
		}
	}
	intercept := interceptFileRange{Incus: r.f, err: errors.New("no file access")}
	r.w.Incus = intercept
	for range 3 {
		r.w.coolIdleBoxes(context.Background())
	}
	intercept.err = errors.New("another reason")
	r.w.Incus = intercept
	r.w.coolIdleBoxes(context.Background())
	if len(logged) != 2 || !strings.Contains(logged[0], in.Name) || !strings.Contains(logged[0], "no file access") ||
		!strings.Contains(logged[1], "another reason") {
		t.Fatalf("logged %q, want one line for each reason", logged)
	}
	if got, _ := r.f.instance(in.Name); got.Status != "Running" || got.Config[jobrun.ThrowawayStopKey] != "" {
		t.Fatalf("the box was stopped or stayed reserved: %+v", got)
	}
}
