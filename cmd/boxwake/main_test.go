package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/wake"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "boxwake.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAllActive(t *testing.T) {
	for out, want := range map[string]bool{
		"active\nactive\nactive\n":                           true,
		"active\r\nactive\r\nactive\r\n":                     true,
		"active\ninactive\nactive\n":                         false, // systemctl exits 0 for this with --quiet
		"active\nactivating\nactive\n":                       false,
		"active\nactive\n":                                   false,
		"wsl: a notice of its own\nactive\nactive\nactive\n": true,
		"wsl: a notice of its own\nactive\nfailed\nactive\n": false,
		"": false, // systemd isn't up yet
		"System has not been booted with systemd as init system (PID 1). Can't operate.\n": false,
	} {
		if got := allActive([]byte(out), 3); got != want {
			t.Errorf("allActive(%q) = %v, want %v", out, got, want)
		}
	}
	if allActive(nil, 0) {
		t.Error("no units count as all active")
	}
}

func TestLoadConfig(t *testing.T) {
	c, err := loadConfig(writeConfig(t, `{"distro":" agents-overflow ","owners":["owner@example.com"]}`))
	if err != nil || c.Distro != "agents-overflow" || c.Listen != defaultListen || len(c.Owners) != 1 || c.idleAfter != wake.IdleAfter {
		t.Fatalf("config = %+v, %v", c, err)
	}
	for v, want := range map[string]time.Duration{"off": 0, " 5m ": 5 * time.Minute, "30s": 30 * time.Second} {
		c, err := loadConfig(writeConfig(t, `{"distro":"agents","idleShutdown":"`+v+`"}`))
		if err != nil || c.idleAfter != want {
			t.Errorf("idleShutdown %q = %s, %v, want %s", v, c.idleAfter, err, want)
		}
	}
	for name, c := range map[string]struct{ body, want string }{
		"no distro":           {`{"owners":["owner@example.com"]}`, "must name this host's WSL distro"},
		"a distro with flags": {`{"distro":"agents --shutdown"}`, "must name this host's WSL distro"},
		"off loopback":        {`{"distro":"agents","listen":"0.0.0.0:7790"}`, "must be an IPv4 loopback address"},
		"IPv6 loopback":       {`{"distro":"agents","listen":"[::1]:7790"}`, "must be an IPv4 loopback address"},
		"any port":            {`{"distro":"agents","listen":"127.0.0.1:0"}`, "needs a port"},
		"not JSON":            {`distro: agents`, "invalid character"},
		"a short idle spell":  {`{"distro":"agents","idleShutdown":"5s"}`, `must be "off" or a time of 30s or more`},
		"no idle spell":       {`{"distro":"agents","idleShutdown":"never"}`, `must be "off" or a time of 30s or more`},
	} {
		if _, err := loadConfig(writeConfig(t, c.body)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func TestCPUPct(t *testing.T) {
	for name, c := range map[string]struct {
		idle0, busy0, idle1, busy1 uint64
		want                       float64
	}{
		"a quarter busy":           {100, 100, 175, 125, 25},
		"all idle":                 {100, 100, 200, 100, 0},
		"no time passed":           {100, 100, 100, 100, 0},
		"busy went backwards":      {100, 100, 200, 90, 0},
		"idle went backwards":      {100, 100, 90, 200, 0},
		"both counters wrapped":    {^uint64(0) - 5, ^uint64(0) - 5, 10, 10, 0},
		"all busy, to the percent": {0, 0, 0, 2_000_000, 100},
	} {
		if got := cpuPct(c.idle0, c.busy0, c.idle1, c.busy1); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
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

// WSL's VM may have what .wslconfig's [wsl2] memory says, and half the machine without it.
func TestWSLMemoryReadsTheOwnersCeiling(t *testing.T) {
	const total = 16 << 30
	for name, c := range map[string]struct {
		cfg  string
		want int64
	}{
		"no file":                  {"", 8 << 30},
		"no memory key":            {"[wsl2]\r\nswap=4GB\r\n", 8 << 30},
		"a ceiling in GB":          {"\ufeff[wsl2]\r\nmemory=6GB\r\n[experimental]\r\nsparseVhd=true\r\n", 6 << 30},
		"in MB, spaced":            {"[WSL2]\n Memory = 4096MB \n", 4 << 30},
		"a unit without its B":     {"[wsl2]\nmemory=4G\n", 4 << 30},
		"plain bytes":              {"[wsl2]\nmemory=4294967296\n", 4 << 30},
		"in TB":                    {"[wsl2]\nmemory=1TB\n", total},
		"small letters, no size":   {"[wsl2]\nmemory=4gb\n", 8 << 30}, // WSL ignores it too
		"more than the machine":    {"[wsl2]\nmemory=64GB\n", total},
		"comments after both":      {"[wsl2] # mine\nmemory=6GB # for Docker\n", 6 << 30},
		"another section's key":    {"[experimental]\nmemory=2GB\n", 8 << 30},
		"a value nobody can read":  {"[wsl2]\nmemory=lots\n", 8 << 30},
		"quoted":                   {"[wsl2]\nmemory=\"4GB\" # mine\n", 4 << 30},
		"set twice":                {"[wsl2]\nmemory=4GB\nmemory=12GB\n", 4 << 30},
		"set twice, first no size": {"[wsl2]\nmemory=4gb\nmemory=12GB\n", 8 << 30},
	} {
		if got := wslMemory(c.cfg, total); got != c.want {
			t.Errorf("%s: wslMemory = %d, want %d", name, got, c.want)
		}
	}
}
