package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "boxwake.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadConfig(t *testing.T) {
	c, err := loadConfig(writeConfig(t, `{"distro":" agents-overflow ","owners":["owner@example.com"]}`))
	if err != nil || c.Distro != "agents-overflow" || c.Listen != defaultListen || len(c.Owners) != 1 {
		t.Fatalf("config = %+v, %v", c, err)
	}
	for name, c := range map[string]struct{ body, want string }{
		"no distro":           {`{"owners":["owner@example.com"]}`, "must name this host's WSL distro"},
		"a distro with flags": {`{"distro":"agents --shutdown"}`, "must name this host's WSL distro"},
		"off loopback":        {`{"distro":"agents","listen":"0.0.0.0:7790"}`, "must be a loopback address"},
		"not JSON":            {`distro: agents`, "boxwake.json"},
	} {
		if _, err := loadConfig(writeConfig(t, c.body)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func TestDistroListed(t *testing.T) {
	utf16 := func(s string) []byte {
		out := []byte{0xff, 0xfe}
		for _, b := range []byte(s) {
			out = append(out, b, 0)
		}
		return out
	}
	running := utf16("docker-desktop\r\nAgents-Overflow\r\n")
	if !distroListed(running, "agents-overflow") {
		t.Error("the distro is listed, whatever its case")
	}
	if distroListed(running, "agents") {
		t.Error("another distro's name is only a prefix of a running one")
	}
	if distroListed(utf16("There are no running distributions.\r\n"), "agents") || distroListed(nil, "agents") {
		t.Error("nothing runs")
	}
}
