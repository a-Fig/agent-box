//go:build windows

package main

import (
	"net"
	"net/netip"
	"os"
	"testing"
)

// dialSelf connects to a listener of the test's own and returns both ends' addresses as the
// accepting side sees them: the test process made the connection.
func dialSelf(t *testing.T) (peer, local netip.AddrPort) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	c, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	s, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return netip.MustParseAddrPort(s.RemoteAddr().String()), netip.MustParseAddrPort(s.LocalAddr().String())
}

func TestConnOwnerNamesTheProcessThatDialled(t *testing.T) {
	peer, local := dialSelf(t)
	pid, err := connOwner(peer, local)
	if err != nil || pid != uint32(os.Getpid()) {
		t.Fatalf("owner of %s -> %s = %d, %v; want this process, %d", peer, local, pid, err, os.Getpid())
	}
	// The accepting end belongs to the listener, so asked the wrong way round it is no
	// caller's connection; and an address nobody holds has no owner.
	if pid, err := connOwner(netip.AddrPortFrom(peer.Addr(), 1), local); err == nil {
		t.Fatalf("a port nobody dialled from has owner %d", pid)
	}
	if _, err := connOwner(netip.MustParseAddrPort("[::1]:5000"), local); err == nil {
		t.Fatal("an IPv6 peer was read from the IPv4 table")
	}
	parent, exe, err := processParent(uint32(os.Getpid()))
	if err != nil || parent != uint32(os.Getppid()) || exe == "" {
		t.Fatalf("this process's parent = %d (%q), %v; want %d", parent, exe, err, os.Getppid())
	}
}

// A program on the machine that connects to the waker itself is not tailscale serve,
// whatever headers it sends: with Tailscale running it is told apart, and without it (CI)
// nothing can be vouched for.
func TestViaServeRefusesALocalProgram(t *testing.T) {
	peer, local := dialSelf(t)
	if ok, err := viaServe(peer, local); ok {
		t.Fatalf("the test's own connection passed as tailscale serve's (err %v)", err)
	}
	if pid, err := servicePID("no-such-service-agent-box"); err == nil {
		t.Fatalf("a service that doesn't exist has process %d", pid)
	}
}
