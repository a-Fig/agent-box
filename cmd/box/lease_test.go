package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
)

// #371: a run on a repo box reserves its setup for a short lease that keeps
// any later reservation, and a renewal protects it again after another run
// took the key.
func TestRepoBoxSetupIsALease(t *testing.T) {
	f := &fakePC{t: t, insts: []instance{{Name: "my-repo", Status: "Running", Config: map[string]string{}}}}
	a, _ := testApp(f)
	t0 := a.Now()
	until, err := a.reserveSetup(context.Background(), "my-repo", "my-repo.a", false, true, false, "")
	if err != nil || !until.Equal(t0.Add(jobrun.RepoLease)) {
		t.Fatalf("reserveSetup = %v, %v", until, err)
	}
	if got := f.inst("my-repo").Config; got[jobrun.SetupKey] != jobrun.SetupUntil("my-repo.a", until) || got[expiresKey] != jobrun.ProtectedExpiry {
		t.Fatalf("config after the reservation = %v", got)
	}

	// An older client's 10 minutes stays.
	f.inst("my-repo").Config[jobrun.SetupKey] = jobrun.SetupValue("my-repo.old", t0)
	if until, err := a.reserveSetup(context.Background(), "my-repo", "my-repo.a", false, true, false, ""); err != nil || !until.Equal(t0.Add(jobrun.SetupTTL)) {
		t.Fatalf("over an older client's reservation: %v, %v", until, err)
	}

	// Run B took the key with a lease ending before A's renewal would.
	f.inst("my-repo").Config[jobrun.SetupKey] = jobrun.SetupUntil("my-repo.b", t0.Add(time.Minute))
	a.Now = func() time.Time { return t0.Add(2 * time.Minute) }
	until, err = a.renewSetup(context.Background(), "my-repo", "my-repo.a")
	if want := t0.Add(2*time.Minute + jobrun.RepoLease); err != nil || !until.Equal(want) ||
		f.inst("my-repo").Config[jobrun.SetupKey] != jobrun.SetupUntil("my-repo.a", want) {
		t.Fatalf("renewSetup = %v, %v; config %v", until, err, f.inst("my-repo").Config)
	}

	// A throwaway keeps SetupTTL.
	if until, err := a.reserveSetup(context.Background(), "my-repo", "my-repo.c", false, false, false, ""); err != nil || !until.Equal(a.Now().Add(jobrun.SetupTTL)) {
		t.Fatalf("a throwaway's reservation = %v, %v", until, err)
	}
}

// A run whose lease ran out during the upload never starts its job: the box
// may have been stopped or made again, and the start would record a failed
// checkout that looks like a failed test.
func TestRunWhoseLeaseRanOutRunsNothing(t *testing.T) {
	f := &fakePC{t: t, insts: []instance{{Name: "my-repo", Status: "Running"}}, log: "ok\n", exit: "0\n"}
	a, out := testApp(f)
	t0 := a.Now()
	now := t0
	a.Now = func() time.Time { return now }
	a.LeaseEvery = time.Hour // no renewal in time
	f.afterBundle = func(string) { now = t0.Add(jobrun.RepoLease) }
	var notices []string
	a.Notify = func(n jobNotice) { notices = append(notices, n.Event) }
	started := false
	f.onStart = func() { started = true }
	r, err := a.Run(context.Background(), RunOpts{Dir: newRepo(t), Cmd: []string{"go", "test"}})
	if err == nil || !strings.Contains(err.Error(), "nothing ran") || r.Code != 1 {
		t.Fatalf("Run = %+v, %v\n%s", r, err, out)
	}
	if started || strings.Contains(strings.Join(notices, " "), "starting_job") || strings.Contains(out.String(), "box: job ") {
		t.Fatalf("the job was started: notices %v\n%s", notices, out)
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
