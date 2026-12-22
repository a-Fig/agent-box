package main

import (
	"bytes"
	"strconv"
	"strings"
)

// cpuPct is how busy the machine was between two readings of its idle and busy CPU time.
// Windows adds up per-CPU counters without a lock, so on an idle machine a reading can step
// backwards: that reads as 0, never as a wrapped-around number.
func cpuPct(idle0, busy0, idle1, busy1 uint64) float64 {
	if idle1 < idle0 || busy1 < busy0 {
		return 0
	}
	idle, busy := idle1-idle0, busy1-busy0
	if idle+busy == 0 {
		return 0
	}
	return 100 * float64(busy) / float64(idle+busy)
}

func isWSLSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\v' || b == '\f'
}

// distroListed reports whether `wsl.exe -l --running -q` output names the distro. wsl.exe
// prints UTF-16, so the NULs (and BOM) are skipped in a single zero-alloc pass.
func distroListed(out []byte, distro string) bool {
	if distro == "" {
		return false
	}
	if len(out) >= 2 && out[0] == 0xff && out[1] == 0xfe {
		out = out[2:]
	}
	var buf [128]byte
	n := 0
	overflow := false
	matchLine := func() bool {
		if overflow {
			n, overflow = 0, false
			return false
		}
		s, e := 0, n
		for s < e && isWSLSpace(buf[s]) {
			s++
		}
		for e > s && isWSLSpace(buf[e-1]) {
			e--
		}
		n = 0
		if e-s != len(distro) {
			return false
		}
		return strings.EqualFold(string(buf[s:e]), distro)
	}
	for _, b := range out {
		if b == 0 {
			continue
		}
		if b == '\n' {
			if matchLine() {
				return true
			}
			continue
		}
		if n < len(buf) {
			buf[n] = b
			n++
		} else {
			overflow = true
		}
	}
	return matchLine()
}

// allActive reports whether `systemctl is-active <n units>` printed "active" for every one.
// It prints one word a unit, last, and nothing when systemd itself isn't up yet. Only those
// last n words are judged, so a notice wsl.exe prints first doesn't read as a unit.
func allActive(out []byte, n int) bool {
	lines := strings.Fields(string(bytes.ReplaceAll(out, []byte{0}, nil)))
	if n == 0 || len(lines) < n {
		return false
	}
	for _, line := range lines[len(lines)-n:] {
		if line != "active" {
			return false
		}
	}
	return true
}

// vmCaps holds the caps the waker asks for inside what the distro itself has: `nproc` and
// /proc/meminfo's MemTotal line, as vmRead prints them. WSL's VM may have less memory than
// Windows has free (its default ceiling is half the machine's), and boxes can't have more
// than 3/4 of it or its CPUs, the caps provision/setup-host.sh gives a server. Output
// that can't be read leaves the caps as asked.
func vmCaps(out []byte, cpus int, memory int64) (int, int64) {
	f := strings.Fields(string(bytes.ReplaceAll(out, []byte{0}, nil)))
	// "16", "MemTotal:", "8040228", "kB"
	if len(f) < 4 || f[1] != "MemTotal:" {
		return cpus, memory
	}
	if n, err := strconv.Atoi(f[0]); err == nil && n > 0 {
		cpus = min(cpus, n)
	}
	if kb, err := strconv.ParseInt(f[2], 10, 64); err == nil && kb > 0 {
		memory = min(memory, kb<<10*3/4>>30<<30)
	}
	return cpus, memory
}

// wslMemory is the most memory WSL's VM may have on a machine with total bytes of RAM, given
// the text of %USERPROFILE%\.wslconfig (empty when there is none): its [wsl2] memory= key, and
// otherwise WSL's default, half the machine. A value it can't read is taken as the default.
func wslMemory(cfg string, total int64) int64 {
	section := ""
	for _, line := range strings.Split(cfg, "\n") {
		line, _, _ = strings.Cut(strings.TrimPrefix(line, "\ufeff"), "#") // a comment ends the line
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			section = strings.ToLower(line)
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok || section != "[wsl2]" || !strings.EqualFold(strings.TrimSpace(key), "memory") {
			continue
		}
		// WSL writes sizes as 8GB or 512MB, and means powers of two.
		val = strings.ToUpper(strings.TrimSpace(val))
		if num, ok := strings.CutSuffix(val, "GB"); ok {
			if n, err := strconv.ParseInt(num, 10, 64); err == nil && n > 0 {
				return min(n*(1<<30), total)
			}
		} else if num, ok := strings.CutSuffix(val, "MB"); ok {
			if n, err := strconv.ParseInt(num, 10, 64); err == nil && n > 0 {
				return min(n*(1<<20), total)
			}
		}
	}
	return total / 2
}

// vmRead is the shell line whose output vmCaps reads.
const vmRead = "nproc; grep MemTotal: /proc/meminfo"
