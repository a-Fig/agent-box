package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

const gpuWatchJob = "my-repo-1234.20261123-110000-beef"

// gpuWatchEnv is a watcher's view of a GPU job on its throwaway box.
func gpuWatchEnv(t *testing.T, f *fakePC) pushEnv {
	t.Helper()
	f.insts = []instance{{Name: "my-repo-1234", Status: "Running", Config: gpuConfig(throwawayKey, "true")}}
	e := newPushEnv(t, f, "thread-1")
	if !e.a.startWatch(jobMeta{}, gpuWatchJob, true, true, false) {
		t.Fatal("no watch record")
	}
	return e
}

// A follow that ends because the PC stopped answering looks paused, as a GPU
// box stopped for My PC does. The watcher called both lost, though the first
// job may still be running (#387). Nothing is pushed while the PC is out of
// reach.
func TestWatcherDoesNotCallAGPUJobLostWhileThePCIsOutOfReach(t *testing.T) {
	f := &fakePC{t: t}
	e := gpuWatchEnv(t, f)
	follows := 0
	e.a.R = lookupRunner(func(ctx context.Context, cmd Cmd) (Result, error) {
		if isScript(cmd, "# follow") {
			// Incus reports the dropped exec as its own exit 1, and from
			// then on the PC doesn't answer.
			f.mu.Lock()
			f.listErr = true
			follows++
			f.mu.Unlock()
			return Result{Code: 1}, nil
		}
		return f.Run(ctx, cmd)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	e.a.Watch(ctx, gpuWatchJob)
	if e.push.count() != 0 || e.a.exists(gpuWatchJob, ".ended") {
		t.Errorf("an unreachable PC was called lost: %+v", e.push.sent)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if follows < 2 {
		t.Errorf("followed %d times, want it to keep trying", follows)
	}
}

// A GPU box the tray really stopped, or one that is gone, is still lost.
func TestWatcherCallsAGPUJobLostWhenItsBoxStoppedOrIsGone(t *testing.T) {
	for name, set := range map[string]func(*fakePC){
		"stopped for My PC": func(f *fakePC) { f.mode, f.stopFor = "mypc", "mypc" },
		"deleted":           func(f *fakePC) { f.followErr, f.insts = 1, nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakePC{t: t}
			e := gpuWatchEnv(t, f)
			f.mu.Lock()
			set(f)
			f.mu.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := e.a.Watch(ctx, gpuWatchJob); err != nil || e.push.count() != 1 || !strings.Contains(e.push.sent[0].msg, "lost") {
				t.Errorf("Watch = %v, pushed %+v", err, e.push.sent)
			}
		})
	}
}
