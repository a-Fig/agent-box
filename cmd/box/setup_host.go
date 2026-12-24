package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/a-Fig/agent-box/internal/update"
	"github.com/a-Fig/agent-box/internal/version"
)

// Running jobs on Linux (#580): the guide checks the machine, says what will change, and runs the
// provision/setup-host.sh that box carries, showing its steps. The script stays the one place that
// knows how a host is built; it checks each step before it acts, so after a failure it goes on.

const (
	minPoolGB = 60 // setup-host.sh's floor: the 30GB cache and one medium box
	maxPoolGB = 200
)

// hostFacts is what a machine needs to become a host, as found on it.
type hostFacts struct {
	id     string // /etc/os-release's ID
	ubuntu string // its VERSION_ID, on Ubuntu
	kernel string
	ramGB  int
	freeGB int // under /var/lib, where the boxes' disk goes
	name   string
	pool   bool // Incus has the boxes' disk
	theirs bool // and it is the owner's own, not from a setup here before
	was    bool // it was a host before, and is one now or was turned off
}

// The timer that deletes expired boxes comes near the end of setup-host.sh, so a setup that stopped
// halfway hasn't enabled it, and it is the last that setup-host.sh --off disables.
const reaperTimer = "/etc/systemd/system/agent-box-reaper.timer"

func hostIsOn() bool {
	return exists("/etc/systemd/system/timers.target.wants/" + filepath.Base(reaperTimer))
}

// hostKind reads what doesn't change on a machine: its name, system and kernel.
func hostKind() hostFacts {
	var f hostFacts
	release, _ := os.ReadFile("/etc/os-release")
	for _, line := range strings.Split(string(release), "\n") {
		k, v, _ := strings.Cut(line, "=")
		v = strings.Trim(v, `"`)
		switch k {
		case "ID":
			f.id = v
		case "VERSION_ID":
			f.ubuntu = v
		}
	}
	if f.id != "ubuntu" {
		f.ubuntu = ""
	}
	host, _ := os.Hostname()
	f.name = hostName(host)
	kernel, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	f.kernel = strings.TrimSpace(string(kernel))
	return f
}

// wsl says the kernel is the one inside Windows.
func (f hostFacts) wsl() bool { return strings.Contains(strings.ToLower(f.kernel), "microsoft") }

// fits says whether setup-host.sh is for this kind of machine. The second switch is shown only there.
func (f hostFacts) fits() bool { return !f.wsl() && (f.id == "ubuntu" || f.id == "debian") }

// readHostFacts reads them without changing anything.
func readHostFacts(ctx context.Context, r Runner) (hostFacts, error) {
	f := hostKind()
	mem, _ := os.ReadFile("/proc/meminfo")
	if m := regexp.MustCompile(`MemTotal:\s+(\d+) kB`).FindSubmatch(mem); m != nil {
		kb, _ := strconv.Atoi(string(m[1]))
		f.ramGB = (kb + 1<<19) >> 20
	}
	df, err := r.Run(ctx, Cmd{Name: "df", Args: []string{"-BG", "--output=avail", "/var/lib"}})
	if err != nil {
		return f, err
	}
	f.freeGB, _ = strconv.Atoi(strings.TrimSuffix(endLine(df.Stdout), "G"))
	_, err = os.Stat("/var/lib/incus/storage-pools/default")
	f.pool = err == nil
	f.was = isFile(reaperTimer)
	// setup-host.sh writes this one before it makes the disk.
	f.theirs = f.pool && !isFile("/etc/modules-load.d/agent-box-btrfs.conf")
	return f, nil
}

// hostName makes a machine's name one box can use for it: lowercase letters, digits and hyphens.
func hostName(s string) string {
	s, _, _ = strings.Cut(strings.ToLower(s), ".")
	s = strings.Trim(regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(s, "-"), "-")
	if s == "" || s == "localhost" || s == "local" {
		return "pc"
	}
	return s
}

// blocked says what stops this machine from being a host, with what to do about it; "" when nothing.
func (f hostFacts) blocked() string {
	var major, minor int
	fmt.Sscanf(f.kernel, "%d.%d", &major, &minor)
	switch {
	case f.wsl():
		return "this Linux runs inside Windows (WSL). A Windows computer is set up from Windows: " + provisionDocs
	case !f.fits():
		return "the host setup needs Ubuntu or Debian"
	case major < 6 || major == 6 && minor < 12:
		fix := "Install a newer one from your distribution"
		switch {
		case f.ubuntu == "24.04":
			fix = "To get one: sudo apt install linux-generic-hwe-24.04"
		case f.ubuntu != "" && f.ubuntu < "24.04":
			fix = "That takes Ubuntu 24.04 or newer"
		}
		return fmt.Sprintf("boxes need Linux 6.12 or newer, and this is %s. %s, restart, then run box setup run", f.kernel, fix)
	case f.ramGB < 6:
		return fmt.Sprintf("it has %d GB of RAM, and a host needs 6", f.ramGB)
	}
	return ""
}

// turnHostOn makes this machine a host, or gives a line for one more computer when it is one.
func (g *guide) turnHostOn(ctx context.Context, st machineState) error {
	g.again = "box setup run"
	switch g.goos {
	case "linux":
	case "windows":
		return fmt.Errorf("box can't set up a Windows computer to run jobs by itself yet. The steps:\n  a gaming PC or a spare machine: %s\n  a laptop you use yourself: %s", provisionDocs, overflowDocs)
	default:
		return errors.New("this computer can't run jobs: boxes need Linux, or Windows with WSL")
	}
	if st.host && st.dashboard == "" { // offered before one more line is made
		if err := g.addDashboard(ctx, st.tailnet); err != nil {
			return err
		}
	}
	line, err := g.makeHost(ctx, st.host)
	if err != nil {
		return err
	}
	if line == "" {
		g.say("\nOn: this computer runs jobs again, for the computers connected to it before.\nTo connect another: box setup run")
		return nil
	}
	if !st.host {
		g.say("\nOn: this computer runs jobs now, for the computers you connect to it.")
		if err := g.addDashboard(ctx, g.tailnet(ctx)); err != nil {
			return err
		}
		// Its own agents take git to copy their work with, as turnOn checks.
		if len(st.agents) > 0 && st.git && !g.yes {
			own, err := g.yesNo(ctx, "\nMay the coding agents on this computer use it too? [Y/n]", true)
			if err != nil && !errors.Is(err, errNoAnswer) {
				return err
			}
			if own {
				g.connect = line
				if st, err = g.look(ctx); err != nil { // the host setup brought the incus client
					return err
				}
				if err := g.turnOn(ctx, st); err != nil {
					return err
				}
				g.say("To connect another computer to this one: box setup run")
				return nil
			}
		}
	}
	g.say("\nOn the computer whose agents may use it, run this. It works once. For one more computer, run\nbox setup run here after that:\n\n  box setup send --connect '%s'", line)
	return nil
}

func (g *guide) turnHostOff(ctx context.Context) error {
	if _, err := g.hostScript(ctx, "--off"); err != nil {
		return err
	}
	g.say("\nOff: this computer no longer runs jobs. box setup turns it on again, for the computers connected\nto it now too.")
	return nil
}

// makeHost turns this machine into a host and returns the line that connects a client to it, or no
// line when it was a host before: then its clients still are.
func (g *guide) makeHost(ctx context.Context, on bool) (string, error) {
	f, err := g.facts(ctx)
	if err != nil {
		return "", err
	}
	if why := f.blocked(); why != "" {
		return "", errors.New("this computer can't run jobs yet: " + why)
	}
	if g.disk > 0 && (f.pool || f.was) {
		return "", errors.New("the disk for boxes here is made already, and keeps its size. Run it again without --disk")
	}
	if on {
		g.say("\nThis computer runs jobs already. Making a line that connects one more to it...")
		return g.hostScript(ctx, "--client-only", "--new-client", "--remote", f.name)
	}
	if f.was {
		g.say("\nThis computer ran jobs before. Turning that on again...")
		return g.hostScript(ctx, "--on")
	}
	// A fifth stays free for the machine itself, as setup-host.sh's own default leaves it.
	most := f.freeGB * 8 / 10
	disk := g.disk
	switch {
	case f.pool:
		disk = 0 // it keeps the size it was made with
	case most < minPoolGB:
		return "", fmt.Errorf("this computer can't run jobs yet: boxes need %d GB of free disk and /var/lib has %d. Free some space, then run box setup run", minPoolGB*5/4, f.freeGB)
	case disk == 0:
		disk = min(most, maxPoolGB)
	case disk < minPoolGB || disk > most:
		return "", fmt.Errorf("--disk is from %d to %d GB here", minPoolGB, most)
	}
	diskLine := fmt.Sprintf("keeps up to %d GB of disk for boxes (%d GB is free now); it fills only as boxes use it", disk, f.freeGB)
	incus := "installs Incus, which runs the boxes, from its maintainers' package repository (Zabbly)"
	switch {
	case f.theirs:
		incus = "upgrades the Incus that is already here to its newest release, from its maintainers' repository\n    (Zabbly). That can't be undone"
		diskLine = "puts boxes on your Incus's own disk (its pool named default)"
	case f.pool:
		diskLine = "keeps the disk set aside for boxes earlier"
	}
	g.say(`
This lets coding agents run jobs on this computer, %s. Setting it up takes 3 to 10 minutes and:
  - %s
  - %s
  - lets boxes use up to three quarters of its %d GB of RAM, and its CPUs, while jobs run
  - listens on port 8443; only computers you connect get in
  - adds a small timer that deletes boxes once they expire`, f.name, incus, diskLine, f.ramGB)
	if g.tailnet(ctx).name != "" {
		g.say("  - goes by its tailnet name, so computers you connect must be on your tailnet")
	}
	if !g.yes && g.disk == 0 && !f.pool {
		if disk, err = g.askDisk(ctx, disk, most); err != nil {
			return "", err
		}
	}
	yes, err := g.ok(ctx, "Set it up now?")
	if err != nil {
		return "", err
	}
	if !yes {
		return "", errors.New("stopped: nothing was changed")
	}
	g.disk = disk
	return g.hostScript(ctx, "--build-base", "--new-client", "--remote", f.name)
}

func (g *guide) askDisk(ctx context.Context, disk, most int) (int, error) {
	for {
		s, err := g.ask(ctx, fmt.Sprintf("\nHow many GB of disk may boxes use, from %d to %d? Enter for %d:", minPoolGB, most, disk))
		if err != nil || s == "" {
			return disk, err
		}
		if n, err := strconv.Atoi(s); err == nil && n >= minPoolGB && n <= most {
			return n, nil
		}
		g.say("Please type a number from %d to %d.", minPoolGB, most)
	}
}

// hostScript runs setup-host.sh as root, shows its steps, and returns the connect line it prints,
// which --new-client makes sure of, or with --dashboard the dashboard's address.
func (g *guide) hostScript(ctx context.Context, flags ...string) (string, error) {
	dir, err := os.MkdirTemp("", "box-host-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if err := writeHostFiles(dir); err != nil {
		return "", err
	}
	// Without XDG_CONFIG_HOME, and with -H below: in the owner's home, root would leave an Incus
	// config there that their own incus can't read.
	args := []string{"env", "-u", "XDG_CONFIG_HOME"}
	newClient := slices.Contains(flags, "--new-client")
	if g.disk > 0 && slices.Contains(flags, "--build-base") {
		args = append(args, fmt.Sprintf("AGENTS_POOL_SIZE=%dGiB", g.disk))
	}
	args = append(append(args, "bash", filepath.Join(dir, "setup-host.sh")), flags...)
	if !g.root {
		sudo := []string{"sudo"}
		if g.in == nil {
			sudo = append(sudo, "-n")
		}
		// Asked for now, so the password prompt isn't lost among the steps.
		r, err := g.a.R.Run(ctx, Cmd{Name: "sudo", Args: append(sudo[1:], "true"), Stdin: g.stdin, Stdout: g.a.Out, Stderr: g.a.Err, Console: true})
		if err != nil || r.Code != 0 {
			return "", errors.New("this needs root, and sudo didn't allow it here. Run box setup as root instead. Nothing was changed")
		}
		args = append(append(sudo, "-H"), args...)
	}
	var log bytes.Buffer
	if g.boxd != nil && slices.Contains(flags, "--dashboard") {
		if err := os.WriteFile(filepath.Join(dir, "boxd"), g.boxd, 0o755); err != nil {
			return "", err
		}
	}
	steps := &stepWriter{g: g, log: &log, tailnet: g.tailnet(ctx).name != ""}
	r, err := g.a.R.Run(ctx, Cmd{Name: args[0], Args: args[1:], Stdout: steps, Stderr: steps, Console: true})
	if err == nil && r.Code == 0 {
		// A full setup prints that address too, when boxd is here already.
		if m := dashboardRe.FindStringSubmatch(log.String()); m != nil && slices.Contains(flags, "--dashboard") {
			return m[1], nil
		}
		if m := hostLineRe.FindString(log.String()); m != "" {
			return m, nil
		}
		if !newClient {
			return "", nil
		}
		err = errors.New("it printed no line to connect with")
	}
	if ctx.Err() != nil {
		return "", errStopped
	}
	why := ""
	for _, m := range hostErrRe.FindAllStringSubmatch(log.String(), -1) {
		if why == "" || !strings.HasPrefix(m[1], "setup-host.sh failed") {
			why = m[1]
		}
	}
	if why == "" && err != nil {
		why = err.Error()
	}
	if strings.HasSuffix(why, "Nothing was changed.") { // it refused, so there is no log to go through
		return "", errors.New(why)
	}
	p := filepath.Join(os.TempDir(), "box-setup-host.log")
	if err := writeFileAtomic(p, log.Bytes(), 0o600); err != nil {
		p = "unsaved: " + err.Error()
	}
	return "", fmt.Errorf("the host setup stopped: %s\nThe last of its output:\n%s\nAll of it: %s. Once that is fixed, run the same again: it keeps what is done and goes on", why, lastLines(strings.TrimSpace(log.String()), 8), p)
}

var (
	hostLineRe    = regexp.MustCompile(`echo [0-9a-f]{64} \| incus remote add .*`)
	tailnetStepRe = regexp.MustCompile(`^(Tailscale|HTTPS certificate)`)
	dashboardRe   = regexp.MustCompile(`(?m)^==> Dashboard: (https://\S+)$`)
	hostErrRe     = regexp.MustCompile(`(?m)^ERROR: (.*)$`)
)

// stepWriter shows setup-host.sh's steps and keeps the rest for a failure: apt and the image
// build print thousands of lines.
type stepWriter struct {
	g       *guide
	log     *bytes.Buffer
	line    []byte
	tailnet bool // off one, the steps that need it are skipped, so they aren't shown
}

func (w *stepWriter) Write(p []byte) (int, error) {
	w.log.Write(p)
	w.line = append(w.line, p...)
	for {
		i := bytes.IndexByte(w.line, '\n')
		if i < 0 {
			return len(p), nil
		}
		line := strings.TrimRight(string(w.line[:i]), "\r")
		w.line = w.line[i+1:]
		if warning, ok := strings.CutPrefix(line, "    WARNING: "); ok {
			w.g.say("  ! %s", warning)
			continue
		}
		step, ok := strings.CutPrefix(line, "==> ")
		if !ok || strings.HasPrefix(step, "Done.") || strings.HasPrefix(step, "Dashboard") || strings.HasPrefix(step, "Virtual machines") || !w.tailnet && tailnetStepRe.MatchString(step) {
			continue
		}
		step, _, _ = strings.Cut(step, " (") // what is in brackets is for the script's own readers
		if strings.HasPrefix(step, "Building image") {
			step += ": the longest step, several minutes"
		}
		w.g.say("  %s", step)
	}
}

// The dashboard and the queue (#581) need a tailnet: Tailscale says who opens the page. They are a
// step of their own, asked for once the host works, so they can also be added or repaired later.

// tailnet is what Tailscale says about this machine; no name when it isn't on one.
type tailnet struct {
	name  string // its address there
	owner string // the login it belongs to; none when it is tagged
	port  string // what tailscale serve shows at that address now, as a local URL; "" for nothing
}

func (g *guide) tailnet(ctx context.Context) tailnet {
	var st struct {
		BackendState string
		Self         struct {
			DNSName string
			UserID  json.Number
			Tags    []string
		}
		User map[string]struct{ LoginName string }
	}
	if !g.readJSON(ctx, &st, "status", "--json", "--peers=false") || st.BackendState != "Running" {
		return tailnet{}
	}
	t := tailnet{name: strings.TrimSuffix(st.Self.DNSName, ".")}
	if len(st.Self.Tags) == 0 {
		t.owner = st.User[st.Self.UserID.String()].LoginName
	}
	var serve struct {
		TCP map[string]json.RawMessage
		Web map[string]struct {
			Handlers map[string]struct{ Proxy string }
		}
	}
	if g.readJSON(ctx, &serve, "serve", "status", "--json") {
		t.port = serve.Web[t.name+":443"].Handlers["/"].Proxy
		if _, used := serve.TCP["443"]; used && t.port == "" {
			t.port = "something else"
		}
	}
	// Set up while this machine was tagged, it lets nobody in. Adding it again fills the owner in.
	if t.port == boxdURL && t.owner != "" && g.noOwner() {
		t.port = ""
	}
	return t
}

func (g *guide) readJSON(ctx context.Context, v any, args ...string) bool {
	r, err := g.a.R.Run(ctx, Cmd{Name: "tailscale", Args: args})
	return err == nil && r.Code == 0 && json.Unmarshal([]byte(r.Stdout), v) == nil
}

// boxdURL is where boxd listens, behind tailscale serve.
const boxdURL = "http://127.0.0.1:7766"

// dashboard is its address when it is shown there; "" when it isn't.
func (t tailnet) dashboard() string {
	if t.port != boxdURL {
		return ""
	}
	return "https://" + t.name
}

const boxdPath = "/opt/agent-box/bin/boxd"

// boxdHasNoOwner says boxd is set up here and lets nobody in.
func boxdHasNoOwner() bool {
	var c struct{ Owners []string }
	b, err := os.ReadFile("/etc/agent-box/boxd.json")
	return err == nil && json.Unmarshal(b, &c) == nil && len(c.Owners) == 0
}

// addDashboard offers the dashboard and the queue on a host that can have them, and doesn't. The
// host works without them, so a failure is said here and stops nothing.
func (g *guide) addDashboard(ctx context.Context, t tailnet) error {
	if t.name == "" || t.dashboard() != "" || !g.hasBoxd {
		return nil
	}
	if t.port != "" && g.yes {
		g.say("\nThe dashboard wasn't added: tailscale serve shows %s at https://%s, and the dashboard would take its\nplace. The owner can add it by running box setup run in a terminal.", t.port, t.name)
		return nil
	}
	g.say(`
This computer is on your tailnet, so it can also have the dashboard, a page with its boxes and jobs,
and the queue, where jobs wait while it is full. Adding them:
  - runs boxd, agent-box's own service, as root; it checks for a new release every hour
  - shows the page at https://%s, on your tailnet only`, t.name)
	if t.owner == "" {
		g.say("  - lets nobody in yet: this computer has a tag on your tailnet, not an owner. Your login goes in\n    \"owners\" in /etc/agent-box/boxd.json, then: sudo systemctl restart agent-box-boxd")
	} else {
		g.say("  - lets only %s open it", t.owner)
	}
	if t.port != "" {
		g.say("  - replaces what tailscale serve shows there now: %s", t.port)
	}
	yes, err := g.ok(ctx, "Add them?")
	if err != nil || !yes {
		return err
	}
	if g.boxd == nil && !isFile(boxdPath) {
		g.say("  Downloading boxd")
		if g.boxd, err = g.getBoxd(ctx); err != nil {
			if ctx.Err() != nil {
				return errStopped
			}
			g.say("The dashboard wasn't added: couldn't download boxd: %v\nTo try again: box setup run", err)
			return nil
		}
	}
	url, err := g.hostScript(ctx, "--dashboard", "--remote", hostKind().name)
	if errors.Is(err, errStopped) {
		return err
	}
	if err != nil {
		g.say("The dashboard wasn't added: %v", err)
		return nil
	}
	if url == "" {
		g.say("The dashboard isn't up yet. Once the above is done: box setup run")
		return nil
	}
	g.say("\nThe dashboard is at %s, for devices on your tailnet.", url)
	return nil
}

// releasedBoxd is the boxd of box's own release, or of the latest stable one for a box built by hand.
func releasedBoxd(ctx context.Context) ([]byte, error) {
	var c update.Client
	find := func() (update.Release, error) { return c.ByTag(ctx, version.Tag) }
	if version.Tag == "" {
		find = func() (update.Release, error) { return c.Latest(ctx) }
	}
	rel, err := find()
	if err != nil {
		return nil, err
	}
	return c.Asset(ctx, rel, "boxd-linux-amd64")
}
