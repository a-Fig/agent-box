package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
)

// #371: a run ends its reservation on a repo box once its job has started, so the box can stop soon
// after it. The key holds one run, so one it took over from a run that may still be uploading is
// put back, and a newer run's is left alone.
func TestRepoBoxSetupReservationEndsWithTheSetup(t *testing.T) {
	ctx := context.Background()
	f := &fakePC{t: t, insts: []instance{{Name: "my-repo", Status: "Running", Config: map[string]string{}}}}
	a, _ := testApp(f)
	t0 := a.Now()
	reserve := func(job string, others *time.Time) {
		t.Helper()
		if err := a.reserveSetup(ctx, "my-repo", job, false, others, false, ""); err != nil {
			t.Fatal(err)
		}
		if got := f.inst("my-repo").Config; got[jobrun.SetupKey] != jobrun.SetupValue(job, a.Now()) || got[expiresKey] != jobrun.ProtectedExpiry {
			t.Fatalf("config after %s reserved = %v", job, got)
		}
	}
	key := func(want string) {
		t.Helper()
		if got := f.inst("my-repo").Config[jobrun.SetupKey]; got != want {
			t.Fatalf("setup key = %q, want %q", got, want)
		}
	}

	var aOthers, bOthers time.Time
	reserve("my-repo.a", &aOthers)
	a.Now = func() time.Time { return t0.Add(2 * time.Minute) }
	reserve("my-repo.b", &bOthers)
	reserve("my-repo.b", &bOthers) // once before starting a stopped box, and again after
	a.endSetup(ctx, "my-repo", "my-repo.a", aOthers)
	key(jobrun.SetupValue("my-repo.b", a.Now())) // b is still uploading
	a.endSetup(ctx, "my-repo", "my-repo.b", bOthers)
	key(jobrun.SetupUntil("my-repo.b", t0.Add(jobrun.SetupTTL))) // a may be, for its own 10 minutes

	a.Now = func() time.Time { return t0.Add(jobrun.SetupTTL) }
	var cOthers time.Time
	reserve("my-repo.c", &cOthers)
	a.endSetup(ctx, "my-repo", "my-repo.c", cOthers)
	if owner, until := jobrun.SetupOwner(f.inst("my-repo").Config); owner != "my-repo.c" || until.After(a.Now()) {
		t.Fatalf("a run on its own left %q", f.inst("my-repo").Config[jobrun.SetupKey])
	}
}

// A whole run on a repo box, new or stopped, leaves no reservation behind.
func TestRunOnARepoBoxLeavesNoReservation(t *testing.T) {
	for _, status := range []string{"", "Running", "Stopped"} {
		f := &fakePC{t: t, log: "ok\n", exit: "0\n"}
		if status != "" {
			f.insts = []instance{{Name: "my-repo", Status: status, Config: map[string]string{}}}
		}
		a, out := testApp(f)
		r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"go", "test"}})
		if err != nil || r.Code != 0 {
			t.Fatalf("%q: Run = %+v, %v\n%s", status, r, err, out)
		}
		if owner, until := jobrun.SetupOwner(f.inst("my-repo").Config); !strings.HasPrefix(owner, "my-repo.") || until.After(a.Now()) {
			t.Errorf("%q: the run left %q", status, f.inst("my-repo").Config[jobrun.SetupKey])
		}
	}
}

// A renewal that can't get the lock in time hasn't lost the lease, so a watcher goes on watching.
func TestRenewalWithABusyLockKeepsTheLease(t *testing.T) {
	e := newPushEnv(t, &fakePC{t: t}, "thread-1")
	token, err := e.a.acquireLease(context.Background(), testBareJobID, ".watch", watchLease)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := e.a.lockLeases(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if !e.a.renewLease(testBareJobID, ".watch", token, watchLease) {
		t.Error("a renewal that found the lock busy says the lease is lost")
	}
}

// Opening the lock file can outlast a release's short wait on a slow disk. A free lock is taken
// all the same, or the lease would stay held after its owner is done (#743).
func TestAFreeLeaseLockIsTakenAfterTheWaitRanOut(t *testing.T) {
	e := newPushEnv(t, &fakePC{t: t}, "thread-1")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	lock, err := e.a.lockLeases(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if second, err := e.a.lockLeases(ctx); err == nil {
		second.Close()
		t.Error("took a lock that is held")
	}
}
