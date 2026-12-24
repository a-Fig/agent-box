package main

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

// A cancelled command returns soon, even while a process it started still holds its output (#755).
func TestCancelledCommandDoesNotWaitForItsChildren(t *testing.T) {
	bash := gitBash(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, w := io.Pipe()
	go func() {
		io.ReadFull(r, make([]byte, 1)) // the child is running
		cancel()
		io.Copy(io.Discard, r)
	}()
	start := time.Now()
	_, err := (execRunner{}).Run(ctx, Cmd{Name: bash, Args: []string{"-c", "(echo x; exec sleep 40) & wait"}, Stdout: w})
	if took := time.Since(start); !errors.Is(err, context.Canceled) || took > 20*time.Second {
		t.Errorf("Run = %v after %s", err, took.Round(time.Second))
	}
}

// A command that ended by itself keeps all its output, however slowly it is read.
func TestSlowReaderGetsAllOutput(t *testing.T) {
	bash := gitBash(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, w := io.Pipe()
	n := make(chan int64)
	go func() {
		time.Sleep(cancelledPipeWait + time.Second)
		c, _ := io.Copy(io.Discard, r)
		n <- c
	}()
	_, err := (execRunner{}).Run(ctx, Cmd{Name: bash, Args: []string{"-c", "head -c 40000 /dev/zero"}, Stdout: w})
	w.Close()
	if got := <-n; err != nil || got != 40000 {
		t.Errorf("Run = %v, read %d bytes", err, got)
	}
}
