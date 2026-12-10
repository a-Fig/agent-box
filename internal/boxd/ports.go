package boxd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
)

// Published ports get a port each on the host's tailnet name, from this
// range: a port of its own is an origin of its own, so a page served from a
// box never shares the dashboard's (docs/ports.md).
const (
	PublicPortMin = 7800
	PublicPortMax = 7899
)

// bridge is the Incus network boxes are on (provision/default-profile.yaml).
const bridge = "incusbr0"

// Ports publishes one port of a box to the tailnet (docs/ports.md). For each
// box with jobrun.PortKey it listens on a loopback port, checks the owner as
// the dashboard does, and forwards to that port in that box; `tailscale serve`
// puts the loopback port on the tailnet with HTTPS.
//
// A box only says which of its ports it wants published. Which public port it
// gets is boxd's record, in File: were it a key on the box, a box could write
// itself another box's port and answer at its address.
type Ports struct {
	Owners []string
	// File keeps which box has which public port, so an address survives a
	// restart of boxd or the host.
	File string
	// Serve turns `tailscale serve` for a loopback port on or off; nil is TailscaleServe.
	Serve func(ctx context.Context, port int, kind serveKind, on bool) error
	// Served reads the configured serve ports and TCP destinations; nil is TailscaleServed.
	Served func(ctx context.Context) (serveStatus, error)
	// Listen opens a loopback port; nil is net.Listen.
	Listen func(addr string) (net.Listener, error)
	// BridgeAddrs lists the host's addresses on the boxes' bridge; nil reads incusbr0.
	BridgeAddrs func() ([]net.Addr, error)
	// HostAddrs lists addresses on all host interfaces; nil is net.InterfaceAddrs.
	HostAddrs func() ([]net.Addr, error)
	// LeasedAddr is the IPv4 address the bridge's DHCP server leased to a
	// MAC, or "" for none; nil reads leasesFile.
	LeasedAddr func(mac string) (string, error)
	Logf       func(format string, args ...any)

	mu     sync.Mutex
	routes map[int]*route     // public port -> where it forwards now
	live   map[string]applied // box -> what answers on the tailnet for it now

	// Only Sync's goroutine uses the rest.
	loaded  bool
	state   portState
	open    map[int]*http.Server // public port -> its loopback listener
	served  map[int]serveKind    // public ports `tailscale serve` has
	cleaned bool                 // the serve entries an earlier boxd left were read
	old     map[int]bool         // those entries, until each is turned off
	unsaved bool                 // the last write of File failed
	said    map[string]string    // what was last logged per box or port, so a failure is logged once
}

// portState is File.
type portState struct {
	// Last is the port given out last. The next one is the next free after
	// it, so a port a deleted box had isn't given to another box until the
	// range comes round: the owner's browser may still hold a service worker
	// from the page that was there.
	Last  int                  `json:"last"`
	Boxes map[string]portOwner `json:"boxes"`
}

type portOwner struct {
	Port int `json:"port"`
	// Created tells a box from a later one of its name, which gets a port of its own.
	Created time.Time `json:"created"`
}

// applied is a publication that took effect: pub answers on the tailnet and
// forwards to port in the box made at created.
type applied struct {
	pub, port int
	created   time.Time
}

// route is where a public port forwards. Its context ends when the route
// changes or goes, which closes the WebSockets through it.
type route struct {
	target string // the box's address and port; "" while the box is down
	ctx    context.Context
	cancel context.CancelFunc
}

// BoxPort is the port a box asks to publish, or 0.
func BoxPort(config map[string]string) int {
	raw := config[jobrun.PortKey]
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != raw {
		return 0
	}
	return n
}

// PublicPort is the tailnet port where port want of a box answers now, or 0
// until it does. For a box that asks for none (want 0) it is the port still
// open on the tailnet for it, until that is closed. A box made again under
// the name of one that published has none until it gets its own.
func (p *Ports) PublicPort(in Instance, want int) int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if a := p.live[in.Name]; a.created.Equal(in.CreatedAt) && (want == 0 || a.port == want) {
		return a.pub
	}
	return 0
}

// Run syncs every PollEvery with the boxes the watcher last read, until ctx
// ends. It has its own loop because a `tailscale serve` call can take
// seconds, which the watcher's polling shouldn't wait for.
func (p *Ports) Run(ctx context.Context, boxes func() (ins []Instance, ok bool)) {
	t := time.NewTicker(PollEvery)
	defer t.Stop()
	for {
		if ins, ok := boxes(); ok { // else the list is stale: leave the ports as they are
			p.Sync(ctx, ins)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Sync brings the published ports in line with the boxes just read: it gives
// a public port to each box that asks for one, frees the port of a box that
// stopped asking or is gone, and opens and closes the listeners. What fails
// is tried again on the next call.
func (p *Ports) Sync(ctx context.Context, ins []Instance) {
	if !p.loaded {
		p.load()
	}
	ins = slices.Clone(ins)
	slices.SortFunc(ins, func(a, b Instance) int { return strings.Compare(a.Name, b.Name) })

	// Who has which port.
	changed := p.unsaved
	var added []string
	last := p.state.Last
	asking := map[string]Instance{}
	// Incus lists a box without its config for a moment while it stops (seen
	// on the PC, 2026-12-06). That says nothing about what the box asks for:
	// its port stays its own, and answers 502 meanwhile.
	unread := map[string]bool{}
	for _, in := range ins {
		if in.Config == nil {
			unread[in.Name] = true
		} else if BoxPort(in.Config) != 0 {
			asking[in.Name] = in
		}
	}
	taken := map[int]bool{}
	for name, o := range p.state.Boxes {
		if in, ok := asking[name]; !unread[name] && (!ok || !in.CreatedAt.Equal(o.Created)) {
			delete(p.state.Boxes, name)
			changed = true
			continue
		}
		taken[o.Port] = true
	}
	for _, in := range ins {
		if _, has := p.state.Boxes[in.Name]; has || BoxPort(in.Config) == 0 {
			continue
		}
		pub := 0
		for i, n := 0, p.state.Last; i <= PublicPortMax-PublicPortMin; i++ {
			if n++; n > PublicPortMax || n < PublicPortMin {
				n = PublicPortMin
			}
			if !taken[n] {
				pub = n
				break
			}
		}
		if pub == 0 {
			p.say(in.Name, "boxd: ports: no public port left for %s (%d-%d are taken)", in.Name, PublicPortMin, PublicPortMax)
			continue
		}
		p.state.Boxes[in.Name] = portOwner{Port: pub, Created: in.CreatedAt}
		p.state.Last, taken[pub], changed = pub, true, true
		added = append(added, in.Name)
	}
	if changed {
		// A port is published only once the file has it: one given out but
		// not written could go to another box after a restart. A port taken
		// away stays taken away either way.
		if err := p.save(); err != nil {
			p.say("file", "boxd: ports: %v", err)
			for _, name := range added {
				delete(p.state.Boxes, name)
			}
			p.state.Last, p.unsaved = last, true
		} else {
			p.unsaved = false
			delete(p.said, "file")
		}
	}

	// Where each port forwards now. A route that changed or went is cut first,
	// before anything slower.
	boxOf, targets, want := map[int]string{}, map[int]string{}, map[int]applied{}
	for name, o := range p.state.Boxes {
		in := asking[name]
		boxOf[o.Port], targets[o.Port], want[o.Port] = name, "", applied{o.Port, BoxPort(in.Config), o.Created}
		if in.Status == "Running" {
			if addr := p.boxAddr(in); addr != "" {
				targets[o.Port] = net.JoinHostPort(addr, strconv.Itoa(BoxPort(in.Config)))
			}
		}
	}
	p.mu.Lock()
	if p.routes == nil {
		p.routes, p.live = map[int]*route{}, map[string]applied{}
	}
	for pub, r := range p.routes {
		if target, ok := targets[pub]; !ok || target != r.target {
			r.cancel()
			delete(p.routes, pub)
		}
	}
	for pub, target := range targets {
		if p.routes[pub] == nil {
			r := &route{target: target}
			r.ctx, r.cancel = context.WithCancel(context.Background())
			p.routes[pub] = r
		}
	}
	p.mu.Unlock()

	// The listeners and `tailscale serve`, outside the lock: requests go on meanwhile.
	if p.open == nil {
		p.open, p.served = map[int]*http.Server{}, map[int]serveKind{}
	}
	if !p.cleaned {
		// An entry outlives boxd. One for a port nothing publishes now would
		// hand whatever later listens there to the tailnet with no owner check.
		have, err := p.listServed(ctx)
		if err != nil {
			p.say("serve", "boxd: ports: tailscale serve status: %v", err)
			return // tailscaled isn't up yet: the next pass looks again
		}
		p.cleaned, p.old = true, map[int]bool{}
		// Every one in the range is turned off below, and those in use are
		// then written new: an old entry may forward somewhere else, or have
		// more handlers than the one boxd writes.
		for pub, kind := range have.ports {
			if pub >= PublicPortMin && pub <= PublicPortMax {
				p.served[pub], p.old[pub] = kind, true
			}
		}
	}
	for pub, kind := range p.served {
		if _, ok := targets[pub]; ok && !p.old[pub] {
			continue
		}
		err := p.serve(ctx, pub, kind, false)
		// An old web entry can have more than one handler. A failed
		// command can also have applied, so check what remains in either case.
		if p.old[pub] || err != nil {
			have, statusErr := p.listServed(ctx)
			switch remaining, present := have.ports[pub]; {
			case statusErr != nil:
				err = fmt.Errorf("checking serve status: %w", statusErr)
			case present:
				p.served[pub] = remaining
				if err == nil {
					err = errors.New("serve entry still present")
				}
			default:
				err = nil
			}
		}
		if err != nil {
			p.old[pub] = true
			p.say(strconv.Itoa(pub), "boxd: ports: waiting for serve entry on %d to close: %v", pub, err)
			continue
		}
		delete(p.served, pub)
		delete(p.old, pub)
		p.say(strconv.Itoa(pub), "boxd: ports: closed %d", pub)
	}
	for pub, srv := range p.open {
		if _, ok := targets[pub]; !ok || p.old[pub] {
			srv.Close()
			delete(p.open, pub)
		}
	}
	// A box's port counts as closed once its serve entry is off, not before.
	p.mu.Lock()
	for name, a := range p.live {
		if _, served := p.served[a.pub]; boxOf[a.pub] != name && !served {
			delete(p.live, name)
		}
	}
	p.mu.Unlock()
	for pub, name := range boxOf {
		if p.old[pub] {
			continue
		}
		if p.open[pub] == nil {
			// The public port of a TCP forward can differ from its destination.
			have, err := p.listServed(ctx)
			if err != nil {
				p.say(strconv.Itoa(pub), "boxd: ports: checking serve status for %d: %v", pub, err)
				continue
			}
			if kind, present := have.ports[pub]; present {
				p.served[pub], p.old[pub] = kind, true
				p.say(strconv.Itoa(pub), "boxd: ports: waiting for serve entry on %d to close", pub)
				continue
			}
			if have.tcpTargets[pub] {
				p.say(strconv.Itoa(pub), "boxd: ports: waiting for TCP forwarding to loopback port %d to close", pub)
				continue
			}
			ln, err := p.listen("127.0.0.1:" + strconv.Itoa(pub))
			if err != nil {
				p.say(strconv.Itoa(pub), "boxd: ports: %v", err)
				continue
			}
			srv := &http.Server{Handler: Owners(p.Owners, p.proxy(pub)), ReadHeaderTimeout: 10 * time.Second}
			p.open[pub] = srv
			go srv.Serve(ln)
		}
		if _, served := p.served[pub]; !served {
			if err := p.serve(ctx, pub, serveHTTPS, true); err != nil {
				p.say(strconv.Itoa(pub), "boxd: ports: tailscale serve on %d: %v", pub, err)
				continue
			}
			p.served[pub] = serveHTTPS
		}
		p.say(strconv.Itoa(pub), "boxd: ports: %d is on the tailnet for %s", pub, name)
		if !unread[name] {
			p.mu.Lock()
			p.live[name] = want[pub]
			p.mu.Unlock()
		}
	}
}

func (p *Ports) load() {
	p.loaded = true
	p.state = portState{Boxes: map[string]portOwner{}}
	b, err := os.ReadFile(p.File)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var s portState
	if err == nil {
		err = json.Unmarshal(b, &s)
	}
	if err != nil {
		// Starting empty gives boxes new ports, which changes their addresses; nothing unsafe.
		p.say("file", "boxd: ports: %s unreadable, starting empty: %v", p.File, err)
		return
	}
	p.state.Last = s.Last
	used := map[int]bool{}
	for name, o := range s.Boxes {
		if o.Port >= PublicPortMin && o.Port <= PublicPortMax && !used[o.Port] {
			p.state.Boxes[name], used[o.Port] = o, true
		}
	}
}

func (p *Ports) save() error {
	b, err := json.Marshal(p.state)
	if err != nil {
		return err
	}
	tmp := p.File + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p.File)
}

// leasesFile is where dnsmasq, which Incus runs for the bridge on the host,
// keeps its DHCP leases: one per line, "<expiry> <mac> <ip> <name> <client-id>".
var leasesFile = "/var/lib/incus/networks/" + bridge + "/dnsmasq.leases"

// leasedAddr reads leasesFile for mac's address. The last line for a MAC
// wins, as dnsmasq appends a renewal.
func leasedAddr(mac string) (string, error) {
	b, err := os.ReadFile(leasesFile)
	if err != nil {
		return "", err
	}
	addr := ""
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) >= 3 && strings.EqualFold(f[1], mac) {
			addr = f[2]
		}
	}
	return addr, nil
}

// boxAddr is the box's IPv4 address on the bridge: the one the bridge's DHCP
// server leased to the MAC Incus gave the box (volatile.eth0.hwaddr), both
// kept on the host (#527). The addresses in the box's state are its own
// report, and a box is root in its network namespace: it can add any address
// to its interface, the bridge gateway's or another box's included (tried on
// the PC, 2026-12-06), so a published port that followed the report could be
// answered by the wrong box. A box with no lease gets no forward.
//
// The leased address must still be inside the bridge's subnet and not the
// host's: forwarding anywhere else would reach what the host can and a box
// can't. This doesn't stop a box answering ARP for another box's address on
// the bridge; filtering that is #404's remaining part.
func (p *Ports) boxAddr(in Instance) string {
	mac := in.Config["volatile.eth0.hwaddr"]
	if mac == "" {
		p.say(in.Name, "boxd: ports: %s has no MAC on eth0; not forwarding", in.Name)
		return ""
	}
	lookup := p.LeasedAddr
	if lookup == nil {
		lookup = leasedAddr
	}
	leased, err := lookup(mac)
	if err != nil {
		p.say("leases", "boxd: ports: reading %s's DHCP leases: %v", bridge, err)
		return ""
	}
	if leased == "" {
		p.say(in.Name, "boxd: ports: %s has no DHCP lease on %s; not forwarding", in.Name, bridge)
		return ""
	}
	bridgeAddrs := p.BridgeAddrs
	if bridgeAddrs == nil {
		bridgeAddrs = func() ([]net.Addr, error) {
			ifc, err := net.InterfaceByName(bridge)
			if err != nil {
				return nil, err
			}
			return ifc.Addrs()
		}
	}
	nets, err := bridgeAddrs()
	if err != nil {
		p.say("bridge", "boxd: ports: %s: %v", bridge, err)
		return ""
	}
	hostAddrs := p.HostAddrs
	if hostAddrs == nil {
		hostAddrs = net.InterfaceAddrs
	}
	locals, err := hostAddrs()
	if err != nil {
		p.say("host-addrs", "boxd: ports: host addresses: %v", err)
		return ""
	}
	locals = append(slices.Clone(nets), locals...)
	ip := net.ParseIP(leased).To4()
	local := ip != nil && slices.ContainsFunc(locals, func(h net.Addr) bool {
		switch h := h.(type) {
		case *net.IPNet:
			return h.IP.Equal(ip)
		case *net.IPAddr:
			return h.IP.Equal(ip)
		}
		return false
	})
	if ip != nil && !local && slices.ContainsFunc(nets, func(h net.Addr) bool {
		n, ok := h.(*net.IPNet)
		return ok && n.Contains(ip)
	}) {
		return ip.String()
	}
	p.say(in.Name, "boxd: ports: %s's lease is %s, which isn't a box's address on %s; not forwarding there", in.Name, leased, bridge)
	return ""
}

// proxy forwards a request that passed the owner check to the box publishing
// pub. The box gets no tailnet identity and no word of the dashboard: every
// Tailscale-* header is dropped. Host is localhost:<port>, which dev servers
// that check it accept (GitHub Codespaces forwards the same way); the name
// the caller used is in X-Forwarded-Host.
func (p *Ports) proxy(pub int) http.Handler {
	rp := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			target := r.Out.Context().Value(targetKey{}).(string)
			r.SetURL(&url.URL{Scheme: "http", Host: target})
			r.SetXForwarded()
			r.Out.Header.Set("X-Forwarded-Proto", "https") // the caller's side is always tailscale serve's HTTPS
			_, port, _ := net.SplitHostPort(target)
			r.Out.Host = "localhost:" + port
			for name := range r.Out.Header {
				if strings.HasPrefix(name, "Tailscale-") {
					r.Out.Header.Del(name)
				}
			}
		},
		Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			MaxIdleConnsPerHost: 8,
			IdleConnTimeout:     time.Minute,
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, "the box isn't answering on its published port", http.StatusBadGateway)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		rt := p.routes[pub]
		p.mu.Unlock()
		if rt == nil || rt.target == "" {
			http.Error(w, "the box that publishes this port isn't running", http.StatusBadGateway)
			return
		}
		// The request ends with the route, a WebSocket through it included.
		ctx, cancel := context.WithCancel(context.WithValue(r.Context(), targetKey{}, rt.target))
		defer cancel()
		defer context.AfterFunc(rt.ctx, cancel)()
		rp.ServeHTTP(w, r.WithContext(ctx))
	})
}

type targetKey struct{}

func (p *Ports) listen(addr string) (net.Listener, error) {
	if p.Listen != nil {
		return p.Listen(addr)
	}
	return net.Listen("tcp", addr)
}

func (p *Ports) serve(ctx context.Context, port int, kind serveKind, on bool) error {
	if kind == "" {
		return errors.New("unmanaged serve entry")
	}
	if p.Serve != nil {
		return p.Serve(ctx, port, kind, on)
	}
	return TailscaleServe(ctx, port, kind, on)
}

func (p *Ports) listServed(ctx context.Context) (serveStatus, error) {
	if p.Served != nil {
		return p.Served(ctx)
	}
	return TailscaleServed(ctx)
}

// say logs a line once per key until the line changes.
func (p *Ports) say(key, format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if p.Logf == nil || p.said[key] == line {
		return
	}
	if p.said == nil {
		p.said = map[string]string{}
	}
	p.said[key] = line
	p.Logf("%s", line)
}

// serveTimeout bounds one tailscale command.
const serveTimeout = 10 * time.Second

// TailscaleServe is Ports.Serve outside tests: HTTPS on the node's tailnet
// name at port, forwarded to the same port on loopback. Tailnet only: never
// Funnel.
func TailscaleServe(ctx context.Context, port int, kind serveKind, on bool) error {
	ctx, cancel := context.WithTimeout(ctx, serveTimeout)
	defer cancel()
	n := strconv.Itoa(port)
	args := []string{"serve", "--bg", "--https=" + n, "http://127.0.0.1:" + n}
	if !on {
		args = []string{"serve", "--" + string(kind) + "=" + n, "off"}
	}
	out, err := exec.CommandContext(ctx, "tailscale", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// TailscaleServed reads `tailscale serve status --json`.
func TailscaleServed(ctx context.Context) (serveStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, serveTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tailscale", "serve", "status", "--json").Output()
	if err != nil {
		return serveStatus{}, err
	}
	return parseServeStatus(out)
}

type serveKind string

const (
	serveHTTPS serveKind = "https"
	serveHTTP  serveKind = "http"
	serveTCP   serveKind = "tcp"
	serveTLS   serveKind = "tls-terminated-tcp"
)

type serveStatus struct {
	ports      map[int]serveKind
	tcpTargets map[int]bool // loopback destination ports, independent of the public port
}

func parseServeStatus(out []byte) (serveStatus, error) {
	type tcpConfig struct {
		TCP map[int]struct {
			HTTPS, HTTP              bool
			TCPForward, TerminateTLS string
		}
	}
	type serveConfig struct {
		tcpConfig
		Services map[string]tcpConfig
	}
	var status struct {
		serveConfig
		Foreground map[string]serveConfig
	}
	if err := json.Unmarshal(out, &status); err != nil {
		return serveStatus{}, err
	}
	ports := make(map[int]serveKind, len(status.TCP))
	for port, h := range status.TCP {
		switch {
		case h.TCPForward != "" && h.TerminateTLS != "":
			ports[port] = serveTLS
		case h.TCPForward != "":
			ports[port] = serveTCP
		case h.HTTPS:
			ports[port] = serveHTTPS
		case h.HTTP:
			ports[port] = serveHTTP
		default:
			ports[port] = ""
		}
	}
	for _, fg := range status.Foreground {
		for port := range fg.TCP {
			ports[port] = "" // a background off command cannot remove a foreground entry
		}
	}
	targets := map[int]bool{}
	addTargets := func(cfg tcpConfig) {
		for _, h := range cfg.TCP {
			host, port, err := net.SplitHostPort(h.TCPForward)
			if err != nil {
				continue // web handlers and Unix socket forwards have no TCP destination
			}
			// A hostname may resolve to loopback. Only exclude IPs we know cannot.
			if ip := net.ParseIP(host); ip != nil && !ip.IsLoopback() && !ip.IsUnspecified() {
				continue
			}
			if n, err := strconv.Atoi(port); err == nil {
				targets[n] = true
			}
		}
	}
	addConfigTargets := func(cfg serveConfig) {
		addTargets(cfg.tcpConfig)
		for _, svc := range cfg.Services {
			addTargets(svc)
		}
	}
	addConfigTargets(status.serveConfig)
	for _, fg := range status.Foreground {
		addConfigTargets(fg)
	}
	return serveStatus{ports: ports, tcpTargets: targets}, nil
}
