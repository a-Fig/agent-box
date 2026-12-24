//go:build windows

package main

import (
	"os"
	"strings"
	"testing"
)

// One waker serves an address: the Scheduled Task's next logon leaves it to one that updated itself.
func TestOnlyWaker(t *testing.T) {
	const listen = "127.0.0.1:47790" // a name only this test takes
	if !onlyWaker(listen, false) {
		t.Fatal("the first waker was turned away")
	}
	if onlyWaker(listen, false) {
		t.Error("a second waker for the same address was let in")
	}
	if !onlyWaker("127.0.0.1:47791", false) {
		t.Error("a waker for another address was turned away")
	}
}

func TestStartInPlaceSaysWhenTheNewOneEnds(t *testing.T) {
	if err := startInPlace(os.Getenv("ComSpec"), []string{"/c", "exit 3"}); err == nil || !strings.Contains(err.Error(), "ended at once: exit status 3") {
		t.Errorf("a program that ends at once: %v", err)
	}
	if err := startInPlace(os.Getenv("ComSpec"), []string{"/c", "ping -n 5 127.0.0.1 >nul"}); err != nil {
		t.Errorf("a program that runs: %v", err)
	}
}
