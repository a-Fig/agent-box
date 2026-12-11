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
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

// The guided setup (#566): box setup with no arguments looks at this machine, asks what it should
// do, does each step itself and proves it with a real run. A machine has roles, read from what is
// installed rather than from a file of their own: it sends jobs when its agents have box's tools
// and a host is connected, and it runs jobs when a host's parts are here. So far the guide sets up
// the first (#576) and names the steps for the second. Each step checks before it acts, so running
// it again repairs or goes on.

const provisionDocs = "https://github.com/a-Fig/agent-box/blob/main/provision/README.md"

// connectExample is the line setup-host.sh ends with (connect_client there).
const connectExample = "echo <fingerprint> | incus remote add pc https://<host>:8443 --token <token> --project agents"

// errNoAnswer is a question nobody answered: the input ended.
var errNoAnswer = errors.New("stopped: no answer. Run box setup again to go on from here")

type guide struct {
	a       *App
	c       joinConfig
	goos    string
	in      *bufio.Reader // nil when nobody can be asked
	stdin   io.Reader
	yes     bool   // the owner already said yes to each step
	connect string // the host's connect line, given up front
}

// runGuide is box setup and box setup send.
func runGuide(ctx context.Context, a *App, args []string, stdin io.Reader) int {
	g := &guide{a: a, goos: runtime.GOOS, stdin: stdin}
	send := len(args) > 0
	if send {
		fs := flag.NewFlagSet("box setup send", flag.ContinueOnError)
		fs.SetOutput(a.Err)
		fs.Usage = func() { fmt.Fprint(a.Err, setupUsage) }
		fs.StringVar(&g.connect, "connect", "", "the line the host's setup printed, in quotes")
		fs.BoolVar(&g.yes, "yes", false, "do every step without asking")
		if fs.Parse(args[1:]) != nil || fs.NArg() != 0 {
			return 2
		}
	}
	if canAsk(stdin) {
		g.in = bufio.NewReader(stdin)
	}
	var err error
	if g.c, err = a.JoinConfig(io.Discard); err == nil {
		err = g.run(ctx, send)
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

func (g *guide) ask(question string) (string, error) {
	fmt.Fprint(g.a.Out, question+" ")
	line, err := g.in.ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		fmt.Fprintln(g.a.Out)
		return "", errNoAnswer
	}
	return strings.TrimSpace(line), nil
}

// ok asks a yes or no question; Enter is yes.
func (g *guide) ok(question string) (bool, error) {
	if g.yes {
		return true, nil
	}
	for {
		s, err := g.ask(question + " [Y/n]")
		if err != nil {
			return false, err
		}
		switch strings.ToLower(s) {
		case "", "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		}
		g.say("Please answer y or n.")
	}
}

func (g *guide) run(ctx context.Context, send bool) error {
	st, err := g.look(ctx)
	if err != nil {
		return err
	}
	if g.in == nil && !(send && g.yes) {
		g.say("This machine (%s):", osName(g.goos))
		g.roles(st)
		g.nobody()
		return nil
	}
	if send {
		return g.sendJobs(ctx, st)
	}
	g.say("This machine (%s):", osName(g.goos))
	g.roles(st)
	g.say(`
What should it do?
  1  Send jobs   Its coding agents run tests and builds on your other machines. Takes a minute or two.
                 Each run copies the repo being worked in to the host, uncommitted files too.
  2  Run jobs    It runs those jobs for your agents. %s
  3  Both`, runJobsAbout(g.goos))
	stop := st.joined()
	if stop {
		g.say("  4  Stop sending jobs   Takes box's tools out of the coding agents here.")
	}
	for {
		s, err := g.ask("\nType a number, or press Enter to leave things as they are:")
		if errors.Is(err, errNoAnswer) { // an agent's empty stdin can look like a terminal
			g.nobody()
			return nil
		}
		if err != nil {
			return err
		}
		switch {
		case s == "":
			g.say("Nothing was changed.")
			return nil
		case s == "1":
			return g.sendJobs(ctx, st)
		case s == "2":
			g.runJobs()
			return nil
		case s == "3":
			if err := g.sendJobs(ctx, st); err != nil {
				return err
			}
			g.say("")
			g.runJobs()
			return nil
		case s == "4" && stop:
			return g.stopSending(ctx, st)
		}
		g.say("Please type one of the numbers.")
	}
}

func (g *guide) nobody() {
	g.say("\nNobody can answer questions here, so nothing was changed. To set it up, run box setup in a\nterminal. Or, once this machine's owner has said yes:\n\n  box setup send --yes --connect '<the line the host's setup printed>'\n\n--connect isn't needed when a host is already connected.")
}

// machineState is what the guide found here.
type machineState struct {
	agents []agentState
	git    bool
	incus  bool
	hosts  []string // the connected hosts' names, as box uses them
	// needIncus: a host here is, or will be, an Incus one. Cloud hosts need no client.
	needIncus bool
	runs      string // how this machine runs jobs, "" when it doesn't
}

func (s machineState) joined() bool {
	return slices.ContainsFunc(s.agents, func(a agentState) bool { return a.MCP || a.Skill })
}

func (g *guide) look(ctx context.Context) (machineState, error) {
	st := machineState{agents: joinStatus(g.c).Agents, runs: runsJobs(g.goos)}
	_, err := g.c.LookPath("git")
	st.git = err == nil
	_, err = g.c.LookPath("incus")
	st.incus = err == nil
	hosts, err := g.a.configuredHosts()
	if err != nil {
		return st, err
	}
	for _, h := range hosts {
		st.hosts = append(st.hosts, h.Name)
		st.needIncus = st.needIncus || h.Kind == ""
	}
	if len(hosts) > 0 {
		return st, nil
	}
	// Without hosts.json box uses its default remote.
	st.needIncus = true
	if st.incus {
		remotes, err := g.remotes(ctx)
		if err != nil {
			return st, err
		}
		if remotes[g.a.Remote] {
			st.hosts = []string{g.a.Remote}
		}
	}
	return st, nil
}

func (g *guide) remotes(ctx context.Context) (map[string]bool, error) {
	out, err := g.a.incusOK(ctx, "remote", "list", "--format", "json")
	if err != nil {
		return nil, fmt.Errorf("list the incus client's remotes: %w", err)
	}
	var list map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("list the incus client's remotes: %w", err)
	}
	names := map[string]bool{}
	for name := range list {
		names[name] = true
	}
	return names, nil
}

// runsJobs reads how this machine runs jobs from what a host's setup leaves on it.
func runsJobs(goos string) string {
	if goos == "linux" && isFile("/etc/agent-box/boxd.json") {
		return "yes, it is a host"
	}
	dir, err := agentBoxConfigDir()
	if goos != "windows" || err != nil {
		return ""
	}
	switch {
	case isFile(filepath.Join(dir, "boxtray.json")):
		return "yes, as an always-on host; the tray sets how much"
	case isFile(filepath.Join(dir, "boxwake.json")):
		return "yes, as overflow: only when a run needs it"
	}
	return ""
}

func (g *guide) roles(st machineState) {
	send := "no"
	ready := readyAgents(st.agents)
	switch {
	case len(ready) > 0 && len(st.hosts) > 0:
		send = "yes: " + andList(ready) + " can use " + andList(st.hosts)
	case len(ready) > 0:
		send = "not yet: " + andList(ready) + " " + pick(len(ready), "has", "have") + " box's tools, but no host is connected"
	case len(st.hosts) > 0:
		send = "not yet: " + andList(st.hosts) + " " + pick(len(st.hosts), "is", "are") + " connected, but no coding agent has box's tools"
	}
	g.say("  sends jobs   %s", send)
	runs := st.runs
	if runs == "" {
		runs = "no"
	}
	g.say("  runs jobs    %s", runs)
}

func (g *guide) sendJobs(ctx context.Context, st machineState) error {
	if !st.git {
		return errors.New("box copies your work with git, which isn't installed here. Install it (https://git-scm.com/downloads), then run box setup again")
	}
	if st.needIncus && !st.incus {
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
		g.say("\nHost: %s already connected.", andList(st.hosts))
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
	if proved {
		g.say("\nDone. This machine:")
	} else {
		g.say("\nSet up, but the check didn't run a job. This machine:")
	}
	g.roles(st)
	if ready := readyAgents(st.agents); len(ready) > 0 {
		g.say("\nStart a new session of %s to see box's tools: one already open may not load them.", andList(ready))
	}
	g.say("Change this any time: box setup")
	return nil
}

// installIncus installs the incus client with the system's own package manager, which asks for
// what it needs itself (sudo's password, winget's terms).
func (g *guide) installIncus(ctx context.Context) error {
	what := "box reaches your host with the incus command-line client (not Incus itself), which isn't\ninstalled here."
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
		cmd = []string{"apt-get", "install", "-y", "incus-client"}
		if os.Geteuid() != 0 {
			cmd = append([]string{"sudo"}, cmd...)
		}
	}
	if cmd == nil {
		return errors.New(strings.ReplaceAll(what, "\n", " ") + " Install it (https://linuxcontainers.org/incus/docs/main/installing/), then run box setup again")
	}
	g.say("\n%s This installs only that client:\n\n  %s\n", what, strings.Join(cmd, " "))
	yes, err := g.ok("Install it now?")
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
		return fmt.Errorf("installing the incus client failed (%w). Install it by hand, then run box setup again", err)
	}
	if !has("incus") && g.goos == "windows" {
		// winget puts it on the user's PATH, which this process read before that.
		found, _ := filepath.Glob(filepath.Join(os.Getenv("LOCALAPPDATA"), "Microsoft", "WinGet", "Packages", "LinuxContainers.Incus_*", "incus.exe"))
		if len(found) > 0 {
			os.Setenv("PATH", filepath.Dir(found[0])+string(os.PathListSeparator)+os.Getenv("PATH"))
		}
	}
	if !has("incus") {
		return errors.New("the incus client is installed, but this terminal doesn't see it yet. Open a new terminal and run box setup again")
	}
	g.say("\nThe incus client is installed. Programs already open, your coding agents too, find it after a restart.")
	return nil
}

// connectLine is what the host's connect line says.
type connectLine struct {
	name, addr, token, fingerprint, project string
}

var (
	connectRe     = regexp.MustCompile(`\bincus\s+remote\s+add\s+(.*)$`)
	remoteNameRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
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
		w := strings.Trim(words[i], `"'`)
		flagName, value, joined := strings.Cut(w, "=")
		if flagName == "--token" || flagName == "--project" {
			if !joined {
				if i++; i == len(words) {
					return bad(flagName + " has no value")
				}
				value = strings.Trim(words[i], `"'`)
			}
			if flagName == "--token" {
				l.token = value
			} else {
				l.project = value
			}
			continue
		}
		switch {
		case strings.HasPrefix(w, "-"):
			return bad("box doesn't know " + flagName + " in a connect line")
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
	if g.connect != "" {
		if l, err = parseConnect(g.connect); err != nil {
			return "", err
		}
	} else if g.in == nil {
		return "", errors.New("no host is connected. Give the line the host's setup printed: box setup send --yes --connect '<line>'")
	}
	if l.name == "" {
		g.say("\nWhich machine should run the jobs? Setting one up ends by printing a line like this:\n\n  %s\n\nNo machine set up yet? Start there: %s\n", connectExample, provisionDocs)
	}
	for l.name == "" {
		s, err := g.ask("Paste that line here, or press Enter to stop:")
		if err != nil {
			return "", err
		}
		if s == "" {
			return "", errors.New("stopped: no host was added. Run box setup again when you have the line")
		}
		if l, err = parseConnect(s); err != nil {
			g.say("%s\n", upperFirst(err.Error()))
		}
	}
	remotes, err := g.remotes(ctx)
	if err != nil {
		return "", err
	}
	if remotes[l.name] {
		return "", fmt.Errorf("the incus client already has a host called %s, so nothing was changed. To replace it: incus remote remove %s, then run box setup again", l.name, l.name)
	}
	args := []string{"remote", "add", l.name, l.addr, "--token", l.token}
	if l.project != "" {
		args = append(args, "--project", l.project)
	}
	g.say("\nConnecting to %s at %s...", l.name, l.addr)
	// The fingerprint answers the client's question about a certificate it can't check itself.
	r, err := g.a.R.Run(ctx, Cmd{Name: "incus", Args: args, Stdin: strings.NewReader(l.fingerprint + "\n")})
	// The client asks about a certificate it doesn't trust, and takes only the right fingerprint.
	if err == nil && r.Code != 0 && strings.Contains(r.Stdout+r.Stderr, "[fingerprint]") {
		return "", fmt.Errorf("didn't connect to %s: the machine at %s isn't the one that printed the line, or the line lacks the fingerprint it starts with. Get a new line on the host, then run box setup again", l.name, l.addr)
	}
	if err == nil && r.Code != 0 {
		err = errors.New(endLine(r.Stdout + "\n" + r.Stderr))
	}
	if err != nil {
		why := strings.ReplaceAll(err.Error(), l.token, "<token>")
		return "", fmt.Errorf("couldn't connect to %s: %s\nThe token works once, and only while the host is up. Check the host answers at %s, get a new line there (setup-host.sh --client-only --new-client), then run box setup again", l.name, why, l.addr)
	}
	g.say("Connected to %s.", l.name)
	// The default remote alone needs no hosts.json.
	otherProject := l.project != "" && l.project != g.a.Project
	if l.name == g.a.Remote && len(st.hosts) == 0 && !otherProject {
		return l.name, nil
	}
	quiet := *g.a
	quiet.Out = io.Discard
	write, err := quiet.planHosts(func(hosts []map[string]json.RawMessage) ([]map[string]json.RawMessage, error) {
		if len(st.hosts) == 0 {
			hosts = nil // only the default remote, which isn't there
		}
		h := map[string]json.RawMessage{}
		h["name"], _ = plainJSON(l.name, "")
		h["remote"], _ = plainJSON(l.name, "")
		if otherProject {
			h["project"], _ = plainJSON(l.project, "")
		}
		return append(hosts, h), nil
	})
	if err == nil {
		err = write()
	}
	if err != nil {
		return "", fmt.Errorf("%s is connected, but couldn't be listed in hosts.json: %w", l.name, err)
	}
	return l.name, nil
}

func (g *guide) joinAgents(ctx context.Context, st machineState) error {
	if len(st.agents) == 0 {
		g.say("\nNo Claude Code, Codex or Antigravity was found here. Install one and run box setup again, or add\nthis server to another agent's MCP config by hand:\n\n%s", manualMCP(g.c.Exe))
		return nil
	}
	// One whose CLI isn't on PATH (Note) can't get the server, so asking again wouldn't help it.
	if !slices.ContainsFunc(st.agents, func(a agentState) bool { return !a.MCP && a.Note == "" || !a.Skill || !a.Hook }) && len(readyAgents(st.agents)) > 0 {
		g.say("Coding agents: %s already %s box's tools.", andList(readyAgents(st.agents)), pick(len(readyAgents(st.agents)), "has", "have"))
		return nil
	}
	names := andList(agentNames(st.agents))
	g.say("\nNext: %s. box adds its tools to them for every project: an MCP server, a skill that\nexplains when to use it and, in Claude Code, a hook that reports finished jobs. Undo it any time\nwith box setup.", names)
	yes, err := g.ok("Add them?")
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
		return fmt.Errorf("couldn't set up every agent: %w", err)
	}
	for _, s := range joinStatus(g.c).Agents {
		if !s.MCP && s.Note != "" {
			g.say("%s: %s, so it only got the skill. Put it on PATH and run box setup again.", s.Name, s.Note)
		}
	}
	return nil
}

// prove runs one tiny job the way an agent's would go, on host when one was just added. A host that can't take it now is still
// connected, so that isn't a failure: proved is false and the reason is said.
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
	r, err := a.Run(ctx, RunOpts{Dir: dir, Host: host, Cmd: []string{"cat hello.txt"}, New: true, TTL: idleTTL, Size: "small",
		Reason: "box setup's check that this machine can send jobs here.", Wake: true})
	where := r.Host
	if where == "" {
		where = g.a.Remote
	}
	switch {
	case err == nil && r.Code == 0 && strings.Contains(out.String(), "hello from your box"):
		g.say("It worked: the job ran on %s and answered in %s.", where, time.Since(start).Round(time.Second))
		return true, nil
	case r.Code == exitPaused:
		g.say("No host can take a job right now:\n  %s\nAgents' jobs wait in line when that happens. Check later with: box status", endLine(errb.String()))
		return false, nil
	case err == nil:
		err = fmt.Errorf("exit %d: %s", r.Code, endLine(errb.String()+"\n"+out.String()))
	}
	return false, fmt.Errorf("the host is connected and the agents are set up, but the check job failed: %w\nSee how the hosts answer with box hosts, then run box setup again", err)
}

func (g *guide) stopSending(ctx context.Context, st machineState) error {
	c := g.c
	c.Out = g.a.Out
	if err := join(ctx, c, true); err != nil {
		return err
	}
	g.say("\nThis machine's agents no longer have box's tools. Its hosts are still connected (%s);\nincus remote remove <name> disconnects one.", andList(st.hosts))
	return nil
}

func runJobsAbout(goos string) string {
	switch goos {
	case "linux":
		return "Needs 6 GB RAM and 75 GB free.\n                 You run the steps yourself for now; box shows them."
	case "windows":
		return "Needs 75 GB free and administrator approval.\n                 You run the steps yourself for now; box shows them."
	}
	return "Not possible on " + osName(goos) + ": boxes need Linux, or Windows with WSL."
}

// runJobs names today's steps, until setup does them (#566).
func (g *guide) runJobs() {
	switch g.goos {
	case "linux":
		g.say("To run jobs here, on Ubuntu or Debian with Linux 6.12 or newer (about 10 minutes):\n\n  git clone https://github.com/a-Fig/agent-box && sudo agent-box/provision/setup-host.sh --build-base\n\nIt ends with a line to paste into box setup on each machine that sends jobs.\nThe details: %s", provisionDocs)
	case "windows":
		g.say("To run jobs here, follow one of these from an administrator PowerShell:\n\n  A gaming PC or a spare machine, always ready, with a tray icon to take it back:\n    %s\n  A laptop you use yourself, which runs jobs only when one needs it:\n    https://github.com/a-Fig/agent-box/blob/main/docs/overflow.md#setting-one-up\n\nEach ends with a line to paste into box setup on each machine that sends jobs.", provisionDocs)
	default:
		g.say("%s can't run jobs: boxes need Linux, or Windows with WSL. It can send them.", osName(g.goos))
	}
}

func osName(goos string) string {
	switch goos {
	case "windows":
		return "Windows"
	case "darwin":
		return "macOS"
	case "linux":
		return "Linux"
	}
	return goos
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
