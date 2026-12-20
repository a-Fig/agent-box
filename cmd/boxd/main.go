// boxd is the agent-box dashboard server. It runs in the agents distro on the
// PC under systemd (agent-box-boxd.service), listens on 127.0.0.1:7766 and is
// put on the tailnet by `tailscale serve`. It polls Incus, keeps the history
// and serves the page and its API. See docs/ui.md.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/a-Fig/agent-box/internal/boxd"
	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mode"
	"github.com/a-Fig/agent-box/internal/update"
	"github.com/a-Fig/agent-box/internal/version"
	"github.com/a-Fig/agent-box/internal/wake"
)

func main() {
	cfgPath := flag.String("config", "/etc/agent-box/boxd.json", "config file")
	socket := flag.String("socket", "/var/lib/incus/unix.socket", "Incus's unix socket")
	page := flag.String("static", "", "serve the page from this folder instead of the embedded copy")
	showVersion := flag.Bool("version", false, "print the release and commit this boxd was built from, and exit")
	reap := flag.Bool("reap", false, "run one expiry pass without starting the HTTP service")
	project := flag.String("project", mode.Project, "Incus project for the expiry pass")
	dryRun := flag.Bool("dry-run", false, "report expiry decisions without writing or deleting")
	idle := flag.Bool("idle", false, "ask the running boxd what this host still holds: exit 0 for nothing, 3 with what it holds")
	drain := flag.Bool("drain", false, "like -idle, and when nothing is held the running boxd refuses new runs, for a shutdown")
	target := flag.Bool("update-target", false, "print the release update-boxd.sh installs over this boxd on -channel with -hold, or nothing, and exit")
	channel := flag.String("channel", "", "with -update-target: the host's update channel (off, stable or nightly)")
	hold := flag.String("hold", "", "with -update-target: the nightly the host went back to stable from")
	flag.Parse()
	if *showVersion {
		fmt.Println(version.Text("boxd", version.Get()))
		return
	}
	if *target {
		// update-boxd.sh asks the boxd it would replace, so the choice of release is internal/update's,
		// as the tray's is (#329). A boxd from before it fails on the flag, and the script takes the
		// latest stable release itself, as before.
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		rel, ok, err := update.Target(ctx, update.Client{}, *channel, version.Tag, *hold)
		if err != nil {
			fmt.Fprintln(os.Stderr, "boxd: update target:", err)
			os.Exit(1)
		}
		if ok {
			fmt.Println(rel.Tag)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if *idle || *drain {
		// An overflow host's waker asks before it shuts the runtime down (#439).
		cfg, err := boxd.LoadConfig(*cfgPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "boxd:", err)
			os.Exit(1)
		}
		// boxd's own limits for a drain are two Incus calls of 20 s each.
		actx, cancel := context.WithTimeout(ctx, 50*time.Second)
		reply, err := boxd.AskDrain(actx, cfg, *drain)
		cancel()
		if err != nil {
			fmt.Fprintln(os.Stderr, "boxd:", err)
			os.Exit(1)
		}
		if reply.Left != "" {
			fmt.Println(reply.Left)
			os.Exit(wake.ExitHolds)
		}
		return
	}
	if *reap {
		sock := boxd.NewSocket(*socket, *project)
		// The reaper gives an expired box whose job ended late the time it is still
		// owed, so it needs the host's role to know how long that is. Without a
		// readable config it keeps the always-on times.
		cfg, _ := boxd.LoadConfig(*cfgPath)
		w := &boxd.Watcher{Incus: sock, Now: time.Now, Logf: log.Printf, Overflow: cfg.Role == boxd.RoleOverflow}
		reapErr := w.ReapExpired(ctx, *dryRun)
		cacheStore := boxd.NewHostCacheStore(sock, boxd.HostCacheVolumeDir(*project))
		_, cacheErr := boxd.TrimGoCache(ctx, cacheStore, time.Now, *dryRun, log.Printf)
		_ = cacheStore.Close()
		if reapErr != nil {
			log.Fatalf("reaper: %v", reapErr)
		}
		if cacheErr != nil {
			log.Fatalf("reaper: cache trim: %v", cacheErr)
		}
		return
	}
	cfg, err := boxd.LoadConfig(*cfgPath)
	if err != nil {
		log.Fatalf("boxd: %v", err)
	}
	if len(cfg.Owners) == 0 {
		log.Printf("boxd: no owners in %s: every request will be refused", *cfgPath)
	}
	if err := boxd.CheckClient(os.Getenv, exec.LookPath); err != nil {
		log.Printf("boxd: WARNING: job scans, logs and queued starts will fail: %v", err)
	}
	hist, err := boxd.OpenHistory(cfg.HistoryDir, time.Now)
	if err != nil {
		log.Fatalf("boxd: history: %v", err)
	}
	queue, err := boxd.OpenQueue(cfg.QueueDir)
	if err != nil {
		log.Fatalf("boxd: queue: %v", err)
	}
	var ver *dash.Version
	if v := version.Get(); v.Commit != "" {
		start := time.Now().UTC().Truncate(time.Second)
		v.Since = &start
		v.UpdatesOff = updatesOff()
		ver = &v
	}
	w := &boxd.Watcher{Version: ver, Queue: queue, Priority: cfg.Priority, Overflow: cfg.Role == boxd.RoleOverflow, Whois: boxd.TailscaleWhois,
		Incus: boxd.NewSocket(*socket, mode.Project), Hist: hist, Now: time.Now,
		MachineID: cfg.MachineID, MachineName: cfg.MachineName, ControllerID: boxd.ControllerHostID(cfg), WSLMemory: wslMemory, HasGPU: hasGPU, NoTray: !inWSL() || cfg.Role == boxd.RoleOverflow, Logf: log.Printf,
	}
	w.Ports = &boxd.Ports{Owners: cfg.Owners, File: filepath.Join(filepath.Dir(cfg.HistoryDir), "ports.json"), Logf: log.Printf}
	go w.Ports.Run(ctx, w.Instances)
	go w.Run(ctx, cfg.CoolIdle())
	pub := boxd.NewPublisherFromConfig(cfg, w, log.Printf)
	if pub != nil {
		go pub.Run(ctx)
	}

	srv := &boxd.Server{
		W:               w,
		Updates:         &boxd.UpdateChecker{Lookup: update.Client{}, BaseCtx: ctx},
		ReuseThrowaways: cfg.ReuseThrowaways,
	}
	if *page != "" {
		srv.Page = os.DirFS(*page)
	}
	if pub != nil {
		srv.Controller = pub.Client
		go boxd.SyncFleet(ctx, w, pub.Client, time.Minute)
	}
	manager, err := boxd.NewManager(cfg.Manager)
	if err != nil {
		log.Fatalf("boxd: %v", err)
	}
	if manager != nil {
		log.Printf("boxd: serving the fleet manager's /v1/* (controller-v1)")
	}
	srv.Notes = boxd.NewHostNotesStore(cfg, manager, pub)
	api := boxd.Owners(cfg.Owners, srv.Handler())
	if cp := boxd.NewCommandPoller(cfg, pub, api, log.Printf); cp != nil {
		log.Printf("boxd: collecting dashboard controls from the controller")
		go cp.Run(ctx)
	} else if cfg.Controller != nil && cfg.Controller.Commands {
		log.Printf("boxd: WARNING: controller.commands is on but the controller isn't configured; controls disabled")
	}
	hs := &http.Server{
		Addr:              cfg.Listen,
		Handler:           boxd.SecurityHeaders(boxd.WithManager(manager, api)),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hs.Shutdown(sctx)
	}()
	if w.Overflow {
		// A drain from before the shutdown that this start follows (#439). A poll tries
		// again if Incus isn't answering yet.
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		if err := w.ClearStaleDrain(cctx); err != nil {
			log.Printf("boxd: clearing a drain from before this start: %v", err)
		}
		cancel()
	}
	log.Printf("boxd %s: listening on %s for %d owner(s)", version.Get(), cfg.Listen, len(cfg.Owners))
	if err := hs.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Printf("boxd: %v", err)
		os.Exit(1)
	}
}

// wslMemory is what the distro's VM holds: the memory Linux isn't leaving
// free, page cache included, since that is what vmmem holds on Windows.
func wslMemory() int64 {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer f.Close()
	var total, free int64
	var gotTotal, gotFree bool
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "MemTotal:") && !strings.HasPrefix(line, "MemFree:") {
			continue
		}
		k, v, _ := strings.Cut(line, ":")
		n, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 10, 64)
		switch k {
		case "MemTotal":
			total, gotTotal = n<<10, true
		case "MemFree":
			free, gotFree = n<<10, true
		}
		if gotTotal && gotFree {
			break
		}
	}
	return total - free
}

// inWSL reports whether boxd runs in WSL, on a Windows PC, where the tray applies modes. Elsewhere,
// as on a Linux server from provision/setup-host.sh, nothing does and the mode stays as set (#379).
func inWSL() bool {
	b, err := os.ReadFile("/proc/sys/kernel/osrelease")
	return err == nil && strings.Contains(strings.ToLower(string(b)), "microsoft")
}

// hasGPU is whether this distro can give a box a GPU: WSL's /dev/dxg, which a GPU box gets as a
// device (mode.GPUDevices).
func hasGPU() bool {
	_, err := os.Stat("/dev/dxg")
	return err == nil
}

// updatesOff says AGENT_BOX_NO_UPDATE turns agent-box-update.timer off, as update-boxd.sh reads it:
// from /etc/agent-box/update.env, the timer's environment file. The page says it overrides the
// host's choice. Read at start: a change shows after boxd restarts.
func updatesOff() bool {
	b, err := os.ReadFile("/etc/agent-box/update.env")
	if err != nil {
		return false
	}
	off := false
	for line := range strings.Lines(string(b)) {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && strings.TrimSpace(k) == update.NoUpdateEnv {
			off = update.EnvOff(strings.Trim(strings.TrimSpace(v), `"'`))
		}
	}
	return off
}
