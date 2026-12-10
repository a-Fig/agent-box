//go:build windows

package main

import (
	"context"
	"strings"
	"testing"
)

// The Windows calls answer with numbers a machine can have.
func TestMachineReading(t *testing.T) {
	read, err := newReader(config{Distro: "agents"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := read.Machine(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if m.CPUPct < 0 || m.CPUPct > 100 || m.MemTotal <= 0 || m.MemFree <= 0 || m.MemFree > m.MemTotal || m.DiskFree <= 0 || m.At.IsZero() {
		t.Fatalf("machine = %+v", m)
	}
	if _, err := newReader(config{Distro: "agents", Disk: `Q:\no\such\drive`}); err == nil {
		t.Error("a disk that isn't there must stop boxwake at start")
	}
}

// A distro this account doesn't have is an error, not "off", and wsl.exe isn't run for it.
func TestUpRefusesAnUnknownDistro(t *testing.T) {
	read, err := newReader(config{Distro: "agent-box-no-such-distro"})
	if err != nil {
		t.Fatal(err)
	}
	if up, err := read.Up(context.Background()); up || err == nil || !strings.Contains(err.Error(), "no WSL distro named") {
		t.Fatalf("Up = %v, %v", up, err)
	}
}
