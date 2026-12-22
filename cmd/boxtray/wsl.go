package main

import (
	"bytes"
	"strings"
)

// distro is the WSL distro agent-box runs in.
const distro = "agents"

// distroNames are the lines of `wsl.exe -l --running -q` output. wsl.exe
// prints UTF-16, so drop the NULs (and BOM) first.
func distroNames(out []byte) (names []string) {
	out = bytes.ReplaceAll(out, []byte{0}, nil)
	out = bytes.TrimPrefix(out, []byte("\xff\xfe"))
	for _, line := range strings.Split(string(out), "\n") {
		if n := strings.TrimSpace(line); n != "" {
			names = append(names, n)
		}
	}
	return names
}

// distroListed reports whether that output names the distro.
func distroListed(out []byte, distro string) bool {
	for _, n := range distroNames(out) {
		if strings.EqualFold(n, distro) {
			return true
		}
	}
	return false
}
