package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/mode"
)

// sandboxKind is one sandbox service box can rent from: a kind in hosts.json, a box setup command
// and a kind on the Connections page. sandboxHost does the rest for all of them.
type sandboxKind struct {
	ID, Label string
	Endpoint  string
	// New is the service's provider; send is the HTTP client.
	New func(host fleetHost, headers map[string]string, send func(*http.Request) (*http.Response, error)) sandboxProvider
	// Header is what the service takes the API key in, given the key.
	Header func(key string) map[string]string
	// Key says where to make an API key, and what it must be allowed to do.
	Key string
	// Prices are the first lines of the cost text, and Hard the service's own spending limit.
	Prices []string
	Hard   string
	// Left is what stays in the account once the host is removed.
	Left string
}

var sandboxKinds = []sandboxKind{{
	ID: "daytona", Label: "Daytona", Endpoint: daytonaEndpoint, New: newDaytona,
	Header: func(key string) map[string]string { return map[string]string{"Authorization": "Bearer " + key} },
	Key:    "an API key from https://app.daytona.com/dashboard/keys that can read and write sandboxes and images, and delete them",
	Prices: []string{
		"Daytona bills by the second: about $0.27 an hour for box's medium size, at its list prices of 2026-12-24. A new account comes with free credit.",
		"It also stores box's image, for well under $1 a month.",
	},
	Hard: "Set a hard limit in Daytona too: a monthly budget on the key's project, in its dashboard. With automatic top-up off, an empty wallet stops new sandboxes as well.",
	Left: "Box's image (agent-box-...) is still in your Daytona account, and the API key still works: delete both at https://app.daytona.com.",
}, {
	ID: "e2b", Label: "E2B", Endpoint: e2bEndpoint, New: newE2B,
	Header: func(key string) map[string]string { return map[string]string{"X-API-Key": key} },
	Key:    "an API key from https://console.e2b.dev/?tab=keys",
	Prices: []string{
		"E2B bills by the second: about $0.27 an hour for box's medium size, at its list prices of 2026-12-24. A new account comes with $100 of credit, once.",
	},
	Hard: "Set a hard limit in E2B too: a monthly spending limit at https://console.e2b.dev/?tab=limits.",
	Left: "Box's templates (agent-box-...) are still in your E2B account, and the API key still works: delete both at https://console.e2b.dev.",
}}

func sandboxKindOf(id string) (sandboxKind, bool) {
	for _, k := range sandboxKinds {
		if k.ID == id {
			return k, true
		}
	}
	return sandboxKind{}, false
}

func sandboxKindIDs() []string {
	var ids []string
	for _, k := range sandboxKinds {
		ids = append(ids, k.ID)
	}
	return ids
}

// defaults are the settings of a host nobody has set up yet.
func (k sandboxKind) defaults() sandboxConfig {
	return (&sandboxHost{p: k.New(fleetHost{}, nil, nil)}).defaultConfig()
}

// costText is shown before anything is spent.
func (k sandboxKind) costText(limit, keep string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "box setup %s: what this costs\n", k.ID)
	line := func(s string) {
		for i, l := range wrapWords(s, 74) {
			b.WriteString([]string{"  - ", "    "}[min(i, 1)] + l + "\n")
		}
	}
	for _, p := range k.Prices {
		line(p)
	}
	line(fmt.Sprintf("box caps it at %s (--cap); at the cap it sends new runs to your other hosts and box status says \"cap reached\". The cap is box's own estimate, and it counts only the jobs this computer started: another computer set up with the same account has a cap of its own.", limit))
	if k.New(fleetHost{}, nil, nil).limits().KeepFree {
		line(fmt.Sprintf("Nothing runs between jobs. A sandbox is kept %s after its job (--keep) so box pull can copy from it, at no cost.", keep))
	} else {
		line(fmt.Sprintf("Nothing runs between jobs. A sandbox stays %s after its job (--keep) so box pull can copy from it, and that time is billed too.", keep))
	}
	line(fmt.Sprintf("If this computer goes offline during a job, the sandbox is billed until the job's time limit and up to about %d minutes more, or %d and --keep if that is longer.", int((sandboxGrace + sandboxUnseen).Minutes()), int(sandboxGrace.Minutes())))
	line(k.Hard)
	line(fmt.Sprintf("Each job copies the repo it runs in, uncommitted changes included, to %s's computers.", k.Label))
	return b.String()
}

func wrapWords(s string, width int) []string {
	var lines []string
	cur := ""
	for _, w := range strings.Fields(s) {
		if cur != "" && len(cur)+1+len(w) > width {
			lines, cur = append(lines, cur), ""
		}
		cur = strings.TrimSpace(cur + " " + w)
	}
	return append(lines, cur)
}

func (k sandboxKind) connKind() connKind {
	c, l := k.defaults(), k.New(fleetHost{}, nil, nil).limits()
	keepCost := " (billed)"
	if l.KeepFree {
		keepCost = " (free)"
	}
	fields := []connField{
		{Flag: "cap", Label: "Monthly cap (USD)", Type: "number", Default: fmt.Sprintf("%g", c.CapUSD), About: "At the cap, new runs go to your other hosts. It is box's estimate, and counts the jobs this computer started."},
		{Flag: "max-concurrent", Label: "Jobs at once", Type: "number", Default: fmt.Sprint(c.MaxConcurrent), About: fmt.Sprintf("Maximum concurrent jobs from this computer (1 to %d).", l.MaxSandboxes)},
		{Flag: "max-timeout", Label: "Longest run", Type: "duration", Default: shortDuration(time.Duration(c.MaxTimeoutSec) * time.Second), About: "Runs with a longer timeout go to another host or its queue."},
		{Flag: "keep", Label: "Kept after a job", Type: "duration", Default: shortDuration(time.Duration(c.KeepSec) * time.Second), About: "How long a finished sandbox is kept for box pull" + keepCost + "."},
	}
	return connKind{
		ID: k.ID, Label: k.Label, Removable: true, Connectable: true,
		Working: "Connecting… the first time, " + k.Label + " builds box's image, a few minutes",
		About:   "Metered overflow: jobs run in " + k.Label + " sandboxes when every owned host is busy, asleep, or in My PC.",
		Setup:   "box setup " + k.ID + " --token-in -",
		Removed: k.Left,
		Cost:    k.costText(fmt.Sprintf("$%.2f a month", c.CapUSD), (time.Duration(c.KeepSec) * time.Second).String()),
		Connect: append([]connField{
			{Flag: "name", Label: "Name", Type: "text", Default: k.ID, About: "Its name in hosts.json and on the dashboard."},
			{Flag: "api-key", Label: "API key", Type: "secret", About: strings.ToUpper(k.Key[:1]) + k.Key[1:] + ". Saved locally to a token file and never shown again."},
		}, fields...),
		Options: append(slices.Clone(fields),
			withAbout(priorityField, " Cloud hosts default to -2, so owned and overflow hosts go first."),
			connField{Flag: "paused", Label: "Paused", Type: "switch", About: "While paused, box starts no new jobs there; running jobs continue."},
		),
	}
}

func sandboxConnKinds() []connKind {
	var out []connKind
	for _, k := range sandboxKinds {
		out = append(out, k.connKind())
	}
	return out
}

type sandboxSetup struct {
	Name          string
	CapUSD        float64
	MaxConcurrent int
	MaxTimeout    time.Duration
	Keep          time.Duration
	TokenIn       string
	DryRun        bool
	Stdin         io.Reader
	Given         map[string]bool // the flags on the command line, by name
}

// setupSandbox is box setup <kind>. A new host starts from the defaults; one that is set up already
// keeps each setting no flag names, as setupModal does.
func (a *App) setupSandbox(ctx context.Context, k sandboxKind, o sandboxSetup) error {
	o.Name = strings.TrimSpace(o.Name)
	if !controller.ValidHostID(o.Name) {
		return errors.New("--name must be a-z, 0-9 and -, up to 40 characters")
	}
	if o.MaxTimeout%time.Second != 0 || o.Keep%time.Second != 0 {
		return errors.New("--max-timeout and --keep must be a whole number of seconds")
	}
	if o.TokenIn == "" {
		return fmt.Errorf("--token-in is required: a file holding %s, or - for stdin (never a flag value)", k.Key)
	}
	dir, err := agentBoxConfigDir()
	if err != nil {
		return err
	}
	tokenFile, hostsPath := filepath.Join(dir, o.Name+"-token.json"), filepath.Join(dir, "hosts.json")
	hosts, err := a.configuredHosts()
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(hosts, func(h fleetHost) bool { return h.Kind == k.ID && h.Name != o.Name }); i >= 0 {
		return fmt.Errorf("%s is your %s host already, and box can use one: --name %s updates it", hosts[i].Name, k.Label, hosts[i].Name)
	}
	_, rerun, err := cloudHostMode(hostsPath, a.Remote, a.Project, k.ID, o.Name)
	if err != nil {
		return err
	}
	before, after, err := mergeCloudHost(hostsPath, a.Remote, a.Project, k.ID, o.Name, k.Endpoint, tokenFile, cloudModeSandbox)
	if err != nil {
		return err
	}

	config := map[string]any{}
	d := k.defaults()
	set := func(name, key string, given, def any) {
		if o.Given[name] {
			config[key] = given
		} else if !rerun {
			config[key] = def
		}
	}
	set("cap", "capUSD", o.CapUSD, d.CapUSD)
	set("max-concurrent", "maxConcurrent", o.MaxConcurrent, d.MaxConcurrent)
	set("max-timeout", "maxTimeoutSec", int(o.MaxTimeout/time.Second), d.MaxTimeoutSec)
	set("keep", "keepSec", int(o.Keep/time.Second), d.KeepSec)
	configJSON, err := plainJSON(config, "")
	if err != nil {
		return err
	}

	costCap, costKeep := "the monthly cap it has now", "as long as it does now"
	if v, ok := config["capUSD"].(float64); ok {
		costCap = fmt.Sprintf("$%.2f a month", v)
	}
	if v, ok := config["keepSec"].(int); ok {
		costKeep = (time.Duration(v) * time.Second).String()
	}
	out := a.Out
	fmt.Fprintln(out, k.costText(costCap, costKeep))
	if rerun {
		fmt.Fprintf(out, "%s is set up already: it keeps every setting you gave no flag for.\n\n", o.Name)
	}
	if o.DryRun {
		source := o.TokenIn
		if source == "-" {
			source = "stdin"
		}
		fmt.Fprintln(out, "dry run: nothing below runs.")
		fmt.Fprintf(out, "1. read the API key from %s and ask %s whether it works\n", source, k.Label)
		fmt.Fprintf(out, "2. save the settings on this computer: %s\n", configJSON)
		fmt.Fprintf(out, "3. have %s build box's image, unless the account has it\n", k.Label)
		fmt.Fprintf(out, "4. write the key to %s (mode 0600)\n", tokenFile)
		fmt.Fprintf(out, "5. update %s:\n%s", hostsPath, lineDiff(before, after))
		fmt.Fprintf(out, "6. with a fleet manager, write %s's first notes if it has none (box hosts notes %s)\n", o.Name, o.Name)
		return nil
	}

	key, err := readAPIKey(o.TokenIn, o.Stdin)
	if err != nil {
		return err
	}
	headers := k.Header(key)
	do := a.HTTP
	if do == nil {
		do = cloudHTTPClient.Do
	}
	p := k.New(fleetHost{Name: o.Name, Kind: k.ID, Endpoint: k.Endpoint}, headers, do)
	if err := p.check(ctx); err != nil {
		if s := statusOf(err); s == http.StatusUnauthorized || s == http.StatusForbidden {
			return fmt.Errorf("%s refused the key (%d): it must be %s", k.Label, s, k.Key)
		}
		return fmt.Errorf("ask %s whether the key works: %w", k.Label, err)
	}
	h, err := newSandboxHost(o.Name, a.StateDir, p, a.Now)
	if err != nil {
		return err
	}
	applied, err := h.configure(ctx, bytes.NewReader(configJSON))
	if err != nil {
		return err
	}
	if !rerun { // the state of one removed before is still here, for its month's spend
		if err := h.update(ctx, func(st *sandboxState) error { st.Paused = false; return nil }); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "building box's image at %s, unless it is there (the first time takes a few minutes)\n", k.Label)
	built := map[string]bool{}
	for _, name := range p.limits().Sizes {
		sz, _ := mode.LookupSize(name)
		image, err := p.image(ctx, sz)
		if err != nil {
			return err
		}
		if !built[image] {
			built[image] = true
			fmt.Fprintln(out, "image:", image)
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(cloudTokenFile{Headers: headers}, "", "  ")
	if err != nil {
		return err
	}
	if err := writeSecretFile(tokenFile, append(raw, '\n')); err != nil {
		return err
	}
	fmt.Fprintln(out, "key:", tokenFile, "(0600)")
	fmt.Fprintf(out, "budget: $%.2f a month, %d at once, runs up to %s, sandboxes kept %s\n", applied.CapUSD, applied.MaxConcurrent,
		time.Duration(applied.MaxTimeoutSec)*time.Second, time.Duration(applied.KeepSec)*time.Second)
	// Read again: the image took minutes.
	if before, after, err = mergeCloudHost(hostsPath, a.Remote, a.Project, k.ID, o.Name, k.Endpoint, tokenFile, cloudModeSandbox); err != nil {
		return err
	}
	if err := writeFileAtomic(hostsPath, after, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s:\n%s", hostsPath, lineDiff(before, after))
	if _, err := a.configuredHosts(); err != nil {
		return fmt.Errorf("hosts.json no longer parses: %w", err)
	}
	if line := a.firstNotes(ctx, o.Name, cloudNotes(k.Label+" sandboxes"), cloudSpecs); line != "" {
		fmt.Fprintln(out, line)
	}
	fmt.Fprintf(out, "\nNext: %s\nbox status shows the host.\n", k.Hard)
	return nil
}

// readAPIKey reads a key on one line from a file, or from stdin ("-").
func readAPIKey(src string, stdin io.Reader) (string, error) {
	var raw []byte
	var err error
	if src != "-" {
		raw, err = os.ReadFile(src)
	} else if stdin == nil {
		return "", errors.New("--token-in -: no stdin")
	} else {
		raw, err = io.ReadAll(io.LimitReader(stdin, 64<<10))
	}
	if err != nil {
		return "", fmt.Errorf("read the key: %w", err)
	}
	key := strings.TrimSpace(string(raw))
	if key == "" {
		return "", errors.New("the key is empty")
	}
	if strings.ContainsAny(key, " \t\r\n{}:") {
		return "", errors.New("want the API key alone, on one line")
	}
	return key, nil
}
