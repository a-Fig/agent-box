//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
)

// machines is an App whose fake PC records what is done to a session's machine.
type machines struct {
	*App
	pc    *fakePC
	mu    sync.Mutex
	did   []string
	left  bool // a process an agent started still runs
	full  bool // no room for a new box
	clock time.Time
	holds []*os.File // of the commands that run
	boot  chan bool  // when set, a started machine is ready once this closes
}

var testSessions = sessionsConfig{Remote: "pc", Project: "agents", Image: "agent-base", Volume: "sessions", Size: "small"}

func newMachines(t *testing.T) *machines {
	old := sessionsRun
	sessionsRun = t.TempDir()
	t.Cleanup(func() { sessionsRun = old })
	f := &fakePC{t: t}
	a, _ := testApp(f)
	m := &machines{App: a, pc: f, clock: time.Now()}
	a.Now = func() time.Time { return m.clock }
	a.R = lookupRunner(func(ctx context.Context, cmd Cmd) (Result, error) {
		args := cmd.Args[2:]
		what := args[0]
		if what == "config" {
			what += " " + args[1]
		}
		m.mu.Lock()
		if !slices.Contains([]string{"list", "project", "profile"}, args[0]) {
			m.did = append(m.did, what)
		}
		full, left := m.full, m.left
		m.mu.Unlock()
		switch what {
		case "create":
			if full {
				return Result{Code: 1, Stderr: `Error: Reached maximum aggregate value "24" for "limits.cpu" in project "agents"`}, nil
			}
			res, err := f.Run(ctx, Cmd{Name: "incus", Args: append([]string{"--project", "agents", "launch"}, args[1:]...), Stdin: cmd.Stdin})
			f.mu.Lock()
			f.inst(args[2]).Status = "Stopped"
			f.mu.Unlock()
			return res, err
		case "stop":
			f.mu.Lock()
			f.inst(args[1]).Status = "Stopped"
			f.mu.Unlock()
			return Result{}, nil
		case "config device", "file":
			return Result{}, nil
		case "exec":
			if strings.HasPrefix(args[len(args)-1], "pgrep") && !left {
				return Result{Code: 1}, nil
			}
			if m.boot != nil {
				<-m.boot
			}
			return Result{}, nil
		}
		return f.Run(ctx, cmd)
	})
	return m
}

// letGo ends the commands that run.
func (m *machines) letGo() {
	for _, f := range m.holds {
		f.Close()
	}
	m.holds = nil
}

func (m *machines) steps() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := strings.Join(m.did, ", ")
	m.did = nil
	return s
}

func (m *machines) use(t *testing.T) {
	t.Helper()
	hold, err := m.useMachine(context.Background(), testSessions, "s-repo-123456", "/home/ubuntu/projects/repo")
	if err != nil {
		t.Fatal(err)
	}
	m.holds = append(m.holds, hold)
}

func (m *machines) tidyAfter(t *testing.T, d time.Duration) *instance {
	t.Helper()
	m.clock = m.clock.Add(d)
	if err := m.SessionsTidy(context.Background()); err != nil {
		t.Fatal(err)
	}
	return m.pc.inst("pc:s-repo-123456")
}

func TestAMachineLivesOnlyWhileItIsUsed(t *testing.T) {
	m := newMachines(t)
	m.use(t)
	in := m.pc.inst("pc:s-repo-123456")
	if got := m.steps(); got != "create, config device, config device, file, start, exec" {
		t.Fatalf("first command: %s", got)
	}
	if in.Config[sessionKey] != "/home/ubuntu/projects/repo" || in.Config[expiresKey] == "" || in.Config[throwawayKey] == "true" {
		t.Fatalf("config %v", in.Config)
	}
	m.use(t)
	if got := m.steps(); got != "" {
		t.Fatalf("second command: %s", got)
	}

	// A command that runs for an hour and a half keeps it, and moves its expiry.
	was := in.Config[expiresKey]
	if in := m.tidyAfter(t, 90*time.Minute); in.Status != "Running" || in.Config[expiresKey] <= was {
		t.Fatalf("while a command runs: %s, expires %s (was %s)", in.Status, in.Config[expiresKey], was)
	}
	m.letGo()
	if in := m.tidyAfter(t, machineStopAfter/2); in.Status != "Running" {
		t.Fatal("stopped too soon")
	}
	if in := m.tidyAfter(t, machineStopAfter); in.Status != "Stopped" || !stoppedIdleRepo(*in, m.clock) {
		t.Fatalf("after %s idle: %s, and a launch short of room can't take it: %v", machineStopAfter, in.Status, in.Config)
	}
	m.steps()

	m.use(t)
	if got := m.steps(); got != "config set, start, exec" || in.Status != "Running" || in.Config[jobrun.ThrowawayStopKey] != "" {
		t.Fatalf("back: %s, %s %v", got, in.Status, in.Config)
	}
}

func TestAMachineWithSomethingLeftRunningStaysLonger(t *testing.T) {
	m := newMachines(t)
	m.use(t)
	m.letGo()
	m.left = true
	if in := m.tidyAfter(t, 2*machineStopAfter); in.Status != "Running" {
		t.Fatal("a dev server was stopped with its machine")
	}
	if in := m.tidyAfter(t, machineLeftAfter); in.Status != "Stopped" {
		t.Fatal("a forgotten process keeps the machine up")
	}
}

func TestCommandsSentAtOnceStartOneMachine(t *testing.T) {
	m := newMachines(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			hold, err := m.useMachine(context.Background(), testSessions, "s-repo-123456", "/home/ubuntu/projects/repo")
			if err != nil {
				t.Error(err)
			}
			defer hold.Close()
		})
	}
	wg.Wait()
	if got := m.steps(); strings.Count(got, "create") != 1 || strings.Count(got, "start") != 1 {
		t.Fatalf("did %s", got)
	}
}

func TestACommandWaitsForAMachineThatIsStillStarting(t *testing.T) {
	m := newMachines(t)
	m.boot = make(chan bool)
	done := make(chan error, 2)
	use := func() {
		hold, err := m.useMachine(context.Background(), testSessions, "s-repo-123456", "/home/ubuntu/projects/repo")
		if err == nil {
			hold.Close()
		}
		done <- err
	}
	go use()
	for !strings.Contains(m.pc.callList(), "start") {
		time.Sleep(time.Millisecond)
	}
	go use() // Incus says Running now
	select {
	case <-done:
		t.Fatal("a command ran on a machine that wasn't ready")
	case <-time.After(50 * time.Millisecond):
	}
	close(m.boot)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

// The tidying's list can be older than a command that made the machine and ended.
func TestTidyingLooksAgainOnceItHasTheLock(t *testing.T) {
	m := newMachines(t)
	m.use(t)
	m.letGo()
	if err := m.tidyMachine(context.Background(), "s-repo-123456"); err != nil {
		t.Fatal(err)
	}
	if in := m.pc.inst("pc:s-repo-123456"); in.Status != "Running" || in.Config[jobrun.ThrowawayStopKey] != "" {
		t.Fatalf("%s %v", in.Status, in.Config)
	}
	if err := m.tidyMachine(context.Background(), "s-gone-123456"); err != nil {
		t.Fatalf("a machine deleted meanwhile: %v", err)
	}
}

func TestABoxOfTheSameNameIsNotUsed(t *testing.T) {
	m := newMachines(t)
	m.pc.insts = []instance{{Name: "s-repo-123456", Status: "Running", Config: map[string]string{sessionKey: "/home/ubuntu/projects/other"}}}
	if _, err := m.useMachine(context.Background(), testSessions, "s-repo-123456", "/home/ubuntu/projects/repo"); err == nil || m.steps() != "" {
		t.Fatalf("used another checkout's machine: %v", err)
	}
}

func TestNoRoomIsNotAskedForAtEveryCommand(t *testing.T) {
	m := newMachines(t)
	m.full = true
	use := func() error {
		hold, err := m.useMachine(context.Background(), testSessions, "s-repo-123456", "/home/ubuntu/projects/repo")
		if err == nil {
			hold.Close()
		}
		return err
	}
	if err := use(); !isNoRoom(err) {
		t.Fatalf("err %v", err)
	}
	if st, err := os.Stat(filepath.Join(sessionsRun, "s-repo-123456.full")); err != nil || st == nil {
		t.Fatal(err)
	}
	m.steps()
	if err := use(); !errors.Is(err, errStillFull) || m.steps() != "" {
		t.Fatalf("asked again at once: %v", err)
	}
	m.full = false
	m.clock = m.clock.Add(machineRetry)
	if err := use(); err != nil {
		t.Fatal(err)
	}
}

func TestAnIdleT3CodesMemoryIsLetGoOnce(t *testing.T) {
	oldRun, oldCgroup := sessionsRun, t3Cgroup
	sessionsRun, t3Cgroup = t.TempDir(), t.TempDir()
	t.Cleanup(func() { sessionsRun, t3Cgroup = oldRun, oldCgroup })
	now, cpu := time.Now(), 40*time.Second
	push := filepath.Join(t3Cgroup, "memory.reclaim")
	// look is one look by the timer, d after the last, with T3 Code having used that much CPU
	// since. It says whether the memory was pushed out.
	look := func(d, used time.Duration) bool {
		t.Helper()
		now, cpu = now.Add(d), cpu+used
		stat := fmt.Sprintf("usage_usec %d\nuser_usec 1\n", cpu.Microseconds())
		if err := errors.Join(os.WriteFile(filepath.Join(t3Cgroup, "cpu.stat"), []byte(stat), 0o600), os.WriteFile(push, nil, 0o600),
			os.WriteFile(filepath.Join(t3Cgroup, "memory.current"), []byte("1048576\n"), 0o600), restT3(now)); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(push)
		return len(b) > 0
	}
	const tick = 30 * time.Second
	idle := func(what string) {
		t.Helper()
		for i := tick; i < restAfter; i += tick {
			if look(tick, tick/100) {
				t.Fatalf("%s: pushed out after only %s idle", what, i)
			}
		}
		if !look(tick, tick/100) {
			t.Fatalf("%s: still in memory after %s idle", what, restAfter)
		}
		if look(tick, tick/100) || look(time.Hour, 0) {
			t.Fatalf("%s: pushed out twice", what)
		}
	}
	look(0, 0)
	if look(tick, tick/100) || look(3*time.Hour, 0) {
		t.Fatal("pushed out for the time it was frozen")
	}
	look(tick, tick/10)
	idle("at first")
	look(tick, tick/10)
	idle("after a thread worked")
}

func TestNoT3CodeIsNothingToLetGo(t *testing.T) {
	old := t3Cgroup
	t3Cgroup = filepath.Join(t.TempDir(), "gone")
	t.Cleanup(func() { t3Cgroup = old })
	if err := restT3(time.Now()); err != nil {
		t.Fatal(err)
	}
}
