package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// hostWorld is a Linux machine whose setup-host.sh is played: it records what ran as root.
type hostWorld struct {
	*guideWorld
	scripts []string // the script's command lines
	denied  bool     // sudo refuses
	out     string   // what the script prints
	code    int
}

func (w *hostWorld) Run(ctx context.Context, c Cmd) (Result, error) {
	line := c.Name + " " + strings.Join(c.Args, " ")
	switch {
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
	g.a.R = w
	g.facts = func(context.Context) (hostFacts, error) {
		return hostFacts{id: "ubuntu", ubuntu: "24.04", kernel: "6.14.0-37-generic", ramGB: 16, freeGB: 200, name: "server-1"}, nil
	}
	return g, w, out
}

func TestGuideMakesAHost(t *testing.T) {
	g, w, out := newHost(t, "2\n500\n100\ny\n")
	if err := g.run(context.Background(), ""); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(w.scripts) != 1 || !strings.HasPrefix(w.scripts[0], "sudo -H env AGENTS_POOL_SIZE=100GiB bash ") ||
		!strings.HasSuffix(w.scripts[0], "setup-host.sh --build-base --new-client --remote server-1") {
		t.Errorf("ran %q", w.scripts)
	}
	mustContain(t, out.String(), "listens on port 8443", "from 60 to 160? Enter for 160:", "Please type a number",
		"  Checking systemd\n", "Building image 'agent-base': the longest step", "box setup send --connect 'echo "+testFpr)
	if strings.Contains(out.String(), "apt noise") || strings.Contains(out.String(), "The echo answers") || strings.Contains(out.String(), "  Tailscale\n") {
		t.Errorf("the script's own output was shown:\n%s", out)
	}

	// Already a host: one more line, and nothing else runs.
	g, w, out = newHost(t, "2\n")
	f, _ := g.facts(context.Background())
	f.ready = true
	g.facts = func(context.Context) (hostFacts, error) { return f, nil }
	if err := g.run(context.Background(), ""); err != nil || len(w.scripts) != 1 || !strings.Contains(w.scripts[0], "--client-only --new-client") {
		t.Errorf("%v, ran %q\n%s", err, w.scripts, out)
	}
}

// After a setup that stopped halfway, the disk is there already: it isn't asked for again, and the
// room its own downloads took doesn't stop it.
func TestGuideHostGoesOn(t *testing.T) {
	g, w, out := newHost(t, "2\ny\n")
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

func TestGuideBoth(t *testing.T) {
	g, w, out := newHost(t, "3\n\ny\ny\n")
	w.project = map[string]string{"info": "{}"}
	if err := g.run(context.Background(), ""); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(w.scripts) != 1 || len(w.added) != 1 || w.added[0].Args[2] != "server-1" || !w.agents.has("claude") {
		t.Errorf("ran %q, added %+v", w.scripts, w.added)
	}
	mustContain(t, out.String(), "It worked: the job ran on server-1", "yes: Claude Code can use server-1")
	if len(w.insts) != 0 {
		t.Errorf("the check job's box is still there: %s", w.names())
	}
}

func TestGuideHostWithoutATerminal(t *testing.T) {
	g, w, out := newHost(t, "")
	g.in, g.yes, g.disk = nil, true, 80
	if err := g.run(context.Background(), "run"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(w.scripts) != 1 || !strings.HasPrefix(w.scripts[0], "sudo -n -H env AGENTS_POOL_SIZE=80GiB ") {
		t.Errorf("ran %q", w.scripts)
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
		"no git":       {answers: "3\n", change: func(w *hostWorld, _ *hostFacts) { w.path["git"] = false }, want: "git"},
		"another kind": {answers: "2\n", change: func(_ *hostWorld, f *hostFacts) { f.id = "fedora" }, want: "Ubuntu or Debian"},
		"wsl":          {answers: "2\n", change: func(_ *hostWorld, f *hostFacts) { f.kernel = "6.18.58.1-microsoft-standard-WSL2" }, want: "Run box setup in Windows"},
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

// With only a host of another name, commands that use the default host use that one, not pc.
func TestDefaultHostWithoutPC(t *testing.T) {
	dir := setupConfigDir(t)
	t.Setenv("BOX_REMOTE", "")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for hosts, want := range map[string]string{
		`{"name":"server-1","remote":"server-1"}`:                                                                "server-1",
		`{"name":"server-1","remote":"server-1"},{"name":"gaming","remote":"pc"}`:                                "pc",
		`{"name":"modal","kind":"modal","endpoint":"https://x.example.test","token_file":"t","mode":"function"}`: "pc",
	} {
		write(t, filepath.Join(dir, "hosts.json"), `{"hosts":[`+hosts+`]}`)
		if got := newApp().Remote; got != want {
			t.Errorf("%s: default %q, want %q", hosts, got, want)
		}
	}
	t.Setenv("BOX_REMOTE", "mine")
	write(t, filepath.Join(dir, "hosts.json"), `{"hosts":[{"name":"server-1","remote":"server-1"}]}`)
	if got := newApp().Remote; got != "mine" {
		t.Errorf("BOX_REMOTE was replaced by %q", got)
	}
}

func TestHostName(t *testing.T) {
	for in, want := range map[string]string{"Server_1.lan": "server-1", "localhost": "pc", "": "pc", "Ana's box": "ana-s-box"} {
		if got := hostName(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
