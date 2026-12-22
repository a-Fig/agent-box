package main

import "strings"

// distro is the WSL distro agent-box runs in.
const distro = "agents"

func isWSLSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\v' || b == '\f'
}

// distroNames are the lines of `wsl.exe -l --running -q` output. wsl.exe
// prints UTF-16, so drop the NULs (and BOM) in a single pass.
func distroNames(out []byte) (names []string) {
	if len(out) >= 2 && out[0] == 0xff && out[1] == 0xfe {
		out = out[2:]
	}
	var line []byte
	flush := func() {
		s, e := 0, len(line)
		for s < e && isWSLSpace(line[s]) {
			s++
		}
		for e > s && isWSLSpace(line[e-1]) {
			e--
		}
		if e > s {
			names = append(names, string(line[s:e]))
		}
		line = line[:0]
	}
	for _, b := range out {
		if b == 0 {
			continue
		}
		if b == '\n' {
			flush()
			continue
		}
		line = append(line, b)
	}
	flush()
	return names
}

// distroListed reports whether that output names the distro, without allocating.
func distroListed(out []byte, target string) bool {
	if target == "" {
		return false
	}
	if len(out) >= 2 && out[0] == 0xff && out[1] == 0xfe {
		out = out[2:]
	}
	// Stack buffer for one trimmed ASCII/UTF-8 line (distro names are short).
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
		if e-s != len(target) {
			return false
		}
		return strings.EqualFold(string(buf[s:e]), target)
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
