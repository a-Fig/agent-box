package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Run jobs on Linux (#580): the guide checks the machine, says what will change, and runs the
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
	pool   bool // Incus has the boxes' disk, from a setup that was here before
	ready  bool // a finished host setup is here
}

// readHostFacts reads them without changing anything.
func readHostFacts(ctx context.Context, r Runner) (hostFacts, error) {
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
	kernel, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	f.kernel = strings.TrimSpace(string(kernel))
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
	host, _ := os.Hostname()
	f.name = hostName(host)
	_, err = os.Stat("/var/lib/incus/storage-pools/default")
	f.pool = err == nil
	f.ready = runsJobs("linux") != ""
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
	case strings.Contains(strings.ToLower(f.kernel), "microsoft"):
		return "this Linux runs inside Windows (WSL). Run box setup in Windows instead"
	case f.id != "ubuntu" && f.id != "debian":
		return "the host setup needs Ubuntu or Debian"
	case major < 6 || major == 6 && minor < 12:
		fix := "Install a newer one from your distribution"
		switch {
		case f.ubuntu == "24.04":
			fix = "To get one: sudo apt install linux-generic-hwe-24.04"
		case f.ubuntu != "" && f.ubuntu < "24.04":
			fix = "That takes Ubuntu 24.04 or newer"
		}
		return fmt.Sprintf("boxes need Linux 6.12 or newer, and this is %s. %s, restart, then run box setup again", f.kernel, fix)
	case f.ramGB < 6:
		return fmt.Sprintf("it has %d GB of RAM, and a host needs 6", f.ramGB)
	}
	return ""
}

// makeHost turns this machine into a host and returns the line that connects a client to it.
func (g *guide) makeHost(ctx context.Context) (string, error) {
	f, err := g.facts(ctx)
	if err != nil {
		return "", err
	}
	if why := f.blocked(); why != "" {
		return "", errors.New("this machine can't run jobs yet: " + why)
	}
	if f.ready {
		g.say("\nThis machine is already a host. Making a line that connects one more machine to it...")
		return g.hostScript(ctx, f.name, 0, "--client-only")
	}
	// A fifth stays free for the machine itself, as setup-host.sh's own default leaves it.
	most := f.freeGB * 8 / 10
	disk := g.disk
	switch {
	case f.pool:
		disk = 0 // it keeps the size it was made with
	case most < minPoolGB:
		return "", fmt.Errorf("this machine can't run jobs yet: boxes need %d GB of free disk and /var/lib has %d. Free some space, then run box setup again", minPoolGB*5/4, f.freeGB)
	case disk == 0:
		disk = min(most, maxPoolGB)
	case disk < minPoolGB || disk > most:
		return "", fmt.Errorf("--disk is from %d to %d GB here", minPoolGB, most)
	}
	diskLine := fmt.Sprintf("keeps up to %d GB of disk for boxes (%d GB is free now); it fills only as boxes use it", disk, f.freeGB)
	if f.pool {
		diskLine = "keeps the disk set aside for boxes earlier"
	}
	g.say(`
This makes this machine, %s, a host for your agents' jobs. It takes 3 to 10 minutes and:
  - installs Incus, which runs the boxes, from its maintainers' package repository (Zabbly)
  - %s
  - lets boxes use up to three quarters of its %d GB of RAM, and its CPUs, while jobs run
  - listens on port 8443; only machines you connect get in
  - adds a small timer that deletes boxes once they expire`, f.name, diskLine, f.ramGB)
	if g.onTailnet(ctx) {
		g.say("  - goes by its tailnet name, so machines you connect must be on your tailnet")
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
	return g.hostScript(ctx, f.name, disk, "--build-base")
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

// hostScript runs setup-host.sh as root, shows its steps, and returns the connect line it prints.
func (g *guide) hostScript(ctx context.Context, name string, diskGB int, mode string) (string, error) {
	dir, err := os.MkdirTemp("", "box-host-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if err := writeHostFiles(dir); err != nil {
		return "", err
	}
	args := []string{"env"}
	if diskGB > 0 {
		args = append(args, fmt.Sprintf("AGENTS_POOL_SIZE=%dGiB", diskGB))
	}
	args = append(args, "bash", filepath.Join(dir, "setup-host.sh"), mode, "--new-client", "--remote", name)
	if !g.root {
		sudo := []string{"sudo"}
		if g.in == nil {
			sudo = append(sudo, "-n")
		}
		// Asked for now, so the password prompt isn't lost among the steps.
		r, err := g.a.R.Run(ctx, Cmd{Name: "sudo", Args: append(sudo[1:], "true"), Stdin: g.stdin, Stdout: g.a.Out, Stderr: g.a.Err, Console: true})
		if err != nil || r.Code != 0 {
			return "", errors.New("the host setup needs root, and sudo didn't allow it here. Run box setup as root instead. Nothing was changed")
		}
		// -H: with the owner's home, root would leave files there that their incus can't read.
		args = append(append(sudo, "-H"), args...)
	}
	var log bytes.Buffer
	steps := &stepWriter{g: g, log: &log, tailnet: g.onTailnet(ctx)}
	r, err := g.a.R.Run(ctx, Cmd{Name: args[0], Args: args[1:], Stdout: steps, Stderr: steps, Console: true})
	if err == nil && r.Code == 0 {
		if m := hostLineRe.FindString(log.String()); m != "" {
			return m, nil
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
	p := filepath.Join(os.TempDir(), "box-setup-host.log")
	if err := writeFileAtomic(p, log.Bytes(), 0o600); err != nil {
		p = "unsaved: " + err.Error()
	}
	return "", fmt.Errorf("the host setup stopped: %s\nThe last of its output:\n%s\nAll of it: %s. Once that is fixed, run box setup again: it keeps what is done and goes on", why, lastLines(strings.TrimSpace(log.String()), 8), p)
}

var (
	hostLineRe    = regexp.MustCompile(`echo [0-9a-f]{64} \| incus remote add .*`)
	tailnetStepRe = regexp.MustCompile(`^(Tailscale|HTTPS certificate)`)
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
		step, ok := strings.CutPrefix(line, "==> ")
		if !ok || strings.HasPrefix(step, "Done.") || strings.HasPrefix(step, "Dashboard server") || !w.tailnet && tailnetStepRe.MatchString(step) {
			continue
		}
		if strings.HasPrefix(step, "Building image") {
			step += ": the longest step, several minutes"
		}
		w.g.say("  %s", step)
	}
}

func (g *guide) onTailnet(ctx context.Context) bool {
	r, err := g.a.R.Run(ctx, Cmd{Name: "tailscale", Args: []string{"status"}})
	return err == nil && r.Code == 0
}
