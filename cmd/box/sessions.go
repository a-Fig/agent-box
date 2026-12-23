package main

// Cloud sessions (docs/sessions.md): T3 Code and the agents in a small box that stays up, with a
// box per checkout for the commands they run (sessions_shell.go). These are the owner's commands.

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
	"github.com/a-Fig/agent-box/internal/version"
)

//go:embed sessions_setup.sh
var sessionsSetup string

const (
	sessionsBox  = "sessions" // the box, and its volume
	sessionsPort = 3773       // T3 Code's
)

const sessionsUsage = `usage:
  box sessions up [--size small] [--machine-size small] [--disk 20GiB] [--no-github]
                                            set up cloud sessions, or update them (which interrupts running threads):
                                            a small always-on box with T3 Code, and a machine per checkout that runs
                                            only while it is used
  box sessions login --token-in <file|->    use a Claude subscription: the token claude setup-token prints
  box sessions add [<git-url>]              clone a repo there (default: this one) and join its Murmur
  box sessions pair                         open T3 Code here and add AgentBox as a machine
  box sessions status                       what runs
  box sessions down [--delete-files]        remove the boxes; threads, files and logins stay on the volume
                                            unless --delete-files
`

func runSessions(ctx context.Context, a *App, args []string, stdin io.Reader) int {
	usage := func() int { fmt.Fprint(a.Err, sessionsUsage); return 2 }
	if len(args) == 0 {
		return usage()
	}
	fs := flag.NewFlagSet("box sessions "+args[0], flag.ContinueOnError)
	fs.SetOutput(a.Err)
	fs.Usage = func() { usage() }
	var err error
	switch args[0] {
	case "up":
		var o sessionsUpOpts
		fs.StringVar(&o.Size, "size", "small", "size of the box T3 Code and the agents run in")
		fs.StringVar(&o.MachineSize, "machine-size", "small", "size of each checkout's machine")
		fs.StringVar(&o.Disk, "disk", "", "size of the volume with the repos and threads (20GiB when new)")
		fs.BoolVar(&o.NoGitHub, "no-github", false, "don't sign sessions in to GitHub as you")
		fs.StringVar(&o.Binary, "box-binary", "", "a Linux box binary to install instead of this version's release")
		if fs.Parse(args[1:]) != nil || fs.NArg() != 0 {
			return usage()
		}
		err = a.SessionsUp(ctx, o)
	case "login":
		src := fs.String("token-in", "", "file holding the token, or - for stdin")
		if fs.Parse(args[1:]) != nil || fs.NArg() != 0 || *src == "" {
			return usage()
		}
		err = a.SessionsLogin(ctx, *src, stdin)
	case "add":
		if fs.Parse(args[1:]) != nil || fs.NArg() > 1 {
			return usage()
		}
		err = a.SessionsAdd(ctx, fs.Arg(0))
	case "pair":
		if fs.Parse(args[1:]) != nil || fs.NArg() != 0 {
			return usage()
		}
		err = a.SessionsPair(ctx)
	case "status":
		if fs.Parse(args[1:]) != nil || fs.NArg() != 0 {
			return usage()
		}
		err = a.SessionsStatus(ctx)
	case "down":
		wipe := fs.Bool("delete-files", false, "also delete the volume: repos, worktrees, threads and logins")
		if fs.Parse(args[1:]) != nil || fs.NArg() != 0 {
			return usage()
		}
		err = a.SessionsDown(ctx, *wipe)
	case "tidy": // the sessions box's timer
		var cfg sessionsConfig
		b, rerr := os.ReadFile(sessionsConfigFile)
		if err = rerr; err == nil {
			err = json.Unmarshal(b, &cfg)
		}
		if err == nil {
			a.Remote, a.Project = cfg.Remote, cfg.Project
			err = a.SessionsTidy(ctx)
		}
	default:
		return usage()
	}
	if err != nil {
		fmt.Fprintln(a.Err, "box:", err)
		if isTempFail(err) {
			return exitPaused
		}
		return 1
	}
	return 0
}

type sessionsUpOpts struct {
	Size, MachineSize, Disk string
	NoGitHub                bool
	Binary                  string
}

var diskSize = regexp.MustCompile(`^[1-9][0-9]*GiB$`)

// SessionsUp sets cloud sessions up, or updates what is there.
func (a *App) SessionsUp(ctx context.Context, o sessionsUpOpts) error {
	sz, err := lookupSize(o.Size)
	if err != nil {
		return err
	}
	msz, err := lookupSize(o.MachineSize)
	if err != nil {
		return err
	}
	if sz.GPU || msz.GPU {
		return errors.New("sessions can't have the GPU: an agent there asks for it with box run --gpu")
	}
	if o.Disk != "" && !diskSize.MatchString(o.Disk) {
		return fmt.Errorf("--disk %q: want a size like 40GiB", o.Disk)
	}
	v := version.Get()
	if o.Binary == "" && v.Tag == "" {
		return errors.New("this box is a development build, so there is no release to install there: pass --box-binary with a Linux build of it")
	}
	// The tray would freeze the box in the middle of its setup.
	if a.mode(ctx) == "mypc" {
		return errMyPC{a.Remote}
	}
	in, err := a.machine(ctx, sessionsBox)
	if err != nil {
		return err
	}
	if in != nil && in.Config[sessionsKey] == "" {
		return errNotOurs
	}
	if err := a.sessionsVolume(ctx, o.Disk, in == nil); err != nil {
		return err
	}
	if in == nil {
		fmt.Fprintln(a.Out, "launching the sessions box")
		if err := a.createSessionsBox(ctx, sz); err != nil {
			return err
		}
	} else if in.Status != "Running" {
		if err := a.bootMachine(ctx, sessionsBox); err != nil {
			return err
		}
	}
	env, err := a.pushSessionsSetup(ctx, o, msz, v.Tag)
	if err != nil {
		return err
	}
	fmt.Fprintln(a.Out, "setting it up (a minute or two)")
	res, err := a.incus(ctx, Cmd{Args: append(append([]string{"exec", a.target(sessionsBox), "--", "env"}, env...), "bash", "-c", sessionsSetup), Stdout: a.Out, Stderr: a.Err})
	if err == nil && res.Code != 0 {
		err = fmt.Errorf("the setup stopped (exit %d); run box sessions up again to go on", res.Code)
	}
	if err != nil {
		return err
	}
	// Machines have the image, size and GitHub login of when they were made.
	if err := a.deleteMachines(ctx); err != nil {
		return err
	}
	// One write makes it a service box (docs/services.md): up whenever boxes may run, never
	// expired, its port on the tailnet for the owner alone.
	if _, err := a.incusOK(ctx, "config", "set", a.target(sessionsBox), jobrun.ServiceKey+"=true", expiresKey+"=",
		fmt.Sprintf("%s=%d", jobrun.PortKey, sessionsPort)); err != nil {
		return err
	}
	if err := a.waitForPublication(ctx, sessionsBox, sessionsPort); err != nil {
		return err
	}
	fmt.Fprint(a.Out, `cloud sessions are up. Next:
  box sessions login --token-in -   sign Claude in with a token from claude setup-token
                                    (or in T3 Code: Settings, Providers, on AgentBox)
  box sessions add                  in a repo: put it there
  box sessions pair                 add AgentBox to T3 Code
`)
	return nil
}

// sessionsKey marks the box and the volume as cloud sessions', so nobody else's of the same name
// is changed or deleted.
const sessionsKey = "user.box.sessions"

var errNotOurs = fmt.Errorf("there is already a box or volume named %s that isn't for cloud sessions", sessionsBox)

// ourVolume says whether the volume exists, or errNotOurs if it is someone else's.
func (a *App) ourVolume(ctx context.Context) (bool, error) {
	res, err := a.incus(ctx, Cmd{Args: []string{"storage", "volume", "get", a.Remote + ":" + sessionsPool, sessionsBox, sessionsKey}})
	switch {
	case err != nil:
		return false, err
	case res.Code != 0 && strings.Contains(strings.ToLower(res.Stderr), "not found"):
		return false, nil
	case res.Code != 0:
		return false, fmt.Errorf("incus storage volume get: %s", strings.TrimSpace(res.Stderr))
	case strings.TrimSpace(res.Stdout) != "true":
		return false, errNotOurs
	}
	return true, nil
}

// sessionsVolume makes the volume, or resizes it. folders says to make its folders, which gives
// them to root until the setup script runs, so only for a box that isn't there yet.
func (a *App) sessionsVolume(ctx context.Context, disk string, folders bool) error {
	vol := a.Remote + ":" + sessionsPool
	ours, err := a.ourVolume(ctx)
	switch {
	case err != nil:
		return err
	case !ours:
		if disk == "" {
			disk = "20GiB"
		}
		fmt.Fprintf(a.Out, "making the %s volume for repos, threads and logins\n", disk)
		_, err = a.incusOK(ctx, "storage", "volume", "create", vol, sessionsBox, "size="+disk, sessionsKey+"=true")
	case disk != "":
		_, err = a.incusOK(ctx, "storage", "volume", "set", vol, sessionsBox, "size="+disk)
	}
	if err != nil || !folders {
		return err
	}
	for _, d := range [][2]string{{"home", "0755"}, {"tmp", "1777"}, {"private", "0700"}} {
		if _, err := a.incusOK(ctx, "storage", "volume", "file", "create", vol, sessionsBox+"/"+d[0], "--type=directory", "--uid", "0", "--gid", "0", "--mode", d[1]); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) createSessionsBox(ctx context.Context, sz mode.Size) (err error) {
	if err := a.create(ctx, sessionsBox, serviceSetupTTL, sz,
		"-c", reasonKey+"=Cloud sessions: T3 Code and its agents. Their commands run on machines named s-*."); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			a.removeQuietly(context.WithoutCancel(ctx), sessionsBox)
		}
	}()
	if err := a.shareVolume(ctx, sessionsBox, sessionsBox); err != nil {
		return err
	}
	if err := a.addVolumeDir(ctx, sessionsBox, sessionsBox, "private", sessionsPrivate); err != nil {
		return err
	}
	// Marked once it has the volume: an up cut short before that leaves a box the reaper deletes in
	// ten minutes, not one the next up would keep its threads in.
	if _, err := a.incusOK(ctx, "config", "set", a.target(sessionsBox), sessionsKey+"=true"); err != nil {
		return err
	}
	return a.bootMachine(ctx, sessionsBox)
}

// pushSessionsSetup puts the files the setup script reads in the box and returns its environment.
func (a *App) pushSessionsSetup(ctx context.Context, o sessionsUpOpts, msz mode.Size, tag string) ([]string, error) {
	cfg, _ := json.Marshal(sessionsConfig{Remote: a.Remote, Project: a.Project, Image: a.Image, Volume: sessionsBox, Size: msz.Name})
	if err := a.pushText(ctx, sessionsBox, sessionsConfigFile, string(cfg)+"\n", "0644"); err != nil {
		return nil, err
	}
	if o.Binary != "" {
		if _, err := a.incusOK(ctx, "file", "push", "--uid", "0", "--gid", "0", "--mode", "0755", o.Binary, a.target(sessionsBox)+"/root/box"); err != nil {
			return nil, err
		}
	}
	// Sessions start and stop their machines with this computer's own key: restricted to the
	// project, it already controls every box there, this one included.
	r, err := a.remote(ctx)
	if err != nil {
		return nil, err
	}
	addr := r.Addr
	if len(r.Addrs) > 0 {
		addr = r.Addrs[0]
	}
	conf := incusConfDir()
	files := map[string]string{"config.yml": fmt.Sprintf(`default-remote: %[1]s
remotes:
  %[1]s:
    addr: %[2]s
    auth_type: tls
    project: %[3]s
    protocol: incus
    public: false
`, a.Remote, addr, a.Project)}
	for _, f := range []string{"client.crt", "client.key", path.Join("servercerts", a.Remote+".crt")} {
		b, err := os.ReadFile(filepath.Join(conf, filepath.FromSlash(f)))
		if errors.Is(err, os.ErrNotExist) && strings.HasPrefix(f, "servercerts/") {
			continue // a certificate an authority signed
		}
		if err != nil {
			return nil, err
		}
		files[f] = string(b)
	}
	env := []string{"BOX_VERSION=" + tag, "BOX_REMOTE=" + a.Remote, "T3_CHANNEL=" + a.t3Channel(ctx)}
	if o.Binary != "" {
		env[0] = "BOX_VERSION="
	}
	for name, text := range files {
		if err := a.pushText(ctx, sessionsBox, path.Join(sessionsPrivate, "incus", name), text, "0600"); err != nil {
			return nil, err
		}
	}
	if !o.NoGitHub {
		if token := a.output(ctx, "gh", "auth", "token", "--hostname", "github.com"); token != "" {
			if err := a.pushText(ctx, sessionsBox, path.Join(sessionsPrivate, "gh-token"), token+"\n", "0600"); err != nil {
				return nil, err
			}
			fmt.Fprintln(a.Out, "sessions will use your GitHub login (gh) from this computer")
		} else {
			fmt.Fprintln(a.Err, "box: gh isn't signed in here, so sessions can't push; run gh auth login, then box sessions up again")
		}
	}
	return append(env, "GIT_NAME="+a.output(ctx, "git", "config", "--global", "user.name"),
		"GIT_EMAIL="+a.output(ctx, "git", "config", "--global", "user.email")), nil
}

// output is a local command's output, or "" if it fails.
func (a *App) output(ctx context.Context, name string, args ...string) string {
	res, err := a.R.Run(ctx, Cmd{Name: name, Args: args})
	if err != nil || res.Code != 0 {
		return ""
	}
	return strings.TrimSpace(res.Stdout)
}

// t3Channel is this computer's T3 Code channel, so both ends are about as new.
func (a *App) t3Channel(ctx context.Context) string {
	getenv := a.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if t3 := findT3(getenv); t3 != "" && strings.Contains(a.output(ctx, t3, "--version"), "nightly") {
		return "nightly"
	}
	return "stable"
}

// inSessions runs a script in the sessions box as ubuntu, with the PATH the tools are on.
func (a *App) inSessions(ctx context.Context, stdin io.Reader, out io.Writer, script string, args ...string) (Result, error) {
	in, err := a.machine(ctx, sessionsBox)
	if err != nil {
		return Result{}, err
	}
	switch {
	case in == nil:
		return Result{}, errors.New("cloud sessions aren't set up here: run box sessions up")
	case in.Config[sessionsKey] == "":
		return Result{}, errNotOurs
	case in.Status == "Frozen":
		return Result{}, errMyPC{a.Remote}
	case in.Status != "Running":
		return Result{}, fmt.Errorf("the sessions box is %s", strings.ToLower(in.Status))
	}
	cmd := Cmd{Stdin: stdin, Stderr: a.Err, Args: append([]string{"exec", a.target(sessionsBox), "--",
		"setpriv", "--reuid=ubuntu", "--regid=ubuntu", "--init-groups", "--",
		"env", "HOME=" + sessionsHome, "USER=ubuntu", "SHELL=/bin/bash", "XDG_RUNTIME_DIR=/run/user/1000",
		"PATH=" + sessionsHome + "/.local/bin:/usr/local/bin:/usr/bin:/bin",
		"bash", "-c", "set -euo pipefail; cd; " + script, "box-sessions"}, args...)}
	if out != nil {
		cmd.Stdout = out
	}
	res, err := a.incus(ctx, cmd)
	if err == nil && res.Code != 0 {
		err = fmt.Errorf("that failed in the sessions box (exit %d)", res.Code)
	}
	return res, err
}

var claudeToken = regexp.MustCompile(`^sk-ant-oat[0-9A-Za-z_-]+$`)

// SessionsLogin gives the sessions' Claude Code a token from `claude setup-token`.
func (a *App) SessionsLogin(ctx context.Context, src string, stdin io.Reader) error {
	var b []byte
	var err error
	if src == "-" {
		b, err = io.ReadAll(io.LimitReader(stdin, 64<<10))
	} else {
		b, err = os.ReadFile(src)
	}
	if err != nil {
		return fmt.Errorf("read the token: %w", err)
	}
	token := strings.Join(strings.Fields(string(b)), "") // a terminal wraps it over two lines
	if !claudeToken.MatchString(token) {
		return errors.New("that isn't a token from claude setup-token (sk-ant-oat...)")
	}
	_, err = a.inSessions(ctx, strings.NewReader(token+"\n"), nil, `read -r token
umask 077
env=~/.t3/service.env
{ grep -v '^CLAUDE_CODE_OAUTH_TOKEN=' "$env" || true; printf 'CLAUDE_CODE_OAUTH_TOKEN=%s\n' "$token"; } > "$env.new"
mv "$env.new" "$env"
t3 service restart >/dev/null`)
	if err == nil {
		fmt.Fprintln(a.Out, "sessions use that Claude account now")
	}
	return err
}

var gitURL = regexp.MustCompile(`^(https://|ssh://|git@)[A-Za-z0-9@:/._~-]+$`)

// SessionsAdd clones a repo into the sessions box, adds it to T3 Code there and, if the repo uses
// Murmur, joins it. A repo already there is only checked again.
func (a *App) SessionsAdd(ctx context.Context, repoURL string) error {
	if repoURL == "" {
		if repoURL = a.output(ctx, "git", "remote", "get-url", "origin"); repoURL == "" {
			return errors.New("this folder's repo has no origin: name one, as in box sessions add https://github.com/you/repo")
		}
	}
	// gh signs in over https there, not with this computer's ssh keys.
	if rest, ok := strings.CutPrefix(repoURL, "git@github.com:"); ok {
		repoURL = "https://github.com/" + rest
	}
	u, err := url.Parse(repoURL)
	if !gitURL.MatchString(repoURL) || (err == nil && u.User != nil && u.Scheme == "https") {
		return errors.New("want a git URL without a login in it, like https://github.com/you/repo")
	}
	name := strings.TrimSuffix(path.Base(repoURL), ".git")
	if name == "" || strings.HasPrefix(name, ".") || strings.ContainsAny(name, ":@") {
		return fmt.Errorf("can't tell the repo's name from %s", repoURL)
	}
	_, err = a.inSessions(ctx, nil, a.Out, `dir=~/projects/$2
if [ -d "$dir" ]; then
  [ "$(git -C "$dir" remote get-url origin)" = "$1" ] || { echo "$dir there is a clone of another repo" >&2; exit 1; }
else
  git clone -q "$1" "$dir"
fi
said=$(t3 project add "$dir" 2>&1) || case $said in *ProjectAlreadyExists*) ;; *) echo "$said" >&2; exit 1 ;; esac
echo "$2 is in T3 Code on AgentBox"
cd "$dir"
if [ -n "$(git ls-remote origin 'refs/murmur/*' | head -c 1)" ]; then
  command -v mur >/dev/null || curl -fsSL https://raw.githubusercontent.com/a-Fig/murmur/main/install.sh | sh >/dev/null
  timeout 150 mur join
fi`, repoURL, name)
	return err
}

// sessionsURL is where T3 Code answers on the tailnet.
func (a *App) sessionsURL(ctx context.Context) (string, error) {
	state := a.boxdURL(ctx, "/api/state")
	if state != "" {
		if pub, ok := a.publicPort(ctx, state, sessionsBox, sessionsPort); ok && pub != 0 {
			u, _ := url.Parse(state)
			return fmt.Sprintf("https://%s:%d/", u.Hostname(), pub), nil
		}
	}
	return "", errors.New("T3 Code there isn't published yet; try again in a few seconds, or box ui shows the box")
}

var pairToken = regexp.MustCompile(`#token=([A-Za-z0-9_-]+)`)

// SessionsPair opens this computer's T3 Code with a one-time link that adds the sessions box.
func (a *App) SessionsPair(ctx context.Context) error {
	at, err := a.sessionsURL(ctx)
	if err != nil {
		return err
	}
	res, err := a.inSessions(ctx, nil, nil, `t3 pair --ttl 15m`)
	if err != nil {
		return err
	}
	m := pairToken.FindStringSubmatch(res.Stdout)
	if m == nil {
		return errors.New("t3 pair gave no link; is T3 Code running there? (box sessions status)")
	}
	link := at + "pair#token=" + m[1]
	app := "t3code://pair?pairingUrl=" + url.QueryEscape(link)
	if err := a.Browse(app); err == nil {
		fmt.Fprintln(a.Out, "opened T3 Code to add AgentBox. If nothing happened, use the link below.")
	}
	fmt.Fprintf(a.Out, "%s\none use, for 15 minutes; it opens in a browser too, on a device signed in to your tailnet\n", link)
	return nil
}

// SessionsStatus lists the sessions box and its machines.
func (a *App) SessionsStatus(ctx context.Context) error {
	insts, err := a.list(ctx)
	if err != nil {
		return err
	}
	main := find(insts, sessionsBox)
	if main == nil {
		fmt.Fprintln(a.Out, "cloud sessions aren't set up on "+a.Remote+": box sessions up")
		return nil
	}
	line := "sessions box: " + strings.ToLower(main.Status)
	if main.Status == "Frozen" {
		line += " (My PC)"
	}
	if at, err := a.sessionsURL(ctx); err == nil && main.Status == "Running" {
		if resp, err := a.get(ctx, at+".well-known/t3/environment"); err == nil && resp == http.StatusOK {
			line += ", T3 Code answers at " + at
		} else {
			line += ", T3 Code doesn't answer at " + at
		}
	}
	fmt.Fprintln(a.Out, line)
	n := 0
	for _, in := range insts {
		checkout := in.Config[sessionKey]
		if checkout == "" {
			continue
		}
		n++
		state := strings.ToLower(in.Status)
		if in.Status == "Stopped" {
			state = "stopped, starts with the next command"
		}
		fmt.Fprintf(a.Out, "machine %s (%s): %s, for %s\n", in.Name, mode.SizeOf(in.Config).Name, state, strings.TrimPrefix(checkout, sessionsHome+"/"))
	}
	if n == 0 {
		fmt.Fprintln(a.Out, "no machines: one starts with a session's first command")
	}
	return nil
}

func (a *App) get(ctx context.Context, u string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	code, _, err := a.boxdRequest(ctx, http.MethodGet, u, "", nil)
	return code, err
}

// SessionsDown deletes the sessions box and its machines, and the volume when wipe says so.
func (a *App) SessionsDown(ctx context.Context, wipe bool) error {
	in, err := a.machine(ctx, sessionsBox)
	if err != nil {
		return err
	}
	if in != nil && in.Config[sessionsKey] == "" {
		return errNotOurs
	}
	// The sessions box first: it makes the machines.
	if in != nil {
		if err := a.deleteBox(ctx, sessionsBox); err != nil {
			return err
		}
	}
	if err := a.deleteMachines(ctx); err != nil {
		return err
	}
	if !wipe {
		fmt.Fprintln(a.Out, "threads, files and logins are kept: box sessions up brings them back (then box sessions pair, as the address changes), box sessions down --delete-files deletes them")
		return nil
	}
	if ours, err := a.ourVolume(ctx); err != nil || !ours {
		return err
	}
	if _, err := a.incusOK(ctx, "storage", "volume", "delete", a.Remote+":"+sessionsPool, sessionsBox); err != nil {
		return err
	}
	fmt.Fprintln(a.Out, "deleted the volume with their threads, files and logins")
	return nil
}

func (a *App) deleteMachines(ctx context.Context) error {
	insts, err := a.list(ctx)
	if err != nil {
		return err
	}
	for _, in := range insts {
		if in.Config[sessionKey] == "" {
			continue
		}
		if err := a.deleteBox(ctx, in.Name); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) deleteBox(ctx context.Context, name string) error {
	if _, err := a.incusOK(ctx, "delete", a.target(name), "--force"); err != nil && !isGone(err) {
		return err
	}
	fmt.Fprintln(a.Out, "deleted "+name)
	return nil
}
