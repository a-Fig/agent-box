// Command box runs commands from a laptop git worktree in Linux boxes on the
// gaming PC, through the incus CLI. See docs/DESIGN.md.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
	"github.com/a-Fig/agent-box/internal/version"
)

func cancelText(job string, cancelled bool, code int) string {
	if cancelled {
		return fmt.Sprintf("cancelled %s (exit %d)", job, code)
	}
	return fmt.Sprintf("%s had already finished (exit %d)", job, code)
}

const usage = `usage:
  box status                                check host availability, mode, room per size, and this repo's box
  box hosts                                 list configured hosts and their current capacity
  box hosts set <name> [--off[=false]] [--priority N] [--queue-wait 5m] [--role overflow|always-on] [--wake URL]
          [--cap USD] [--spent USD] [--mode function|sandbox] [--max-concurrent N] [--max-timeout 1h] [--keep 5m] [--paused=true|false]
                                            update a host's settings (--off, --priority, --queue-wait: any host; --role, --wake: Incus hosts;
                                            --queue-wait: how long a run waits in the queue before this host may take it;
                                            second line: cloud runners; --spent: this month's real
                                            total from the provider, in place of box's estimate)
  box hosts remove <name>                   remove a host from hosts.json
  box hosts notes [edit] <name>             show a host's notes, or edit prose and specs in $EDITOR
  box hosts notes set <name> --spec k=v...  set host specs (pass an empty value to remove one)
  box run --reason "why" [--box name | --new] [--size S | --gpu] [--host name,...]
          [--env K=V]... [--timeout 30m] [--no-queue] [--user]
          [--keep path]... [--keep-for 48h] -- <cmd...>
                                            sync this worktree to a box and run cmd
  box job <id> [--offset N] [--limit N]     follow a job to completion, or read a slice of its log
  box jobs [--box name]                     list fleet jobs, newest first (--box filters the default host)
  box cancel <id>                           stop a running job (the job exits 130) or remove a queued job
  box later "<task>" [--under 50] [--for 10m] [--max 12h]
                                            wake this agent's T3 thread once the PC stays under 50%% active box CPUs
                                            for 10m, one agent at a time, or after 12h anyway. - reads the task from
                                            stdin; with no task, lists who is waiting; --cancel [id] removes this
                                            thread (or id) from the line
  box pull <id|box> <remote-path> <local-dir>
                                            copy a file or directory from a job or box into local-dir
  box tell "<anything>"                     annoying, confusing, broken or missing? Tell box's devs, one line is plenty
                                            (box tell --off turns this off here, --on turns it back on)
  box stats [--days 7] [--repo name] [--json]
                                            summarize local telemetry on this machine (sync/setup phases, MCP tool errors
                                            and waste signals, result delivery latency)
  box cloud pause|resume|stop [--host name]
                                            pause or resume a cloud runner, or pause and cancel all its jobs
  box setup                                 let this machine's coding agents use your other computers, step
                                            by step; run it again to see what's on or turn it off
  box setup send [--connect <host>|ssh:<host>|'<line>'] [--yes]
                                            turn it on without the first question, go on after a problem, or
                                            check it again; on a tailnet it asks your host, and you approve
                                            on its dashboard; --connect names that host, or one you reach
                                            with ssh, or takes the line its setup printed; --yes answers
                                            every question
  box setup run [--disk <GB>] [--yes]       make this Linux machine a host, or print the line that connects
                                            one more machine to it
  box setup files <folder>                  write the scripts that make a machine a host, over any
                                            already there; runs nothing
  box setup modal --token-in <file|-> [--cap 25] [--max-concurrent 4] [--max-timeout 1h]
          [--mode function|sandbox] [--keep 5m] [--name modal] [--endpoint URL] [--dry-run]
                                            deploy the Modal cloud runner, set its spend cap, and add it to hosts.json
  box setup daytona --token-in <file|-> [--cap 25] [--max-concurrent 4] [--max-timeout 1h]
          [--keep 5m] [--name daytona] [--dry-run]
                                            use Daytona's sandboxes as a cloud host: check the key, build the
                                            image, set the spend cap, and add it to hosts.json
  box setup cloudflare [--redeploy] [--dry-run]
                                            deploy the free Cloudflare fleet controller and write controller.json
                                            (--redeploy updates code while keeping existing tokens)
  box setup manager --url https://<host>.<tailnet>.ts.net [--dry-run]
                                            use a host's boxd as the fleet controller instead of Cloudflare
  box new [name] [--ttl 2h] [--size S | --gpu] [--reason "why"]
                                            launch a box with a positive TTL
  box rm <name>                             delete a box
  box ls                                    list boxes on the default host
  box service add <name> [--size small] [--port N] [--reason "why"] -- <cmd...>
                                            create a non-expiring service box (restarted on exit and after reboot or
                                            My PC; --port publishes it like box expose; box rm deletes it)
  box sessions up|login|add|pair|status|down
                                            cloud sessions: run T3 Code threads on the host, each checkout on a machine that
                                            stops when idle (box sessions prints more)
  box expose <box> <port>|off               publish one port of a box at an owner-only HTTPS tailnet URL (off closes it)
  box mcp                                   serve MCP on stdio (box_status, box_run, box_job, box_cancel, box_pull, box_expose, box_tell)
  box join [--leave]                        register box mcp, install the box skill, and configure Claude Code hooks
                                            for installed agents (Claude Code, Codex, Antigravity)
  box ui [--url U]                          open the host's dashboard in your browser
  box app [--url U] [--wait]                open the dashboard in a standalone window
  box --version                             print the release tag and commit
  box help advanced                         owner-only dashboard controls from the terminal
  box update [--version <tag>] [--rollback] update box now, install a specific tag, or roll back to box.old
             [--channel off|stable|nightly|host]
                                            --channel picks what hourly auto-updates install: stable (default),
                                            nightly (stable and nightly releases), off, or host (follow the host's
                                            channel; default where the tray runs; AGENT_BOX_NO_UPDATE=1 also disables it)

Reason (--reason, required for run):
  One or two sentences (10-300 characters) explaining why this run needs a box.
  Shown to the host's owner on the dashboard.

Sizes & GPU (CPUs, RAM, disk; identical in every mode):
  %s.
  --size picks the size of a newly launched box (default medium). Existing boxes
  are never resized; requesting a different size launches a throwaway.
  --gpu gives the box the PC's GPU, at any --size (alone it is --size gpu). At most two GPU boxes
  share the card; in Shared two of size gpu don't fit. Always throwaways; exits 75 on hosts
  without a GPU; stopped by the tray in My PC.
  CPU throwaways may reuse an idle box for the same repo and size (--fresh skips reuse).

Queue & exit codes:
  Runs that can't start now (no room, GPU busy, My PC) wait in the fleet's queue, or
  the PC's own without a fleet manager, and box run follows the job until it finishes.
  A fleet run's snapshot stays on this machine until its turn, so it starts only while
  something here follows it; it then gets a new job ID, and its old one still works.
  A run that only the PC can take (--host pc) waits on the PC, and starts without this machine.
  Ctrl-C leaves a job queued (follow with box job, drop with box cancel).
  GPU runs don't wait out My PC; --no-queue exits 75 immediately instead.
  box run exits with the command's exit code, 124 on --timeout, or 75 when the box
  was paused/stopped or the run was refused/dropped. Paused jobs resume if the owner
  leaves My PC within 15 minutes (4 hours once its memory is moved to swap),
  otherwise they are lost; use box job to reattach.

Files & permissions:
  Commands run as root. --user runs as ubuntu (passwordless sudo; Incus hosts only)
  so permission tests fail as expected. --keep paths stay pullable by job ID for 48
  hours after the job (--keep-for: up to 7d), even once the box is gone. Cloud runs
  can keep files when the fleet controller has an R2 bucket.
  In box pull, relative remote paths start at the checkout and absolute paths start
  with / (in Git Bash, set MSYS_NO_PATHCONV=1). Pulling by job ID still works once
  the box is gone or a later job replaced the checkout: it gets the copy of what the
  job wrote (kept 24 hours) or of its --keep paths.

Multiple hosts & cloud:
  With hosts.json, box run picks the best host, names it in the result, and returns a
  qualified job ID. --host pc keeps a run to that host, and --host pc,modal to those
  two; --box uses the default host unless --host is given. The dashboard is https://<host>/ (--url overrides).
  Cloud runs print a cost line. box pull gets their --keep paths, and in sandbox mode
  any file for a few minutes after the job. Control a cloud runner immediately with
  box cloud pause|resume|stop; its monthly cap is box's estimate (set a hard spend
  limit with the provider too).
  box setup is for humans, except box setup send --yes once the machine's owner agreed.
  modal, daytona and cloudflare explain costs and read secrets only from a file or stdin
  (--dry-run previews changes; see docs/cloud.md).

Settings:
  BOX_REMOTE (pc, or first Incus host in hosts.json if none uses pc),
  BOX_PROJECT (agents), BOX_IMAGE (agent-base), BOX_TELEMETRY (0 disables local flight-recorder logs).
`

// advancedUsage is box help advanced: the owner's commands, which do what the dashboard's
// controls do. Agents don't need them, so they stay out of the main list, the skill and MCP.
const advancedUsage = `Advanced: owner-only dashboard controls from the terminal (docs/box.md, "Owner's commands").
Agents don't need these.
  box extend <name> 1h|4h|24h               extend a box's expiry and hold it until then
  box front <id>                            move a waiting run to the front of the fleet's queue. For the owner, or
                                            an agent they put in charge of the line; needs the host token
  box tell --list [--after N]               for box's devs: read the notes agents sent (tell/README.md)
`

// usageText is usage with the size table filled in.
func usageText() string {
	var sizes []string
	for _, s := range mode.Sizes {
		sizes = append(sizes, fmt.Sprintf("%s %d, %s, %s", s.Name, s.CPUs, s.Memory, s.Disk))
	}
	return fmt.Sprintf(usage, strings.Join(sizes, "; "))
}

// commandUsage is what usage says about one command, or all of usage for a name it doesn't list.
func commandUsage(name string) string {
	commands, _, _ := strings.Cut(usageText(), "\n\n")
	var b strings.Builder
	on := false
	for line := range strings.Lines(commands + "\n" + advancedUsage) {
		if !strings.HasPrefix(line, "   ") { // not a line that continues the entry above
			on = strings.HasPrefix(line, "  box "+name+" ")
		}
		if on {
			b.WriteString(line)
		}
	}
	if b.Len() == 0 {
		return usageText()
	}
	return "usage:\n" + b.String() + "box help explains the options and lists every command.\n"
}

// badUsage is the exit for wrong arguments. A flag error (parse) already printed fs's usage.
func badUsage(fs *flag.FlagSet, parse error) int {
	if parse == nil {
		fs.Usage()
	}
	return 2
}

// envFlags collects repeated --env K=V flags.
type envFlags map[string]string

func (e envFlags) String() string { return "" }

func (e envFlags) Set(s string) error {
	k, v, ok := strings.Cut(s, "=")
	if !ok || k == "" {
		return fmt.Errorf("want K=V, got %q", s)
	}
	e[k] = v
	return nil
}

type keepFlags []string

func (k *keepFlags) String() string     { return "" }
func (k *keepFlags) Set(s string) error { *k = append(*k, s); return nil }

func main() {
	// The shell of a cloud session (sessions_shell.go).
	if name := strings.TrimPrefix(filepath.Base(os.Args[0]), "-"); name == "bash" {
		os.Exit(sessionShell(os.Args[1:]))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	os.Exit(run(ctx, newApp(), os.Args[1:], os.Stdin))
}

func run(ctx context.Context, a *App, args []string, stdin io.Reader) int {
	if len(args) == 0 {
		fmt.Fprint(a.Err, usageText())
		return 2
	}
	if args[0] == "--version" || args[0] == "version" {
		fmt.Fprintln(a.Out, version.Text("box", version.Get()))
		return 0
	}
	fs := flag.NewFlagSet("box "+args[0], flag.ContinueOnError)
	fs.SetOutput(a.Err)
	fs.Usage = func() { fmt.Fprint(a.Err, commandUsage(args[0])) }
	fail := func(err error) int {
		fmt.Fprintln(a.Err, "box:", err)
		return 1
	}
	code := func(r JobResult, err error) int {
		c := r.Code
		if r.Job != "" {
			fmt.Fprintln(a.Err, "box:", sourceLine(r.Source))
		}
		if r.Timing != "" {
			fmt.Fprintln(a.Err, "box:", r.Timing)
		}
		if r.Used != "" {
			fmt.Fprintln(a.Err, "box:", r.Used)
		}
		if line := costLine(r.Cost); line != "" {
			fmt.Fprintln(a.Err, "box:", line)
		}
		if r.Digest != "" {
			fmt.Fprint(a.Err, "\n"+r.Digest)
		}
		if err != nil {
			fmt.Fprintln(a.Err, "box:", err)
			if c == 0 {
				c = 1
			}
		}
		a.rememberFailure(r, err)
		if hint := a.tellHint(tellByCLI); hint != "" && letDown(r, err) && ctx.Err() == nil {
			fmt.Fprintln(a.Err, "box:", hint)
		}
		return c
	}

	switch args[0] {
	case "run", "job", "status", "hosts":
		a.resendNotes()
	}
	switch args[0] {
	case "tell":
		return runTell(ctx, a, args[1:])
	case "stats":
		return runStats(a, args[1:])
	case "tell-send": // started by box tell, on its own (tell.go)
		a.sendNotes(ctx)
		return 0
	case "new":
		ttl := fs.Duration("ttl", idleTTL, "lifetime, stored as user.expires; it also holds the box until then")
		size := fs.String("size", "", mode.SizeNames()+" (default "+mode.DefaultSize+")")
		gpu := fs.Bool("gpu", false, "give the box the GPU; without --size, a box of size gpu")
		reason := fs.String("reason", "", "why this needs a box (optional; 10 to 300 characters)")
		if err := parseInterspersed(fs, args[1:]); err != nil || fs.NArg() > 1 {
			return badUsage(fs, err)
		}
		if *gpu {
			*size = mode.WithGPU(*size)
		}
		why, err := checkReason(*reason, false, "--reason")
		if err != nil {
			fmt.Fprintln(a.Err, "box:", err)
			return 2
		}
		name, err := a.New(ctx, fs.Arg(0), *ttl, *size, why)
		if isTempFail(err) {
			fmt.Fprintf(a.Err, "box: refused: %v; nothing started\n", err)
			requested, _ := lookupSize(*size)
			a.printCapacity(a.capacityHint(ctx, requested, "", launchLimits(err)))
			return exitPaused
		}
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(a.Out, name)
		return 0
	case "run":
		box := fs.String("box", "", "box to use (default: the repo's own box)")
		host := fs.String("host", "", "run only on this configured host, or on these (comma-separated); a run that can only use the PC waits there, so this computer can be closed")
		isNew := fs.Bool("new", false, fmt.Sprintf("use a throwaway box, deleted within %d minutes (%d on an overflow host) of the job; box pull still gets what the job wrote for a day", int(endedKeep.Minutes()), int(jobrun.OverflowKeep.Minutes())))
		fresh := fs.Bool("fresh", false, "launch a new throwaway without reusing an idle box")
		timeout := fs.Duration("timeout", 0, "kill the command after this long (exit 124)")
		size := fs.String("size", "", "size of a box this run launches: "+mode.SizeNames()+" (default "+mode.DefaultSize+")")
		gpu := fs.Bool("gpu", false, "run in a throwaway box with the GPU; without --size, one of size gpu")
		envs := envFlags{}
		fs.Var(envs, "env", "K=V passed to the command (repeatable; no secrets)")
		reason := fs.String("reason", "", "required: one or two sentences (10 to 300 characters) on why this run needs a box")
		noQueue := fs.Bool("no-queue", false, "exit 75 at once when the run can't start now, instead of waiting in the queue")
		user := fs.Bool("user", false, "run the command as the box's ubuntu user, not root, so permission checks apply (sudo works)")
		var keep keepFlags
		fs.Var(&keep, "keep", "path in the checkout box pull can get after the job, even once the box is gone (repeatable)")
		var keepFor time.Duration
		fs.Func("keep-for", "how long --keep paths last, like 48h or 7d, at most 7 days (default 48h, or keep_for in hosts.json)", func(s string) (err error) {
			keepFor, err = parseKeepFor(s)
			return err
		})
		if fs.Parse(args[1:]) != nil {
			return 2
		}
		if *box != "" && (*isNew || *fresh) {
			fmt.Fprintln(a.Err, "box: --box cannot be used with --new or --fresh")
			return 2
		}
		if *gpu {
			*size = mode.WithGPU(*size)
		}
		why, err := checkReason(*reason, true, "--reason")
		if err != nil {
			fmt.Fprintln(a.Err, "box:", err)
			return 2
		}
		dir, err := os.Getwd()
		if err != nil {
			return fail(err)
		}
		r, err := a.Run(ctx, RunOpts{Dir: dir, Cmd: fs.Args(), Box: *box, Host: *host, New: *isNew, Fresh: *fresh, Env: envs, Timeout: *timeout, Size: *size, Reason: why, Queue: !*noQueue, Wake: !*noQueue, User: *user, Keep: keep, KeepFor: keepFor})
		if err == nil && r.State == stateQueued {
			// This process follows the job through the queue and into its box (#93).
			info := jobMeta{Reason: why, Command: displayCommand(fs.Args()), Agent: agentInfo{Worktree: dir}, Source: r.Source}
			a.recordQueuedOnHost(info, r.Job, r.fleetHost, isGPUSize(*size), r.throwaway)
			r, err = a.followQueuedResult(ctx, r)
			if r.Source == nil {
				r.Source = info.Source
			}
			a.markRead(r.Job, r, err, "box run")
		}
		return code(r, err)
	case "job":
		offset := fs.Int64("offset", 0, "print the log from this byte, without waiting")
		limit := fs.Int64("limit", 0, "print at most this many bytes of the log (default 32KiB)")
		if err := parseInterspersed(fs, args[1:]); err != nil || fs.NArg() != 1 {
			return badUsage(fs, err)
		}
		paged := false
		fs.Visit(func(f *flag.Flag) { paged = paged || f.Name == "offset" || f.Name == "limit" })
		lookup, err := a.lookupJob(fs.Arg(0))
		if err != nil {
			if !paged {
				return code(JobResult{Code: 2}, err)
			}
			return fail(err)
		}
		if !paged {
			var r JobResult
			var err error
			if _, queued, queueErr := lookup.queued(ctx); queued {
				seen := queueErr == nil
				r, err = lookup.app.followQueuedJob(ctx, lookup.id, seen)
			} else {
				r, err = lookup.job(ctx, 0)
			}
			job := lookup.id.ID
			if next := a.movedTo(job); next != "" { // while this followed it
				job = next
			}
			a.markRead(job, r, err, "box job")
			return code(r, err)
		}
		p, end, err := lookup.page(ctx, *offset, *limit)
		if err != nil {
			if end != nil {
				fmt.Fprintf(a.Err, "box: can't read the log (%s); this is the tail recorded when the job ended\n", firstLine(err.Error()))
				fmt.Fprintln(a.Err, "box:", sourceLine(end.Source))
				if line := costLine(end.Cost); line != "" {
					fmt.Fprintln(a.Err, "box:", line)
				}
				io.WriteString(a.Out, end.Tail)
				return 0
			}
			return fail(err)
		}
		fmt.Fprintln(a.Err, "box: "+p.pageHead())
		fmt.Fprintln(a.Err, "box:", sourceLine(p.Source))
		io.WriteString(a.Out, p.Text)
		return 0
	case "status", "hosts":
		if args[0] == "hosts" && len(args) > 1 && (args[1] == "set" || args[1] == "remove") {
			return runHosts(ctx, a, args[1:])
		}
		if args[0] == "hosts" && len(args) > 1 && args[1] == "notes" {
			return runHostNotes(ctx, a, args[2:])
		}
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
			return badUsage(fs, err)
		}
		dir, _ := os.Getwd()
		listOnly := args[0] == "hosts"
		if listOnly {
			dir = ""
		}
		s, err := a.fleetStatus(ctx, dir, listOnly)
		if err != nil {
			return fail(err)
		}
		if listOnly {
			writeFleet(a.Out, s.Hosts)
			writeOrder(a.Out, s.Order)
			return 0
		}
		writeStatus(a.Out, s)
		if !s.Available {
			return exitPaused
		}
		return 0
	case "jobs":
		box := fs.String("box", "", "only this box")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
			return badUsage(fs, err)
		}
		jobs, err := a.listJobs(ctx, *box)
		if err != nil {
			return fail(err)
		}
		if err := printJobs(a, jobs); err != nil {
			return fail(err)
		}
		return 0
	case "cancel":
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 1 {
			return badUsage(fs, err)
		}
		removed, cancelled, c, err := a.CancelAny(ctx, fs.Arg(0))
		if err != nil {
			return fail(err)
		}
		if removed {
			fmt.Fprintln(a.Out, "removed "+fs.Arg(0)+" from the queue; it never ran")
			return 0
		}
		fmt.Fprintln(a.Out, cancelText(fs.Arg(0), cancelled, c))
		return 0
	case "pull":
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 3 {
			return badUsage(fs, err)
		}
		dest, err := a.Pull(ctx, fs.Arg(0), fs.Arg(1), fs.Arg(2))
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(a.Out, dest)
		return 0
	case "cloud":
		return runCloud(ctx, a, fs, args[1:])
	case "setup":
		return runSetup(ctx, a, args[1:], stdin)
	case "join":
		leave := fs.Bool("leave", false, "unregister box and remove the skill")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
			return badUsage(fs, err)
		}
		c, err := a.JoinConfig(a.Out)
		if err != nil {
			return fail(err)
		}
		if err := join(ctx, c, *leave); err != nil {
			return fail(err)
		}
		return 0
	case "rm":
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 1 {
			return badUsage(fs, err)
		}
		if err := a.Rm(ctx, fs.Arg(0)); err != nil {
			return fail(err)
		}
		return 0
	case "service":
		size := fs.String("size", "", "mini, small (default), medium or large")
		port := fs.Int("port", 0, "port of the service to publish on the tailnet (box expose)")
		reason := fs.String("reason", "", "what this service is for (optional; 10 to 300 characters)")
		// The command follows "--": its own flags aren't box's.
		sep := slices.Index(args, "--")
		if sep < 0 || len(args) < 2 || args[1] != "add" || parseInterspersed(fs, args[2:sep]) != nil ||
			fs.NArg() != 1 || sep == len(args)-1 || *port < 0 || *port > 65535 {
			fmt.Fprintln(a.Err, `usage: box service add <name> [--size small] [--port N] [--reason "why"] -- <cmd...>`)
			return 2
		}
		why, err := checkReason(*reason, false, "--reason")
		if err != nil {
			fmt.Fprintln(a.Err, "box:", err)
			return 2
		}
		if err := a.ServiceAdd(ctx, fs.Arg(0), *size, why, *port, args[sep+1:]); err != nil {
			if isTempFail(err) {
				fmt.Fprintf(a.Err, "box: refused: %v; nothing started\n", err)
				return exitPaused
			}
			return fail(err)
		}
		return 0
	case "sessions":
		return runSessions(ctx, a, args[1:], stdin)
	case "expose":
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 2 {
			return badUsage(fs, err)
		}
		port, err := strconv.Atoi(fs.Arg(1))
		if fs.Arg(1) == "off" {
			port, err = 0, nil
		} else if err != nil || port < 1 || port > 65535 {
			return fail(fmt.Errorf("%q is not a port (1-65535) or off", fs.Arg(1)))
		}
		if err := a.Expose(ctx, fs.Arg(0), port); err != nil {
			return fail(err)
		}
		return 0
	case "front":
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 1 {
			return badUsage(fs, err)
		}
		if err := a.front(ctx, fs.Arg(0)); err != nil {
			return fail(err)
		}
		return 0
	case "extend":
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 2 {
			return badUsage(fs, err)
		}
		hours, err := parseExtendHours(fs.Arg(1))
		if err != nil {
			fmt.Fprintln(a.Err, "box:", err)
			return 2
		}
		if err := a.Extend(ctx, fs.Arg(0), hours); err != nil {
			return fail(err)
		}
		return 0
	case "ls":
		if err := a.Ls(ctx); err != nil {
			return fail(err)
		}
		return 0
	case "mcp":
		go autoUpdate(ctx, a)
		if exe, err := os.Executable(); err == nil {
			a.MCPExe, a.Fresh = exe, newApp
			started := fileStamp(exe)
			a.Updated = func() bool { return fileStamp(exe) != started }
		}
		mcpCtx, stop := context.WithCancel(ctx)
		defer stop()
		go a.reconcilePushes(mcpCtx, pushReconcileInterval)
		go a.keepLater(mcpCtx, true)
		if err := serveMCP(mcpCtx, a, stdin, a.Out); err != nil {
			return fail(err)
		}
		return 0
	case "update":
		tag := fs.String("version", "", "install this release tag, a nightly included")
		rollback := fs.Bool("rollback", false, "swap box.old back in")
		auto := fs.Bool("auto", false, "box mcp's hourly check, for the tray to run (#552)")
		channel := fs.String("channel", "", "what the hourly check installs: off, stable, nightly or host")
		if err := parseInterspersed(fs, args[1:]); err != nil || fs.NArg() > 0 || *rollback && *tag != "" || *channel != "" && (*rollback || *tag != "") ||
			*auto && (*rollback || *tag != "" || *channel != "") {
			return badUsage(fs, err)
		}
		if *auto {
			autoCheck(ctx, a)
			return 0
		}
		u, err := newUpdater(a, a.Out)
		if err == nil {
			switch {
			case *channel != "":
				// Then a check now, as Murmur's daemon checks within seconds of a change.
				if err = u.SetChannel(*channel); err == nil && version.Tag != "" {
					err = u.checkNow(ctx)
				}
			case *rollback:
				err = u.Rollback(ctx)
			default:
				err = u.Update(ctx, *tag)
			}
		}
		if err != nil {
			return fail(err)
		}
		return 0
	case "skill-sync": // from an updater (update.go): print the skill's SHA-256, or update copies of an old one
		if len(args) == 1 {
			fmt.Fprintln(a.Out, skillSHA())
			return 0
		}
		home, err := os.UserHomeDir()
		if err == nil { // not box join's config: that refuses a box under the temp folder
			err = skillSync(joinConfig{Home: home, ClaudeConfigDir: os.Getenv("CLAUDE_CONFIG_DIR"),
				CodexHome: os.Getenv("CODEX_HOME"), GeminiHome: os.Getenv("GEMINI_HOME"),
				T3Home: os.Getenv("T3CODE_HOME"), Out: a.Out}, args[1:]...)
		}
		if err != nil {
			return fail(err)
		}
		return 0
	case "mcp-call": // one request from box mcp, through the newest box.exe (mcpexe.go)
		if err := runMCPCall(ctx, stdin, a.Out, callInProcess(a)); err != nil {
			return fail(err)
		}
		return 0
	case "ui":
		return runUI(ctx, a, fs, args[1:])
	case "app":
		return runApp(ctx, a, fs, args[1:])
	case "watch":
		state := fs.String("state", a.StateDir, "directory of per-job push state")
		if err := parseInterspersed(fs, args[1:]); err != nil || fs.NArg() != 1 {
			return badUsage(fs, err)
		}
		a.StateDir = *state
		a.DeliverFor = watchDeliverFor
		if err := a.Watch(ctx, fs.Arg(0)); err != nil {
			return fail(err)
		}
		return 0
	case "later":
		under := fs.String("under", strconv.Itoa(laterUnder), "max active box CPU load on the PC, 1 to 100 (optional %)")
		quiet := fs.Duration("for", laterFor, "how long load must stay under --under")
		longest := fs.Duration("max", laterMax, "start anyway after this long")
		cancel := fs.Bool("cancel", false, "remove this thread (or the given id) from the line")
		if err := parseInterspersed(fs, args[1:]); err != nil || fs.NArg() > 1 {
			return badUsage(fs, err)
		}
		pct, err := parseUnder(*under)
		if err != nil {
			return fail(err)
		}
		switch {
		case *cancel:
			msg, err := a.cancelLater(fs.Arg(0))
			if err != nil {
				return fail(err)
			}
			fmt.Fprintln(a.Out, msg)
		case fs.NArg() == 0:
			a.listLater(ctx)
		default:
			task := fs.Arg(0)
			if task == "-" {
				b, err := io.ReadAll(stdin)
				if err != nil {
					return fail(err)
				}
				task = string(b)
			}
			told, err := a.later(ctx, task, pct, *quiet, *longest)
			if err != nil {
				return fail(err)
			}
			fmt.Fprintln(a.Out, told)
		}
		return 0
	case "later-watch": // started by box later: keeps the line until it is empty
		state := fs.String("state", a.StateDir, "directory of per-job push state")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
			return badUsage(fs, err)
		}
		a.StateDir = *state
		a.keepLater(ctx, false)
		return 0
	case "hook":
		// Claude Code's PostToolUse hook: never an error, never a delay.
		a.Hook(stdin, a.Out)
		return 0
	case "-h", "--help", "help":
		if len(args) > 1 && args[1] == "advanced" {
			fmt.Fprint(a.Out, advancedUsage)
			return 0
		}
		fmt.Fprint(a.Out, usageText())
		return 0
	}
	fmt.Fprint(a.Err, usageText())
	return 2
}

// parseInterspersed lets flags follow positional arguments ("box new foo --ttl 2h").
func parseInterspersed(fs *flag.FlagSet, args []string) error {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	return fs.Parse(pos)
}
