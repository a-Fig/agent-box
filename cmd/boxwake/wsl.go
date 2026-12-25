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

// distroListed reports whether `wsl.exe -l --running -q` output names the distro. wsl.exe
// prints UTF-16, so the NULs (and BOM) are dropped first. The tray reads the same output
// for the PC (cmd/boxtray/wsl.go).
func distroListed(out []byte, distro string) bool {
	out = bytes.ReplaceAll(out, []byte{0}, nil)
	out = bytes.TrimPrefix(out, []byte("\xff\xfe"))
	for _, line := range strings.Split(string(out), "\n") {
		if strings.EqualFold(strings.TrimSpace(line), distro) {
			return true
		}
	}
	return false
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
		for suffix, mult := range map[string]int64{"GB": 1 << 30, "MB": 1 << 20} {
			if n, err := strconv.ParseInt(strings.TrimSuffix(val, suffix), 10, 64); err == nil && strings.HasSuffix(val, suffix) && n > 0 {
				return min(n*mult, total)
			}
		}
	}
	return total / 2
}
