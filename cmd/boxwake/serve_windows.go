//go:build windows

package main

import (
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	tcpBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 64<<10)
			return &b
		},
	}
	procBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 1<<20)
			return &b
		},
	}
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

var tailscaleServiceUTF16 = windows.StringToUTF16Ptr(tailscaleService)

// viaServe says whether the connection from peer to local was made by Tailscale, which is
// where `tailscale serve`'s proxy runs. Every local program reaches the waker's loopback
// port, and any of them can send the login header serve sets, so the header counts only on
// a connection Tailscale itself made. The connection's owner is read from Windows's own
// table, which a caller can't write.
//
// It vouches for the connection, not for what is sent on it: serve's HTTP proxy
// (`tailscale serve --https=<port> http://127.0.0.1:<port>`) writes the login header
// itself, but a TCP forward to this port would pass a caller's bytes through untouched.
//
// It doesn't keep the machine's own programs out altogether. One that asks through serve's
// address is, to Tailscale, the machine's own login, and gets in if that login is an owner.
//
// A request costs one table read, one service query and, unless the service's own process
// made the connection, one list of the machine's processes: a few milliseconds together.
// Nothing runs between requests.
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
	procs, err := processesFor(pid, svc)
	if err != nil {
		return false, err
	}
	return fromTailscale(pid, svc, procs), nil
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
	bp := tcpBufPool.Get().(*[]byte)
	buf := *bp
	defer func() {
		if cap(buf) <= 4<<20 {
			*bp = buf
			tcpBufPool.Put(bp)
		}
	}()
	size := uint32(len(buf))
	for try := 0; ; try++ {
		if uint32(len(buf)) < size {
			buf = make([]byte, size)
		}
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
		// A closed connection's row lingers a while with no owner.
		if row.PID != 0 && row.local() == peer && row.remote() == local {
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
	var p *uint16
	if name == tailscaleService {
		p = tailscaleServiceUTF16
	} else {
		var err error
		p, err = windows.UTF16PtrFromString(name)
		if err != nil {
			return 0, err
		}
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

// processes lists every process on the machine. Unlike a process's own handle, the list
// is open to an ordinary account for the system's processes too.
func processes() (map[uint32]process, error) {
	return queryProcesses(false, 0, 0)
}

// processesFor returns only the entries for pidA and pidB from the machine's process
// table, avoiding allocating a full process map and hundreds of ImageName strings.
func processesFor(pidA, pidB uint32) (map[uint32]process, error) {
	return queryProcesses(true, pidA, pidB)
}

func queryProcesses(filter bool, pidA, pidB uint32) (map[uint32]process, error) {
	bp := procBufPool.Get().(*[]byte)
	buf := *bp
	defer func() {
		if cap(buf) <= 8<<20 {
			*bp = buf
			procBufPool.Put(bp)
		}
	}()
	size := uint32(len(buf))
	for try := 0; ; try++ {
		if uint32(len(buf)) < size {
			buf = make([]byte, size)
		}
		var need uint32
		err := windows.NtQuerySystemInformation(windows.SystemProcessInformation, unsafe.Pointer(&buf[0]), size, &need)
		if err == nil {
			break
		}
		if err != windows.STATUS_INFO_LENGTH_MISMATCH || try == 4 {
			return nil, fmt.Errorf("listing processes: %w", err)
		}
		size = max(need, size) + 64<<10 // processes start between the two calls
	}
	initCap := 2
	if !filter {
		initCap = 256
	}
	out := make(map[uint32]process, initCap)
	entry := unsafe.Sizeof(windows.SYSTEM_PROCESS_INFORMATION{})
	for off := uintptr(0); ; {
		if off+entry > uintptr(len(buf)) {
			return nil, errors.New("listing processes: the list runs past its buffer")
		}
		p := (*windows.SYSTEM_PROCESS_INFORMATION)(unsafe.Pointer(&buf[off]))
		pid := uint32(p.UniqueProcessID)
		if !filter || pid == pidA || pid == pidB {
			var name string
			if !filter || pid == pidA {
				name = p.ImageName.String()
			}
			out[pid] = process{parent: uint32(p.InheritedFromUniqueProcessID), created: p.CreateTime,
				name: name, session: p.SessionID}
			if filter && len(out) == 2 {
				return out, nil
			}
		}
		if p.NextEntryOffset == 0 {
			return out, nil
		}
		off += uintptr(p.NextEntryOffset)
	}
}
