//go:build windows

package main

import (
	"errors"
	"fmt"
	"net/netip"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	iphlpapi                = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetExtendedTcpTable = iphlpapi.NewProc("GetExtendedTcpTable")
)

// tailscaleService is the Windows service that runs tailscaled. `tailscale serve`'s proxy
// lives in it, or in the worker process it starts (seen on Tailscale for Windows,
// 2026-12-09: the service is one tailscaled.exe and the proxy's connections belong to a
// second one, its child).
const tailscaleService = "Tailscale"

// viaServe says whether the connection from peer to local was made by `tailscale serve`.
// Every local program reaches the waker's loopback port, and any of them can send the login
// header serve sets, so the header counts only on a connection Tailscale itself made. The
// connection's owner is read from Windows's own table, which a caller can't write.
//
// It costs one table read and one service query a request, and nothing between requests.
func viaServe(peer, local netip.AddrPort) (bool, error) {
	pid, err := connOwner(peer, local)
	if err != nil {
		return false, err
	}
	svc, err := servicePID(tailscaleService)
	if err != nil {
		return false, err
	}
	if pid == svc {
		return true, nil
	}
	parent, exe, err := processParent(pid)
	if err != nil {
		return false, err
	}
	return parent == svc && exe == "tailscaled.exe", nil
}

// tcpRow is MIB_TCPROW_OWNER_PID. The addresses and ports are in network byte order.
type tcpRow struct {
	State      uint32
	LocalAddr  [4]byte
	LocalPort  uint32
	RemoteAddr [4]byte
	RemotePort uint32
	PID        uint32
}

func (r tcpRow) local() netip.AddrPort {
	return netip.AddrPortFrom(netip.AddrFrom4(r.LocalAddr), tablePort(r.LocalPort))
}
func (r tcpRow) remote() netip.AddrPort {
	return netip.AddrPortFrom(netip.AddrFrom4(r.RemoteAddr), tablePort(r.RemotePort))
}

// tablePort reads a port as the TCP table holds it: big-endian in the low two bytes.
func tablePort(p uint32) uint16 { return uint16(p&0xff)<<8 | uint16(p>>8&0xff) }

const tcpTableOwnerPIDConnections = 4 // TCP_TABLE_OWNER_PID_CONNECTIONS

// connOwner is the process that owns the peer's end of the connection from peer to local:
// the socket whose own address is peer and whose far end is local. Only IPv4 is read, and
// loadConfig lets the waker listen nowhere else.
func connOwner(peer, local netip.AddrPort) (uint32, error) {
	peer, local = netip.AddrPortFrom(peer.Addr().Unmap(), peer.Port()), netip.AddrPortFrom(local.Addr().Unmap(), local.Port())
	if !peer.Addr().Is4() || !local.Addr().Is4() {
		return 0, fmt.Errorf("can't tell who made the connection from %s to %s: only IPv4 is read", peer, local)
	}
	size := uint32(64 << 10)
	var buf []byte
	for try := 0; ; try++ {
		buf = make([]byte, size)
		r, _, _ := procGetExtendedTcpTable.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0,
			windows.AF_INET, tcpTableOwnerPIDConnections, 0)
		if r == 0 {
			break
		}
		// The table grew between the two calls: size now says how much it needs.
		if windows.Errno(r) != windows.ERROR_INSUFFICIENT_BUFFER || try == 4 || size == 0 {
			return 0, fmt.Errorf("reading the TCP table: %w", windows.Errno(r))
		}
	}
	n := *(*uint32)(unsafe.Pointer(&buf[0]))
	if uint64(n)*uint64(unsafe.Sizeof(tcpRow{}))+4 > uint64(len(buf)) {
		return 0, errors.New("reading the TCP table: it is longer than the buffer")
	}
	if n == 0 {
		return 0, fmt.Errorf("no connection from %s to %s in the TCP table", peer, local)
	}
	for _, row := range unsafe.Slice((*tcpRow)(unsafe.Pointer(&buf[4])), n) {
		if row.local() == peer && row.remote() == local {
			return row.PID, nil
		}
	}
	return 0, fmt.Errorf("no connection from %s to %s in the TCP table", peer, local)
}

// servicePID is the process a running service's main program is. Asking needs no rights
// beyond an ordinary account's.
func servicePID(name string) (uint32, error) {
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return 0, fmt.Errorf("opening the service manager: %w", err)
	}
	defer windows.CloseServiceHandle(scm)
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	svc, err := windows.OpenService(scm, p, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return 0, fmt.Errorf("opening the %s service: %w", name, err)
	}
	defer windows.CloseServiceHandle(svc)
	var st windows.SERVICE_STATUS_PROCESS
	var needed uint32
	if err := windows.QueryServiceStatusEx(svc, windows.SC_STATUS_PROCESS_INFO, (*byte)(unsafe.Pointer(&st)),
		uint32(unsafe.Sizeof(st)), &needed); err != nil {
		return 0, fmt.Errorf("asking the %s service for its process: %w", name, err)
	}
	if st.ProcessId == 0 {
		return 0, fmt.Errorf("the %s service isn't running", name)
	}
	return st.ProcessId, nil
}

// processParent is the process that started pid, and pid's program name.
func processParent(pid uint32) (parent uint32, exe string, err error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, "", fmt.Errorf("listing processes: %w", err)
	}
	defer windows.CloseHandle(snap)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		if e.ProcessID == pid {
			return e.ParentProcessID, windows.UTF16ToString(e.ExeFile[:]), nil
		}
	}
	return 0, "", fmt.Errorf("process %d isn't running any more", pid)
}
