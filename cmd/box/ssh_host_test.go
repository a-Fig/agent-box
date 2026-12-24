package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// sshWorld is a machine that reaches a host with ssh.
type sshWorld struct {
	*guideWorld
	ran    []string
	denied string // why ssh doesn't get in
	out    string // what box setup run prints on the host
	first  string // what it prints the first time, if not that
	code   int
}

func (w *sshWorld) Run(ctx context.Context, c Cmd) (Result, error) {
	if c.Name != "ssh" {
		return w.guideWorld.Run(ctx, c)
	}
	w.ran = append(w.ran, strings.Join(c.Args, " "))
	if c.Args[len(c.Args)-1] == "true" {
		if w.denied != "" {
			return Result{Code: 255, Stderr: w.denied}, nil
		}
		return Result{}, nil
	}
	out := w.out
	if w.first != "" {
		out, w.first = w.first, ""
	}
	c.Stdout.Write([]byte(out))
	return Result{Code: w.code}, nil
}

func newSSH(t *testing.T, answers string) (*guide, *sshWorld, *bytes.Buffer, *[]string) {
	g, gw, out := newGuide(t, answers)
	gw.path["ssh"] = true
	w := &sshWorld{guideWorld: gw, out: "On the computer whose agents may use it, run this.\r\n\r\n  box setup send --connect '" +
		strings.Replace(testConnect, "add pc https://pc.example.test", "add attic https://192.0.2.7", 1) + "'\r\n"}
	g.a.R = w
	g.connect = "ssh:me@attic"
	opened := &[]string{}
	g.forward = func(_ context.Context, to, addr string) error {
		*opened = append(*opened, to+" "+addr)
		return nil
	}
	g.certEnds = func(context.Context, string) (time.Time, error) { return time.Now().AddDate(10, 0, 0), nil }
	return g, w, out, opened
}

func TestGuideConnectsOverSSH(t *testing.T) {
	g, w, out, opened := newSSH(t, "y\n")
	if err := g.run(context.Background(), "send"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(w.ran) != 2 || w.ran[1] != `-t -- me@attic PATH="$HOME/.local/bin:$PATH" box setup run` {
		t.Errorf("ran %q", w.ran)
	}
	if len(w.added) != 1 || len(*opened) != 1 {
		t.Fatalf("added %+v, opened %q", w.added, *opened)
	}
	addr := strings.TrimPrefix((*opened)[0], "me@attic ")
	if got := strings.Join(w.added[0].Args, " "); got != "remote add attic https://"+addr+" --token tok-secret --project agents" || !strings.HasPrefix(addr, "127.0.0.1:184") || w.fprs[0] != testFpr {
		t.Errorf("added %q with %q", got, w.fprs)
	}
	hosts, err := g.a.configuredHosts()
	if err != nil || len(hosts) != 1 || hosts[0].Remote != "attic" || hosts[0].SSH != "me@attic" {
		t.Errorf("hosts.json: %+v, %v", hosts, err)
	}
	// One listed without SSH, as from a tailnet before, gets it, and loses it the other way.
	for _, ssh := range []string{"", "me@attic"} {
		if _, err := g.listHost(connectLine{name: "attic", project: "agents", ssh: ssh}, machineState{}); err != nil {
			t.Fatal(err)
		}
		if hosts, err := g.a.configuredHosts(); err != nil || len(hosts) != 1 || hosts[0].SSH != ssh {
			t.Errorf("listed again with ssh %q: %+v, %v", ssh, hosts, err)
		}
	}
	// Again: it is connected, so no new line is made.
	if err := g.run(context.Background(), "send"); err != nil || len(w.ran) != 2 || len(w.added) != 1 {
		t.Errorf("again: %v, ran %q", err, w.ran)
	}
}

// A host that was set up a moment ago may give its first line to its own agents.
func TestGuideOverSSHAsksForTheLineAgain(t *testing.T) {
	g, w, out, _ := newSSH(t, "y\n")
	w.first = "To connect another computer to this one: box setup run\r\n"
	if err := g.run(context.Background(), "send"); err != nil || len(w.ran) != 3 || len(w.added) != 1 {
		t.Errorf("%v, ran %q\n%s", err, w.ran, out)
	}
}

// fakeSSH is what the test program does when it runs as ssh: it answers on the forward's port.
func fakeSSH(dir string, args []string) int {
	to, addr := args[len(args)-2], ""
	if i := slices.Index(args, "-L"); i >= 0 {
		addr = strings.TrimSuffix(args[i+1], ":127.0.0.1:8443")
	}
	cwd, _ := os.Getwd()
	os.WriteFile(filepath.Join(dir, to+".cwd"), []byte(cwd), 0o644)
	switch to {
	case "dead":
		time.Sleep(3 * time.Second)
		os.Stderr.WriteString("connect to host dead port 22: Connection timed out\n")
		return 255
	case "denied":
		os.Stderr.WriteString("Warning: something\nme@denied: Permission denied (publickey).\n")
		return 255
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return 255
	}
	time.AfterFunc(4*time.Second, func() { os.Exit(0) }) // Windows can't delete the test's folders before
	for {
		c, err := l.Accept()
		if err != nil {
			return 1
		}
		c.Close()
	}
}

func TestOpenForward(t *testing.T) {
	setupConfigDir(t)
	t.Setenv("LOCALAPPDATA", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	bin, seen, name := t.TempDir(), t.TempDir(), "ssh"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.WriteFile(filepath.Join(bin, name), self, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BOX_TEST_SSH", seen)
	free := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().String()
	}
	dead := make(chan error, 1)
	go func() { dead <- openForward(context.Background(), "dead", free()) }()
	addr, start := free(), time.Now()
	errs := make(chan error, 3)
	for range 3 { // at once
		go func() { errs <- openForward(context.Background(), "attic", addr) }()
	}
	for range 3 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if took := time.Since(start); took > 2500*time.Millisecond {
		t.Errorf("took %s: it waited for the host that is off", took)
	}
	if err := openForward(context.Background(), "denied", free()); err == nil || err.Error() != "couldn't reach denied over SSH: me@denied: Permission denied (publickey)." {
		t.Errorf("denied: %v", err)
	}
	if err := <-dead; err == nil || !strings.Contains(err.Error(), "Connection timed out") {
		t.Errorf("dead: %v", err)
	}
	here, _ := os.Getwd()
	if cwd, err := os.ReadFile(filepath.Join(seen, "attic.cwd")); err != nil || string(cwd) == here {
		t.Errorf("ssh runs in the caller's folder: %q, %v", cwd, err)
	}
}

func TestGuideOverSSHSaysWhatIsWrong(t *testing.T) {
	for name, c := range map[string]struct {
		set  func(*guide, *sshWorld)
		want string
	}{
		"an option":    {func(g *guide, _ *sshWorld) { g.connect = "ssh:-oProxyCommand=x" }, "isn't a host's name for ssh"},
		"a password":   {func(_ *guide, w *sshWorld) { w.denied = "me@attic: Permission denied (publickey)." }, "without asking you something: me@attic: Permission denied"},
		"no box there": {func(_ *guide, w *sshWorld) { w.out, w.code = "", 127 }, "box isn't installed on me@attic"},
		"no line":      {func(_ *guide, w *sshWorld) { w.out, w.code = "box: stopped", 1 }, "gave no line to connect with"},
		"no forward": {func(g *guide, _ *sshWorld) {
			g.forward = func(context.Context, string, string) error { return errors.New("no route") }
		}, "no route"},
		"renewed": {func(g *guide, _ *sshWorld) {
			g.certEnds = func(context.Context, string) (time.Time, error) { return time.Now().AddDate(0, 0, 80), nil }
		}, "renews its certificate"},
		"the name is used": {func(_ *guide, w *sshWorld) { w.remotes["attic"] = "https://192.0.2.9:8443" }, "already has another host called attic"},
	} {
		t.Run(name, func(t *testing.T) {
			g, w, _, _ := newSSH(t, "y\n")
			c.set(g, w)
			if err := g.run(context.Background(), "send"); err == nil || !strings.Contains(err.Error(), c.want) || len(w.added) != 0 {
				t.Errorf("%v, added %+v", err, w.added)
			}
		})
	}
}

// remoteLister is an incus command that knows its remotes.
type remoteLister struct{ ran []string }

func (l *remoteLister) Run(_ context.Context, c Cmd) (Result, error) {
	line := strings.Join(c.Args, " ")
	if strings.HasSuffix(line, "remote list --format json") {
		return Result{Stdout: `{"attic":{"Addrs":["https://127.0.0.1:18443"]},"moved":{"Addrs":["https://192.0.2.7:8443"]}}`}, nil
	}
	l.ran = append(l.ran, line)
	return Result{}, nil
}

func TestSSHRunner(t *testing.T) {
	next, opened, fail := &remoteLister{}, []string{}, error(nil)
	r := &sshRunner{next: next,
		hosts: func() ([]fleetHost, error) {
			return []fleetHost{{Name: "pc", Remote: "pc"}, {Name: "attic", Remote: "attic", Project: "agents", SSH: "me@attic"}, {Name: "moved", Remote: "moved", SSH: "moved"}}, nil
		},
		open: func(_ context.Context, to, addr string) error { opened = append(opened, to+" "+addr); return fail }}
	run := func(args ...string) Result {
		t.Helper()
		res, err := r.Run(context.Background(), Cmd{Name: "incus", Args: append([]string{"--project", "agents"}, args...)})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	run("list", "attic:", "--format", "json")
	run("exec", "attic:web", "--", "true")
	if !slices.Equal(opened, []string{"me@attic 127.0.0.1:18443", "me@attic 127.0.0.1:18443"}) || len(next.ran) != 2 {
		t.Errorf("opened %q, ran %q", opened, next.ran)
	}
	opened = nil
	run("list", "pc:")
	run("exec", "pc:web", "--", "echo", "attic:x")
	if len(opened) != 0 || len(next.ran) != 4 {
		t.Errorf("another host opened %q", opened)
	}
	fail = errors.New("couldn't reach me@attic over SSH: Connection refused")
	if res := run("list", "attic:"); res.Code != 1 || !strings.Contains(res.Stderr, "Error: couldn't reach me@attic") || len(next.ran) != 4 {
		t.Errorf("no way there: %+v", res)
	}
	if res := run("list", "moved:"); res.Code != 1 || !strings.Contains(res.Stderr, "not a port on this computer") {
		t.Errorf("a remote that isn't a forward: %+v", res)
	}
}

func TestSSHHostInHostsFile(t *testing.T) {
	dir := setupConfigDir(t)
	a, _ := testApp(&fakePC{t: t})
	for ssh, ok := range map[string]bool{"attic": true, "me@192.0.2.7": true, "ssh://me@attic:2222": true, "-oProxyCommand=x": false, "a b": false} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, "hosts.json"), `{"hosts":[{"name":"attic","remote":"attic","ssh":"`+ssh+`"}]}`)
		if _, err := a.configuredHosts(); (err == nil) != ok {
			t.Errorf("%q: %v", ssh, err)
		}
	}
}
