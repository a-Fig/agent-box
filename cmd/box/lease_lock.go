package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// lockLeases serializes lease changes between processes. The lock file stays
// in place so each opener locks the same file, including after a crash. It tries
// once even when ctx has ended: opening the file on a slow disk can take all of
// lockLeasesBriefly's wait, and a release that then gave up left the lease held (#743).
func (a *App) lockLeases(ctx context.Context) (*os.File, error) {
	if a.StateDir == "" {
		return nil, errors.New("no state directory")
	}
	return openLocked(ctx, filepath.Join(a.StateDir, ".lease-lock"))
}

// openLocked opens the lock file at p, creating it, and waits for its lock until ctx ends. Closing
// the file, or the process ending, releases it.
func openLocked(ctx context.Context, p string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		locked, err := tryLeaseLockFile(f)
		if err != nil {
			f.Close()
			return nil, err
		}
		if locked {
			return f, nil
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// retryInUse runs fn again for up to about 100ms while Windows says the file is
// open elsewhere. leaseHeld reads a lease without the lock, and on Windows a
// reader blocks removing the file for that moment. Before this, a
// release that met a reader left the lease in place until it expired, which
// delayed a failed push's retry by up to the lease's length (#350).
func retryInUse(fn func() error) error {
	err := fn()
	for i := 0; i < 50 && fileInUse(err); i++ {
		time.Sleep(2 * time.Millisecond)
		err = fn()
	}
	return err
}

// Housekeeping is best-effort. A suspended lock holder should not strand a
// cancelled watcher or delay an unrelated tool call.
func (a *App) lockLeasesBriefly() (*os.File, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	return a.lockLeases(ctx)
}
