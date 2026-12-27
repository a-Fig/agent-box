package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	cfworker "github.com/a-Fig/agent-box/controller"
	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash/static"
	modalrunner "github.com/a-Fig/agent-box/provision/modal"
)

// wranglerPin is the wrangler controller/package.json pins, used through npx
// when wrangler isn't installed.
const wranglerPin = "wrangler@4.135.0"

const setupUsage = `usage:
  box setup                                 let this machine's coding agents use your other computers:
                                            it does the steps and checks them; run it again to see
                                            what's on or turn it off
  box setup send [--connect <host>|ssh:<host>|'<line>'] [--yes]
                                            turn it on without the first question, go on after a
                                            problem, or check it again. On a tailnet it finds your
                                            hosts and asks one; you approve on its dashboard.
                                            --connect names the host to ask, or one you reach with
                                            ssh, or takes the line its setup printed; --yes answers
                                            yes to every step, for use without a terminal
  box setup run [--disk <GB>] [--yes]       make this computer run jobs for coding agents (Ubuntu or
                                            Debian, with sudo), or connect one more computer to it. On
                                            a tailnet it adds the dashboard and the queue too
  box setup files <folder>                  write the scripts that make a machine a host, from this
                                            box's release, over any already there; it runs nothing
  box setup modal --token-in <file|-> [--name modal] [--cap 25] [--max-concurrent 4]
          [--max-timeout 1h] [--mode function|sandbox] [--keep 5m] [--endpoint URL] [--dry-run]
                                            deploy the Modal cloud runner, set its budget, add it to hosts.json;
                                            run again, it updates the code and token and keeps
                                            every setting you give no flag for
  box setup daytona --token-in <file|-> [--name daytona] [--cap 25] [--max-concurrent 4]
          [--max-timeout 1h] [--keep 5m] [--dry-run]
                                            rent sandboxes from Daytona when your hosts are busy: build
                                            box's image there, set the budget, add it to hosts.json;
                                            run again, it takes a new key and keeps the other settings
  box setup cloudflare [--redeploy] [--dry-run]
                                            deploy the free fleet controller, write controller.json;
                                            --redeploy updates its code and keeps its tokens
  box setup manager --url https://<host>.<tailnet>.ts.net [--dry-run]
                                            make that host's boxd the fleet controller instead
  box setup carry [--dry-run] [--forget]    after setup manager replaced a manager: copy the cloud
                                            pause, tier list, hosts turned off and host notes
                                            from the old one
                                            (--dry-run reads both and writes nothing; --forget
                                            goes on without it)
--dry-run prints every step and the config changes without running modal or
wrangler, touching the network or writing files. docs/cloud.md explains the costs.
`

var (
	modalURLRe  = regexp.MustCompile(`https://[A-Za-z0-9.-]+\.modal\.run\b`)
	workerURLRe = regexp.MustCompile(`https://[A-Za-z0-9.-]+\.workers\.dev\b`)
)

func runSetup(ctx context.Context, a *App, args []string, stdin io.Reader) int {
	if len(args) == 0 || args[0] == "send" || args[0] == "run" {
		return runGuide(ctx, a, args, stdin)
	}
	fs := flag.NewFlagSet("box setup "+args[0], flag.ContinueOnError)
	fs.SetOutput(a.Err)
	fs.Usage = func() { fmt.Fprint(a.Err, setupUsage) }
	var err error
	switch args[0] {
	case "modal":
		o := modalSetup{}
		fs.StringVar(&o.Name, "name", "modal", "host name in hosts.json")
		fs.Float64Var(&o.CapUSD, "cap", 25, "monthly budget cap in USD")
		fs.IntVar(&o.MaxConcurrent, "max-concurrent", 4, "most jobs at once")
		fs.DurationVar(&o.MaxTimeout, "max-timeout", time.Hour, "longest allowed run")
		fs.StringVar(&o.Mode, "mode", cloudModeFunction, "function (1x rates) or sandbox (3x, box pull works)")
		fs.DurationVar(&o.Keep, "keep", 5*time.Minute, "how long a sandbox stays after its job, for box pull (billed)")
		fs.StringVar(&o.Endpoint, "endpoint", "", "runner URL, when modal deploy's output doesn't show it")
		fs.StringVar(&o.TokenIn, "token-in", "", "file holding the Modal proxy-auth token, or - for stdin")
		fs.BoolVar(&o.DryRun, "dry-run", false, "print the plan only")
		if fs.Parse(args[1:]) != nil || fs.NArg() != 0 {
			fmt.Fprint(a.Err, setupUsage)
			return 2
		}
		o.Stdin = stdin
		o.Given = map[string]bool{}
		fs.Visit(func(f *flag.Flag) { o.Given[f.Name] = true })
		err = a.setupModal(ctx, o)
	case "cloudflare":
		o := cloudflareSetup{}
		fs.BoolVar(&o.DryRun, "dry-run", false, "print the plan only")
		fs.BoolVar(&o.Redeploy, "redeploy", false, "deploy the current code only; keep the tokens hosts have")
		if fs.Parse(args[1:]) != nil || fs.NArg() != 0 {
			fmt.Fprint(a.Err, setupUsage)
			return 2
		}
		err = a.setupCloudflare(ctx, o)
	case "manager":
		o := managerSetup{}
		fs.StringVar(&o.URL, "url", "", "the manager host's tailnet address")
		fs.BoolVar(&o.DryRun, "dry-run", false, "print the plan only")
		if fs.Parse(args[1:]) != nil || fs.NArg() != 0 {
			fmt.Fprint(a.Err, setupUsage)
			return 2
		}
		err = a.setupManager(ctx, o)
	case "files":
		if fs.Parse(args[1:]) != nil || fs.NArg() != 1 {
			fmt.Fprint(a.Err, setupUsage)
			return 2
		}
		var dir string
		if dir, err = filepath.Abs(fs.Arg(0)); err == nil {
			err = writeHostFiles(dir)
		}
		if err == nil {
			fmt.Fprintf(a.Out, "The host setup scripts are in %s. Nothing has run yet.\n", dir)
			if runtime.GOOS == "linux" {
				fmt.Fprintf(a.Out, "Next: sudo %s --build-base\nThe details: %s\n", filepath.Join(dir, "setup-host.sh"), provisionDocs)
			} else { // which script and flags depends on whose machine it is
				fmt.Fprintf(a.Out, "Next, on the machine that will run jobs, the steps for its kind:\n  a Linux server, a gaming PC or a spare Windows machine: %s\n  a Windows laptop someone also uses: %s\n", provisionDocs, overflowDocs)
			}
		}
	case "carry":
		o := carrySetup{}
		fs.BoolVar(&o.DryRun, "dry-run", false, "read both managers and write nothing")
		fs.BoolVar(&o.Forget, "forget", false, "drop the record of the old manager without copying")
		if fs.Parse(args[1:]) != nil || fs.NArg() != 0 {
			fmt.Fprint(a.Err, setupUsage)
			return 2
		}
		err = a.setupCarry(ctx, o)
	case "-h", "--help", "help":
		fmt.Fprint(a.Out, setupUsage)
		return 0
	default:
		k, ok := sandboxKindOf(args[0])
		if !ok {
			fmt.Fprintf(a.Err, "box: unknown setup target %q (want send, run, files, modal, %s, cloudflare, manager or carry)\n", args[0], strings.Join(sandboxKindIDs(), ", "))
			return 2
		}
		o := sandboxSetup{}
		fs.StringVar(&o.Name, "name", k.ID, "host name in hosts.json")
		fs.Float64Var(&o.CapUSD, "cap", 0, "monthly budget cap in USD")
		fs.IntVar(&o.MaxConcurrent, "max-concurrent", 0, "most jobs at once")
		fs.DurationVar(&o.MaxTimeout, "max-timeout", 0, "longest allowed run")
		fs.DurationVar(&o.Keep, "keep", 0, "how long a sandbox stays after its job, for box pull")
		fs.StringVar(&o.TokenIn, "token-in", "", "file holding the API key, or - for stdin")
		fs.BoolVar(&o.DryRun, "dry-run", false, "print the plan only")
		if fs.Parse(args[1:]) != nil || fs.NArg() != 0 {
			fmt.Fprint(a.Err, setupUsage)
			return 2
		}
		o.Stdin = stdin
		o.Given = map[string]bool{}
		fs.Visit(func(f *flag.Flag) { o.Given[f.Name] = true })
		err = a.setupSandbox(ctx, k, o)
	}
	if err != nil {
		fmt.Fprintln(a.Err, "box:", err)
		return 1
	}
	return 0
}

type modalSetup struct {
	Name          string
	CapUSD        float64
	MaxConcurrent int
	MaxTimeout    time.Duration
	Mode          string
	Keep          time.Duration
	Endpoint      string
	TokenIn       string
	DryRun        bool
	Stdin         io.Reader
	Given         map[string]bool // the flags on the command line, by name
}

const modalCostText = `box setup modal: what this costs
  - Modal's Starter plan includes $30 of free compute credit each month.
  - box caps the runner at %s (--cap); at the cap it turns new runs
    away to your other hosts and box status says "cap reached". The cap is
    box's own estimate, meant to err high: the jobs plus the runner's web
    endpoint and sandbox supervisors, each counted at its CPU and memory
    limits, at Modal's list rates. It isn't Modal's bill.
  - The runner keeps no warm containers (min_containers=0). Its endpoint bills
    only while it answers and for about a minute after.
  - --mode function (the default) bills Modal's 1x Functions rate; --mode
    sandbox bills about 3x for CPU and memory but lets box pull fetch files.
    A sandbox stays %s after its job (--keep) so box pull can copy from it,
    and that time is billed too.
  - Spending past the free credit needs a card on file with Modal.
  - Set a hard limit in Modal too (Usage & Billing; an Owner or Manager can):
    a workspace spend limit caps what you pay after credits, and Modal stops
    workloads that would cost more. Set it at what you'd pay past the free
    credit. It holds even if box's estimate is short.
`

func (a *App) setupModal(ctx context.Context, o modalSetup) error {
	o.Name = strings.TrimSpace(o.Name)
	if !controller.ValidHostID(o.Name) {
		// It names the token file too, so it can't hold a path.
		return errors.New("--name must be a-z, 0-9 and -, up to 40 characters")
	}
	if o.Mode != cloudModeFunction && o.Mode != cloudModeSandbox {
		return fmt.Errorf("--mode must be %s or %s", cloudModeFunction, cloudModeSandbox)
	}
	if o.CapUSD < 0 {
		return errors.New("--cap must not be negative")
	}
	if o.MaxConcurrent < 1 || o.MaxConcurrent > 100 {
		return errors.New("--max-concurrent must be between 1 and 100")
	}
	if o.MaxTimeout < time.Second || o.MaxTimeout%time.Second != 0 {
		return errors.New("--max-timeout must be a whole number of seconds, at least 1s")
	}
	// The runner's limits (provision/modal/core.py, validate_config_update), checked before the
	// deploy rather than at the PUT after it.
	if o.MaxTimeout > 24*time.Hour {
		return errors.New("--max-timeout must be at most 24h")
	}
	if o.Keep < 0 || o.Keep%time.Second != 0 || o.Keep > 24*time.Hour {
		return errors.New("--keep must be a whole number of seconds, at most 24h")
	}
	if o.Mode == cloudModeSandbox && o.MaxTimeout+o.Keep > 24*time.Hour {
		return errors.New("--max-timeout plus --keep must be at most 24h in sandbox mode (Modal's sandbox limit)")
	}
	if o.Endpoint != "" && !controller.ValidControllerURL(o.Endpoint) {
		return errors.New("--endpoint must be an absolute https:// URL without credentials, query, or fragment")
	}
	if o.TokenIn == "" {
		return errors.New("--token-in is required: a file holding the Modal proxy-auth token, or - for stdin (never a flag value)")
	}
	dir, err := agentBoxConfigDir()
	if err != nil {
		return err
	}
	tokenFile := filepath.Join(dir, o.Name+"-token.json")
	hostsPath := filepath.Join(dir, "hosts.json")
	config := map[string]any{
		"capUSD":        o.CapUSD,
		"maxConcurrent": o.MaxConcurrent,
		"maxTimeoutSec": int(o.MaxTimeout / time.Second),
		"keepSec":       int(o.Keep / time.Second),
		"mode":          o.Mode,
	}
	out := a.Out
	costCap, costKeep := fmt.Sprintf("$%.2f a month", o.CapUSD), o.Keep.String()
	// A runner that is already set up (this is a new token, or newer code) keeps the settings no
	// flag names: the defaults would raise a lowered spend cap without a word.
	mode, rerun, err := cloudHostMode(hostsPath, a.Remote, a.Project, hostKindModal, o.Name)
	if err != nil {
		return err
	}
	asked := map[string]any{} // what a flag named
	for key, name := range map[string]string{"capUSD": "cap", "maxConcurrent": "max-concurrent", "maxTimeoutSec": "max-timeout", "keepSec": "keep", "mode": "mode"} {
		if o.Given[name] {
			asked[key] = config[key]
		}
	}
	if rerun {
		config = asked
		if !o.Given["mode"] {
			o.Mode = mode
		}
		if !o.Given["cap"] {
			costCap = "the monthly cap it has now"
		}
		if !o.Given["keep"] {
			costKeep = "as long as it does now"
		}
	}
	// A workspace has one runner, so a second host for it would be the first under another name.
	// modal deploy names the workspace only once it has run: a new name needs --endpoint to say it
	// is another one.
	hosts, err := a.configuredHosts()
	if err != nil {
		return err
	}
	taken := func(endpoint string) error {
		for _, h := range hosts {
			if h.Kind != hostKindModal || h.Name == o.Name {
				continue
			}
			if endpoint == "" && !rerun {
				return fmt.Errorf("%s is your Modal host already: --name %s updates it. For a runner in another Modal workspace, add --endpoint https://<workspace>--agent-box-runner-web-app.modal.run", h.Name, h.Name)
			}
			if strings.TrimRight(h.Endpoint, "/") == strings.TrimRight(endpoint, "/") {
				return fmt.Errorf("%s is the runner at %s already: --name %s updates it", h.Name, endpoint, h.Name)
			}
		}
		return nil
	}
	if err := taken(o.Endpoint); err != nil {
		return err
	}
	configJSON, _ := plainJSON(config, "")
	fmt.Fprintf(out, modalCostText, costCap, costKeep)
	fmt.Fprintln(out)
	if rerun {
		fmt.Fprintf(out, "%s is set up already: its runner keeps every setting you gave no flag for.\n\n", o.Name)
	}

	if o.DryRun {
		endpoint := o.Endpoint
		if endpoint == "" {
			endpoint = "<URL from modal deploy>"
		}
		source := o.TokenIn
		if source == "-" {
			source = "stdin"
		}
		fmt.Fprintln(out, "dry run: nothing below runs.")
		fmt.Fprintln(out, "1. run: modal --version")
		fmt.Fprintf(out, "2. read the proxy-auth token from %s\n", source)
		fmt.Fprintf(out, "3. write the runner (%s) to a temporary directory\n", strings.Join(embeddedNames(modalrunner.FS), ", "))
		fmt.Fprintln(out, "4. run: modal deploy <tmp>/agent_box_runner.py")
		fmt.Fprintf(out, "5. write the token to %s (mode 0600)\n", tokenFile)
		fmt.Fprintf(out, "6. PUT %s/v1/config %s\n", strings.TrimRight(endpoint, "/"), configJSON)
		fmt.Fprintf(out, "7. update %s:\n", hostsPath)
		before, after, err := mergeCloudHost(hostsPath, a.Remote, a.Project, hostKindModal, o.Name, endpoint, tokenFile, o.Mode)
		if err != nil {
			return err
		}
		fmt.Fprint(out, lineDiff(before, after))
		fmt.Fprintf(out, "8. with a fleet manager, write %s's first notes if it has none (box hosts notes %s)\n", o.Name, o.Name)
		fmt.Fprintln(out, "9. remind you to set a workspace spend limit in Modal")
		return nil
	}

	saveLimits, err := a.planLimits(ctx, namedHost(hosts, o.Name, hostKindModal), asked)
	if err != nil {
		return err
	}
	if r, err := a.R.Run(ctx, Cmd{Name: "modal", Args: []string{"--version"}}); err != nil || r.Code != 0 {
		return errors.New("modal CLI not found: install it (pip install modal), run modal setup, then try again")
	}
	headers, err := readModalToken(o.TokenIn, o.Stdin)
	if err != nil {
		return err
	}
	tmp, err := writeEmbedded(modalrunner.FS, "agent-box-modal-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	fmt.Fprintln(out, "deploying the runner: modal deploy agent_box_runner.py (the first deploy builds its image, a few minutes)")
	// modal is Python, and with its output in a pipe on Windows it writes the image build's log
	// in the ANSI code page, so the first character outside it ends the deploy ("'charmap'
	// codec can't encode character", seen 2026-11-29). UTF-8 mode avoids that.
	r, err := a.R.Run(ctx, Cmd{Name: "modal", Args: []string{"deploy", filepath.Join(tmp, "agent_box_runner.py")}, Dir: tmp, Env: []string{"PYTHONUTF8=1"}})
	if err != nil {
		return fmt.Errorf("modal deploy: %w", err)
	}
	if r.Code != 0 {
		return fmt.Errorf("modal deploy exited %d; the end of its output:\n%s", r.Code, lastLines(strings.TrimSpace(r.Stdout+"\n"+r.Stderr), 30))
	}
	endpoint, printed := o.Endpoint, pickModalURL(r.Stdout+"\n"+r.Stderr)
	if endpoint == "" {
		endpoint = printed
		if endpoint == "" {
			return errors.New("modal deploy didn't print the runner's URL; run again with --endpoint https://<workspace>--agent-box-runner-web-app.modal.run")
		}
	} else if printed != "" && strings.TrimRight(printed, "/") != strings.TrimRight(endpoint, "/") {
		return fmt.Errorf("the runner was deployed at %s, not at --endpoint %s, and hosts.json is unchanged. If the modal CLI is signed in to the wrong workspace, switch it (modal profile activate <workspace>) and run this again; if not, correct --endpoint", printed, endpoint)
	}
	fmt.Fprintln(out, "runner:", endpoint)
	if err := taken(endpoint); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(cloudTokenFile{Headers: headers}, "", "  ")
	if err := writeSecretFile(tokenFile, append(raw, '\n')); err != nil {
		return err
	}
	fmt.Fprintln(out, "token:", tokenFile, "(0600)")
	ch, err := a.newCloudHost(fleetHost{Name: o.Name, Kind: hostKindModal, Endpoint: endpoint, TokenFile: tokenFile, Mode: o.Mode})
	if err != nil {
		return err
	}
	var applied sandboxConfig
	if err := ch.doJSON(ctx, http.MethodPut, "/v1/config", config, &applied); err != nil {
		var se *cloudHTTPStatusError
		if errors.As(err, &se) && se.status == http.StatusUnauthorized {
			return errors.New("Modal refused the token (401): it must be a proxy-auth token (ID wk-..., secret ws-...), not an API token (ak-...), and allowed in the runner's environment: modal workspace proxy-tokens allow <wk-id> main; then run box setup modal again")
		}
		return fmt.Errorf("set the runner's budget (PUT /v1/config): %w", err)
	}
	// The runner's answer, not the flags: it is what a rerun left as it was, too.
	fmt.Fprintf(out, "budget: $%.2f a month, %d at once, runs up to %s, %s mode\n", applied.CapUSD, applied.MaxConcurrent, time.Duration(applied.MaxTimeoutSec)*time.Second, applied.Mode)
	if applied.Mode == cloudModeSandbox {
		fmt.Fprintf(out, "sandboxes stay %s after each job, for box pull\n", time.Duration(applied.KeepSec)*time.Second)
	}
	before, after, err := mergeCloudHost(hostsPath, a.Remote, a.Project, hostKindModal, o.Name, endpoint, tokenFile, applied.Mode)
	if err != nil {
		return err
	}
	if err := a.checkHosts(hostsPath, after); err != nil {
		return err
	}
	if err := writeFileAtomic(hostsPath, after, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s:\n%s", hostsPath, lineDiff(before, after))
	if err := saveLimits(ctx); err != nil {
		return err
	}
	if line := a.firstNotes(ctx, o.Name, cloudNotes("Modal cloud runner"), cloudSpecs); line != "" {
		fmt.Fprintln(out, line)
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Next: set a workspace spend limit in Modal too, on its Usage & Billing page.")
	fmt.Fprintln(out, "box's cap is an estimate; Modal's spend limit is the hard stop. box status")
	fmt.Fprintln(out, "shows the runner.")
	return nil
}

type cloudflareSetup struct {
	DryRun bool
	// Redeploy runs wrangler deploy alone. Secrets survive a deploy, so hosts keep their tokens.
	Redeploy bool
}

const cloudflareCostText = `box setup cloudflare: what this costs
  - It runs on Cloudflare's Workers Free plan: $0 a month, no card needed.
  - Its state is in one SQLite Durable Object (free on Workers Free).
  - Files that cloud runs keep (box run --keep) go to an R2 bucket for 48 hours,
    or up to 7 days when a run asks. R2 is free up to 10 GB, then $0.015 a GB a
    month. Turning R2 on is your choice, in Cloudflare's dashboard, and it asks
    for a payment method. Without R2 the rest works, and runs that keep files
    go only to your own hosts.
  - Workers Free allows 100,000 requests a day. Each host sends about 2,000 to
    3,000 a day, so a few hosts fit easily; past the limit Cloudflare refuses
    requests until the next day rather than charging.
`

func (a *App) setupCloudflare(ctx context.Context, o cloudflareSetup) error {
	dir, err := agentBoxConfigDir()
	if err != nil {
		return err
	}
	controllerPath := filepath.Join(dir, "controller.json")
	clientTokenFile := filepath.Join(dir, "controller-client-token")
	hostTokenFile := filepath.Join(dir, "controller-host-token")
	out := a.Out
	var current string
	if o.Redeploy {
		var c struct{ URL string }
		data, err := os.ReadFile(controllerPath)
		if err == nil {
			err = json.Unmarshal(data, &c)
		}
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("read %s: %w", controllerPath, err)
		}
		current = workerURLRe.FindString(c.URL)
		if current == "" {
			return fmt.Errorf("--redeploy updates a Worker that box setup cloudflare deployed, and %s names none (a host's boxd as manager is updated with boxd)", controllerPath)
		}
	} else {
		fmt.Fprint(out, cloudflareCostText)
		fmt.Fprintln(out)
	}

	if o.DryRun && o.Redeploy {
		fmt.Fprintln(out, "dry run: nothing below runs.")
		fmt.Fprintln(out, "1. run: wrangler --version (or npx --yes "+wranglerPin+" when wrangler isn't installed)")
		fmt.Fprintln(out, "2. run: wrangler whoami (wrangler login first if it says you're not signed in)")
		fmt.Fprintf(out, "3. write the worker (%s) and the dashboard's page to a temporary directory\n", strings.Join(embeddedNames(cfworker.FS), ", "))
		fmt.Fprintf(out, "4. run: wrangler r2 bucket create %s, unless it's there or the account has no R2\n", keptBucket)
		fmt.Fprintf(out, "5. run: wrangler deploy --keep-vars, which updates %s and keeps its tokens and vars\n", current)
		return nil
	}
	if o.DryRun {
		fmt.Fprintln(out, "dry run: nothing below runs.")
		fmt.Fprintln(out, "1. run: wrangler --version (or npx --yes "+wranglerPin+" when wrangler isn't installed)")
		fmt.Fprintln(out, "2. run: wrangler whoami (wrangler login first if it says you're not signed in)")
		fmt.Fprintf(out, "3. write the worker (%s) and the dashboard's page to a temporary directory\n", strings.Join(embeddedNames(cfworker.FS), ", "))
		fmt.Fprintf(out, "4. run: wrangler r2 bucket create %s, unless it's there or the account has no R2\n", keptBucket)
		fmt.Fprintln(out, "5. run: wrangler deploy --keep-vars")
		fmt.Fprintln(out, "6. make HOST_TOKEN and CLIENT_TOKEN (32 random bytes each)")
		fmt.Fprintln(out, "7. run: wrangler secret put HOST_TOKEN, then CLIENT_TOKEN (each token on stdin)")
		fmt.Fprintf(out, "8. write %s and %s (mode 0600)\n", clientTokenFile, hostTokenFile)
		fmt.Fprintf(out, "9. update %s:\n", controllerPath)
		before, after, err := mergeControllerConfig(controllerPath, "<URL from wrangler deploy>", clientTokenFile, "")
		if err != nil {
			return err
		}
		fmt.Fprint(out, lineDiff(before, after))
		fmt.Fprintln(out, "10. print the boxd.json snippet for each host")
		if oldURL, oldPrev, _ := readControllerMove(controllerPath); previousManager(oldURL, oldPrev, "") != "" {
			fmt.Fprintf(out, "11. if the deploy made a new manager: copy the cloud pause, tier list, hosts turned off and host notes to it from %s\n", previousManager(oldURL, oldPrev, ""))
		}
		return nil
	}

	wrangler := []string{"wrangler"}
	if _, err := a.R.Run(ctx, Cmd{Name: "wrangler", Args: []string{"--version"}}); err != nil {
		wrangler = []string{"npx", "--yes", wranglerPin}
	}
	wr := func(dir string, stdin io.Reader, args ...string) (Result, error) {
		return a.R.Run(ctx, Cmd{Name: wrangler[0], Args: append(append([]string{}, wrangler[1:]...), args...), Dir: dir, Stdin: stdin})
	}
	r, err := wr("", nil, "whoami")
	if err != nil {
		return fmt.Errorf("couldn't run %s (%v): box setup cloudflare needs wrangler, or Node.js for npx, on PATH", wrangler[0], err)
	}
	if r.Code != 0 || strings.Contains(strings.ToLower(r.Stdout+r.Stderr), "not authenticated") {
		return errors.New("wrangler isn't signed in to Cloudflare: run wrangler login (or npx --yes " + wranglerPin + " login), then try again")
	}
	tmp, worker, err := writeControllerTree()
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	// In tmp, which has no wrangler config for the command to offer to edit.
	r, err = wr(tmp, nil, "r2", "bucket", "create", keptBucket)
	if err != nil {
		return fmt.Errorf("wrangler r2 bucket create: %w", err)
	}
	switch said := r.Stdout + "\n" + r.Stderr; {
	case r.Code == 0:
		fmt.Fprintf(out, "made the R2 bucket %s, for the files cloud runs keep\n", keptBucket)
	case strings.Contains(said, "already exists"):
	case strings.Contains(said, "10042"): // Cloudflare's code for an account without R2
		fmt.Fprintln(out, "This account has no R2, so runs that keep files (--keep) go only to your own hosts. To let them use cloud hosts, turn R2 on in Cloudflare's dashboard, then run box setup cloudflare --redeploy.")
		if err := dropKeptBucket(filepath.Join(worker, "wrangler.jsonc")); err != nil {
			return err
		}
	default:
		return fmt.Errorf("wrangler r2 bucket create exited %d:\n%s", r.Code, strings.TrimSpace(said))
	}
	// --keep-vars: wrangler otherwise deletes vars the embedded config lacks, such as the
	// dashboard's ACCESS_TEAM and OWNERS when they were set in Cloudflare's dashboard.
	fmt.Fprintln(out, "deploying the controller: wrangler deploy --keep-vars")
	r, err = wr(worker, nil, "deploy", "--keep-vars")
	if err != nil {
		return fmt.Errorf("wrangler deploy: %w", err)
	}
	if r.Code != 0 {
		return fmt.Errorf("wrangler deploy exited %d:\n%s", r.Code, strings.TrimSpace(r.Stdout+"\n"+r.Stderr))
	}
	url := workerURLRe.FindString(r.Stdout + "\n" + r.Stderr)
	if url == "" {
		return errors.New("wrangler deploy didn't print a workers.dev URL; check the worker's route in Cloudflare's dashboard")
	}
	fmt.Fprintln(out, "controller:", url)
	if o.Redeploy {
		if url != current {
			return fmt.Errorf("wrangler deployed %s, but %s names %s; that Worker has no tokens yet: check wrangler's account, or run box setup cloudflare without --redeploy", url, controllerPath, current)
		}
		fmt.Fprintln(out, "updated; the tokens hosts have still work.")
		return nil
	}
	tokens := map[string]string{}
	for _, name := range []string{"HOST_TOKEN", "CLIENT_TOKEN"} {
		tok, err := randomToken()
		if err != nil {
			return err
		}
		tokens[name] = tok
		r, err := wr(worker, strings.NewReader(tok+"\n"), "secret", "put", name)
		if err != nil {
			return fmt.Errorf("wrangler secret put %s: %w", name, err)
		}
		if r.Code != 0 {
			return fmt.Errorf("wrangler secret put %s exited %d:\n%s", name, r.Code, strings.TrimSpace(r.Stdout+"\n"+r.Stderr))
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// The manager until now, and the client token that reads it, before both are replaced:
	// what it holds is copied to the Worker below (setup_carry.go).
	oldURL, oldPrev, _ := readControllerMove(controllerPath)
	from := managerEnd{URL: previousManager(oldURL, oldPrev, url)}
	if _, tok, err := configuredController(); err == nil {
		from.ClientToken = tok
	}
	if err := writeSecretFile(clientTokenFile, []byte(tokens["CLIENT_TOKEN"]+"\n")); err != nil {
		return err
	}
	if err := writeSecretFile(hostTokenFile, []byte(tokens["HOST_TOKEN"]+"\n")); err != nil {
		return err
	}
	before, after, err := mergeControllerConfig(controllerPath, url, clientTokenFile, "")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(controllerPath, after, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s:\n%s", controllerPath, lineDiff(before, after))
	if from.URL != "" && from.ClientToken == "" {
		fmt.Fprintf(out, "\nNothing was carried from %s: its client token couldn't be read. If cloud launches were paused there, pause them again, set the tier list again if it had one, and turn off again any host that was off.\n", from.URL)
	} else if from.URL != "" {
		fmt.Fprintln(out)
		to := managerEnd{URL: url, ClientToken: tokens["CLIENT_TOKEN"], HostToken: tokens["HOST_TOKEN"]}
		if !a.carryManager(ctx, out, from, to, false) {
			fmt.Fprintln(out, "Not everything was carried, and the old manager's tokens are replaced, so box can't try again: pause cloud launches again if they were paused, set the tier list again, turn off again any host that was off, and write again the notes that matter.")
		}
	}
	snippet, _ := plainJSON(map[string]any{"controller": map[string]string{
		"url": url, "token_file": "/etc/agent-box/controller-host-token", "id": "<host-id>",
	}}, "  ")
	fmt.Fprintf(out, `
Each host publishes its state with the host token, which is in
  %s (0600; it is never printed).
On each host (the PC's agents distro):
  1. Copy that file to /etc/agent-box/controller-host-token, readable only by
     boxd's user (chmod 600).
  2. Add this to /etc/agent-box/boxd.json, then restart boxd. For the id, use
     the host's name in hosts.json (pc without hosts.json); a-z, 0-9 and -,
     up to 40 characters. If they differ, set "controller_id" on that host.
%s
Running box setup cloudflare again makes new tokens; copy the host token again.
To update the controller's code and keep its tokens: box setup cloudflare --redeploy.
The dashboard at the controller's URL answers only after you put Cloudflare
Access in front of it: controller/README.md, "Deploy".
`, hostTokenFile, indent(strings.TrimSpace(string(snippet)), "     "))
	return nil
}

// agentBoxConfigDir is agent-box's folder in the user's config directory,
// where hosts.json and controller.json live.
func agentBoxConfigDir() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("find the config directory: %w", err)
	}
	return filepath.Join(dir, "agent-box"), nil
}

// readSecret reads what --token-in names: a file, or stdin ("-"), at most 64 KiB of it.
func readSecret(src string, stdin io.Reader) ([]byte, error) {
	if src != "-" {
		return os.ReadFile(src)
	}
	if stdin == nil {
		return nil, errors.New("--token-in -: no stdin")
	}
	return io.ReadAll(io.LimitReader(stdin, 64<<10))
}

// readModalToken reads proxy-auth headers from a file or stdin ("-"). It
// takes the token file's own {"headers":{...}} form, or the token ID and secret
// on two lines.
func readModalToken(src string, stdin io.Reader) (map[string]string, error) {
	raw, err := readSecret(src, stdin)
	if err != nil {
		return nil, fmt.Errorf("read the token: %w", err)
	}
	headers, err := parseModalToken(raw)
	if err != nil {
		return nil, fmt.Errorf("read the token from %s: %w", src, err)
	}
	return headers, nil
}

func parseModalToken(raw []byte) (map[string]string, error) {
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return nil, errors.New("it is empty")
	}
	bad := errors.New(`want the token ID and secret on two lines, or {"headers":{"Modal-Key":"...","Modal-Secret":"..."}}`)
	if !strings.HasPrefix(text, "{") {
		f := strings.Fields(text)
		if len(f) != 2 || strings.Contains(text, ":") { // a colon: header lines, not an ID and secret
			return nil, bad
		}
		return map[string]string{"Modal-Key": f[0], "Modal-Secret": f[1]}, nil
	}
	var file cloudTokenFile
	if json.Unmarshal([]byte(text), &file) != nil || len(file.Headers) == 0 {
		return nil, bad
	}
	for k, v := range file.Headers {
		if strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			return nil, errors.New("a header name or value is empty")
		}
	}
	return file.Headers, nil
}

// pickModalURL finds the runner's web endpoint in modal deploy's output,
// preferring the web_app function's URL.
func pickModalURL(output string) string {
	urls := modalURLRe.FindAllString(output, -1)
	for _, u := range urls {
		if strings.Contains(u, "web-app") {
			return u
		}
	}
	if len(urls) > 0 {
		return urls[0]
	}
	return ""
}

// cloudHostMode is the mode of the host of that kind hosts.json already has by that name, and
// whether it has one.
func cloudHostMode(hostsPath, remote, project, kind, name string) (mode string, found bool, err error) {
	_, _, hosts, err := readHostsFile(hostsPath, remote, project)
	if err != nil {
		return "", false, err
	}
	for _, h := range hosts {
		var hostKind string
		_ = json.Unmarshal(h["kind"], &hostKind)
		if rawName(h) != name || hostKind != kind {
			continue
		}
		_ = json.Unmarshal(h["mode"], &mode)
		if mode == "" {
			mode = cloudModeFunction
		}
		return mode, true, nil
	}
	return "", false, nil
}

// mergeCloudHost returns hosts.json before and after adding or updating the
// named cloud host. Other hosts, their fields, and other top-level keys stay
// as they were; an existing entry keeps its fields (priority included) and
// gets the new endpoint, token file and mode. With no hosts yet, box used
// the default remote alone, so that host goes in first and keeps working.
func mergeCloudHost(hostsPath, remote, project, kind, name, endpoint, tokenFile, mode string) (before, after []byte, err error) {
	before, top, hosts, err := readHostsFile(hostsPath, remote, project)
	if err != nil {
		return nil, nil, err
	}
	if remote != "" && remote == name && len(hosts) == 1 && rawName(hosts[0]) == name && hosts[0]["kind"] == nil {
		return nil, nil, fmt.Errorf("--name %q is the default host's name; pick another", name)
	}
	set := func(h map[string]json.RawMessage, k string, v any) {
		h[k], _ = plainJSON(v, "")
	}
	i := slices.IndexFunc(hosts, func(h map[string]json.RawMessage) bool { return rawName(h) == name })
	if i < 0 {
		h := map[string]json.RawMessage{}
		set(h, "name", name)
		set(h, "kind", kind)
		hosts, i = append(hosts, h), len(hosts)
	}
	h := hosts[i]
	var hostKind string
	if _ = json.Unmarshal(h["kind"], &hostKind); hostKind != kind {
		return nil, nil, fmt.Errorf("%s already has a host named %q that isn't a %s host; pick another --name", hostsPath, name, kind)
	}
	set(h, "endpoint", endpoint)
	set(h, "token_file", tokenFile)
	set(h, "mode", mode)
	if _, ok := h["priority"]; !ok {
		set(h, "priority", cloudPriority)
	}
	after, err = hostsFileBytes(top, hosts)
	return before, after, err
}

// mergeControllerConfig returns controller.json before and after setting its
// url and token_file, keeping any other keys. An empty tokenFile keeps the one
// it has. previous is the manager url replaces, still to be carried from
// (setup_carry.go); "" removes that record.
func mergeControllerConfig(p, url, tokenFile, previous string) (before, after []byte, err error) {
	before, err = os.ReadFile(p)
	if err != nil && !os.IsNotExist(err) {
		return nil, nil, err
	}
	top := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(before)) > 0 {
		if err := json.Unmarshal(before, &top); err != nil {
			return nil, nil, fmt.Errorf("parse %s: %w", p, err)
		}
	}
	top["url"], _ = plainJSON(url, "")
	if tokenFile != "" {
		top["token_file"], _ = plainJSON(tokenFile, "")
	}
	delete(top, "previous_url")
	if previous != "" {
		top["previous_url"], _ = plainJSON(previous, "")
	}
	after, err = plainJSON(top, "  ")
	return before, after, err
}

// plainJSON marshals v without escaping <, > and &, so placeholders read as
// typed. With an indent it ends in a newline, as a config file does.
func plainJSON(v any, indent string) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	if indent == "" {
		return bytes.TrimRight(b.Bytes(), "\n"), nil
	}
	return b.Bytes(), nil
}

// lineDiff is a small line diff for config files: unchanged lines start
// with two spaces, removed ones with "- ", added ones with "+ ".
func lineDiff(before, after []byte) string {
	split := func(b []byte) []string {
		s := strings.TrimRight(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
		if s == "" {
			return nil
		}
		return strings.Split(s, "\n")
	}
	x, y := split(before), split(after)
	lcs := make([][]int, len(x)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(y)+1)
	}
	for i := len(x) - 1; i >= 0; i-- {
		for j := len(y) - 1; j >= 0; j-- {
			if x[i] == y[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	var b strings.Builder
	i, j := 0, 0
	for i < len(x) || j < len(y) {
		switch {
		case i < len(x) && j < len(y) && x[i] == y[j]:
			b.WriteString("  " + x[i] + "\n")
			i, j = i+1, j+1
		case j < len(y) && (i == len(x) || lcs[i][j+1] >= lcs[i+1][j]):
			b.WriteString("+ " + y[j] + "\n")
			j++
		default:
			b.WriteString("- " + x[i] + "\n")
			i++
		}
	}
	return b.String()
}

// writeEmbedded copies an embedded tree into a new temporary directory.
func writeEmbedded(src fs.FS, prefix string) (string, error) {
	tmp, err := os.MkdirTemp("", prefix)
	if err != nil {
		return "", err
	}
	if err := copyFS(src, tmp); err != nil {
		os.RemoveAll(tmp)
		return "", err
	}
	return tmp, nil
}

// writeControllerTree lays the controller out in a new temporary directory as it sits in this
// repository: the worker in controller/, and the dashboard's page in internal/dash/static, which
// wrangler.jsonc serves as the Worker's assets. It returns that directory and the worker's.
func writeControllerTree() (tmp, worker string, err error) {
	tmp, err = os.MkdirTemp("", "agent-box-controller-")
	if err != nil {
		return "", "", err
	}
	worker = filepath.Join(tmp, "controller")
	page := filepath.Join(tmp, "internal", "dash", "static")
	err = copyFS(cfworker.FS, worker)
	if err == nil {
		err = copyFS(static.FS, page)
	}
	if err == nil {
		err = os.WriteFile(filepath.Join(page, "_headers"), static.Headers, 0o600)
	}
	if err != nil {
		os.RemoveAll(tmp)
		return "", "", err
	}
	return tmp, worker, nil
}

// keptBucket is wrangler.jsonc's bucket for the files cloud runs keep (#855).
const keptBucket = "agent-box-kept"

// dropKeptBucket takes the bucket, and the cron that empties it, out of the wrangler.jsonc at p:
// a deploy that names a bucket fails on an account without R2.
func dropKeptBucket(p string) error {
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	before, rest, ok := strings.Cut(string(b), `"r2_buckets"`)
	_, after, ok2 := strings.Cut(rest, `"migrations"`)
	if !ok || !ok2 {
		return fmt.Errorf("%s has no r2_buckets before its migrations", p)
	}
	return os.WriteFile(p, []byte(before+`"migrations"`+after), 0o600)
}

// copyFS copies an embedded tree into dst, making it if needed.
func copyFS(src fs.FS, dst string) error {
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	return fs.WalkDir(src, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == "." {
			return err
		}
		to := filepath.Join(dst, filepath.FromSlash(p))
		if d.IsDir() {
			return os.MkdirAll(to, 0o700)
		}
		data, err := fs.ReadFile(src, p)
		if err != nil {
			return err
		}
		return os.WriteFile(to, data, 0o600)
	})
}

func embeddedNames(src fs.FS) []string {
	var names []string
	_ = fs.WalkDir(src, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			names = append(names, path.Clean(p))
		}
		return nil
	})
	sort.Strings(names)
	return names
}

// writeSecretFile writes data readable only by this user, replacing any
// file that was there (and tightening its mode).
func writeSecretFile(p string, data []byte) error {
	return writeFileAtomic(p, data, 0o600)
}

// writeFileAtomic writes data beside p and renames it into place, so a
// failed write never leaves half a config.
func writeFileAtomic(p string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(p), ".tmp-*") // reconcile sweeps this name from the state folder
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, perm); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func indent(s, prefix string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n")
}
