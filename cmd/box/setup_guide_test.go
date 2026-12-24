package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	testFpr     = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testAddr    = "https://pc.example.test:8443"
	testConnect = "echo " + testFpr + " | incus remote add pc https://pc.example.test:8443 --token tok-secret --project agents"
)

// guideWorld is a machine for the guide: its PATH, the incus client's remotes, the agents' CLIs
// and a host that answers the check job.
type guideWorld struct {
	*fakePC
	agents  *fakeAgents
	path    map[string]bool
	remotes map[string]string // name to address
	addErr  string            // incus remote add fails with this
	added   []Cmd
	fprs    []string
	ran     []string // installers
	home    string
}

func (w *guideWorld) Run(ctx context.Context, c Cmd) (Result, error) {
	line := strings.Join(c.Args, " ")
	switch {
	case c.Name == "incus" && strings.HasPrefix(line, "remote add"):
		var in bytes.Buffer
		in.ReadFrom(c.Stdin)
		w.added, w.fprs = append(w.added, c), append(w.fprs, strings.TrimSpace(in.String()))
		if w.addErr != "" {
			return Result{Code: 1, Stderr: w.addErr}, nil
		}
		w.remotes[c.Args[2]] = c.Args[3]
		return Result{}, nil
	case c.Name == "incus" && strings.Contains(line, "remote list"):
		var names []string
		for n, addr := range w.remotes {
			names = append(names, `"`+n+`":{"Addrs":["`+addr+`"]}`)
		}
		return Result{Stdout: "{" + strings.Join(names, ",") + "}"}, nil
	case strings.Contains(filepath.Base(c.Name), "claude"):
		r, err := w.agents.Run(ctx, c)
		cfg := `{"mcpServers":{}}`
		if w.agents.has("claude") {
			cfg = `{"mcpServers":{"box":{"command":"box"}}}`
		}
		write(w.t, filepath.Join(w.home, ".claude.json"), cfg)
		return r, err
	case c.Name == "tailscale":
		return Result{}, errors.New("not installed")
	case c.Console:
		w.ran = append(w.ran, c.Name+" "+line)
		w.path["incus"] = true
		return Result{}, nil
	}
	return w.fakePC.Run(ctx, c)
}

// newGuide is a machine with git, the incus client and Claude Code, and no host yet, of a kind that
// has one switch. newHost has both.
func newGuide(t *testing.T, answers string) (*guide, *guideWorld, *bytes.Buffer) {
	t.Helper()
	setupConfigDir(t)
	home := isolateHome(t)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	w := &guideWorld{
		fakePC: &fakePC{t: t, mode: "shared", log: "hello from your box\n", exit: "0"}, home: home,
		agents: &fakeAgents{registered: map[string]bool{}},
		path:   map[string]bool{"git": true, "incus": true, "claude": true}, remotes: map[string]string{"local": "unix://"},
	}
	a, out := testApp(w.fakePC)
	a.R = w
	in := strings.NewReader(answers)
	g := &guide{a: a, goos: "linux", hostOn: func() bool { return false }, in: bufio.NewReader(in), stdin: in}
	g.c = joinConfig{
		R: w, Home: home, Exe: filepath.Join(home, "bin", "box"), Out: out,
		LookPath: func(name string) (string, error) {
			if w.path[name] {
				return filepath.Join(home, "bin", name), nil
			}
			return "", errors.New("not found")
		},
	}
	return g, w, out
}

func mustContain(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
}

func TestGuideSendsJobsFromStartToFinish(t *testing.T) {
	g, w, out := newGuide(t, "y\n"+testConnect+"\ny\n")
	if err := g.run(context.Background(), ""); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(w.added) != 1 || strings.Join(w.added[0].Args, " ") != "remote add pc https://pc.example.test:8443 --token tok-secret --project agents" || w.fprs[0] != testFpr {
		t.Errorf("added %+v with %q", w.added, w.fprs)
	}
	if !w.agents.has("claude") {
		t.Error("Claude Code wasn't set up")
	}
	dir, _ := agentBoxConfigDir()
	if exists(filepath.Join(dir, "hosts.json")) {
		t.Error("the default remote alone needs no hosts.json")
	}
	mustContain(t, out.String(), "[ ] My coding agents can use my other computers\n\nTurn it on? [Y/n]", "Connected to pc.", "It worked: the job ran on pc",
		"[x] My coding agents can use my other computers\n      Claude Code can use pc.", "Start a new session of Claude Code")
	if strings.Contains(out.String(), "tok-secret") {
		t.Errorf("the token was printed:\n%s", out)
	}

	// Again: it is on, and Enter leaves it on.
	out.Reset()
	g.in = bufio.NewReader(strings.NewReader("\n"))
	if err := g.run(context.Background(), ""); err != nil || !w.agents.has("claude") {
		t.Fatalf("%v\n%s", err, out)
	}
	mustContain(t, out.String(), "[x] My coding agents", "Turn it off? [y/N]", "Nothing was changed.")

	// setup send does what is left, here nothing, and proves it again.
	out.Reset()
	if err := g.run(context.Background(), "send"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	mustContain(t, out.String(), "Hosts already connected: pc", "Claude Code already has box's tools", "It worked")
	if len(w.added) != 1 {
		t.Error("the remote was added twice")
	}

	// And turned off. The host stays connected, so Enter turns it on again without a new line.
	out.Reset()
	g.in = bufio.NewReader(strings.NewReader("y\n"))
	if err := g.run(context.Background(), ""); err != nil || w.agents.has("claude") {
		t.Fatalf("leave: %v\n%s", err, out)
	}
	mustContain(t, out.String(), "no longer have box's tools", "pc stays connected")
	out.Reset()
	g.in = bufio.NewReader(strings.NewReader("\ny\n"))
	if err := g.run(context.Background(), ""); err != nil || !w.agents.has("claude") || len(w.added) != 1 {
		t.Fatalf("on again: %v\n%s", err, out)
	}
	mustContain(t, out.String(), "[ ] My coding agents", "pc is connected, but no coding agent has box's tools.", "Turn it on? [Y/n]")
}

func TestGuideChangesNothingWithoutAnAnswer(t *testing.T) {
	for name, c := range map[string]struct {
		answers string
		noTTY   bool
		send    bool
		wantErr bool
		want    string
	}{
		"no":              {answers: "maybe\nn\n", want: "Please answer y or n.\n\nTurn it on? [Y/n] Nothing was changed."},
		"input ended":     {answers: "", want: "box setup send --yes --connect"},
		"no terminal":     {noTTY: true, want: "box setup send --yes --connect"},
		"send, no --yes":  {noTTY: true, send: true, want: "nothing was changed"},
		"no connect line": {answers: "\n\n", wantErr: true, want: "Which computer should they use?"},
		"a wrong one":     {answers: "\nhello\n", wantErr: true, want: "That isn't a connect line"},
	} {
		t.Run(name, func(t *testing.T) {
			g, w, out := newGuide(t, c.answers)
			if c.noTTY {
				g.in = nil
			}
			only := ""
			if c.send {
				only = "send"
			}
			if err := g.run(context.Background(), only); (err != nil) != c.wantErr {
				t.Errorf("error %v", err)
			}
			mustContain(t, out.String(), c.want)
			if len(w.added) != 0 || len(w.agents.calls) != 0 || len(w.launches) != 0 || len(w.ran) != 0 {
				t.Errorf("it changed something: %+v %q %q %q", w.added, w.agents.calls, w.launches, w.ran)
			}
		})
	}
}

func TestGuideWithoutATerminal(t *testing.T) {
	g, w, out := newGuide(t, "")
	g.in, g.yes, g.connect = nil, true, testConnect
	if err := g.run(context.Background(), "send"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(w.added) != 1 || !w.agents.has("claude") {
		t.Errorf("not set up:\n%s", out)
	}

	g, _, _ = newGuide(t, "")
	g.in, g.yes = nil, true
	if err := g.run(context.Background(), "send"); err == nil || !strings.Contains(err.Error(), "--connect") {
		t.Errorf("no host and no line: %v", err)
	}
}

func TestGuideInstallsTheClientOnlyAfterAYes(t *testing.T) {
	g, w, out := newGuide(t, "y\nn\n")
	w.path["incus"], w.path["apt-get"] = false, true
	if err := g.run(context.Background(), ""); err == nil || len(w.ran) != 0 {
		t.Fatalf("said no, ran %q, error %v", w.ran, err)
	}
	mustContain(t, out.String(), "the incus command-line client (not Incus itself)", "apt-get install -y incus-client")

	g, w, out = newGuide(t, "y\ny\n"+testConnect+"\ny\n")
	w.path["incus"], w.path["apt-get"] = false, true
	if err := g.run(context.Background(), ""); err != nil || len(w.ran) != 1 {
		t.Fatalf("ran %q, error %v\n%s", w.ran, err, out)
	}
	mustContain(t, out.String(), "The incus client is installed.", "It worked")

	// No package manager it knows.
	g, w, _ = newGuide(t, "y\n")
	w.path["incus"] = false
	if err := g.run(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "linuxcontainers.org") {
		t.Errorf("error %v", err)
	}
}

func TestGuideAddsAHostWithItsOwnName(t *testing.T) {
	g, w, out := newGuide(t, "")
	g.in, g.yes, g.connect = nil, true, strings.Replace(testConnect, "add pc", "add lab", 1)
	if _, err := g.connectHost(context.Background(), lookT(t, g)); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	hosts, err := g.a.configuredHosts()
	if err != nil || len(hosts) != 1 || hosts[0].Name != "lab" || hosts[0].Remote != "lab" {
		t.Errorf("the first host isn't alone in hosts.json: %+v, %v", hosts, err)
	}

	// Beside a default host that box used without a hosts.json, that one stays.
	g, w, _ = newGuide(t, "")
	w.remotes["pc"] = testAddr
	g.in, g.connect = nil, strings.Replace(testConnect, "add pc", "add lab", 1)
	if _, err := g.connectHost(context.Background(), lookT(t, g)); err != nil {
		t.Fatal(err)
	}
	if hosts, _ = g.a.configuredHosts(); len(hosts) != 2 || hosts[0].Name != "pc" || hosts[1].Name != "lab" {
		t.Errorf("hosts %+v", hosts)
	}

	// A name the client already has for another machine is never replaced.
	g, w, _ = newGuide(t, "")
	g.in, g.connect, w.remotes["pc"] = nil, testConnect, "https://other.example.test:8443"
	if _, err := g.connectHost(context.Background(), lookT(t, g)); err == nil || len(w.added) != 0 {
		t.Errorf("error %v, added %+v", err, w.added)
	}

	// A refused token is explained without being printed.
	g, w, _ = newGuide(t, "")
	g.in, g.connect, w.addErr = nil, testConnect, "Error: no trust for tok-secret"
	if _, err := g.connectHost(context.Background(), lookT(t, g)); err == nil ||
		strings.Contains(err.Error(), "tok-secret") || !strings.Contains(err.Error(), "--new-client") {
		t.Errorf("error %v", err)
	}

	// The client shows the certificate and asks even when it is the right one, so a used token
	// isn't blamed on another machine.
	g, w, _ = newGuide(t, "")
	g.in, g.connect = nil, testConnect
	w.addErr = "Certificate fingerprint: " + testFpr + "\nok (y/n/[fingerprint])? \nError: No matching certificate add operation found"
	if _, err := g.connectHost(context.Background(), lookT(t, g)); err == nil || !strings.Contains(err.Error(), "No matching certificate") {
		t.Errorf("error %v", err)
	}

	// Another machine answering at that address is.
	g, w, _ = newGuide(t, "")
	g.in, g.connect, w.addErr = nil, testConnect, "Certificate fingerprint: "+strings.Repeat("a", 64)+"\nok (y/n/[fingerprint])? "
	if _, err := g.connectHost(context.Background(), lookT(t, g)); err == nil || !strings.Contains(err.Error(), "isn't the one that printed the line") {
		t.Errorf("error %v", err)
	}
}

// The same command twice, as an agent told to run it again does, goes on from where it is.
func TestGuideSameCommandTwice(t *testing.T) {
	for _, name := range []string{"pc", "lab"} {
		g, w, out := newGuide(t, "")
		g.in, g.yes, g.connect = nil, true, strings.Replace(testConnect, "add pc", "add "+name, 1)
		for range 2 {
			if err := g.run(context.Background(), "send"); err != nil {
				t.Fatalf("%s: %v\n%s", name, err, out)
			}
		}
		mustContain(t, out.String(), name+" is already connected.")
		if len(w.added) != 1 {
			t.Errorf("%s was added %d times", name, len(w.added))
		}

		// Its remote removed, as advice says to do before a new line: not connected any more, and
		// hosts.json still lists it once after the new line.
		delete(w.remotes, name)
		if st := lookT(t, g); len(st.hosts) != 0 {
			t.Errorf("%s still counts as connected", name)
		} else if name == "lab" {
			out.Reset()
			g.show(st)
			mustContain(t, out.String(), "lab is in hosts.json, but not connected here")
		}
		if err := g.run(context.Background(), "send"); err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		if hosts, err := g.a.configuredHosts(); err != nil || len(hosts) > 1 {
			t.Errorf("hosts %+v, %v", hosts, err)
		}
	}
}

// winget's PATH change doesn't reach a terminal that was already open.
func TestGuideFindsWingetsIncusOffPath(t *testing.T) {
	g, w, out := newGuide(t, "")
	local := t.TempDir()
	dir := filepath.Join(local, "Microsoft", "WinGet", "Packages", "LinuxContainers.Incus_source")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "incus.exe"), "")
	t.Setenv("LOCALAPPDATA", local)
	t.Setenv("PATH", os.Getenv("PATH"))
	g.goos, g.in, g.yes, g.connect, w.path["incus"] = "windows", nil, true, testConnect, false
	if err := g.run(context.Background(), "send"); err != nil || len(w.ran) != 0 {
		t.Fatalf("ran %q, error %v\n%s", w.ran, err, out)
	}
	if !strings.HasPrefix(os.Getenv("PATH"), dir) {
		t.Error("the client's folder isn't on PATH for what box runs")
	}
	mustContain(t, out.String(), "from a new terminal")
}

func TestGuideStopsOnCtrlC(t *testing.T) {
	g, _, out := newGuide(t, "")
	never, w := io.Pipe()
	defer w.Close()
	g.in = bufio.NewReader(never)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	if err := g.run(ctx, ""); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Errorf("error %v\n%s", err, out)
	}
}

func lookT(t *testing.T, g *guide) machineState {
	t.Helper()
	st, err := g.look(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestGuideProof(t *testing.T) {
	// No room or My PC: connected all the same.
	g, w, out := newGuide(t, "y\ny\n")
	w.remotes["pc"], w.mode = testAddr, "mypc"
	if err := g.run(context.Background(), ""); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	mustContain(t, out.String(), "It couldn't start now", "Check again later with: box setup send",
		"Set up, but the check didn't run a job", "[x] My coding agents", "Claude Code can use pc.")
	out.Reset()
	w.mode = "shared"
	if err := g.run(context.Background(), "send"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	mustContain(t, out.String(), "It worked")

	// A job that fails is a failure.
	g, w, _ = newGuide(t, "y\ny\n")
	w.remotes["pc"], w.exit, w.log = testAddr, "1", "cat: broken\n"
	if err := g.run(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "the check job failed") {
		t.Errorf("error %v", err)
	}
}

// box can take its server out of Claude Code only through claude, so without that on PATH it is not off.
func TestGuideTurnsOffOnlyWhatItCan(t *testing.T) {
	g, w, out := newGuide(t, "y\n")
	w.remotes["pc"], w.path["claude"] = testAddr, false
	write(t, filepath.Join(w.home, ".claude.json"), `{"mcpServers":{"box":{"command":"box"}}}`)
	if err := g.run(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "Claude Code still has box's tools") {
		t.Errorf("error %v", err)
	}
	mustContain(t, out.String(), "Turn it off?", "isn't on PATH")
	if strings.Contains(out.String(), "Off: this computer") {
		t.Errorf("it says off:\n%s", out)
	}
}

// A second Claude Code folder without the tools isn't hidden behind the first.
func TestGuideNamesTheFolderWithoutTools(t *testing.T) {
	g, _, out := newGuide(t, "")
	g.show(machineState{hosts: []string{"pc"}, agents: []agentState{
		{Name: "Claude Code", Where: "/a", MCP: true}, {Name: "Claude Code", Where: "/b"}, {Name: "Codex", Where: "/c", Note: "codex isn't on PATH here"},
	}})
	mustContain(t, out.String(), "Claude Code can use pc.", "Claude Code in /b doesn't have box's tools yet. To add them: box setup send")

	out.Reset()
	g.show(machineState{hosts: []string{"pc"}, agents: []agentState{
		{Name: "Codex", Where: "/c", MCP: true}, {Name: "Claude Code", Where: "/a"}, {Name: "Claude Code", Where: "/b"},
	}})
	mustContain(t, out.String(), "Claude Code in /a and Claude Code in /b don't have")
}

// A stop names the command that goes on only once something was begun: stopping at "Turn it off?"
// must not send someone to the command that turns it on.
func TestGuideStopSaysHowToGoOn(t *testing.T) {
	for answers, want := range map[string]bool{"y\n": true, "": false} {
		g, _, _ := newGuide(t, answers)
		_ = g.run(context.Background(), "")
		if got := g.again != ""; got != want {
			t.Errorf("%q: goes on with %q", answers, g.again)
		}
	}
}

func TestGuideWithoutAgents(t *testing.T) {
	g, w, out := newGuide(t, "y\n")
	w.remotes["pc"], w.path["claude"] = testAddr, false
	if err := os.RemoveAll(filepath.Join(w.home, ".claude")); err != nil {
		t.Fatal(err)
	}
	if err := g.run(context.Background(), ""); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	mustContain(t, out.String(), "No Claude Code, Codex or Antigravity was found", `"mcp"`, "It worked")
}

func TestParseConnect(t *testing.T) {
	full := connectLine{name: "pc", addr: "https://h.example.test:8443", token: "tok", fingerprint: testFpr, project: "agents"}
	noEcho := full
	noEcho.fingerprint = ""
	for line, want := range map[string]connectLine{
		"echo " + testFpr + " | incus remote add pc https://h.example.test:8443 --token tok --project agents":        full,
		"  echo " + testFpr + " |\tincus remote add pc\n https://h.example.test:8443 --token tok --project agents\n": full,
		"incus remote add pc https://h.example.test:8443 --token tok --project agents":                               noEcho,
	} {
		if got, err := parseConnect(line); err != nil || got != want {
			t.Errorf("%q: %+v, %v", line, got, err)
		}
	}
	for _, line := range []string{
		"", "hello", "incus remote add pc", "incus remote add pc https://h:8443", "incus remote add pc https://h:8443 --token",
		"incus remote add pc http://h:8443 --token tok", "incus remote add --token tok https://h:8443",
		"incus remote add pc https://h:8443 --token tok; rm -rf /", "incus remote add pc https://h:8443 --token tok --accept-certificate",
		connectExample,
	} {
		if got, err := parseConnect(line); err == nil {
			t.Errorf("%q was taken as %+v", line, got)
		}
	}
}

func TestSetupWithoutATerminalOnlyLooks(t *testing.T) {
	g, w, out := newGuide(t, "")
	a := g.a
	a.JoinConfig = func(_ io.Writer) (joinConfig, error) { return g.c, nil }
	for _, args := range [][]string{{"setup"}, {"setup", "send"}} {
		out.Reset()
		if code := run(context.Background(), a, args, nil); code != 0 || len(w.added) != 0 {
			t.Errorf("%v: exit %d: %s", args, code, out)
		}
		mustContain(t, out.String(), "nothing was changed")
	}
	if code := run(context.Background(), a, []string{"setup", "send", "extra"}, nil); code != 2 {
		t.Errorf("an extra argument: exit %d", code)
	}
}
