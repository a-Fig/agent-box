package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A host that is reached over SSH, with no tailnet (#762). Its incus remote is a port on this
// computer's loopback, forwarded to the host's Incus by the system's own ssh. box opens the forward
// before a command for the host when nothing answers on the port, so there is no service to install.
// Incus still checks this computer's certificate, and its own is pinned, so the port alone lets no
// other program in, and one that took the port gets nothing.

const (
	sshFirstPort = 18443 // the first of the ports the forwards take
	sshPorts     = 100
	sshOpenFor   = 30 * time.Second
	// The forward lasts as long as this command on the host, and then until its last connection
	// closes, so none stays behind when box isn't used.
	sshStays = "sleep 3600"
)

// sshName is what ssh itself takes for a host, but never one of its options.
var sshName = regexp.MustCompile(`^(ssh://)?[A-Za-z0-9_][A-Za-z0-9_.@:%\[\]-]*$`)

// sshTarget reads --connect ssh:<host>, or a whole ssh:// address.
func sshTarget(s string) (string, bool) {
	if !strings.HasPrefix(s, "ssh:") {
		return "", false
	}
	if !strings.HasPrefix(s, "ssh://") {
		s = strings.TrimPrefix(s, "ssh:")
	}
	return s, true
}

// sshRunner opens the forward to a host before an incus command for it runs.
type sshRunner struct {
	next  Runner
	hosts func() ([]fleetHost, error)
	open  func(ctx context.Context, to, addr string) error
}

func (r *sshRunner) Run(ctx context.Context, c Cmd) (Result, error) {
	if c.Name == "incus" {
		if h, ok := r.over(c.Args); ok {
			addr, err := r.addr(ctx, h)
			if err == nil {
				err = r.open(ctx, h.SSH, addr)
			}
			if ctx.Err() != nil {
				return Result{}, ctx.Err()
			}
			if err != nil {
				msg := fmt.Sprintf("Error: %v\n", err)
				if c.Stderr != nil {
					io.WriteString(c.Stderr, msg)
				}
				return Result{Stderr: msg, Code: 1}, nil
			}
		}
	}
	return r.next.Run(ctx, c)
}

// over is the SSH host an incus command is for: one of its arguments names it as <remote>:.
func (r *sshRunner) over(args []string) (fleetHost, bool) {
	if i := slices.Index(args, "--"); i >= 0 { // what follows is a box's own command
		args = args[:i]
	}
	hosts, _ := r.hosts() // what is wrong with hosts.json is said by the commands that need it
	for _, h := range hosts {
		if h.SSH != "" && slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, h.Remote+":") }) {
			return h, true
		}
	}
	return fleetHost{}, false
}

// addr is where h's remote is: the forward's end on this computer.
func (r *sshRunner) addr(ctx context.Context, h fleetHost) (string, error) {
	res, err := r.next.Run(ctx, Cmd{Name: "incus", Args: []string{"--project", h.Project, "remote", "list", "--format", "json"}})
	if err != nil {
		return "", err
	}
	var remotes map[string]incusRemote
	json.Unmarshal([]byte(res.Stdout), &remotes)
	at := remotes[h.Remote].Addr
	if as := remotes[h.Remote].Addrs; at == "" && len(as) > 0 {
		at = as[0]
	}
	u, err := url.Parse(at)
	if err != nil || u.Hostname() != "127.0.0.1" || u.Port() == "" {
		return "", fmt.Errorf("%s is reached over SSH, but its incus remote is at %q, not a port on this computer. To connect it again: incus remote remove %s, then box setup send --connect ssh:%s", h.Name, at, h.Remote, h.SSH)
	}
	return u.Host, nil
}

func answers(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err == nil {
		c.Close()
	}
	return err == nil
}

var sshOpening sync.Map // address to *sync.Mutex: this process opens each forward once at a time

// openForward makes addr answer for the Incus of the host ssh calls to. Of two box commands that do
// this at once, one's ssh finds the port taken and ends, and both use the other's.
func openForward(ctx context.Context, to, addr string) error {
	if answers(addr) {
		return nil
	}
	mu, _ := sshOpening.LoadOrStore(addr, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if answers(addr) { // another call opened it meanwhile
		return nil
	}
	log := filepath.Join(filepath.Dir(defaultStateDir()), "ssh-"+strings.ReplaceAll(addr, ":", "-")+".log")
	if err := os.MkdirAll(filepath.Dir(log), 0o755); err != nil {
		return err
	}
	f, err := os.Create(log)
	if err != nil {
		return err
	}
	defer f.Close()
	ended := make(chan struct{})
	err = startDetached(func(breakaway bool) error {
		cmd := exec.Command("ssh", sshForwardArgs(to, addr)...)
		cmd.Stdout, cmd.Stderr = f, f
		cmd.Dir = filepath.Dir(log) // not the caller's worktree, which Windows then couldn't delete
		detach(cmd, breakaway)
		if err := cmd.Start(); err != nil {
			return err
		}
		go func() { cmd.Wait(); close(ended) }()
		return nil
	})
	if err != nil && !errors.Is(err, errWatcherInJob) { // it then ends with this process, and the next opens its own
		return fmt.Errorf("couldn't start ssh: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, sshOpenFor)
	defer cancel()
	for {
		select {
		case <-ended:
			if answers(addr) {
				return nil
			}
			b, _ := os.ReadFile(log)
			return fmt.Errorf("couldn't reach %s over SSH: %s", to, sshSaid(string(b)))
		case <-ctx.Done():
			return fmt.Errorf("couldn't reach %s over SSH in %s", to, sshOpenFor)
		case <-time.After(100 * time.Millisecond):
			if answers(addr) {
				return nil
			}
		}
	}
}

// ControlPath=none: on a connection its user shares (ControlMaster), the forward would keep their
// own ssh from ending, or outlive its hour there.
func sshForwardArgs(to, addr string) []string {
	return []string{"-o", "BatchMode=yes", "-o", "ControlPath=none", "-o", "ConnectTimeout=15", "-o", "ExitOnForwardFailure=yes",
		"-o", "ServerAliveInterval=10", "-o", "ServerAliveCountMax=2", "-L", addr + ":127.0.0.1:8443", "--", to, sshStays}
}

// sshSaid is why ssh ended: its last line.
func sshSaid(out string) string {
	if s := endLine(out); s != "" {
		return s
	}
	return "ssh ended without saying why"
}

// connectSSH gets a connect line from a host over SSH and makes it one that goes through SSH too.
func (g *guide) connectSSH(ctx context.Context, to string, st machineState) (connectLine, error) {
	if !sshName.MatchString(to) {
		return connectLine{}, fmt.Errorf("%q isn't a host's name for ssh. It looks like ssh:server or ssh:me@server", to)
	}
	if _, err := g.c.LookPath("ssh"); err != nil {
		return connectLine{}, errors.New("this needs the ssh command, which isn't installed here")
	}
	hosts, err := g.a.configuredHosts()
	if err != nil {
		return connectLine{}, err
	}
	for _, h := range hosts {
		if addrs := st.remotes[h.Remote]; h.SSH == to && len(addrs) > 0 {
			return connectLine{name: h.Remote, addr: addrs[0], project: h.Project, ssh: to}, nil
		}
	}
	// box opens the connection in the background later, where nobody can type a password.
	r, err := g.a.R.Run(ctx, Cmd{Name: "ssh", Args: []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=15", "--", to, "true"}})
	if err != nil {
		return connectLine{}, err
	}
	if r.Code != 0 {
		return connectLine{}, fmt.Errorf("ssh can't get into %s without asking you something: %s\nTry ssh %s yourself. It must get in with a key that is in ssh-agent or has no passphrase, and without questions", to, sshSaid(r.Stderr), to)
	}
	run, args := "box setup run", []string{"-t"}
	if g.in == nil {
		args = nil
	}
	if g.yes {
		run += " --yes"
	}
	g.say("\nRunning box setup on %s. It prints a line to connect with, which is used here for you...\n", to)
	var out bytes.Buffer
	line := ""
	for range 2 { // a host just set up may have kept its line for its own agents; the next one is for here
		out.Reset()
		r, err = g.a.R.Run(ctx, Cmd{Name: "ssh", Args: append(args, "--", to, `PATH="$HOME/.local/bin:$PATH" `+run),
			Stdin: g.stdin, Stdout: io.MultiWriter(g.a.Out, &out), Stderr: g.a.Err, Console: true})
		line = strings.TrimRight(strings.TrimSpace(hostLineRe.FindString(out.String())), "'")
		if err != nil || r.Code != 0 || line != "" {
			break
		}
	}
	if ctx.Err() != nil {
		return connectLine{}, errStopped
	}
	if err != nil {
		return connectLine{}, err
	}
	if r.Code == 127 {
		return connectLine{}, fmt.Errorf("box isn't installed on %s. Install it there first:\n\n  curl -fsSL https://raw.githubusercontent.com/a-Fig/agent-box/main/install.sh | sh\n\nthen run this again", to)
	}
	if r.Code != 0 || line == "" {
		return connectLine{}, fmt.Errorf("%s gave no line to connect with. Once it runs jobs, run this again", to)
	}
	l, err := parseConnect(line)
	if err != nil {
		return connectLine{}, err
	}
	if _, there := st.remotes[l.name]; there {
		return connectLine{}, errTaken(l.name, "ssh:"+to)
	}
	l.ssh = to
	if l.addr, err = freeForward(st.remotes); err != nil {
		return connectLine{}, err
	}
	g.say("\nOpening a connection to %s over SSH...", to)
	addr := strings.TrimPrefix(l.addr, "https://")
	if err := g.forward(ctx, to, addr); err != nil {
		return connectLine{}, err
	}
	ends, err := g.certEnds(ctx, addr)
	if err != nil {
		return connectLine{}, fmt.Errorf("%s answers over SSH, but its Incus doesn't: %w", to, err)
	}
	// Incus's own certificate is good for 10 years. One from Let's Encrypt is renewed within 90 days,
	// and the pinned one would stop matching.
	if time.Until(ends) < 200*24*time.Hour {
		return connectLine{}, fmt.Errorf("%s renews its certificate every few weeks, as hosts on a tailnet do, and a connection over SSH would stop working then. Join this computer to that tailnet and run box setup send", to)
	}
	return l, nil
}

// freeForward is an address on this computer for one more forward.
func freeForward(remotes map[string][]string) (string, error) {
	for p := sshFirstPort; p < sshFirstPort+sshPorts; p++ {
		at := "https://127.0.0.1:" + strconv.Itoa(p)
		taken := false
		for _, as := range remotes {
			taken = taken || slices.Contains(as, at)
		}
		if taken {
			continue
		}
		l, err := net.Listen("tcp", strings.TrimPrefix(at, "https://"))
		if err != nil {
			continue
		}
		l.Close()
		return at, nil
	}
	return "", fmt.Errorf("no port from %d to %d is free on this computer", sshFirstPort, sshFirstPort+sshPorts-1)
}

// certificateEnds is when the certificate of the server at addr runs out. Which one it is gets
// checked by its fingerprint as the remote is added.
func certificateEnds(ctx context.Context, addr string) (time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, sshOpenFor)
	defer cancel()
	c, err := (&tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true}}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return time.Time{}, err
	}
	defer c.Close()
	return c.(*tls.Conn).ConnectionState().PeerCertificates[0].NotAfter, nil
}
