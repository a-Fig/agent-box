// boxwake is an overflow host's waker (#439): the one agent-box process that runs while
// the host is idle. It runs outside the host's runtime (the WSL distro with Incus and boxd)
// and says whether that runtime is up, so box shows the host as asleep without waking it.
// It listens on loopback; `tailscale serve` puts it on the tailnet for the owner only.
// Starting the runtime on demand and stopping it when idle come in later steps.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/version"
	"github.com/a-Fig/agent-box/internal/wake"
)

// defaultListen is the loopback address `tailscale serve` proxies to. boxd has 7766.
const defaultListen = "127.0.0.1:7790"

// config is boxwake.json, beside the tray's boxtray.json (%APPDATA%\agent-box on Windows).
type config struct {
	// Distro is the WSL distro that holds this host's runtime. boxwake only ever looks at,
	// and later starts and stops, this one distro.
	Distro string `json:"distro"`
	// Owners are the tailnet logins allowed to ask. Empty lets nobody in.
	Owners []string `json:"owners"`
	// Listen is the loopback address to serve on.
	Listen string `json:"listen"`
	// Disk is a folder on the drive that holds the distro's disk, for the free-space reading.
	// Empty is the system drive. One that can't be read stops boxwake at start.
	Disk string `json:"disk"`
}

var validDistro = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func loadConfig(path string) (config, error) {
	var c config
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	if c.Distro = strings.TrimSpace(c.Distro); !validDistro.MatchString(c.Distro) {
		return c, fmt.Errorf("%s: distro %q must name this host's WSL distro", path, c.Distro)
	}
	if c.Listen == "" {
		c.Listen = defaultListen
	}
	host, port, err := net.SplitHostPort(c.Listen)
	// IPv4, because that is the table viaServe reads to see who made a connection.
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() || ip.To4() == nil {
		return c, fmt.Errorf("%s: listen %q must be an IPv4 loopback address: tailscale serve is what puts the waker on the tailnet", path, c.Listen)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return c, fmt.Errorf("%s: listen %q needs a port for tailscale serve to proxy to", path, c.Listen)
	}
	return c, nil
}

func defaultConfigPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "boxwake.json"
	}
	return filepath.Join(dir, "agent-box", "boxwake.json")
}

func main() {
	cfgPath := flag.String("config", defaultConfigPath(), "config file")
	logPath := flag.String("log", "", "append the log to this file instead of standard error")
	showVersion := flag.Bool("version", false, "print the release and commit this boxwake was built from, and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version.Text("boxwake", version.Get()))
		return
	}
	if *logPath != "" {
		f, err := os.OpenFile(*logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			log.Fatalf("boxwake: %v", err)
		}
		defer f.Close()
		log.SetOutput(f)
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatalf("boxwake: %v", err)
	}
	read, err := newReader(cfg)
	if err != nil {
		log.Fatalf("boxwake: %v", err)
	}
	if len(cfg.Owners) == 0 {
		log.Printf("boxwake: %s names no owners, so nobody may ask", *cfgPath)
	}
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           (&wake.Server{Owners: cfg.Owners, ViaServe: viaServe, Read: read, Logf: log.Printf}).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       2 * time.Minute, // serve keeps its connections open between questions
	}
	// It holds nothing to finish or save, so it has no shutdown of its own: ending the
	// process ends it.
	log.Printf("boxwake: %s, distro %s, on %s", version.Text("boxwake", version.Get()), cfg.Distro, cfg.Listen)
	log.Fatalf("boxwake: %v", srv.ListenAndServe())
}
