package main

// The machines cloud sessions work on (docs/sessions.md).
//
// The sessions box holds T3 Code, the agents and the logins, and is small and always up. The
// commands an agent runs go to another box, its checkout's machine, which starts with the first
// command and stops a minute after the last. An agent runs commands with $SHELL, so in the
// sessions box $SHELL is this program under the name bash: it finds or starts the machine and
// runs bash there, in the same folder, since both boxes mount the same home and /tmp.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

const (
	// sessionKey is a machine's checkout, a path on the sessions volume. Only machines have it.
	sessionKey = "user.box.session"

	// machineStopAfter is how long a machine runs with no command before it stops. Coming back
	// costs the next command 0.7 s (on the PC, 2026-12-23).
	machineStopAfter = time.Minute
	// machineLeftAfter is how long it runs when a command left something behind, such as a dev
	// server started with &, or a container.
	machineLeftAfter = 15 * time.Minute
	// machineRetry is how long commands run in the sessions box before a machine that had no
	// room is tried again.
	machineRetry = 30 * time.Second
)

// sessionsConfigFile is written by `box sessions up` in the sessions box.
const sessionsConfigFile = "/etc/box-sessions.json"

type sessionsConfig struct {
	Remote  string `json:"remote"`
	Project string `json:"project"`
	Image   string `json:"image"`
	Volume  string `json:"volume"`
	Size    string `json:"size"` // of a machine
}

// Where things are in the sessions box and its machines.
const (
	sessionsHome    = "/home/ubuntu"          // on the volume, in both
	sessionsPrivate = "/var/lib/box-sessions" // on the volume, in the sessions box only: the logins and T3's data
	sessionsPool    = "default"
)

// sessionsRun holds the machines' lock files; tests replace it.
var sessionsRun = "/run/box-sessions"

// sharedTmpConf goes to /etc/tmpfiles.d/tmp.conf in every box that mounts the volume's /tmp.
// Ubuntu's own empties /tmp at each boot, which would empty it for every session. Only the
// sessions box deletes old files there (sessions_setup.sh).
const sharedTmpConf = "# box sessions: /tmp is shared, so a boot must not empty it.\nd /tmp 1777 root root -\n"

// checkoutOf is the git checkout dir is in, or the folder of a thread without a project, if that
// is on the shared home, or "".
func checkoutOf(dir, home string) string {
	dir, err := filepath.EvalSymlinks(dir) // T3 Code reaches its scratch folder through one
	if err != nil {
		return ""
	}
	for d := dir; strings.HasPrefix(d, home+"/"); d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil || filepath.Dir(d) == home+"/scratch" {
			return d
		}
	}
	return ""
}

// machineName is the box for a checkout: s-<repo>-<hash of its path>. A worktree's repo is the
// one its .git file points into.
func machineName(checkout string) string {
	repo := filepath.Base(checkout)
	if b, err := os.ReadFile(filepath.Join(checkout, ".git")); err == nil {
		if main, _, ok := strings.Cut(strings.TrimSpace(string(b)), "/.git/worktrees/"); ok {
			repo = filepath.Base(main)
		}
	}
	repo = strings.Trim(notBoxName.ReplaceAllString(strings.ToLower(repo), "-"), "-")
	repo = strings.Trim(repo[:min(len(repo), 40)], "-")
	sum := sha256.Sum256([]byte(checkout))
	if repo == "" {
		return fmt.Sprintf("s-%x", sum[:3])
	}
	return fmt.Sprintf("s-%s-%x", repo, sum[:3])
}

var notBoxName = regexp.MustCompile(`[^a-z0-9]+`)

// agentSetup says whether a shell call is the agent looking at its own environment, which is the
// sessions box, rather than running a command: Claude Code 2.1 starts by saving a snapshot of
// the shell to its config folder and printing its environment. What it runs for the model is
// always inside an eval after other words. Anything not recognised runs on the machine.
func agentSetup(args []string) bool {
	if len(args) == 0 {
		return false
	}
	cmd := strings.TrimSpace(args[len(args)-1])
	return strings.HasPrefix(cmd, `\builtin echo '--- claude-code-snapshot`) ||
		strings.HasPrefix(cmd, `{ 'eval' `) && strings.HasSuffix(cmd, "&& env")
}

// machineEnv is what of the agent's environment its commands get on the machine. HOME, PATH and
// the like come from the machine's own login shell. Names that look like secrets stay behind, as
// in box run: an exec's environment can be read by every client of the project.
func machineEnv(environ []string) []string {
	var out []string
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		switch {
		case !validEnvName.MatchString(k), secretName.MatchString(strings.ToUpper(k)), strings.ContainsRune(v, 0):
		case slices.Contains([]string{"HOME", "USER", "LOGNAME", "PATH", "SHELL", "PWD", "OLDPWD", "SHLVL", "_", "TMPDIR",
			"HOSTNAME", "INVOCATION_ID", "JOURNAL_STREAM", "NOTIFY_SOCKET", "SYSTEMD_EXEC_PID", "MANAGERPID",
			"LD_LIBRARY_PATH", "DBUS_SESSION_BUS_ADDRESS"}, k):
		case strings.HasPrefix(k, "T3"), strings.HasPrefix(k, "ANTHROPIC_"), strings.HasPrefix(k, "CLAUDE_CODE_"),
			strings.HasPrefix(k, "BOX_"), strings.HasPrefix(k, "XDG_"), strings.HasPrefix(k, "MEMORY_PRESSURE_"):
		default:
			out = append(out, kv)
		}
	}
	return out
}

// onMachine is the incus command that runs bash with args on a machine, in dir, as ubuntu with
// its groups (docker), from a login shell for the PATH and caches a box's jobs have.
func onMachine(cfg sessionsConfig, name, dir string, env, args []string) []string {
	argv := []string{"incus", "exec", cfg.Remote + ":" + name, "--project", cfg.Project, "--cwd", dir}
	for _, kv := range env {
		argv = append(argv, "--env", kv)
	}
	argv = append(argv, "--env", "HOME="+sessionsHome, "--env", "USER=ubuntu", "--env", "SHELL=/bin/bash", "--",
		"setpriv", "--reuid=ubuntu", "--regid=ubuntu", "--init-groups", "--",
		"/bin/bash", "-l", "-c", `exec /bin/bash "$@"`, "bash")
	return append(argv, args...)
}

// sessionShell is bash in the sessions box. It returns only if it couldn't become the command.
func sessionShell(args []string) int {
	local := func() int { return become("/bin/bash", append([]string{"bash"}, args...)) }
	var cfg sessionsConfig
	b, err := os.ReadFile(sessionsConfigFile)
	if err != nil || json.Unmarshal(b, &cfg) != nil {
		return local()
	}
	dir, err := os.Getwd()
	if err == nil {
		dir, err = filepath.EvalSymlinks(dir)
	}
	if err != nil || strings.HasPrefix(dir+"/", sessionsPrivate+"/") || agentSetup(args) {
		return local()
	}
	// After a `cd /tmp` the folder says nothing; the agent that runs this one still does.
	checkout := checkoutOf(dir, sessionsHome)
	if checkout == "" {
		parent, _ := os.Readlink(fmt.Sprintf("/proc/%d/cwd", os.Getppid()))
		checkout = checkoutOf(parent, sessionsHome)
	}
	if checkout == "" {
		return local()
	}
	a := sessionsApp(cfg)
	name := machineName(checkout)
	hold, err := a.useMachine(context.Background(), cfg, name, checkout)
	if err != nil && !isNoRoom(err) && !errors.Is(err, errStillFull) {
		fmt.Fprintf(os.Stderr, "box: this session's machine didn't start, so nothing ran: %v\n", err)
		return exitPaused
	}
	if err != nil {
		// The sessions box has the same files, so the command still works there, in less room.
		// If that room runs out, the command goes, not T3 or the agent. The logins are files it
		// could read there, but it needn't have them in its environment.
		for _, kv := range os.Environ() {
			if k, _, _ := strings.Cut(kv, "="); secretName.MatchString(strings.ToUpper(k)) {
				os.Unsetenv(k)
			}
		}
		if isNoRoom(err) { // not errStillFull: it was said when the machine was tried
			fmt.Fprintf(os.Stderr, "box: no room on %s for this session's machine now, so commands run in the small sessions box: keep them light, and use box_run for heavy ones\n", cfg.Remote)
		}
		return become("/usr/bin/choom", append([]string{"choom", "-n", "900", "--", "/bin/bash"}, args...))
	}
	argv := onMachine(cfg, name, dir, machineEnv(os.Environ()), args)
	code := become("/usr/bin/incus", argv)
	runtime.KeepAlive(hold)
	return code
}

// sessionsApp is the App the shell and the tidying use. What a launch says about making room is
// not the agent's business, so it goes to a log.
func sessionsApp(cfg sessionsConfig) *App {
	a := newApp()
	a.Remote, a.Project, a.Image = cfg.Remote, cfg.Project, cfg.Image
	a.Out = io.Discard
	a.Err = io.Discard
	if f, err := os.OpenFile(filepath.Join(sessionsPrivate, "machines.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		a.Err = f
	}
	return a
}

// useMachine returns once the machine runs. The file it returns holds the machine: its shared
// lock lasts across become, so tidying knows a command runs for as long as the incus command does.
func (a *App) useMachine(ctx context.Context, cfg sessionsConfig, name, checkout string) (hold *os.File, err error) {
	base := filepath.Join(sessionsRun, name)
	hold, err = lockFile(base+".lock", false, true)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			hold.Close()
			hold = nil
		}
	}()
	now := a.Now()
	os.Chtimes(base+".lock", now, now)
	// Running isn't ready: whoever starts it holds this until it is.
	ready, err := lockFile(base+".start", false, true)
	if err != nil {
		return hold, err
	}
	in, err := a.machineOf(ctx, name, checkout)
	ready.Close()
	if err != nil {
		return hold, err
	}
	if in != nil && in.Status == "Running" {
		return hold, nil
	}
	if st, serr := os.Stat(base + ".full"); serr == nil && now.Sub(st.ModTime()) < machineRetry {
		return hold, errStillFull
	}
	// One of several commands sent at once starts it; the others wait here.
	start, err := lockFile(base+".start", true, true)
	if err != nil {
		return hold, err
	}
	defer start.Close()
	err = a.startMachine(ctx, cfg, name, checkout)
	if isNoRoom(err) {
		os.WriteFile(base+".full", nil, 0o600)
		os.Chtimes(base+".full", now, now)
	} else {
		os.Remove(base + ".full")
	}
	return hold, err
}

// machineOf is the checkout's machine, or nil if it has none now.
func (a *App) machineOf(ctx context.Context, name, checkout string) (*instance, error) {
	in, err := a.machine(ctx, name)
	if err == nil && in != nil && in.Config[sessionKey] != checkout {
		return nil, fmt.Errorf("box %s isn't this checkout's machine", name)
	}
	return in, err
}

func (a *App) machine(ctx context.Context, name string) (*instance, error) {
	insts, err := a.listBox(ctx, name)
	if err != nil {
		return nil, err
	}
	return find(insts, name), nil
}

// machineTTL is a machine's expiry after its last use, when the host's reaper deletes it. It is
// a repo box's, so a launch short of room treats a stopped machine as one.
const machineTTL = idleTTL

func (a *App) startMachine(ctx context.Context, cfg sessionsConfig, name, checkout string) error {
	in, err := a.machineOf(ctx, name, checkout)
	if err != nil {
		return err
	}
	if in != nil && in.Status == "Running" {
		return nil
	}
	if in != nil {
		// Take it back from the spare boxes first, so no launch deletes it as it starts.
		err := jobrun.RetryETag(ctx, func() error {
			_, err := a.incusOK(ctx, "config", "set", a.target(name), jobrun.ThrowawayStopKey+"=", expiresKey+"="+a.machineExpiry())
			return err
		})
		if err == nil {
			err = a.bootMachine(ctx, name)
		}
		if err == nil || !isGone(err) {
			return err
		}
	}
	return a.createMachine(ctx, cfg, name, checkout)
}

func (a *App) machineExpiry() string { return a.Now().Add(machineTTL).UTC().Format(time.RFC3339) }

func (a *App) createMachine(ctx context.Context, cfg sessionsConfig, name, checkout string) (err error) {
	sz, err := lookupSize(cfg.Size)
	if err != nil {
		return err
	}
	if a.mode(ctx) == "mypc" {
		return errMyPC{a.Remote}
	}
	if err := a.create(ctx, name, machineTTL, sz, "-c", sessionKey+"="+checkout,
		"-c", reasonKey+"=Runs a cloud session's commands: "+strings.TrimPrefix(checkout, sessionsHome+"/")); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			a.removeQuietly(context.WithoutCancel(ctx), name)
		}
	}()
	if err := a.shareVolume(ctx, name, cfg.Volume); err != nil {
		return err
	}
	// git and gh on the machine sign in as the sessions box does. As a file it stays out of
	// command lines and of the environment Incus records with each exec.
	gh := filepath.Join(sessionsPrivate, "gh", "hosts.yml")
	if _, serr := os.Stat(gh); serr == nil {
		if _, err := a.incusOK(ctx, "file", "push", "-p", "--uid", "1000", "--gid", "1000", "--mode", "0600", gh, a.target(name)+gh); err != nil {
			return err
		}
	}
	return a.bootMachine(ctx, name)
}

// create is launch without the start, for a box that needs devices or files before it first boots.
func (a *App) create(ctx context.Context, name string, ttl time.Duration, sz mode.Size, extra ...string) error {
	b := *a
	b.createOnly = true
	return b.launch(ctx, name, ttl, false, sz, extra...)
}

// shareVolume gives a box that hasn't started yet the volume's home and /tmp.
func (a *App) shareVolume(ctx context.Context, name, volume string) error {
	for _, d := range [][2]string{{"home", sessionsHome}, {"tmp", "/tmp"}} {
		if err := a.addVolumeDir(ctx, name, volume, d[0], d[1]); err != nil {
			return err
		}
	}
	return a.pushText(ctx, name, "/etc/tmpfiles.d/tmp.conf", sharedTmpConf, "0644")
}

func (a *App) addVolumeDir(ctx context.Context, name, volume, dir, path string) error {
	_, err := a.incusOK(ctx, "config", "device", "add", a.target(name), dir, "disk",
		"pool="+sessionsPool, "source="+volume+"/"+dir, "path="+path)
	return err
}

// pushText writes a file, owned by root, in a box. The text goes over stdin.
func (a *App) pushText(ctx context.Context, name, path, text, perm string) error {
	res, err := a.incus(ctx, Cmd{Args: []string{"file", "push", "-p", "--uid", "0", "--gid", "0", "--mode", perm, "-", a.target(name) + path},
		Stdin: strings.NewReader(text)})
	if err == nil && res.Code != 0 {
		err = fmt.Errorf("incus file push %s: %s", path, strings.TrimSpace(res.Stderr))
	}
	return err
}

// machineReady gives ubuntu its folder of logins and caches it can write to, for its login
// shells, and waits for the network, which comes up a moment after the box does.
var machineReady = `chown ubuntu:ubuntu ` + sessionsPrivate + ` ` + sessionsPrivate + `/gh 2>/dev/null
` + jobrun.UserCaches + `[ ${#__box_env[@]} = 0 ] || printf 'export %s\n' "${__box_env[@]}" > /etc/profile.d/box-sessions.sh
for _ in $(seq 100); do [ -n "$(ip route show default)" ] && exit 0; sleep 0.1; done`

func (a *App) bootMachine(ctx context.Context, name string) error {
	if _, err := a.incusOK(ctx, "start", a.target(name)); err != nil && !strings.Contains(err.Error(), "already running") {
		return err
	}
	_, err := a.incusOK(ctx, "exec", a.target(name), "--", "bash", "-c", machineReady)
	return err
}

// machineLeft exits 0 if something an agent started still runs: a process of ubuntu's, or a
// container.
const machineLeft = `pgrep -u ubuntu >/dev/null || { systemctl is-active -q docker && [ -n "$(docker ps -q)" ]; }`

// SessionsTidy stops the machines no command has used for a while, and lets go of an idle T3
// Code's memory. A timer in the sessions box runs it.
func (a *App) SessionsTidy(ctx context.Context) error {
	errs := []error{restT3(a.Now())}
	insts, err := a.list(ctx)
	errs = append(errs, err)
	for _, in := range insts {
		if in.Config[sessionKey] == "" {
			continue
		}
		if err := a.tidyMachine(ctx, in.Name); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", in.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (a *App) tidyMachine(ctx context.Context, name string) error {
	path := filepath.Join(sessionsRun, name+".lock")
	now := a.Now()
	lock, err := lockFile(path, true, false)
	inUse := errors.Is(err, errLocked) // a command runs
	if err != nil && !inUse {
		return err
	}
	// Read under the lock, which is held until this is done: a command that comes now waits, then
	// starts the machine again.
	defer lock.Close()
	in, err := a.machine(ctx, name)
	if err != nil || in == nil {
		return err
	}
	if inUse {
		os.Chtimes(path, now, now)
		return a.keepMachine(ctx, *in)
	}
	st, err := lock.Stat()
	if err != nil {
		return err
	}
	idle := now.Sub(st.ModTime())
	if in.Status == "Running" && idle >= machineStopAfter {
		if idle < machineLeftAfter {
			res, err := a.incus(ctx, Cmd{Args: []string{"exec", a.target(in.Name), "--", "bash", "-c", machineLeft}})
			if err != nil {
				return err
			}
			if res.Code == 0 {
				return a.keepMachine(ctx, *in)
			}
		}
		if _, err := a.incusOK(ctx, "stop", a.target(in.Name), "--force"); err != nil {
			return err
		}
		in.Status = "Stopped"
	}
	if in.Status != "Stopped" || in.Config[jobrun.ThrowawayStopKey] != "" {
		return nil
	}
	// Incus counts a stopped box against the host's caps. The mark lets a launch or a queued job
	// short of room delete it, as it would an idle repo box. That loses only what was installed
	// outside the home, and the next command makes it again.
	return jobrun.RetryETag(ctx, func() error {
		_, err := a.incusOK(ctx, "config", "set", a.target(in.Name), jobrun.ThrowawayStopKey+"="+jobrun.ThrowawayStopped, expiresKey+"="+a.machineExpiry())
		return err
	})
}

// t3Cgroup holds T3 Code's service in the sessions box and, beside it, a scope for each agent with
// its MCP servers. ubuntu's own systemd made it, so ubuntu may write to it. Tests replace it.
var t3Cgroup = fmt.Sprintf("/sys/fs/cgroup/user.slice/user-%[1]d.slice/user@%[1]d.service/app.slice", os.Getuid())

const (
	restAfter = 5 * time.Minute // idle for this long, T3 Code's memory goes to swap
	restCPU   = 3               // and idle is under this percentage of one CPU
)

// restT3 pushes the memory of T3 Code and its agents to swap once they have been idle for
// restAfter. What they still use comes back page by page, and the rest stays there. It does so
// once each time they fall idle, since each push writes to the disk.
func restT3(now time.Time) error {
	b, err := os.ReadFile(filepath.Join(t3Cgroup, "cpu.stat"))
	if errors.Is(err, os.ErrNotExist) {
		return nil // T3 Code isn't running
	}
	if err != nil {
		return err
	}
	type look struct {
		CPU  int64 // microseconds used by then
		At   time.Time
		Idle time.Duration
	}
	var last look
	next := look{At: now}
	if _, err := fmt.Sscanf(string(b), "usage_usec %d", &next.CPU); err != nil {
		return fmt.Errorf("T3 Code's cpu.stat: %w", err)
	}
	path := filepath.Join(sessionsRun, "t3.idle")
	if b, err := os.ReadFile(path); err == nil && json.Unmarshal(b, &last) == nil {
		if since := now.Sub(last.At); next.CPU-last.CPU < since.Microseconds()*restCPU/100 {
			next.Idle = last.Idle + min(since, time.Minute) // a long gap is a freeze (My PC), not idling
		}
	}
	b, _ = json.Marshal(next)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return err
	}
	if last.Idle >= restAfter || next.Idle < restAfter {
		return nil
	}
	return reclaim(t3Cgroup)
}

// keepMachine puts off the expiry of a machine in use once half of it is gone.
func (a *App) keepMachine(ctx context.Context, in instance) error {
	if exp, err := time.Parse(time.RFC3339, in.Config[expiresKey]); err == nil && exp.After(a.Now().Add(machineTTL/2)) {
		return nil
	}
	return a.setExpiry(ctx, in.Name, machineTTL)
}

// errStillFull is a machine that isn't tried, since there was no room moments ago.
var errStillFull = errors.New("no room moments ago")

// errLocked is a lock someone else holds.
var errLocked = errors.New("locked")
