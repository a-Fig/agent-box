package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

// The guided setup (#566): box setup with no arguments shows what is on, asks whether to switch it,
// does each step itself and proves it with a real run. What is on is read from what is installed
// rather than from a file of its own. There are two switches: this machine's agents can use the
// owner's other computers (#576), and this machine runs jobs (#580, setup_host.go). The second is
// shown only where setup can do all of it, so far Linux. Each step checks before it acts, so
// box setup send and box setup run go on after a problem.

const (
	provisionDocs = "https://github.com/a-Fig/agent-box/blob/main/provision/README.md"
	overflowDocs  = "https://github.com/a-Fig/agent-box/blob/main/docs/overflow.md#setting-one-up"
)

// connectExample is the line setup-host.sh ends with (connect_client there).
const connectExample = "echo <fingerprint> | incus remote add pc https://<host>:8443 --token <token> --project agents"

// errNoAnswer is a question nobody answered: the input ended.
var errNoAnswer = errors.New("stopped: no answer")

var errNoGit = errors.New("box copies your work with git, which isn't installed here. Install it (https://git-scm.com/downloads), then run box setup send")

var errStopped = errors.New("stopped")

type guide struct {
	a        *App
	c        joinConfig
	goos     string
	in       *bufio.Reader // nil when nobody can be asked
	stdin    io.Reader
	yes      bool   // the owner already said yes to each step
	connect  string // the host's connect line, given up front
	disk     int    // GB for a new host's boxes; 0 asks, or takes the default with yes
	root     bool
	hasBoxd  bool // releases have a boxd for this machine
	getBoxd  func(context.Context) ([]byte, error)
	boxd     []byte // it, once downloaded
	noOwner  func() bool
	askEvery time.Duration                                    // between looks while a host's owner decides
	forward  func(ctx context.Context, to, addr string) error // opens a connection over SSH
	certEnds func(ctx context.Context, addr string) (time.Time, error)
	facts    func(context.Context) (hostFacts, error)
	canHost  bool // the second switch is here
	hostOn   func() bool
	oldPath  bool   // this terminal's PATH is from before the incus client was installed
	again    string // the command that goes on from where a stop left it, once something was begun
}

// runGuide is box setup, box setup send and box setup run.
func runGuide(ctx context.Context, a *App, args []string, stdin io.Reader) int {
	g := &guide{a: a, goos: runtime.GOOS, stdin: stdin, root: os.Geteuid() == 0, canHost: hostKind().fits(), hostOn: hostIsOn,
		hasBoxd: runtime.GOARCH == "amd64", getBoxd: releasedBoxd, noOwner: boxdHasNoOwner, askEvery: 2 * time.Second,
		forward: openForward, certEnds: certificateEnds,
		facts: func(ctx context.Context) (hostFacts, error) { return readHostFacts(ctx, a.R) }}
	only := ""
	if len(args) > 0 {
		only = args[0]
		fs := flag.NewFlagSet("box setup "+only, flag.ContinueOnError)
		fs.SetOutput(a.Err)
		fs.Usage = func() { fmt.Fprint(a.Err, setupUsage) }
		if only == "send" {
			fs.StringVar(&g.connect, "connect", "", "a host's name on your tailnet, ssh:<host>, or the line its setup printed, in quotes")
		} else {
			fs.IntVar(&g.disk, "disk", 0, "GB of disk boxes may use")
		}
		fs.BoolVar(&g.yes, "yes", false, "do every step without asking")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
			return badUsage(fs, err)
		}
	}
	if canAsk(stdin) {
		g.in = bufio.NewReader(stdin)
	}
	var err error
	if g.c, err = a.JoinConfig(io.Discard); err == nil {
		err = g.run(ctx, only)
	}
	if g.again != "" && (errors.Is(err, errStopped) || errors.Is(err, errNoAnswer)) {
		err = fmt.Errorf("%w. To go on from here: %s", err, g.again)
	}
	if err != nil {
		fmt.Fprintln(a.Err, "box:", err)
		return 1
	}
	return 0
}

// canAsk says whether someone may be at the other end of stdin: a terminal, not a pipe or a file.
// An empty device that looks like one ends at the first question (errNoAnswer).
func canAsk(stdin io.Reader) bool {
	f, ok := stdin.(*os.File)
	if !ok {
		return stdin != nil
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func (g *guide) say(format string, args ...any) { fmt.Fprintf(g.a.Out, format+"\n", args...) }

// ask waits for a line, or for Ctrl-C, which ends ctx but not a read.
func (g *guide) ask(ctx context.Context, question string) (string, error) {
	fmt.Fprint(g.a.Out, question+" ")
	var line string
	var err error
	done := make(chan struct{})
	go func() { line, err = g.in.ReadString('\n'); close(done) }()
	select {
	case <-ctx.Done():
		fmt.Fprintln(g.a.Out)
		return "", errStopped
	case <-done:
		// Windows ends the read too on Ctrl-C, sometimes just before ctx.
		if err != nil {
			select {
			case <-ctx.Done():
				return "", errStopped
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	if err != nil && strings.TrimSpace(line) == "" {
		fmt.Fprintln(g.a.Out)
		return "", errNoAnswer
	}
	return strings.TrimSpace(line), nil
}

// ok asks for a go-ahead, which --yes has given; Enter is yes.
func (g *guide) ok(ctx context.Context, question string) (bool, error) {
	if g.yes {
		return true, nil
	}
	return g.yesNo(ctx, question+" [Y/n]", true)
}

// yesNo asks a yes or no question; enter is what Enter means.
func (g *guide) yesNo(ctx context.Context, question string, enter bool) (bool, error) {
	for {
		s, err := g.ask(ctx, question)
		if err != nil {
			return false, err
		}
		switch strings.ToLower(s) {
		case "":
			return enter, nil
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		}
		g.say("Please answer y or n.")
	}
}

// run is the whole guide, or only the part named: send or run.
func (g *guide) run(ctx context.Context, only string) error {
	st, err := g.look(ctx)
	if err != nil {
		return err
	}
	if g.in == nil && !(only != "" && g.yes) {
		g.show(st)
		g.nobody()
		return nil
	}
	switch only {
	case "send":
		return g.turnOn(ctx, st)
	case "run":
		return g.turnHostOn(ctx, st)
	}
	if _, err := g.c.LookPath("box"); err != nil {
		g.say("box isn't on PATH in this terminal, so where this says box, type:\n  %s\n", g.c.Exe)
	}
	g.show(st)
	pick, change := "1", true
	if g.canHost {
		pick, err = g.pick(ctx)
		change = pick != ""
	}
	on := pick == "1" && st.on() || pick == "2" && st.host
	switch {
	case err != nil || !change:
	case on:
		if pick == "2" {
			g.say("\nJobs running here now would stop, and the computers connected to this one couldn't use it until it\nis on again. Incus is turned off as a whole, so containers of your own in it wouldn't start either.\nThe disk for boxes and the connections stay.")
		}
		change, err = g.yesNo(ctx, "\nTurn it off? [y/N]", false)
	case !g.canHost:
		change, err = g.yesNo(ctx, "\nTurn it on? [Y/n]", true)
	}
	if errors.Is(err, errNoAnswer) { // an agent's empty stdin can look like a terminal
		g.nobody()
		return nil
	}
	switch {
	case err != nil:
		return err
	case !change:
		g.say("Nothing was changed.")
		if st.on() && pick != "2" {
			g.say("To check it or finish what is missing: box setup send\nTo add another computer: box setup send --connect <its name on your tailnet, ssh:<host>, or in\nquotes the line its setup printed>")
		}
		return nil
	case pick == "2" && on:
		return g.turnHostOff(ctx)
	case pick == "2":
		return g.turnHostOn(ctx, st)
	case on:
		return g.turnOff(ctx, st)
	}
	return g.turnOn(ctx, st)
}

func (g *guide) pick(ctx context.Context) (string, error) {
	for {
		s, err := g.ask(ctx, "\nType 1 or 2 to turn one on or off, or press Enter to leave them:")
		if err != nil || s == "" || s == "1" || s == "2" {
			return s, err
		}
		g.say("Please type 1 or 2.")
	}
}

func (g *guide) nobody() {
	g.say("\nNobody can answer questions here, so nothing was changed. To change it, run box setup in a\nterminal. Or, to turn it on once this computer's owner has said yes:\n\n  box setup send --yes --connect '<the line the host's setup printed>'\n\n--connect isn't needed when a host is already connected. Without it, on your tailnet, it asks the host\nthere, and the owner approves that on the host's dashboard. For a host reached only with ssh, it is\n--connect ssh:<host>.")
	if g.canHost {
		g.say("To have this computer run jobs: box setup run --yes")
	}
}

// machineState is what the guide found here.
type machineState struct {
	agents []agentState
	git    bool
	incus  bool
	hosts  []string // the connected hosts' names, as box uses them
	// missing are hosts.json's hosts whose remote the incus client doesn't have.
	missing []string
	noFile  bool // hosts.json lists no hosts
	remotes map[string][]string
	// needIncus: a host here is, or will be, an Incus one. Cloud hosts need no client.
	needIncus bool
	host      bool    // this machine runs jobs
	tailnet   tailnet // read only then
	dashboard string  // its dashboard's address
}

// on says whether an agent here can use a host.
func (s machineState) on() bool { return len(readyAgents(s.agents)) > 0 && len(s.hosts) > 0 }

func (g *guide) look(ctx context.Context) (machineState, error) {
	st := machineState{agents: joinStatus(g.c).Agents, host: g.canHost && g.hostOn()}
	if st.host {
		st.tailnet = g.tailnet(ctx)
		st.dashboard = st.tailnet.dashboard()
	}
	_, err := g.c.LookPath("git")
	st.git = err == nil
	st.incus = g.findIncus()
	if st.incus {
		if st.remotes, err = g.remotes(ctx); err != nil {
			return st, err
		}
	}
	hosts, err := g.a.configuredHosts()
	if err != nil {
		return st, err
	}
	if len(hosts) == 0 { // box then uses its default remote alone
		hosts = []fleetHost{{Name: g.a.Remote, Remote: g.a.Remote}}
		st.noFile = true
	}
	for _, h := range hosts {
		_, connected := st.remotes[h.Remote]
		switch {
		case h.Kind != "" || connected:
			st.hosts = append(st.hosts, h.Name)
		case !st.noFile:
			st.missing = append(st.missing, h.Name)
		}
		st.needIncus = st.needIncus || h.Kind == ""
	}
	return st, nil
}

// findIncus says whether box can run the incus client. On Windows winget puts it on the user's
// PATH, which a terminal opened before that doesn't have, so it is added to this process's.
func (g *guide) findIncus() bool {
	if _, err := g.c.LookPath("incus"); err == nil {
		return true
	}
	if g.goos != "windows" {
		return false
	}
	found, _ := filepath.Glob(filepath.Join(os.Getenv("LOCALAPPDATA"), "Microsoft", "WinGet", "Packages", "LinuxContainers.Incus_*", "incus.exe"))
	if len(found) == 0 {
		return false
	}
	os.Setenv("PATH", filepath.Dir(found[0])+string(os.PathListSeparator)+os.Getenv("PATH"))
	g.oldPath = true
	return true
}

// remotes are the incus client's, by name, with the addresses of each.
func (g *guide) remotes(ctx context.Context) (map[string][]string, error) {
	out, err := g.a.incusOK(ctx, "remote", "list", "--format", "json")
	if err != nil {
		return nil, fmt.Errorf("list the incus client's remotes: %w", err)
	}
	var list map[string]struct {
		Addr  string
		Addrs []string
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("list the incus client's remotes: %w", err)
	}
	remotes := map[string][]string{}
	for name, r := range list {
		remotes[name] = append(r.Addrs, r.Addr)
	}
	return remotes, nil
}

// show prints the switches as they are now, and under each what that means here.
func (g *guide) show(st machineState) {
	tick := map[bool]string{true: "[x]", false: "[ ]"}
	number, pad := "", "      "
	if g.canHost {
		number, pad = "1 ", "        "
	}
	g.say("agent-box on this computer\n\n  %s%s My coding agents can use my other computers", number, tick[st.on()])
	g.showAgents(st, pad)
	if g.canHost {
		g.say("  2 %s This computer runs jobs for coding agents", tick[st.host])
		if st.host {
			more := "To connect a computer whose agents may use it"
			switch {
			case st.dashboard != "":
				g.say(pad+"Its dashboard: %s", st.dashboard)
			case st.tailnet.name != "" && g.hasBoxd:
				more = "To add its dashboard and queue, or connect a computer whose agents may use it"
			}
			g.say(pad + more + ": box setup run")
		}
	}
}

func (g *guide) showAgents(st machineState, pad string) {
	ready := readyAgents(st.agents)
	switch {
	case st.on():
		g.say(pad+"%s can use %s.", andList(ready), andList(st.hosts))
	case len(ready) > 0:
		g.say(pad+"%s %s box's tools, but no computer is connected.", andList(ready), pick(len(ready), "has", "have"))
	case len(st.hosts) > 0:
		g.say(pad+"%s %s connected, but no coding agent has box's tools.", andList(st.hosts), pick(len(st.hosts), "is", "are"))
	}
	// One whose CLI isn't on PATH (Note) can't get them. Claude Code can have several config folders.
	var without []string
	for _, a := range st.agents {
		if a.MCP || a.Note != "" {
			continue
		}
		name := a.Name
		if several := func(o agentState) bool { return o.Name == name && o.Where != a.Where }; slices.ContainsFunc(st.agents, several) {
			name += " in " + a.Where
		}
		without = append(without, name)
	}
	if st.on() && len(without) > 0 {
		g.say(pad+"%s %s box's tools yet. To add them: box setup send", andList(without), pick(len(without), "doesn't have", "don't have"))
	}
	if len(st.missing) > 0 {
		g.say(pad+"%s %s in hosts.json, but not connected here.", andList(st.missing), pick(len(st.missing), "is", "are"))
	}
}

func (g *guide) turnOn(ctx context.Context, st machineState) error {
	g.again = "box setup send"
	g.say("\nYour coding agents run tests and builds on another computer instead of this one. Each run copies the\nrepo being worked in to it, uncommitted files too.")
	if !st.git {
		return errNoGit
	}
	if !st.incus && (st.needIncus || g.connect != "") {
		if err := g.installIncus(ctx); err != nil {
			return err
		}
		// The client may have remotes from before.
		var err error
		if st, err = g.look(ctx); err != nil {
			return err
		}
	}
	added := ""
	if g.connect != "" || len(st.hosts) == 0 {
		var err error
		if added, err = g.connectHost(ctx, st); err != nil {
			return err
		}
	} else {
		g.say("\nHosts already connected: %s. To add another: box setup send --connect <its name on your\ntailnet, ssh:<host>, or in quotes the line its setup printed>", andList(st.hosts))
	}
	if err := g.joinAgents(ctx, st); err != nil {
		return err
	}
	proved, err := g.prove(ctx, added)
	if err != nil {
		return err
	}
	if st, err = g.look(ctx); err != nil {
		return err
	}
	if !proved {
		g.say("\nSet up, but the check didn't run a job.")
	}
	g.say("")
	g.show(st)
	if ready := readyAgents(st.agents); len(ready) > 0 {
		where := ""
		if g.oldPath {
			where = " from a new terminal"
		}
		g.say("\nStart a new session of %s%s to see box's tools: one already open may not load them.", andList(ready), where)
	}
	g.say("Change this any time: box setup")
	return nil
}

// installIncus installs the incus client with the system's own package manager, which asks for
// what it needs itself (sudo's password, winget's terms).
func (g *guide) installIncus(ctx context.Context) error {
	what := "box reaches your host with the incus command-line client (not Incus itself), which isn't\ninstalled here."
	const byHand = "Install it (https://linuxcontainers.org/incus/docs/main/installing/), then run box setup send"
	var cmd []string
	has := func(name string) bool { _, err := g.c.LookPath(name); return err == nil }
	switch {
	case g.goos == "windows":
		// winget isn't always on PATH, though Windows 11 has it.
		winget := "winget"
		if p := filepath.Join(os.Getenv("LOCALAPPDATA"), "Microsoft", "WindowsApps", "winget.exe"); !has(winget) && exists(p) {
			winget = p
		}
		if has(winget) || winget != "winget" {
			cmd = []string{winget, "install", "--exact", "--id", "LinuxContainers.Incus", "--source", "winget"}
		}
	case g.goos == "darwin" && has("brew"):
		cmd = []string{"brew", "install", "incus"}
	case g.goos == "linux" && has("apt-get"):
		cmd = []string{"sh", "-c", "apt-get update; apt-get install -y incus-client"}
		if os.Geteuid() != 0 {
			cmd = append([]string{"sudo"}, cmd...)
		}
	}
	if cmd == nil {
		return errors.New(strings.ReplaceAll(what, "\n", " ") + " " + byHand)
	}
	g.say("\n%s This installs only that client:\n\n  %s\n", what, quoteArgs(cmd))
	yes, err := g.ok(ctx, "Install it now?")
	if err != nil {
		return err
	}
	if !yes {
		return errors.New("stopped: box can't reach a host without the incus client. Nothing was changed")
	}
	r, err := g.a.R.Run(ctx, Cmd{Name: cmd[0], Args: cmd[1:], Stdin: g.stdin, Stdout: g.a.Out, Stderr: g.a.Err, Console: true})
	if err == nil && r.Code != 0 {
		err = fmt.Errorf("exit %d", r.Code)
	}
	if err != nil {
		return fmt.Errorf("installing the incus client failed (%w). %s", err, byHand)
	}
	if !g.findIncus() {
		return errors.New("the incus client is installed, but this terminal doesn't see it yet. Open a new terminal and run box setup send")
	}
	g.say("\nThe incus client is installed. Programs already open, your coding agents too, find it after a restart.")
	return nil
}

// connectLine is what the host's connect line says.
type connectLine struct {
	name, addr, token, fingerprint, project string
	ssh                                     string // what ssh calls the host, when it is reached through it
}

var (
	connectRe     = regexp.MustCompile(`\bincus\s+remote\s+add\s+(.*)$`)
	remoteNameRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	shownRe       = regexp.MustCompile(`(?i)fingerprint: *([0-9a-f]{64})`)
	fingerprintRe = regexp.MustCompile(`\becho\s+["']?([0-9a-fA-F]{64})\b`)
)

// parseConnect reads the line setup-host.sh prints. It is read, never run.
func parseConnect(s string) (connectLine, error) {
	var l connectLine
	bad := func(why string) (connectLine, error) {
		return connectLine{}, errors.New(why + ". Copy the whole line from the host; it looks like this:\n  " + connectExample)
	}
	s = strings.Join(strings.Fields(s), " ")
	m := connectRe.FindStringSubmatch(s)
	if m == nil {
		return bad("that isn't a connect line")
	}
	if f := fingerprintRe.FindStringSubmatch(s); f != nil {
		l.fingerprint = strings.ToLower(f[1])
	}
	words := strings.Fields(m[1])
	for i := 0; i < len(words); i++ {
		w := words[i]
		if w == "--token" || w == "--project" {
			if i++; i == len(words) {
				return bad(w + " has no value")
			}
			if w == "--token" {
				l.token = words[i]
			} else {
				l.project = words[i]
			}
			continue
		}
		switch {
		case strings.HasPrefix(w, "-"):
			return bad("box doesn't know " + w + " in a connect line")
		case l.name == "":
			l.name = w
		case l.addr == "":
			l.addr = w
		default:
			return bad("that line has more in it than a connect line")
		}
	}
	switch {
	case !remoteNameRe.MatchString(l.name):
		return bad("that line has no name for the host")
	case !strings.HasPrefix(l.addr, "https://") || strings.Contains(l.addr, "<"):
		return bad("that line has no https:// address")
	case l.token == "" || strings.ContainsAny(l.token, "<>"):
		return bad("that line has no token")
	}
	return l, nil
}

// connectHost adds a host from its connect line and returns its name in box.
func (g *guide) connectHost(ctx context.Context, st machineState) (string, error) {
	var l connectLine
	var err error
	if strings.ContainsAny(g.connect, " \t") {
		if l, err = parseConnect(g.connect); err != nil {
			return "", err
		}
	} else if to, ok := sshTarget(g.connect); ok {
		if l, err = g.connectSSH(ctx, to, st); err != nil {
			return "", err
		}
	} else if h, ask, err := g.chooseHost(ctx); err != nil {
		return "", err
	} else if ask {
		if l, err = g.reach(ctx, h, st); err != nil {
			return "", err
		}
	} else if g.in == nil {
		return "", errors.New("no host is connected, and none on a tailnet can be asked. Give the line the host's setup printed, or ssh:<host>: box setup send --yes --connect '<line>'")
	}
	if l.name == "" {
		g.say("\nWhich computer should they use? Setting one up ends by printing a line like this:\n\n  %s\n\nNone set up yet? Start there: %s\n", connectExample, provisionDocs)
	}
	for l.name == "" {
		s, err := g.ask(ctx, "Paste that line here, or ssh:<host> for one you reach with ssh, or press Enter to stop:")
		if err != nil {
			return "", err
		}
		if to, ok := sshTarget(s); ok {
			if l, err = g.connectSSH(ctx, to, st); err != nil {
				return "", err
			}
			break
		}
		if s == "" {
			return "", errors.New("stopped: no host was added. Run box setup send when you have the line")
		}
		if l, err = parseConnect(s); err != nil {
			g.say("%s\n", upperFirst(err.Error()))
		}
	}
	addrs, there := st.remotes[l.name]
	switch {
	case there && slices.Contains(addrs, l.addr):
		g.say("\n%s is already connected. If it was set up again or took this computer out since, do\nthis, then run this again: incus remote remove %s", l.name, l.name)
	case there:
		return "", errTaken(l.name, "'<its line>'")
	default:
		if err := g.addRemote(ctx, l); err != nil {
			return "", err
		}
	}
	return g.listHost(l, st)
}

// reach is how to connect to h: the line it gives once its owner approves, or the remote the incus
// client has for it already.
func (g *guide) reach(ctx context.Context, h askable, st machineState) (connectLine, error) {
	for _, addr := range st.remotes[h.id] {
		if u, err := url.Parse(addr); err == nil && strings.EqualFold(u.Hostname(), h.name) {
			return connectLine{name: h.id, addr: addr, project: g.a.Project}, nil
		}
	}
	if len(st.remotes[h.id]) > 0 { // before the owner is asked for nothing
		return connectLine{}, errTaken(h.id, h.show)
	}
	return g.askHost(ctx, h)
}

func errTaken(name, connect string) error {
	return fmt.Errorf("the incus client already has another host called %s, so nothing was changed. To replace it: incus remote remove %s, then run box setup send --connect %s", name, name, connect)
}

func (g *guide) addRemote(ctx context.Context, l connectLine) error {
	args := []string{"remote", "add", l.name, l.addr, "--token", l.token}
	if l.project != "" {
		args = append(args, "--project", l.project)
	}
	g.say("\nConnecting to %s at %s...", l.name, l.addr)
	// The fingerprint answers the client's question about a certificate it can't check itself.
	r, err := g.a.R.Run(ctx, Cmd{Name: "incus", Args: args, Stdin: strings.NewReader(l.fingerprint + "\n")})
	out := r.Stdout + "\n" + r.Stderr
	if err == nil && r.Code == 0 {
		g.say("Connected to %s.", l.name)
		return nil
	}
	next := "Get a new line on the host, then run box setup send --connect '<the new line>'"
	if l.ssh != "" {
		next = "To try again with a new line: box setup send --connect ssh:" + l.ssh
	}
	// The client shows the certificate's fingerprint when it asks.
	if m := shownRe.FindStringSubmatch(out); m != nil && !strings.EqualFold(m[1], l.fingerprint) {
		return fmt.Errorf("didn't connect to %s: the machine at %s isn't the one that printed the line, or the line lacks the fingerprint it starts with. %s", l.name, l.addr, next)
	}
	if err == nil {
		err = errors.New(endLine(out))
	}
	if l.ssh != "" {
		return fmt.Errorf("couldn't connect to %s over SSH: %s\n%s", l.name, strings.ReplaceAll(err.Error(), l.token, "<token>"), next)
	}
	again := "setup-host.sh --client-only --new-client"
	if l.name != "pc" {
		again += " --remote " + l.name
	}
	again = "on Linux: box setup run; on Windows: " + again
	return fmt.Errorf("couldn't connect to %s: %s\nThe token works once, and only while the host is up. Check the host answers at %s, get a new line there (%s), then run box setup send --connect '<the new line>'",
		l.name, strings.ReplaceAll(err.Error(), l.token, "<token>"), l.addr, again)
}

// listHost puts a connected remote in hosts.json when box needs it there, and returns the host's
// name in box.
func (g *guide) listHost(l connectLine, st machineState) (string, error) {
	hosts, err := g.a.configuredHosts()
	if err != nil {
		return "", err
	}
	for _, h := range hosts {
		if h.Kind != "" || h.Remote != l.name {
			continue
		}
		if h.SSH == l.ssh {
			return h.Name, nil
		}
		return h.Name, g.editHosts(l.name, func(hosts []map[string]json.RawMessage) ([]map[string]json.RawMessage, error) {
			for _, raw := range hosts {
				if remote, _ := plainJSON(l.name, ""); string(raw["remote"]) != string(remote) {
					continue
				}
				if delete(raw, "ssh"); l.ssh != "" {
					raw["ssh"], _ = plainJSON(l.ssh, "")
				}
			}
			return hosts, nil
		})
	}
	// The default remote alone needs no hosts.json.
	otherProject := l.project != "" && l.project != g.a.Project
	if l.name == g.a.Remote && st.noFile && !otherProject && l.ssh == "" {
		return l.name, nil
	}
	return l.name, g.editHosts(l.name, func(hosts []map[string]json.RawMessage) ([]map[string]json.RawMessage, error) {
		if st.noFile && len(st.hosts) == 0 {
			hosts = nil // only the default remote, which isn't there
		}
		h := map[string]json.RawMessage{}
		h["name"], _ = plainJSON(l.name, "")
		h["remote"], _ = plainJSON(l.name, "")
		if otherProject {
			h["project"], _ = plainJSON(l.project, "")
		}
		if l.ssh != "" {
			h["ssh"], _ = plainJSON(l.ssh, "")
		}
		return append(hosts, h), nil
	})
}

// editHosts changes hosts.json for the host called name.
func (g *guide) editHosts(name string, edit func([]map[string]json.RawMessage) ([]map[string]json.RawMessage, error)) error {
	quiet := *g.a
	quiet.Out = io.Discard
	write, err := quiet.planHosts(edit)
	if err == nil {
		err = write()
	}
	if err != nil {
		return fmt.Errorf("%s is connected, but couldn't be listed in hosts.json: %w", name, err)
	}
	return nil
}

func (g *guide) joinAgents(ctx context.Context, st machineState) error {
	if len(st.agents) == 0 {
		g.say("\nNo Claude Code, Codex or Antigravity was found here. Install one and run box setup send, or add\nthis server to another agent's MCP config by hand:\n\n%s", manualMCP(g.c.Exe))
		return nil
	}
	// One whose CLI isn't on PATH (Note) can't get the server, so asking again wouldn't help it.
	if !slices.ContainsFunc(st.agents, func(a agentState) bool { return !a.MCP && a.Note == "" || !a.Skill || !a.Hook }) && len(readyAgents(st.agents)) > 0 {
		g.say("Coding agents: %s already %s box's tools. (box join sets them up again, with this copy of box.)", andList(readyAgents(st.agents)), pick(len(readyAgents(st.agents)), "has", "have"))
		return nil
	}
	names := agentNames(st.agents)
	g.say("\nNext: %s. box adds its tools for every project: an MCP server, and a skill that explains\nwhen to use it.", andList(names))
	if slices.Contains(names, "Claude Code") {
		g.say("In Claude Code it also adds a hook that reports finished jobs, and settings that move long box\ncalls to the background. They move long subagents too, and a one-shot claude -p then exits\nwithout their results, unless it runs with %s=1.", noBackgroundAtAll)
	}
	g.say("box join --leave takes them out again.")
	yes, err := g.ok(ctx, "Add them?")
	if err != nil {
		return err
	}
	if !yes {
		g.say("Skipped: no coding agent here can use box until you add them.")
		return nil
	}
	var log bytes.Buffer
	c := g.c
	c.Out = &log
	if err := join(ctx, c, false); err != nil {
		g.say("%s", strings.TrimSpace(log.String()))
		if strings.Contains(err.Error(), "differs from the embedded") {
			err = fmt.Errorf("%w. If you didn't change that skill, it is an older copy: delete it, then run box setup send", err)
		}
		return fmt.Errorf("couldn't set up every agent: %w", err)
	}
	for _, s := range joinStatus(g.c).Agents {
		if !s.MCP && s.Note != "" {
			g.say("%s: %s, so it only got the skill. Put it on PATH and run box setup send.", s.Name, s.Note)
		}
	}
	return nil
}

// prove runs one tiny job the way an agent's would go, on host when one was just added. A host
// that can't take it now is still connected, so that isn't a failure: proved is false and the reason is said.
func (g *guide) prove(ctx context.Context, host string) (proved bool, err error) {
	g.say("\nChecking it with one tiny job. The first one can take a minute...")
	tmp, err := os.MkdirTemp("", "box-setup-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(tmp)
	dir := filepath.Join(tmp, "box-setup-check")
	if err := os.Mkdir(dir, 0o755); err != nil {
		return false, err
	}
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello from your box\n"), 0o644); err != nil {
		return false, err
	}
	if _, err := git(ctx, g.a.R, dir, nil, "init", "--quiet"); err != nil {
		return false, err
	}
	var out, errb bytes.Buffer
	a := *g.a
	a.Out, a.Err, a.Warn = &out, &errb, nil
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	r, err := a.Run(ctx, RunOpts{Dir: dir, Host: host, Cmd: []string{"cat hello.txt"}, New: true, Size: "small",
		Reason: "box setup's check that this machine can send jobs here.", Wake: true})
	where := r.Host
	if where == "" {
		where = g.a.Remote
	}
	switch {
	case err == nil && r.Code == 0 && strings.Contains(out.String(), "hello from your box"):
		g.say("It worked: the job ran on %s and answered in %s.", where, time.Since(start).Round(time.Second))
		// Kept, it would hold most of a small host's room for half an hour.
		on := &a
		if r.fleetHost != nil {
			on = a.jobHostApp(*r.fleetHost)
		}
		if r.fleetHost == nil || r.fleetHost.Kind == "" {
			on.incusOK(ctx, "delete", on.target(r.Box), "--force")
		}
		return true, nil
	case r.Code == exitPaused:
		g.say("It couldn't start now:\n  %s\nbox hosts shows how each host answers. Check again later with: box setup send", endLine(errb.String()))
		return false, nil
	case err == nil:
		err = fmt.Errorf("exit %d: %s", r.Code, endLine(errb.String()+"\n"+out.String()))
	}
	return false, fmt.Errorf("the host is connected, but the check job failed: %w\nSee how the hosts answer with box hosts, then run box setup send", err)
}

func (g *guide) turnOff(ctx context.Context, st machineState) error {
	c := g.c
	c.Out = g.a.Out
	if err := join(ctx, c, true); err != nil {
		return err
	}
	// join takes the server out with the agent's own CLI, so not when that isn't on PATH or fails.
	if left := readyAgents(joinStatus(g.c).Agents); len(left) > 0 {
		return fmt.Errorf("not all off: %s still %s box's tools. box takes them out with the agent's own command, so get that working in this terminal, then run box setup again", andList(left), pick(len(left), "has", "have"))
	}
	g.say("\nOff: this computer's agents no longer have box's tools. A session already open may keep them until\nit restarts.")
	// The connection stays: a connect line works once, so without it turning this on again needs a new one.
	g.say("%s %s connected, so turning this on again needs no new line.", andList(st.hosts), pick(len(st.hosts), "stays", "stay"))
	return nil
}

// agentNames is each agent once: Claude Code can have several config folders.
func agentNames(agents []agentState) []string {
	var names []string
	for _, a := range agents {
		if !slices.Contains(names, a.Name) {
			names = append(names, a.Name)
		}
	}
	return names
}

func readyAgents(agents []agentState) []string {
	return agentNames(slices.DeleteFunc(slices.Clone(agents), func(a agentState) bool { return !a.MCP }))
}

func andList(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

func pick(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func exists(path string) bool {
	_, err := os.Lstat(path) // winget.exe is an app alias, which Stat can't follow
	return err == nil
}

// endLine is the last line with something in it.
func endLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
