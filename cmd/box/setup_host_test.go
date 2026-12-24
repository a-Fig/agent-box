package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// hostWorld is a Linux machine whose setup-host.sh is played: it records what ran as root.
type hostWorld struct {
	*guideWorld
	scripts  []string // the script's command lines
	denied   bool     // sudo refuses
	tailnet  string   // tailscale status --json; "" is no Tailscale
	serve    string   // tailscale serve status --json
	out      string   // what the script prints
	code     int
	dashOut  string // what it prints for --dashboard
	dashCode int
	boxd     string // the boxd it was given
}

func (w *hostWorld) Run(ctx context.Context, c Cmd) (Result, error) {
	line := c.Name + " " + strings.Join(c.Args, " ")
	switch {
	case c.Name == "tailscale" && w.tailnet != "":
		if c.Args[0] == "serve" {
			return Result{Stdout: w.serve}, nil
		}
		return Result{Stdout: w.tailnet}, nil
	case c.Name == "tailscale":
		return Result{}, errors.New("not installed")
	case strings.HasPrefix(line, "sudo ") && strings.HasSuffix(line, " true"):
		if w.denied {
			return Result{Code: 1}, nil
		}
		return Result{}, nil
	case strings.Contains(line, "setup-host.sh"):
		for _, a := range c.Args {
			if filepath.Base(a) == "setup-host.sh" && !isFile(a) {
				w.t.Errorf("%s isn't there", a)
			}
		}
		w.scripts = append(w.scripts, line)
		if strings.Contains(line, "--dashboard") {
			b, _ := os.ReadFile(filepath.Join(filepath.Dir(c.Args[slices.IndexFunc(c.Args, func(a string) bool { return filepath.Base(a) == "setup-host.sh" })]), "boxd"))
			w.boxd = string(b)
			c.Stdout.Write([]byte(w.dashOut))
			return Result{Code: w.dashCode}, nil
		}
		c.Stdout.Write([]byte(w.out))
		return Result{Code: w.code}, nil
	}
	return w.guideWorld.Run(ctx, c)
}

func newHost(t *testing.T, answers string) (*guide, *hostWorld, *bytes.Buffer) {
	g, gw, out := newGuide(t, answers)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("TMP", t.TempDir())
	w := &hostWorld{guideWorld: gw, out: "==> Checking systemd\n    systemd is running\n==> Tailscale\n    skipped\n==> Building image 'agent-base'\napt noise\n==> Done. Connect a client\n\n    " +
		strings.Replace(testConnect, "add pc", "add server-1", 1) + "\n\n  The echo answers\n"}
	g.a.R, g.canHost = w, true
	g.facts = func(context.Context) (hostFacts, error) {
		return hostFacts{id: "ubuntu", ubuntu: "24.04", kernel: "6.14.0-37-generic", ramGB: 16, freeGB: 200, name: "server-1"}, nil
	}
	return g, w, out
}

func TestGuideMakesAHost(t *testing.T) {
	g, w, out := newHost(t, "2\n500\n100\ny\nn\n")
	if err := g.run(context.Background(), ""); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(w.scripts) != 1 || !strings.HasPrefix(w.scripts[0], "sudo -H env -u XDG_CONFIG_HOME AGENTS_POOL_SIZE=100GiB bash ") ||
		!strings.HasSuffix(w.scripts[0], "setup-host.sh --build-base --new-client --remote server-1") {
		t.Errorf("ran %q", w.scripts)
	}
	mustContain(t, out.String(), "listens on port 8443", "from 60 to 160? Enter for 160:", "Please type a number",
		"  Checking systemd\n", "Building image 'agent-base': the longest step", "box setup send --connect 'echo "+testFpr)
	if strings.Contains(out.String(), "apt noise") || strings.Contains(out.String(), "The echo answers") || strings.Contains(out.String(), "  Tailscale\n") {
		t.Errorf("the script's own output was shown:\n%s", out)
	}

	// It is on: box setup run gives one more line, and nothing else runs.
	g, w, out = newHost(t, "")
	wasHost(g, true)
	if err := g.run(context.Background(), "run"); err != nil || len(w.scripts) != 1 || !strings.Contains(w.scripts[0], "--client-only --new-client") {
		t.Errorf("%v, ran %q\n%s", err, w.scripts, out)
	}
	mustContain(t, out.String(), "box setup send --connect 'echo "+testFpr)
}

const (
	onTailnet  = `{"BackendState":"Running","Self":{"DNSName":"server-1.example.ts.net.","UserID":7},"User":{"7":{"LoginName":"ana@example.test"}}}`
	serveBoxd  = `{"TCP":{"443":{"HTTPS":true}},"Web":{"server-1.example.ts.net:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:7766"}}}}}`
	serveOther = `{"TCP":{"443":{"HTTPS":true}},"Web":{"server-1.example.ts.net:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:3000"}}}}}`
)

func newDashHost(t *testing.T, answers string) (*guide, *hostWorld, *bytes.Buffer) {
	g, w, out := newHost(t, answers)
	w.tailnet, w.serve, w.dashOut = onTailnet, "{}", "==> Dashboard server (boxd)\n==> Dashboard: https://server-1.example.ts.net\n"
	g.hasBoxd, g.getBoxd = true, func(context.Context) ([]byte, error) { return []byte("boxd"), nil }
	g.noOwner = func() bool { return false }
	return g, w, out
}

func TestGuideAddsTheDashboard(t *testing.T) {
	// A new host, after it is set up.
	g, w, out := newDashHost(t, "2\n\ny\ny\nn\n")
	if err := g.run(context.Background(), ""); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(w.scripts) != 2 || !strings.Contains(w.scripts[1], "setup-host.sh --dashboard --remote ") || w.boxd != "boxd" {
		t.Errorf("ran %q with boxd %q", w.scripts, w.boxd)
	}
	mustContain(t, out.String(), "lets only ana@example.test open it", "The dashboard is at https://server-1.example.ts.net,", "box setup send --connect")

	// boxd was here before the host was: the whole setup prints its address too, not only the line.
	g, w, out = newDashHost(t, "2\n\ny\ny\nn\n")
	w.out = w.dashOut + w.out
	if err := g.run(context.Background(), ""); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	mustContain(t, out.String(), "box setup send --connect 'echo "+testFpr)

	// A host that joined a tailnet later: box setup says so and box setup run adds it.
	g, w, out = newDashHost(t, "")
	wasHost(g, true)
	g.show(lookT(t, g))
	g.yes = true
	if err := g.run(context.Background(), "run"); err != nil || len(w.scripts) != 2 || !strings.Contains(w.scripts[1], "--client-only") {
		t.Errorf("%v, ran %q", err, w.scripts)
	}
	mustContain(t, out.String(), "To add its dashboard and queue")

	// With it, there is nothing to add.
	g, w, out = newDashHost(t, "")
	w.serve, g.yes = serveBoxd, true
	wasHost(g, true)
	g.show(lookT(t, g))
	if err := g.run(context.Background(), "run"); err != nil || len(w.scripts) != 1 {
		t.Errorf("%v, ran %q", err, w.scripts)
	}
	mustContain(t, out.String(), "Its dashboard: https://server-1.example.ts.net")
}

// The host works without its dashboard, so what goes wrong with it doesn't cost the connect line.
func TestGuideDashboardFailureKeepsTheLine(t *testing.T) {
	g, w, out := newDashHost(t, "")
	g.in, g.yes = nil, true
	g.getBoxd = func(context.Context) ([]byte, error) { return nil, errors.New("GitHub is down") }
	if err := g.run(context.Background(), "run"); err != nil || len(w.scripts) != 1 {
		t.Errorf("%v, ran %q", err, w.scripts)
	}
	mustContain(t, out.String(), "The dashboard wasn't added: couldn't download boxd: GitHub is down", "box setup send --connect")

	g, w, out = newDashHost(t, "")
	g.in, g.yes, w.dashCode, w.dashOut = nil, true, 1, "ERROR: no room\n"
	wasHost(g, true)
	if err := g.run(context.Background(), "run"); err != nil || len(w.scripts) != 2 {
		t.Errorf("%v, ran %q", err, w.scripts)
	}
	mustContain(t, out.String(), "The dashboard wasn't added: ", "no room", "box setup send --connect")
}

// A dashboard set up while the machine was tagged lets nobody in. Once it has an owner it is offered again.
func TestGuideDashboardWithoutAnOwner(t *testing.T) {
	g, w, _ := newDashHost(t, "")
	g.in, g.yes, w.serve = nil, true, serveBoxd
	g.noOwner = func() bool { return true }
	wasHost(g, true)
	if err := g.run(context.Background(), "run"); err != nil || len(w.scripts) != 2 || !strings.Contains(w.scripts[0], "--dashboard") {
		t.Errorf("%v, ran %q", err, w.scripts)
	}
}

func TestGuideDashboardAsksFirst(t *testing.T) {
	// Another page is there already: named, and never replaced without someone to ask.
	g, w, out := newDashHost(t, "n\n")
	w.serve = serveOther
	wasHost(g, true)
	if err := g.run(context.Background(), "run"); err != nil || len(w.scripts) != 1 {
		t.Errorf("%v, ran %q", err, w.scripts)
	}
	mustContain(t, out.String(), "replaces what tailscale serve shows there now: http://127.0.0.1:3000")
	g, w, out = newDashHost(t, "")
	w.serve, g.in, g.yes = serveOther, nil, true
	wasHost(g, true)
	if err := g.run(context.Background(), "run"); err != nil || len(w.scripts) != 1 {
		t.Errorf("%v, ran %q", err, w.scripts)
	}
	mustContain(t, out.String(), "The dashboard wasn't added")

	// Not up yet: what stops it is shown.
	g, w, out = newDashHost(t, "y\n")
	w.dashOut = "==> Dashboard server (boxd)\n    WARNING: nobody can open the dashboard yet\n"
	w.tailnet = strings.Replace(onTailnet, `"UserID":7`, `"UserID":7,"Tags":["tag:server"]`, 1)
	wasHost(g, true)
	if err := g.run(context.Background(), "run"); err != nil {
		t.Error(err)
	}
	mustContain(t, out.String(), "lets nobody in yet", "  ! nobody can open the dashboard yet", "The dashboard isn't up yet")
}

func wasHost(g *guide, on bool) {
	f, _ := g.facts(context.Background())
	f.pool, f.was = true, true
	g.facts = func(context.Context) (hostFacts, error) { return f, nil }
	g.hostOn = func() bool { return on }
}

// Off stops it and keeps the disk and the connections, so on again needs no question and no line.
func TestGuideHostOffAndOn(t *testing.T) {
	g, w, out := newHost(t, "2\n\n")
	wasHost(g, true)
	if err := g.run(context.Background(), ""); err != nil || len(w.scripts) != 0 {
		t.Fatalf("Enter: %v, ran %q\n%s", err, w.scripts, out)
	}
	mustContain(t, out.String(), "2 [x] This computer runs jobs", "Turn it off? [y/N]", "Nothing was changed.")

	g, w, out = newHost(t, "2\ny\n")
	wasHost(g, true)
	w.out = "==> Stopping the boxes\n==> Stopping Incus\n"
	if err := g.run(context.Background(), ""); err != nil || len(w.scripts) != 1 || !strings.HasSuffix(w.scripts[0], "setup-host.sh --off") {
		t.Fatalf("off: %v, ran %q\n%s", err, w.scripts, out)
	}
	mustContain(t, out.String(), "Off: this computer no longer runs jobs.")

	g, w, _ = newHost(t, "2\ny\n")
	wasHost(g, true)
	w.code, w.out = 1, "==> Stopping the boxes\nERROR: Incus here also runs web. Nothing was changed.\n"
	if err := g.run(context.Background(), ""); err == nil || err.Error() != "Incus here also runs web. Nothing was changed." {
		t.Errorf("off refused: %v", err)
	}
	g, w, _ = newHost(t, "2\ny\n")
	wasHost(g, true)
	w.code, w.out = 1, "==> Stopping the boxes\nError: Instance not found\nERROR: setup-host.sh failed (exit 1) at line 129\n"
	if err := g.run(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "Error: Instance not found") {
		t.Errorf("off failed: %v", err)
	}

	g, w, out = newHost(t, "2\n")
	wasHost(g, false)
	w.out = "==> Done.\n"
	if err := g.run(context.Background(), ""); err != nil || len(w.scripts) != 1 || !strings.HasSuffix(w.scripts[0], "setup-host.sh --on") {
		t.Fatalf("on again: %v, ran %q\n%s", err, w.scripts, out)
	}
	mustContain(t, out.String(), "2 [ ] This computer runs jobs", "for the computers connected to it before")
}

// After a setup that stopped halfway, the disk is there already: it isn't asked for again, and the
// room its own downloads took doesn't stop it.
func TestGuideHostGoesOn(t *testing.T) {
	g, w, out := newHost(t, "2\ny\nn\n")
	f, _ := g.facts(context.Background())
	f.pool, f.freeGB = true, 20
	g.facts = func(context.Context) (hostFacts, error) { return f, nil }
	if err := g.run(context.Background(), ""); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(w.scripts) != 1 || strings.Contains(w.scripts[0], "AGENTS_POOL_SIZE") {
		t.Errorf("ran %q", w.scripts)
	}
}

// A new host's own agents can use it: one more yes, and the line is used here.
func TestGuideHostForItsOwnAgents(t *testing.T) {
	g, w, out := newHost(t, "2\n\ny\n\ny\n")
	w.project = map[string]string{"info": "{}"}
	if err := g.run(context.Background(), ""); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(w.scripts) != 1 || len(w.added) != 1 || w.added[0].Args[2] != "server-1" || !w.agents.has("claude") {
		t.Errorf("ran %q, added %+v", w.scripts, w.added)
	}
	mustContain(t, out.String(), "It worked: the job ran on server-1", "1 [x] My coding agents can use my other computers\n        Claude Code can use server-1.", "box setup run")
	if len(w.insts) != 0 {
		t.Errorf("the check job's box is still there: %s", w.names())
	}
}

// An Incus that was the owner's before is upgraded and shared, so the yes is asked for that.
func TestGuideHostNamesTheOwnersIncus(t *testing.T) {
	g, w, out := newHost(t, "2\nn\n")
	f, _ := g.facts(context.Background())
	f.pool, f.theirs = true, true
	g.facts = func(context.Context) (hostFacts, error) { return f, nil }
	if err := g.run(context.Background(), ""); err == nil || len(w.scripts) != 0 {
		t.Errorf("%v, ran %q", err, w.scripts)
	}
	mustContain(t, out.String(), "upgrades the Incus that is already here", "your Incus's own disk")
}

func TestHostKindFits(t *testing.T) {
	for want, kinds := range map[bool][]hostFacts{
		true:  {{id: "ubuntu", kernel: "6.8.0-51-generic"}, {id: "debian", kernel: "6.12.9"}},
		false: {{id: "fedora", kernel: "6.14.0"}, {id: "ubuntu", kernel: "6.18.58.1-microsoft-standard-WSL2"}, {}},
	} {
		for _, f := range kinds {
			if f.fits() != want {
				t.Errorf("%+v: %v", f, !want)
			}
		}
	}
}

func TestGuideHostWithoutATerminal(t *testing.T) {
	g, w, out := newHost(t, "")
	g.in, g.yes, g.disk = nil, true, 80
	if err := g.run(context.Background(), "run"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(w.scripts) != 1 || !strings.HasPrefix(w.scripts[0], "sudo -n -H env -u XDG_CONFIG_HOME AGENTS_POOL_SIZE=80GiB ") {
		t.Errorf("ran %q", w.scripts)
	}
	// The disk is made once.
	g, w, _ = newHost(t, "")
	g.in, g.yes, g.disk = nil, true, 80
	wasHost(g, true)
	if err := g.run(context.Background(), "run"); err == nil || !strings.Contains(err.Error(), "keeps its size") || len(w.scripts) != 0 {
		t.Errorf("--disk on a host: %v, ran %q", err, w.scripts)
	}
	g, w, _ = newHost(t, "")
	g.in, g.yes, g.disk = nil, true, 20
	if err := g.run(context.Background(), "run"); err == nil || len(w.scripts) != 0 {
		t.Errorf("too small a disk: %v, ran %q", err, w.scripts)
	}
}

func TestGuideHostStops(t *testing.T) {
	for name, c := range map[string]struct {
		answers string
		change  func(*hostWorld, *hostFacts)
		want    string
		ran     int
	}{
		"said no":      {answers: "2\n\nn\n", want: "nothing was changed"},
		"no sudo":      {answers: "2\n\ny\n", change: func(w *hostWorld, _ *hostFacts) { w.denied = true }, want: "needs root"},
		"old kernel":   {answers: "2\n", change: func(_ *hostWorld, f *hostFacts) { f.kernel = "6.8.0-51-generic" }, want: "linux-generic-hwe-24.04"},
		"small disk":   {answers: "2\n", change: func(_ *hostWorld, f *hostFacts) { f.freeGB = 40 }, want: "need 75 GB"},
		"old ubuntu":   {answers: "2\n", change: func(_ *hostWorld, f *hostFacts) { f.kernel, f.ubuntu = "5.15.0-1-generic", "22.04" }, want: "Ubuntu 24.04 or newer"},
		"little RAM":   {answers: "2\n", change: func(_ *hostWorld, f *hostFacts) { f.ramGB = 4 }, want: "a host needs 6"},
		"another kind": {answers: "2\n", change: func(_ *hostWorld, f *hostFacts) { f.id = "fedora" }, want: "Ubuntu or Debian"},
		"wsl":          {answers: "2\n", change: func(_ *hostWorld, f *hostFacts) { f.kernel = "6.18.58.1-microsoft-standard-WSL2" }, want: "is set up from Windows"},
		"script fails": {answers: "2\n\ny\n", ran: 1, want: "the pool is too small", change: func(w *hostWorld, _ *hostFacts) {
			w.code, w.out = 1, "==> Initialising Incus (preseed)\nERROR: the pool is too small\nERROR: setup-host.sh failed (exit 1) at line 3\n"
		}},
	} {
		t.Run(name, func(t *testing.T) {
			g, w, out := newHost(t, c.answers)
			f, _ := g.facts(context.Background())
			if c.change != nil {
				c.change(w, &f)
			}
			g.facts = func(context.Context) (hostFacts, error) { return f, nil }
			err := g.run(context.Background(), "")
			if err == nil || !strings.Contains(err.Error(), c.want) || len(w.scripts) != c.ran {
				t.Errorf("error %v, ran %q\n%s", err, w.scripts, out)
			}
			if c.ran > 0 {
				if b, err := os.ReadFile(filepath.Join(os.TempDir(), "box-setup-host.log")); err != nil || !strings.Contains(string(b), "Initialising") {
					t.Errorf("log %q, %v", b, err)
				}
			}
		})
	}
}

func TestHostName(t *testing.T) {
	for in, want := range map[string]string{"Server_1.lan": "server-1", "localhost": "pc", "": "pc", "Ana's box": "ana-s-box"} {
		if got := hostName(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
