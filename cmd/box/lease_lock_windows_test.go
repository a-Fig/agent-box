//go:build windows

package main

import (
	"context"
	"os"
	"testing"
	"time"
)

// A reader holding a lease file open (leaseHeld takes no lock) must not leave
// the lease in place after its holder releases it (#350).
func TestReleaseLeaseWaitsOutAReader(t *testing.T) {
	a := reconciliationApp(t, t.TempDir())
	job := testBareJobID
	token, err := a.acquireLease(context.Background(), job, ".watch", watchLease)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(a.statePath(job, ".watch"))
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		reader.Close()
	}()
	a.releaseLease(job, ".watch", token)
	if a.exists(job, ".watch") {
		t.Fatal("the lease outlived its release while a reader had it open")
	}
}
