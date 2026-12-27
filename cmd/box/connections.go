package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/mode"
	"github.com/a-Fig/agent-box/internal/update"
	"github.com/a-Fig/agent-box/internal/version"
)

// Connections (#410): everything box can run on, in one list, and how each is added, changed and
// removed. The CLI (box setup, box hosts set, box hosts remove) and the Connections page in box app
// run the same code: the page's forms are those commands' flags, and connectionsCall runs the
// commands with what the form holds. A new kind of host is one more entry in connKinds, plus its
// setup command; the page draws its forms from the entry.

// connKind is one kind of thing box can run on.
type connKind struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	About string `json:"about"`
	// Setup is how to add one from a terminal; Cost, what it costs, shown before connecting.
	Setup string `json:"setup"`
	Cost  string `json:"cost,omitempty"`
	// Connect is box setup's form, when the page can add one; Options is box hosts set's.
	Connect []connField `json:"connect,omitempty"`
	Options []connField `json:"options,omitempty"`
	// Removable says whether box hosts remove takes one off.
	Removable bool `json:"removable"`
	// Removed is what the page says stays behind when one is removed.
	Removed string `json:"removed,omitempty"`
	// Connectable says the page can run its setup, with the Connect fields (none for some kinds);
	// Once, that there is only ever one, so the page offers no Connect once it is there; Working,
	// what the page says while it connects.
	Connectable bool   `json:"connectable,omitempty"`
	Once        bool   `json:"once,omitempty"`
	Working     string `json:"working,omitempty"`
	// Slot names the one place several kinds can fill: the fleet has one manager, on Cloudflare
	// or on a host (#530). With one of them connected, the page offers no Connect for the others.
	Slot string `json:"slot,omitempty"`
}

// connField is one flag of a command, as a field of the page's form.
type connField struct {
	Flag  string `json:"flag"`
	Label string `json:"label"`
	About string `json:"about"`
	// Type is number, duration, choice, switch, text or secret. A secret is no flag: what the
	// secret fields hold goes to the command on stdin, one line each, in order.
	Type    string      `json:"type"`
	Choices [][2]string `json:"choices,omitempty"` // value, label
	Default string      `json:"default,omitempty"`
}

var (
	priorityField = connField{Flag: "priority", Label: "Priority", Type: "number", About: "Higher goes first. box picks among the highest-priority hosts with room before trying lower tiers."}
	roleField     = connField{Flag: "role", Label: "Role", Type: "choice", Default: "always-on", Choices: [][2]string{{"always-on", "Always on"}, {roleOverflow, "Overflow"}}, About: "Overflow hosts never take queued runs. Without an explicit priority, they default to -1 (after always-on hosts at 0, before cloud hosts at -2)."}
	wakeField     = connField{Flag: "wake", Label: "Waker URL", Type: "text", About: "An overflow host's waker daemon URL, so box sees it as asleep and wakes it on demand."}
	modalFields   = []connField{
		{Flag: "cap", Label: "Monthly cap (USD)", Type: "number", Default: "25", About: "At the cap, the runner turns new runs away to your other hosts. Modal Starter includes $30/month in compute credit."},
		{Flag: "mode", Label: "Mode", Type: "choice", Default: cloudModeFunction, Choices: [][2]string{{cloudModeFunction, "Function"}, {cloudModeSandbox, "Sandbox"}}, About: "Function bills Modal's 1x rate (no box pull). Sandbox bills ~3x for CPU and memory and keeps job files for box pull."},
		{Flag: "max-concurrent", Label: "Jobs at once", Type: "number", Default: "4", About: "Maximum concurrent jobs on the runner (1 to 100)."},
		{Flag: "max-timeout", Label: "Longest run", Type: "duration", Default: "1h", About: "Runs with a longer timeout go to another host or its queue (up to 24h, e.g. 30m or 2h)."},
		{Flag: "keep", Label: "Kept after a job", Type: "duration", Default: "5m", About: "In Sandbox mode, how long a finished sandbox stays up for box pull (billed at the sandbox rate)."},
	}
)

var connKinds = slices.Concat([]connKind{
	{
		ID: "pc", Label: "PC", Removable: true,
		About:   "An Incus host (Windows PC in WSL or Linux server) that runs boxes.",
		Setup:   "Set the host up with provision/ (docs/DESIGN.md), add it as an Incus remote, then add it to hosts.json.",
		Options: []connField{withAbout(priorityField, " A priority set in the host's boxd.json overrides this value."), roleField, wakeField},
	},
	{
		ID: hostKindModal, Label: "Modal", Removable: true, Connectable: true,
		Working: "Connecting… the first deploy builds the runner's image, a few minutes",
		About:   "Metered overflow: jobs run on Modal when every owned host is busy, asleep, or in My PC.",
		Setup:   "box setup modal --token-in -",
		Removed: "The runner stays deployed in your Modal workspace, where it costs nothing idle; the result says how to delete it.",
		Cost:    fmt.Sprintf(modalCostText, "$25.00 a month", 5*time.Minute),
		Connect: append([]connField{
			{Flag: "name", Label: "Name", Type: "text", Default: "modal", About: "Its name in hosts.json and on the dashboard."},
			{Flag: "token-id", Label: "Token ID", Type: "secret", About: "A proxy-auth token from Modal's dashboard (Settings, Proxy Auth Tokens). Saved locally to a token file and never shown again."},
			{Flag: "token-secret", Label: "Token secret", Type: "secret"},
		}, modalFields...),
		Options: append(append([]connField{}, modalFields...),
			withAbout(priorityField, " Cloud hosts default to -2, so owned and overflow hosts go first."),
			connField{Flag: "paused", Label: "Paused", Type: "switch", About: "A paused runner rejects new jobs; running jobs continue."},
		),
	},
}, sandboxConnKinds(), []connKind{
	{
		ID: "cloudflare", Label: "Fleet controller", Connectable: true, Once: true, Slot: managerSlot,
		About:   "A free Cloudflare Worker that keeps each host's last state, and serves this page from anywhere behind Cloudflare Access.",
		Setup:   "box setup cloudflare",
		Cost:    cloudflareCostText,
		Working: "Deploying the Worker with your wrangler login, about a minute",
	},
	{
		ID: "manager", Label: "Fleet controller on a host", Connectable: true, Once: true, Slot: managerSlot,
		About:   "One of your own hosts does the controller's job instead of Cloudflare: its boxd keeps each host's last state and the pause on cloud launches. Only your tailnet reaches it.",
		Setup:   "box setup manager --url https://<host>.<tailnet>.ts.net",
		Cost:    managerCostText,
		Working: "Writing this laptop's side",
		Connect: []connField{managerURLField},
	},
})

// managerSlot is the Slot of the kinds that can be the fleet's manager.
const managerSlot = "manager"

// managerURLField is box setup manager's --url. With hosts in hosts.json that can be the manager,
// the page gets it as a choice among them (managerKinds).
var managerURLField = connField{Flag: "url", Label: "Host", Type: "text", About: "The host's tailnet address, https://<host>.<tailnet>.ts.net. Choose one that is always on. Connect writes this laptop's side and then lists what to copy to each host."}

func withAbout(f connField, more string) connField {
	f.About += more
	return f
}

func connKindOf(id string) (connKind, bool) {
	i := slices.IndexFunc(connKinds, func(k connKind) bool { return k.ID == id })
	if i < 0 {
		return connKind{}, false
	}
	return connKinds[i], true
}

// hostKindID is a hosts.json kind as a connKind's ID: an Incus host has none.
func hostKindID(kind string) string {
	if kind == "" {
		return "pc"
	}
	return kind
}

// connection is one thing box runs on, as the page lists it.
type connection struct {
	Name string `json:"name"`
	// ID is a host's key in the fleet controller's tier list; the controller's own row has none.
	ID   string `json:"id,omitempty"`
	Kind string `json:"kind"`
	// State is ok, warn, down or asleep, and Line says it in words; checking, with no line, before
	// it is asked (connectionsAsConfigured).
	State string `json:"state"`
	Line  string `json:"line"`
	Where string `json:"where,omitempty"`
	// Values are the options' current values, by flag; a missing one is unknown.
	Values map[string]string `json:"values,omitempty"`
}

type connList struct {
	Kinds       []connKind   `json:"kinds"`
	Connections []connection `json:"connections"`
	// Order is the fleet controller's tier list (#539), absent when there is none, and Off the hosts
	// turned off there (#568), by ID.
	Order *orderInfo                    `json:"order,omitempty"`
	Off   map[string]controller.HostOff `json:"off,omitempty"`
	// Config is the folder hosts.json and controller.json are in, and Error what's wrong with them.
	Config string `json:"config"`
	Error  string `json:"error,omitempty"`
}

// connections lists the hosts in hosts.json (or the default host without it) and the fleet
// controller, each as it answers now. It answers when the slowest has, so the page asks for the
// parts instead (connectionsAsConfigured, probeConnection, fleetConnection) and draws each as it
// comes; a page from before those asks for this.
func (a *App) connections(ctx context.Context) connList {
	out := connList{Kinds: connKinds, Connections: []connection{}}
	out.Config, _ = agentBoxConfigDir()
	ordered := make(chan struct{})
	go func() { out.Order, out.Off = a.pageOrder(ctx); close(ordered) }()
	s, err := a.fleetStatus(ctx, "", true)
	<-ordered
	if err != nil {
		out.Error = err.Error()
		return out
	}
	hosts, _ := a.listedHosts()
	down := map[string]bool{}
	for _, row := range s.Hosts {
		// By name: hosts.json may have changed since the probes read it.
		if i := slices.IndexFunc(hosts, func(h fleetHost) bool { return h.Name == row.Name }); i >= 0 {
			out.Connections = append(out.Connections, hostConnection(hosts[i], row))
		}
		down[row.Name] = !row.Reachable
	}
	if c := a.controllerConnection(ctx, hosts, true); c != nil {
		out.Connections = append(out.Connections, *c)
	} else {
		// A host that didn't answer the probe above isn't asked again, and waited for again.
		out.Kinds = a.managerKinds(ctx, hosts, down)
	}
	return out
}

// listedHosts is the hosts in hosts.json, or the default host without it.
func (a *App) listedHosts() ([]fleetHost, error) {
	hosts, err := a.configuredHosts()
	if err == nil && len(hosts) == 0 {
		hosts = []fleetHost{{Name: a.Remote, Remote: a.Remote, Project: a.Project}}
	}
	return hosts, err
}

// connectionsAsConfigured is the list as this laptop's files have it, with nothing asked: every
// connection's state is checking, and the order is the copy box last read.
func (a *App) connectionsAsConfigured() connList {
	out := connList{Kinds: connKinds, Connections: []connection{}}
	out.Config, _ = agentBoxConfigDir()
	hosts, err := a.listedHosts()
	if err != nil {
		out.Error = err.Error()
		return out
	}
	for _, h := range hosts {
		c := connection{Name: h.Name, ID: notesID(h.Name, h.ControllerID), Kind: hostKindID(h.Kind), State: "checking"}
		c.Where, c.Values = hostOptions(h)
		c.Values["priority"] = strconv.Itoa(h.Priority)
		out.Connections = append(out.Connections, c)
	}
	if c := a.controllerConnection(context.Background(), hosts, false); c != nil {
		out.Connections = append(out.Connections, *c)
		if o, ok := a.readFleetOrderCache(); ok {
			out.Order, out.Off = orderOf(controller.Priorities{Hosts: o.Hosts}), o.Off
			out.Order.Cached = true
		}
	}
	return out
}

// probeConnection is one host of the list as it answers now. Nothing else waits for it, so it has
// as long as a cloud runner's cold start may take, where a fleet probe gives up sooner.
func (a *App) probeConnection(ctx context.Context, name string) (connection, error) {
	hosts, err := a.listedHosts()
	if err != nil {
		return connection{}, err
	}
	i := slices.IndexFunc(hosts, func(h fleetHost) bool { return h.Name == name })
	if i < 0 {
		return connection{}, unknownHost(name, hosts)
	}
	timeout := fleetProbeTimeout
	if hosts[i].Kind != "" {
		timeout = cloudProbeTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	row, _ := a.probeHost(ctx, hosts[i], "", true, func(string) {})
	return hostConnection(hosts[i], row), nil
}

// fleetConnection is what the page shows of the fleet controller, asked now: its own row, the
// order and the hosts off, or, with none, the kinds with the owner's hosts to choose from.
type fleetConnection struct {
	Controller *connection                   `json:"controller,omitempty"`
	Order      *orderInfo                    `json:"order,omitempty"`
	Off        map[string]controller.HostOff `json:"off,omitempty"`
	Kinds      []connKind                    `json:"kinds"`
}

func (a *App) fleetConnection(ctx context.Context) (fleetConnection, error) {
	hosts, err := a.listedHosts()
	if err != nil {
		return fleetConnection{}, err
	}
	out := fleetConnection{Kinds: connKinds}
	var wg sync.WaitGroup
	wg.Go(func() { out.Order, out.Off = a.pageOrder(ctx) })
	if out.Controller = a.controllerConnection(ctx, hosts, true); out.Controller == nil {
		out.Kinds = a.managerKinds(ctx, hosts, nil)
	}
	wg.Wait()
	return out, nil
}

// hostOptions is where a host is, and its options as hosts.json has them; a cloud runner has the
// rest of its own.
func hostOptions(h fleetHost) (where string, values map[string]string) {
	if h.Kind != "" {
		mode := h.Mode
		if mode == "" {
			mode = cloudModeFunction
		}
		return h.Endpoint, map[string]string{"mode": mode}
	}
	role := "always-on"
	if h.Role == roleOverflow {
		role = roleOverflow
	}
	return h.Remote + "/" + h.Project, map[string]string{"role": role, "wake": h.Wake}
}

// hostConnection is a host as its probe found it.
func hostConnection(h fleetHost, row fleetHostStatus) connection {
	c := connection{Name: h.Name, ID: notesID(h.Name, h.ControllerID), Kind: hostKindID(h.Kind)}
	c.Where, c.Values = hostOptions(h)
	c.Values["priority"] = strconv.Itoa(row.Priority)
	switch {
	case row.Asleep:
		c.State, c.Line = "asleep", "Asleep · runtime "+row.Runtime
		if row.RuntimeReason != "" {
			c.Line += ": " + row.RuntimeReason
		}
		if m := row.Machine; m != nil {
			if size := m.Largest(); size != "" {
				c.Line += " · room for a " + size + " box"
			} else {
				c.Line += " · no room: " + m.NoRoom()
			}
		}
	case !row.Reachable || row.Error != "":
		c.State, c.Line = "down", "Not answering"
		if row.Error != "" {
			c.Line += ": " + row.Error
		}
	case row.Kind == "":
		c.State, c.Line = "ok", strings.TrimSpace(row.Mode+" · "+row.Room)
	default:
		c.State, c.Line = "ok", fmt.Sprintf("%d of %d running", row.Running, row.MaxConcurrent)
		if b := row.Budget; b != nil && b.CapUSD > 0 {
			c.Line += fmt.Sprintf(" · ~$%.2f of $%.2f this month", b.SpentUSD+b.RunningUSD, b.CapUSD)
			if b.SpentUSD+b.RunningUSD >= b.CapUSD {
				c.State, c.Line = "warn", c.Line+", cap reached"
			}
		}
		if row.Paused {
			c.State, c.Line = "warn", "Paused · "+c.Line
		}
		c.Values["cap"] = ""
		if b := row.Budget; b != nil {
			c.Values["cap"] = strconv.FormatFloat(b.CapUSD, 'f', -1, 64)
		}
		c.Values["max-concurrent"] = strconv.Itoa(row.MaxConcurrent)
		if row.maxTimeout > 0 {
			c.Values["max-timeout"] = shortDuration(row.maxTimeout)
		}
		c.Values["paused"] = strconv.FormatBool(row.Paused)
	}
	return c
}

// controllerConnection is the fleet controller's row, nil when there is none. Without ask it is
// only what controller.json says.
func (a *App) controllerConnection(ctx context.Context, hosts []fleetHost, ask bool) *connection {
	cfg, _, cfgErr := configuredController()
	if cfgErr != nil {
		c := connection{Name: "controller", Kind: "cloudflare", State: "down", Line: cfgErr.Error()}
		// Which kind it is still shows from the URL, when that much can be read.
		if dir, err := agentBoxConfigDir(); err == nil {
			if u, _, _ := readControllerMove(filepath.Join(dir, "controller.json")); u != "" && workerURLRe.FindString(u) == "" {
				c.Kind = "manager"
			}
		}
		return &c
	}
	if cfg == nil {
		return nil
	}
	// Where the manager is now (#530): Cloudflare, or one of the owner's hosts by name.
	c := connection{Name: "controller", Kind: "cloudflare", Where: cfg.URL, State: "ok"}
	where := "On Cloudflare"
	if workerURLRe.FindString(cfg.URL) == "" {
		c.Kind, where = "manager", "On "+managerHostName(cfg.URL, hosts)+"'s boxd"
	}
	if !ask {
		c.State = "checking"
		return &c
	}
	if cl, err := a.configuredControllerClient(); err != nil || cl == nil {
		c.State, c.Line = "down", fmt.Sprint(err)
	} else if u, err := cl.Usage(ctx); err != nil {
		c.State, c.Line = "down", where+" · not answering: "+firstLine(err.Error())
	} else {
		c.Line = where + " · " + strings.TrimPrefix(formatControllerUsage(u), "controller: ")
	}
	if cfg.PreviousURL != "" && c.State == "ok" {
		c.State, c.Line = "warn", where+" · moved from "+cfg.PreviousURL+": cloud launches are stopped until box setup carry has run"
	}
	return &c
}

// managerHostName is the host in hosts.json whose boxd answers at base, or base's own name.
func managerHostName(base string, hosts []fleetHost) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	for _, h := range hosts {
		if hu, err := url.Parse(h.DashboardURL); err == nil && h.DashboardURL != "" && strings.EqualFold(hu.Hostname(), u.Hostname()) {
			return h.Name
		}
	}
	return u.Hostname()
}

// managerKinds is connKinds with the hosts the owner already has offered as the manager (#530):
// the host kind's url field becomes a choice among them, and its cost text ends with what box
// setup manager would say of each, so a host that sleeps is named before anything is written.
// Each is asked once, as the command asks, unless it is in down: a host that just failed to
// answer gets the command's "couldn't ask" line without a second wait. Without such a host the
// field stays a URL to type.
func (a *App) managerKinds(ctx context.Context, hosts []fleetHost, down map[string]bool) []connKind {
	kinds := slices.Clone(connKinds)
	i := slices.IndexFunc(kinds, func(k connKind) bool { return k.ID == "manager" })
	type candidate struct {
		name, url, line string
		warn            bool
	}
	var cands []candidate
	for _, h := range hosts {
		// What box setup manager takes: the host's tailscale serve address, with no port or path.
		u, err := url.Parse(strings.TrimRight(strings.TrimSpace(h.DashboardURL), "/"))
		if h.Kind != "" || err != nil || u.Scheme != "https" || u.Port() != "" || u.Path != "" || !controller.ValidControllerURL(u.String()) {
			continue
		}
		cands = append(cands, candidate{name: h.Name, url: u.String()})
	}
	if i < 0 || len(cands) == 0 {
		return kinds
	}
	var wg sync.WaitGroup
	for n := range cands {
		wg.Go(func() {
			ask := ctx
			if down[cands[n].name] {
				// Cancelled before it starts: what hosts.json says of the host still counts.
				var cancel context.CancelFunc
				ask, cancel = context.WithCancel(ctx)
				cancel()
			}
			cands[n].line, cands[n].warn = a.managerKind(ask, cands[n].url, false)
		})
	}
	wg.Wait()
	f := managerURLField
	f.Type, f.About = "choice", "The hosts in hosts.json that have a tailnet address. Connect writes this laptop's side and then lists what to copy to each host."
	cost := strings.TrimRight(managerCostText, "\n") + "\nYour hosts:\n"
	for _, c := range cands {
		label := c.name
		if c.warn {
			label += " (sleeps)"
		} else if f.Default == "" {
			f.Default = c.url
		}
		f.Choices = append(f.Choices, [2]string{c.url, label})
		cost += "  - " + c.name + ": " + c.line + "\n"
	}
	if f.Default == "" {
		f.Default = cands[0].url
	}
	kinds[i].Connect, kinds[i].Cost = []connField{f}, cost
	return kinds
}

// runHosts is box hosts set and box hosts remove.
func runHosts(ctx context.Context, a *App, args []string) int {
	fs := flag.NewFlagSet("box hosts "+args[0], flag.ContinueOnError)
	fs.SetOutput(a.Err)
	fs.Usage = func() { fmt.Fprint(a.Err, commandUsage("hosts")) }
	var c hostChange
	var err error
	switch args[0] {
	case "set":
		priority := fs.Int("priority", 0, "")
		capUSD := fs.Float64("cap", 0, "")
		spent := fs.Float64("spent", 0, "")
		maxConcurrent := fs.Int("max-concurrent", 0, "")
		maxTimeout := fs.Duration("max-timeout", 0, "")
		keep := fs.Duration("keep", 0, "")
		mode := fs.String("mode", "", "")
		paused := fs.Bool("paused", false, "")
		role := fs.String("role", "", "")
		wakeURL := fs.String("wake", "", "")
		off := fs.Bool("off", false, "")
		queueWait := fs.Duration("queue-wait", 0, "")
		if err := parseInterspersed(fs, args[1:]); err != nil || fs.NArg() != 1 {
			return badUsage(fs, err)
		}
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "priority":
				c.Priority = priority
			case "cap":
				c.Cap = capUSD
			case "spent":
				c.Spent = spent
			case "max-concurrent":
				c.MaxConcurrent = maxConcurrent
			case "max-timeout":
				c.MaxTimeout = maxTimeout
			case "keep":
				c.Keep = keep
			case "mode":
				c.Mode = mode
			case "paused":
				c.Paused = paused
			case "role":
				c.Role = role
			case "wake":
				c.Wake = wakeURL
			case "off":
				c.Off = off
			case "queue-wait":
				c.QueueWait = queueWait
			}
		})
		err = a.changeHost(ctx, fs.Arg(0), c)
	case "remove":
		if err := parseInterspersed(fs, args[1:]); err != nil || fs.NArg() != 1 {
			return badUsage(fs, err)
		}
		err = a.removeHost(fs.Arg(0))
	}
	if err != nil {
		fmt.Fprintln(a.Err, "box:", err)
		return 1
	}
	return 0
}

// hostChange is box hosts set: each field set is a flag given.
type hostChange struct {
	Priority      *int
	Cap           *float64
	Spent         *float64 // what the provider says this month has cost (#838)
	MaxConcurrent *int
	MaxTimeout    *time.Duration
	Keep          *time.Duration
	Mode          *string
	Paused        *bool
	Role          *string
	Wake          *string        // "" takes the waker out
	Off           *bool          // for every laptop, on the fleet manager (#567)
	QueueWait     *time.Duration // likewise (#886)
}

// changeHost changes a host's options. hosts.json's part is checked first, then a cloud runner
// takes its limits and pause, and only then is hosts.json written, so a change either refuses
// leaves hosts.json as it was. (A pause that fails after the limits were taken leaves those.)
func (a *App) changeHost(ctx context.Context, name string, c hostChange) error {
	hosts, err := a.configuredHosts()
	if err != nil {
		return err
	}
	if len(hosts) == 0 {
		hosts = []fleetHost{{Name: a.Remote, Remote: a.Remote, Project: a.Project}}
	}
	i := slices.IndexFunc(hosts, func(h fleetHost) bool { return h.Name == name })
	if i < 0 {
		return unknownHost(name, hosts)
	}
	host := hosts[i]
	runner := map[string]any{}
	if c.Cap != nil {
		runner["capUSD"] = *c.Cap
	}
	if c.MaxConcurrent != nil {
		runner["maxConcurrent"] = *c.MaxConcurrent
	}
	if c.MaxTimeout != nil {
		if *c.MaxTimeout%time.Second != 0 {
			return errors.New("--max-timeout must be a whole number of seconds")
		}
		runner["maxTimeoutSec"] = int(*c.MaxTimeout / time.Second)
	}
	if c.Keep != nil {
		if *c.Keep%time.Second != 0 {
			return errors.New("--keep must be a whole number of seconds")
		}
		runner["keepSec"] = int(*c.Keep / time.Second)
	}
	if c.Mode != nil {
		if *c.Mode != cloudModeFunction && *c.Mode != cloudModeSandbox {
			return fmt.Errorf("--mode must be %s or %s", cloudModeFunction, cloudModeSandbox)
		}
		runner["mode"] = *c.Mode
	}
	if host.Kind == "" && (len(runner) > 0 || c.Paused != nil || c.Spent != nil) {
		return fmt.Errorf("%s is a PC: only --off, --priority, --queue-wait, --role and --wake apply to it", name)
	}
	if c.Role != nil && *c.Role != roleOverflow && *c.Role != "always-on" {
		return fmt.Errorf("--role must be %s or always-on", roleOverflow)
	}
	if c.Role != nil && host.Kind != "" {
		return fmt.Errorf("%s is a cloud runner: --role applies to a PC", name)
	}
	if c.Wake != nil {
		*c.Wake = strings.TrimSpace(*c.Wake)
		overflow := host.overflow()
		if c.Role != nil {
			overflow = *c.Role == roleOverflow
		}
		switch {
		case host.Kind != "":
			return fmt.Errorf("%s is a cloud runner: --wake applies to a PC", name)
		case *c.Wake != "" && !overflow:
			return fmt.Errorf("%s is always-on: --wake applies to an overflow host (--role overflow)", name)
		case *c.Wake != "" && !controller.ValidControllerURL(*c.Wake):
			return errors.New("--wake must be an https:// URL (or http:// on loopback) without credentials, query or fragment")
		}
	}
	if c.Spent != nil {
		if !(*c.Spent >= 0 && *c.Spent <= controller.MaxCapUSD) {
			return errors.New("--spent must be the dollars spent this month")
		}
		ch, err := a.newCloudHost(host)
		if err != nil {
			return err
		}
		cand, p := ch.probeStatus(ctx)
		if !cand.Reachable || cand.Error != "" {
			return fmt.Errorf("%s didn't say what it has counted, so nothing was changed: %s", name, cand.Error)
		}
		if ch.count(ctx, &cand, &p, ""); cand.Unavailable == spendUnknown {
			return fmt.Errorf("%s: nothing was changed: %s", name, spendUnknown)
		}
		adj, err := spentAdjust(p, *c.Spent)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		runner["spentAdjust"] = adj
	}
	if len(runner) == 0 && c.Paused == nil && c.Priority == nil && c.Role == nil && c.Wake == nil && c.Off == nil && c.QueueWait == nil {
		return errors.New("nothing to change: give --off, --priority, --queue-wait, --role or --wake, or a cloud host's --cap, --spent, --mode, --max-concurrent, --max-timeout, --keep or --paused")
	}
	saveLimits, err := a.planLimits(ctx, host, runner)
	if err != nil {
		return err
	}
	saveQueueWait := func(context.Context) error { return nil }
	if c.QueueWait != nil {
		if saveQueueWait, err = a.planQueueWait(host, *c.QueueWait); err != nil {
			return err
		}
	}
	write := func() error { return nil }
	saveOff := func(context.Context) error { return nil }
	if c.Off != nil {
		save, err := a.planHostOff(host, *c.Off)
		if err != nil {
			return err
		}
		saveOff = func(ctx context.Context) error { _, err := save(ctx); return err }
	}
	var saveOrder func() error // the manager keeps the order when there is one (#539)
	if c.Priority != nil {
		if saveOrder, err = a.planPriority(ctx, host, *c.Priority); err != nil {
			return err
		}
		if saveOrder != nil {
			c.Priority = nil
		}
	}
	if c.Priority != nil || c.Mode != nil || c.Role != nil || c.Wake != nil {
		if write, err = a.planHosts(func(hosts []map[string]json.RawMessage) ([]map[string]json.RawMessage, error) {
			h := hosts[slices.IndexFunc(hosts, func(h map[string]json.RawMessage) bool { return rawName(h) == name })]
			if c.Priority != nil {
				h["priority"], _ = plainJSON(*c.Priority, "")
			}
			if c.Mode != nil {
				h["mode"], _ = plainJSON(*c.Mode, "")
			}
			if c.Role != nil {
				if *c.Role == roleOverflow {
					h["role"], _ = plainJSON(roleOverflow, "")
				} else {
					delete(h, "role") // always-on is the default
					delete(h, "wake") // and has no waker
				}
			}
			if c.Wake != nil {
				if *c.Wake != "" {
					h["wake"], _ = plainJSON(*c.Wake, "")
				} else {
					delete(h, "wake")
				}
			}
			return hosts, nil
		}); err != nil {
			return err
		}
	}
	if host.Kind != "" && (len(runner) > 0 || c.Paused != nil) {
		ch, err := a.newCloudHost(host)
		if err != nil {
			return err
		}
		if len(runner) > 0 {
			var applied sandboxConfig
			if err := ch.doJSON(ctx, http.MethodPut, "/v1/config", runner, &applied); err != nil {
				return fmt.Errorf("the runner refused the change: %w", err)
			}
			fmt.Fprintf(a.Out, "%s: $%.2f a month, %d at once, runs up to %s, %s mode", name, applied.CapUSD, applied.MaxConcurrent, shortDuration(time.Duration(applied.MaxTimeoutSec)*time.Second), applied.Mode)
			if applied.Mode == cloudModeSandbox {
				fmt.Fprintf(a.Out, ", sandboxes kept %s", shortDuration(time.Duration(applied.KeepSec)*time.Second))
			}
			if c.Spent != nil {
				fmt.Fprintf(a.Out, ", $%.2f spent this month", *c.Spent)
			}
			fmt.Fprintln(a.Out)
			if err := saveLimits(ctx); err != nil {
				return err
			}
		}
		if c.Paused != nil {
			if err := ch.pause(ctx, *c.Paused); err != nil {
				return err
			}
			if *c.Paused {
				fmt.Fprintf(a.Out, "paused %s: it takes no new jobs\n", name)
			} else {
				fmt.Fprintf(a.Out, "resumed %s\n", name)
			}
		}
	}
	if err := write(); err != nil {
		return err
	}
	if saveOrder != nil {
		if err := saveOrder(); err != nil {
			return err
		}
	}
	if err := saveQueueWait(ctx); err != nil {
		return err
	}
	return saveOff(ctx)
}

// removeHost takes a host out of hosts.json, and says what is left of it elsewhere.
func (a *App) removeHost(name string) error {
	hosts, err := a.configuredHosts()
	if same := (*sameHostError)(nil); errors.As(err, &same) {
		hosts = same.hosts
	} else if err != nil {
		return err
	}
	if len(hosts) == 0 {
		if name == a.Remote {
			return fmt.Errorf("%s is the only host: without hosts.json box uses the %s remote alone", name, a.Remote)
		}
		hosts = []fleetHost{{Name: a.Remote}}
	}
	i := slices.IndexFunc(hosts, func(h fleetHost) bool { return h.Name == name })
	if i < 0 {
		return unknownHost(name, hosts)
	}
	if len(hosts) == 1 {
		return fmt.Errorf("%s is the only host in hosts.json: add another before removing it", name)
	}
	host := hosts[i]
	if err := a.editHosts(func(raw []map[string]json.RawMessage) ([]map[string]json.RawMessage, error) {
		return slices.DeleteFunc(raw, func(h map[string]json.RawMessage) bool { return rawName(h) == name }), nil
	}); err != nil {
		return err
	}
	tag, _ := jobHostTag(host)
	twin := slices.IndexFunc(hosts, func(h fleetHost) bool { t, _ := jobHostTag(h); return h.Name != name && t == tag })
	if twin >= 0 {
		fmt.Fprintf(a.Out, "removed %s: it was the same host as %s, which stays\n", name, hosts[twin].Name)
		// Either token can be the one that works, so neither file is deleted.
		if host.Kind != "" {
			fmt.Fprintf(a.Out, "%s uses the token file %s\n", hosts[twin].Name, hosts[twin].TokenFile)
			if host.TokenFile != hosts[twin].TokenFile {
				fmt.Fprintf(a.Out, "%s's token file is kept: %s\n", name, host.TokenFile)
			}
		}
		return nil
	}
	fmt.Fprintf(a.Out, "removed %s: box sends it no more jobs\n", name)
	// The token file goes with the host when box setup made it and no other host uses it.
	dir, _ := agentBoxConfigDir()
	shared := slices.ContainsFunc(hosts, func(h fleetHost) bool { return h.Name != name && h.TokenFile == host.TokenFile })
	if filepath.Dir(host.TokenFile) == dir && !shared {
		if err := os.Remove(host.TokenFile); err == nil {
			fmt.Fprintln(a.Out, "deleted its token file", host.TokenFile)
		}
	}
	if host.Kind == "" {
		fmt.Fprintf(a.Out, "Its boxes and boxd are untouched, and so is the Incus remote %s (incus remote remove %s removes it).\n", host.Remote, host.Remote)
		return nil
	}
	if k, ok := sandboxKindOf(host.Kind); ok {
		fmt.Fprintf(a.Out, "A job still running there goes on until its time limit; box can't stop it now. %s\n", k.Left)
		return nil
	}
	fmt.Fprintf(a.Out, "The runner is still deployed in your Modal workspace, as %s. Idle it costs nothing (it keeps no warm containers); jobs already running on it go on. To delete it: modal app stop %s\n", modalAppName, modalAppName)
	return nil
}

// modalAppName is the runner's app on Modal (APP_NAME in provision/modal/agent_box_runner.py).
const modalAppName = "agent-box-runner"

func unknownHost(name string, hosts []fleetHost) error {
	names := make([]string, len(hosts))
	for i, h := range hosts {
		names[i] = h.Name
	}
	return fmt.Errorf("no host named %q (hosts: %s)", name, strings.Join(names, ", "))
}

func rawName(h map[string]json.RawMessage) string {
	var n string
	_ = json.Unmarshal(h["name"], &n)
	return strings.TrimSpace(n)
}

// editHosts rewrites hosts.json with edit (planHosts, then its write).
func (a *App) editHosts(edit func([]map[string]json.RawMessage) ([]map[string]json.RawMessage, error)) error {
	write, err := a.planHosts(edit)
	if err != nil {
		return err
	}
	return write()
}

// planHosts makes hosts.json's new text with edit, keeping every other field and key as it was,
// and checks that it parses; write puts it in place. Without hosts.json, box used the default
// remote alone, so edit starts from that host.
func (a *App) planHosts(edit func([]map[string]json.RawMessage) ([]map[string]json.RawMessage, error)) (write func() error, err error) {
	dir, err := agentBoxConfigDir()
	if err != nil {
		return nil, err
	}
	p := filepath.Join(dir, "hosts.json")
	before, top, hosts, err := readHostsFile(p, a.Remote, a.Project)
	if err != nil {
		return nil, err
	}
	count := len(hosts)
	if hosts, err = edit(hosts); err != nil {
		return nil, err
	}
	after, err := hostsFileBytes(top, hosts)
	if err != nil {
		return nil, err
	}
	// Taking out one of several duplicates helps, even when another is left.
	var same *sameHostError
	if err := a.checkHosts(p, after); err != nil && !(errors.As(err, &same) && len(hosts) < count) {
		return nil, err
	}
	return func() error {
		if err := writeFileAtomic(p, after, 0o644); err != nil {
			return err
		}
		fmt.Fprintf(a.Out, "%s:\n%s", p, lineDiff(before, after))
		return nil
	}, nil
}

// checkHosts reads data as the hosts.json at p from a copy beside it, so that a change that breaks
// hosts.json is refused before it lands.
func (a *App) checkHosts(p string, data []byte) error {
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := writeFileAtomic(p+".new", data, 0o644); err != nil {
		return err
	}
	defer os.Remove(p + ".new")
	_, err := a.readHosts(p+".new", dir)
	return err
}

// readHostsFile reads hosts.json as raw fields, so a rewrite keeps the ones box doesn't know.
// Without hosts, box used the default remote alone, so that host comes first.
func readHostsFile(p, remote, project string) (before []byte, top map[string]json.RawMessage, hosts []map[string]json.RawMessage, err error) {
	before, err = os.ReadFile(p)
	if err != nil && !os.IsNotExist(err) {
		return nil, nil, nil, err
	}
	top = map[string]json.RawMessage{}
	if len(bytes.TrimSpace(before)) > 0 {
		if err := json.Unmarshal(before, &top); err != nil {
			return nil, nil, nil, fmt.Errorf("parse %s: %w", p, err)
		}
	}
	if raw, ok := top["hosts"]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &hosts); err != nil {
			return nil, nil, nil, fmt.Errorf("parse %s hosts: %w", p, err)
		}
	}
	if len(hosts) == 0 && remote != "" {
		h := map[string]json.RawMessage{}
		h["name"], _ = plainJSON(remote, "")
		h["remote"], _ = plainJSON(remote, "")
		h["project"], _ = plainJSON(project, "")
		hosts = append(hosts, h)
	}
	return before, top, hosts, nil
}

func hostsFileBytes(top map[string]json.RawMessage, hosts []map[string]json.RawMessage) ([]byte, error) {
	var err error
	if top["hosts"], err = plainJSON(hosts, ""); err != nil {
		return nil, err
	}
	return plainJSON(top, "  ")
}

// connResult is what the page is told after it ran a command: whether it worked, what went wrong
// in a line, and everything the command said.
type connResult struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	Log   string `json:"log"`
	Name  string `json:"name,omitempty"` // the box New box made
}

// connectionsCall is what the Connections page calls in box app's window (internal/desktop binds
// it as window.boxConnections): op is hosts, probe, fleet, list, add, set, remove, stop or resume,
// arg its JSON. hosts, probe and fleet are the list in parts, for a page that draws each as it comes. add,
// set and remove run box setup and box hosts with the form's values as flags, and stop and resume
// run box cloud on a cloud host, one at a time. self, update, channel and rollback are Settings'
// row for this laptop's box (#465). notes and notes-save are a host page's notes (#499), and order
// saves the fleet's tier list (#539), off turns a host off or on there (#568), and limits sets a
// cloud host's (#564).
func (a *App) connectionsCall(ctx context.Context) func(op, arg string) (any, error) {
	var mu sync.Mutex
	var giving sync.Mutex // op limits, giving a runner its limits
	// The running box is found once: on Linux os.Executable follows the rename an update makes, so
	// asking again after one would find box.old and update that.
	var exe string
	if u, err := makeUpdater(a, io.Discard); err == nil {
		exe = u.Exe
	}
	updaterFor := func(out io.Writer) (*updater, error) {
		u, err := makeUpdater(a, out)
		if err == nil && exe != "" {
			u.Exe = exe
		}
		return u, err
	}
	return func(op, arg string) (any, error) {
		var req struct {
			Kind    string                `json:"kind"`
			Name    string                `json:"name"`
			Values  map[string]string     `json:"values"`
			Secrets map[string]string     `json:"secrets"`
			Hosts   map[string]int        `json:"hosts"` // op order: the whole tier list
			ID      string                `json:"id"`    // op off
			Off     *bool                 `json:"off"`
			Limits  controller.HostLimits `json:"limits"` // op limits, with id
		}
		if arg != "" {
			if err := json.Unmarshal([]byte(arg), &req); err != nil {
				return nil, fmt.Errorf("bad request: %w", err)
			}
		}
		switch op {
		case "list":
			return a.connections(ctx), nil
		case "hosts":
			return a.connectionsAsConfigured(), nil
		case "probe":
			return a.probeConnection(ctx, req.Name)
		case "fleet":
			return a.fleetConnection(ctx)
		case "self":
			return selfInfo(ctx, updaterFor)
		case "update", "channel", "rollback":
			// Settings' row for this laptop's box (#465): box update, --channel and --rollback.
			// Outside the mutex: update.lock keeps updates apart, and a download shouldn't hold
			// Connections' changes.
			var log bytes.Buffer
			cctx, cancel := context.WithTimeout(ctx, selfUpdateTimeout)
			defer cancel()
			if err := selfUpdate(cctx, updaterFor, &log, op, req.Values["channel"]); err != nil {
				return connResult{Log: strings.TrimSpace(log.String()), Error: err.Error()}, nil
			}
			return connResult{OK: true, Log: strings.TrimSpace(log.String())}, nil
		case "notes", "notes-save":
			// A host's page (#499): its notes, read and saved with this laptop's client token,
			// as box hosts notes does, so the page can edit them where its own server can't.
			return a.notesCall(ctx, op, arg)
		case "order":
			// The tier list, replaced (#539). It touches no file here but the cached copy.
			if req.Hosts == nil {
				return nil, errors.New("order needs hosts")
			}
			return a.saveOrder(ctx, req.Hosts)
		case "off":
			// A host turned off or on, by its ID on the manager (#568): one this laptop doesn't
			// have can be turned on again too.
			if req.ID == "" || req.Off == nil {
				return nil, errors.New("off needs id and off")
			}
			app := *a
			app.Out = io.Discard
			save, err := app.planHostOff(fleetHost{Name: req.ID, ControllerID: req.ID}, *req.Off)
			if err != nil {
				return nil, err
			}
			return save(ctx)
		case "limits":
			// A cloud host's limits, by its ID on the manager as for off (#564).
			if req.ID == "" {
				return nil, errors.New("limits needs id")
			}
			return a.limitsCall(ctx, &giving, req.ID, req.Limits)
		case "agents":
			c, err := a.JoinConfig(io.Discard)
			if err != nil {
				return nil, err
			}
			return joinStatus(c), nil
		case "new", "service":
			// Boxes' New box (#462) and its Service (#463). Outside the mutex: a launch touches
			// no hosts.json or setup state, and box already handles launches at the same time.
			return a.newBoxCall(ctx, op, req.Name, req.Values), nil
		}
		mu.Lock()
		defer mu.Unlock()
		var log, errs bytes.Buffer
		app := *a
		app.Out, app.Err, app.Warn = &log, io.MultiWriter(&log, &errs), func(string) {}
		var code int
		switch op {
		case "add":
			k, ok := connKindOf(req.Kind)
			if !ok || !k.Connectable {
				return nil, fmt.Errorf("%q can't be connected from the page", req.Kind)
			}
			if k.Once {
				// box setup cloudflare again makes new tokens, which every host would have to copy,
				// and a move to another manager has steps on every host (docs/cloud.md, "Moving
				// the manager"): both stay a terminal's job.
				cfg, _, err := configuredController()
				switch {
				case err != nil && k.ID == "manager":
					return nil, fmt.Errorf("controller.json can't be used (%v); mend it or remove it, then connect again", err)
				case err != nil:
					return nil, fmt.Errorf("controller.json can't be used (%v); box setup %s in a terminal sets the %s up again, with new tokens", err, k.ID, strings.ToLower(k.Label))
				case cfg != nil && k.ID == "manager":
					return nil, fmt.Errorf("a fleet controller is connected already, at %s; box setup manager in a terminal moves it to a host, then box setup carry", cfg.URL)
				case cfg != nil && workerURLRe.FindString(cfg.URL) == "":
					return nil, fmt.Errorf("a fleet controller is connected already, at %s; box setup %s in a terminal moves it to Cloudflare", cfg.URL, k.ID)
				case cfg != nil:
					return nil, fmt.Errorf("the %s is connected already; box setup %s in a terminal sets it up again, with new tokens", strings.ToLower(k.Label), k.ID)
				}
			}
			args, stdin, secrets := []string{k.ID}, "", false
			for _, f := range k.Connect {
				if f.Type == "secret" {
					stdin += strings.TrimSpace(req.Secrets[f.Flag]) + "\n"
					secrets = true
				} else if v := strings.TrimSpace(req.Values[f.Flag]); v != "" && (f.Type != "choice" || v != f.Default) {
					// The page fills a choice's default in by itself. It is the command's default too,
					// and naming it would change a runner that is set up already.
					args = append(args, "--"+f.Flag+"="+v)
				}
			}
			if secrets {
				args = append(args, "--token-in", "-")
			}
			// A stalled download or deploy would otherwise hold the spinner, and every other change,
			// until the window closes; ten minutes covers Modal's first image build.
			actx, cancel := context.WithTimeout(ctx, connectTimeout)
			code = runSetup(actx, &app, args, strings.NewReader(stdin))
			cancel()
		case "set":
			k, ok := connKindOf(req.Kind)
			if !ok {
				return nil, fmt.Errorf("unknown kind %q", req.Kind)
			}
			args := []string{"set", req.Name}
			for _, f := range k.Options {
				// An emptied text field is sent, as the way to take its value out.
				if v, ok := req.Values[f.Flag]; ok && (strings.TrimSpace(v) != "" || f.Type == "text") {
					args = append(args, "--"+f.Flag+"="+strings.TrimSpace(v))
				}
			}
			if v := req.Values["spent"]; v != "" { // the host's page has it, not the form here
				args = append(args, "--spent="+v)
			}
			if code = runHosts(ctx, &app, args); code == 0 && k.ID != "pc" {
				cctx, cancel := context.WithTimeout(ctx, cloudControlTimeout)
				a.reprobeCloud(cctx, req.Name) // a cloud host's page shows what the runner has now
				cancel()
			}
		case "remove":
			code = runHosts(ctx, &app, []string{"remove", req.Name})
		case "join", "leave":
			// The Agents section (#466): box join, or box join --leave, for every agent it finds.
			c, err := a.JoinConfig(app.Out)
			if err == nil {
				jctx, cancel := context.WithTimeout(ctx, joinTimeout)
				err = join(jctx, c, op == "leave")
				cancel()
			}
			if err != nil {
				// join gathers one error per agent; each is part of the answer.
				return connResult{Log: strings.TrimSpace(log.String()), Error: strings.ReplaceAll(err.Error(), "\n", "; ")}, nil
			}
		case "stop", "resume":
			// A cloud host's page (#459): box cloud stop or resume, then a fresh probe, so the page
			// shows the runner paused and its jobs gone without waiting for an agent's next run.
			// box cloud takes no host as the only cloud host; the page always names one.
			if req.Name == "" {
				return nil, errors.New("name the cloud host")
			}
			// The runner's client has no timeout of its own, and a window has no Ctrl-C.
			cctx, cancel := context.WithTimeout(ctx, cloudControlTimeout)
			defer cancel()
			fs := flag.NewFlagSet("box cloud", flag.ContinueOnError)
			fs.SetOutput(app.Err)
			if code = runCloud(cctx, &app, fs, []string{op, "--host", req.Name}); code == 0 {
				a.reprobeCloud(cctx, req.Name)
			}
		default:
			return nil, fmt.Errorf("unknown op %q", op)
		}
		res := connResult{OK: code == 0, Log: strings.TrimSpace(log.String())}
		if !res.OK {
			res.Error = lastBoxError(errs.String())
		}
		return res, nil
	}
}

// joinTimeout bounds a join or leave from the page: a few claude and codex mcp calls.
const joinTimeout = 2 * time.Minute

// newBoxTimeout bounds box new or box service add from the page: a launch, its retries and any
// room it makes, and a service's start.
const newBoxTimeout = 5 * time.Minute

// newBoxCall is box new (op new) or box service add (op service) with the dialog's values: the
// same App methods, so the same checks, reclaim and refusals, with each refusal put as a person
// reads it. Name is the box made.
func (a *App) newBoxCall(ctx context.Context, op, name string, v map[string]string) connResult {
	var log bytes.Buffer
	app := *a
	app.Out, app.Err, app.Warn = &log, &log, func(string) {}
	val := func(k string) string { return strings.TrimSpace(v[k]) }
	res := func(err error) connResult {
		r := connResult{OK: err == nil, Log: strings.TrimSpace(log.String()), Name: name}
		if err != nil {
			r.Error = app.launchRefusal(ctx, err, val("size"))
		}
		return r
	}
	why, err := checkReason(val("reason"), false, "the reason")
	if err != nil {
		return res(err)
	}
	ctx, cancel := context.WithTimeout(ctx, newBoxTimeout)
	defer cancel()
	if op == "new" {
		ttl := idleTTL
		if s := val("ttl"); s != "" {
			if ttl, err = time.ParseDuration(s); err != nil || ttl <= 0 {
				return res(fmt.Errorf("%q isn't a time to keep it, like 2h", s))
			}
		}
		name, err = app.New(ctx, name, ttl, val("size"), why)
		return res(err)
	}
	port := 0
	if s := val("port"); s != "" {
		if port, err = strconv.Atoi(s); err != nil || port < 1 || port > 65535 {
			return res(errors.New("a port is a number from 1 to 65535"))
		}
	}
	switch {
	case name == "":
		return res(errors.New("a service box needs a name"))
	case val("command") == "":
		return res(errors.New("a service box needs a command to run"))
	}
	// One argument: a shell string, as box service add -- "cmd" runs it.
	return res(app.ServiceAdd(ctx, name, val("size"), why, port, []string{val("command")}))
}

// launchRefusal is err as the page says it: a launch box refused (no room, the GPU, My PC) in
// plain words, anything else as box said it.
func (a *App) launchRefusal(ctx context.Context, err error, size string) string {
	var room *errNoRoom
	var busy *errGPUBusy
	var my errMyPC
	switch {
	case errors.As(err, &room):
		s := "No room on the PC for a " + room.size + " box now"
		switch room.resource {
		case "instances":
			s = "No room on the PC for another box now (it has as many as it allows)"
		case "", "unknown":
		default:
			s += " (" + room.resource + " limit)"
		}
		sz, ok := mode.LookupSize(size)
		if ok {
			if d := a.capacityHint(ctx, sz, "", launchLimits(err)); d != nil && d.SmallerSize != "" {
				return s + "; a " + d.SmallerSize + " one fits."
			}
		}
		if ok && sz.Name != mode.Sizes[0].Name && room.resource != "instances" {
			return s + ". Try again when a box ends, or pick a smaller size."
		}
		return s + ". Try again when a box ends."
	case errors.As(err, &busy):
		return "The GPU is in use (" + busy.holder + "). Try again when one ends."
	case errors.Is(err, errNoGPU{}):
		return "This PC has no GPU for boxes."
	case errors.As(err, &my):
		return "The PC is in My PC mode, so no box starts until its owner switches to Shared or Full."
	case isConflict(err):
		return "A box with that name already exists: pick another, or delete it on Boxes first."
	}
	// box service add's way back out is a CLI command; the page's is Delete.
	return strings.ReplaceAll(err.Error(), "unless you box rm it first", "unless you delete it on Boxes first")
}

// cloudControlTimeout bounds a stop or resume from the page, its probe after included.
const cloudControlTimeout = 45 * time.Second

// reprobeCloud probes the cloud host called name and reports what it said to boxd, as box does
// each time it probes one. A best effort: a host that can't be read is left as last reported.
func (a *App) reprobeCloud(ctx context.Context, name string) {
	hosts, err := a.configuredHosts()
	if err != nil {
		return
	}
	host, err := resolveCloudHost(hosts, name)
	if err != nil {
		return
	}
	host = a.withLimits(ctx, host)
	ch, err := a.newCloudHost(host)
	if err != nil {
		return
	}
	if cand, p := ch.probeWithLimits(ctx); cand.Reachable && cand.Error == "" {
		a.reportCloudUsage(ctx, host, p)
	}
}

// connectTimeout bounds Connect on the Connections page (box setup run for it).
const connectTimeout = 10 * time.Minute

// selfUpdateTimeout bounds an update from the page: a download, its check, and the swap.
const selfUpdateTimeout = 5 * time.Minute

// makeUpdater is newUpdater; tests put a fake in its place.
var makeUpdater = newUpdater

// selfState is what Settings shows of this laptop's box (#465): the build on disk, its update
// channel, the latest release its last check found and when, and whether box.old is there to
// roll back to. It reads update.json and asks GitHub nothing. Skip is the release a rollback left
// behind, which the hourly check passes over; NoUpdate, that AGENT_BOX_NO_UPDATE is set where box
// app runs, as it most likely is for box mcp too. Running is the build this process runs, which
// is older than Version once an update installs while box app is open.
type selfState struct {
	Version  string    `json:"version"` // "" for a dev build
	Running  string    `json:"running,omitempty"`
	Channel  string    `json:"channel"`
	Latest   string    `json:"latest,omitempty"`
	Checked  time.Time `json:"checked,omitzero"`
	Skip     string    `json:"skip,omitempty"`
	Rollback bool      `json:"rollback"`
	NoUpdate bool      `json:"noUpdate,omitempty"`
}

func selfInfo(ctx context.Context, updaterFor func(io.Writer) (*updater, error)) (selfState, error) {
	u, err := updaterFor(io.Discard)
	if err != nil {
		return selfState{}, err
	}
	s := u.readStamp()
	st := selfState{Version: u.installed(ctx), Running: version.Tag, Channel: s.Channel, Checked: s.Checked, Skip: s.Skip,
		NoUpdate: update.EnvOff(os.Getenv(update.NoUpdateEnv))}
	// A channel change clears Checked and keeps the last channel's Latest, which this one may not
	// install.
	if !s.Checked.IsZero() {
		st.Latest = s.Latest
	}
	if st.Channel == "" && u.Host != nil {
		// On a host, unset is the host's channel (#553); unread, the row says stable as before.
		if ch, _, err := u.Host(ctx); err == nil {
			st.Channel = update.Channel(ch)
		}
	}
	if st.Channel == "" {
		st.Channel = "stable"
	}
	if _, err := os.Stat(u.oldPath()); err == nil {
		st.Rollback = true
	}
	return st, nil
}

// selfUpdate is box update (op update), box update --channel (channel) or box update --rollback
// (rollback), saying what it did on out.
func selfUpdate(ctx context.Context, updaterFor func(io.Writer) (*updater, error), out io.Writer, op, channel string) error {
	u, err := updaterFor(out)
	if err != nil {
		return err
	}
	switch op {
	case "channel":
		if err := u.SetChannel(channel); err != nil {
			return err
		}
		// Then a check now, as box update --channel does. The channel is set either way, so a
		// failed check is said, not returned as a failed change.
		if u.installed(ctx) == "" {
			return nil
		}
		if err := u.checkNow(ctx); err != nil {
			fmt.Fprintf(out, "box: the channel is set; checking for a release failed: %v\n", err)
		}
		return nil
	case "rollback":
		return u.Rollback(ctx)
	}
	return u.Update(ctx, "")
}

// shortDuration is d as a person types it: 1h rather than 1h0m0s.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// lastBoxError is a flag's error when the command refused its flags (and then printed its usage),
// or else the last "box: " line it wrote, without the prefix.
func lastBoxError(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for _, l := range lines {
		for _, p := range []string{"invalid value", "invalid boolean", "flag provided but not defined", "flag needs an argument"} {
			if strings.HasPrefix(l, p) {
				return l
			}
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if rest, ok := strings.CutPrefix(lines[i], "box: "); ok {
			return rest
		}
	}
	if s = strings.TrimSpace(s); s != "" {
		return lines[len(lines)-1]
	}
	return "That didn't work."
}
