// boxwake is an overflow host's waker (#439): the one agent-box process that runs while
// the host is idle. It runs outside the host's runtime (the WSL distro with Incus and boxd)
// and says whether that runtime is up, so box shows the host as asleep without waking it.
// It listens on loopback; `tailscale serve` puts it on the tailnet for the owner only.
// It starts the runtime when a run asks, and shuts it down once it has idled.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/update"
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
	// IdleShutdown is how long the runtime holds nothing before boxwake shuts it down, like
	// "5m". Empty is two minutes; "off" leaves it running until its owner stops it.
	IdleShutdown string `json:"idleShutdown"`

	idleAfter time.Duration // IdleShutdown as read; 0 is off
}

// minIdleShutdown keeps a typo from shutting the runtime down under a run that just woke it.
const minIdleShutdown = 30 * time.Second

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
	switch v := strings.TrimSpace(c.IdleShutdown); v {
	case "":
		c.idleAfter = wake.IdleAfter
	case "off":
	default:
		d, err := time.ParseDuration(v)
		if err != nil || d < minIdleShutdown {
			return c, fmt.Errorf(`%s: idleShutdown %q must be "off" or a time of %s or more, like "5m"`, path, v, minIdleShutdown)
		}
		c.idleAfter = d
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
	updateTo := flag.String("update", "", "install this release, like v0.3.0, in this boxwake's place, and exit")
	replacing := flag.Bool(afterUpdate, false, "set by a boxwake that starts this one in its place")
	flag.Parse()
	if *showVersion {
		fmt.Println(version.Text("boxwake", version.Get()))
		return
	}
	if *updateTo != "" {
		// By hand: AGENT_BOX_NO_UPDATE stops the hourly check, not this.
		u, err := newSelfUpdater(version.Tag, func(f string, a ...any) { fmt.Printf("boxwake: "+f+"\n", a...) })
		if err == nil {
			err = u.Install(context.Background(), *updateTo)
		}
		if err != nil {
			log.Fatalf("boxwake: -update %s: %v", *updateTo, err)
		}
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
	if !onlyWaker(cfg.Listen, *replacing) {
		log.Printf("boxwake: another boxwake serves %s already: leaving it to that one", cfg.Listen)
		return
	}
	if len(cfg.Owners) == 0 {
		log.Printf("boxwake: %s names no owners, so nobody may ask", *cfgPath)
	}
	waker := &wake.Server{Owners: cfg.Owners, ViaServe: viaServe, Read: read, Logf: log.Printf}
	if cfg.idleAfter > 0 {
		go waker.WatchIdle(context.Background(), cfg.idleAfter)
	}
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           waker.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       2 * time.Minute, // serve keeps its connections open between questions
	}
	// It holds nothing to finish or save, so it has no shutdown of its own: ending the
	// process ends it.
	idle := "idle shutdown off"
	if cfg.idleAfter > 0 {
		idle = "idle shutdown after " + cfg.idleAfter.String()
	}
	log.Printf("boxwake: %s, distro %s, on %s, %s", version.Text("boxwake", version.Get()), cfg.Distro, cfg.Listen, idle)
	updateItself(waker)
	log.Fatalf("boxwake: %v", srv.Serve(listenWhenFree(cfg.Listen, listenRetry, log.Printf)))
}

// afterUpdate is the flag a waker passes to the one it starts in its place.
const afterUpdate = "after-update"

// updateItself keeps this boxwake on its channel's release, unless it is a dev build or
// AGENT_BOX_NO_UPDATE is set.
func updateItself(waker *wake.Server) {
	if version.Tag == "" {
		return
	}
	if update.EnvOff(os.Getenv(update.NoUpdateEnv)) {
		log.Printf("boxwake: updates off (%s)", update.NoUpdateEnv)
		return
	}
	u, err := newSelfUpdater(version.Tag, log.Printf)
	if err != nil {
		log.Printf("boxwake: updates off (%v)", err)
		return
	}
	args := slices.DeleteFunc(slices.Clone(os.Args[1:]), func(a string) bool { return a == "-"+afterUpdate })
	u.Restart = func() (err error) {
		waker.HandOver(func() {
			if err = startInPlace(u.Exe, append(args, "-"+afterUpdate)); err == nil {
				log.Printf("boxwake: the %s on disk takes over from this %s", u.disk, u.Tag)
				os.Exit(0)
			}
		})
		return err
	}
	go u.watch(context.Background())
}

// listenRetry is how often the waker asks again for a port another program holds.
const listenRetry = 30 * time.Second

// listenWhenFree listens on addr, waiting for it when something else has it. The waker starts
// at logon and nothing restarts it, so one that gave up would leave the host asleep for good
// with nothing saying why; the first live install found its port held by a leftover dev
// server (2026-12-10). It says so once, then asks again every interval until the port is free.
func listenWhenFree(addr string, every time.Duration, logf func(string, ...any)) net.Listener {
	for said := false; ; time.Sleep(every) {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			if said {
				logf("boxwake: %s is free now: listening", addr)
			}
			return ln
		}
		if !said {
			logf("boxwake: %v. Something else holds the port: the waker waits for it and answers nobody until then", err)
			said = true
		}
	}
}
