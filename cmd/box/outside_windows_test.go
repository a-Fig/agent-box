//go:build windows

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStartOutsideJob(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a folder")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// It runs in dir, and an argument with spaces arrives whole.
	if err := startOutsideJob(dir, os.Getenv("ComSpec"), "/c", "mkdir", "made here"); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "made here")); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the process didn't run in its folder")
		}
	}
	if err := startOutsideJob(dir, filepath.Join(dir, "missing.exe")); err == nil {
		t.Error("a program that doesn't exist started")
	}
}
