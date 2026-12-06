package boxd

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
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

// Ports publishes one port of a box to the tailnet (docs/ports.md). For each
// box with jobrun.PortKey it listens on a loopback port, checks the owner as
// the dashboard does, and forwards to that port in that box; `tailscale serve`
// puts the loopback port on the tailnet with HTTPS.
type Ports struct {
	Owners []string
	// Config writes the port boxd gave a box onto it; Incus outside tests.
	Config interface {
		SetConfigIf(ctx context.Context, name string, decide func(Instance) map[string]string) (bool, error)
	}
	// Serve turns `tailscale serve` for a loopback port on or off; nil is TailscaleServe.
	Serve func(ctx context.Context, port int, on bool) error
	// Listen opens a loopback port; nil is net.Listen.
	Listen func(addr string) (net.Listener, error)
	// HostAddrs lists the host's own addresses; nil is net.InterfaceAddrs.
	HostAddrs func() ([]net.Addr, error)
	Logf      func(format string, args ...any)

	mu      sync.Mutex
	targets map[int]string       // public port -> the box's address and port, while it runs
	open    map[int]*http.Server // public port -> its loopback listener
	served  map[int]bool         // public ports `tailscale serve` has
	said    map[string]string    // what was last logged per box or port, so a failure is logged once
}

// BoxPort is the port a box asks to publish, or 0.
func BoxPort(config map[string]string) int {
	return portIn(config[jobrun.PortKey], 1, 65535)
}

// PublicPort is the tailnet port boxd gave a box that publishes one, or 0.
func PublicPort(config map[string]string) int {
	if BoxPort(config) == 0 {
		return 0
	}
	return portIn(config[jobrun.PublicPortKey], PublicPortMin, PublicPortMax)
}

func portIn(raw string, lo, hi int) int {
	n, err := strconv.Atoi(raw)
	if err != nil || n < lo || n > hi || strconv.Itoa(n) != raw {
		return 0
	}
	return n
}

// Sync brings the listeners in line with the boxes just read: it gives a
// public port to each box that asks for one, takes it from a box that stopped
// asking, and opens and closes the listeners. What fails is tried again on
// the next call.
func (p *Ports) Sync(ctx context.Context, ins []Instance) {
	ins = slices.Clone(ins)
	slices.SortFunc(ins, func(a, b Instance) int { return strings.Compare(a.Name, b.Name) })
	// The public port is the box's own to write, so two boxes can claim one:
	// the first by name keeps it and the other gets a new one.
	owner := map[int]string{}
	for _, in := range ins {
		if pub := PublicPort(in.Config); pub != 0 && owner[pub] == "" {
			owner[pub] = in.Name
		}
	}
	targets := map[int]string{}
	for _, in := range ins {
		want, pub := BoxPort(in.Config), PublicPort(in.Config)
		if want == 0 {
			if in.Config[jobrun.PublicPortKey] != "" {
				p.setPublic(ctx, in.Name, 0)
			}
			continue
		}
		if pub == 0 || owner[pub] != in.Name {
			pub = 0
			for n := PublicPortMin; n <= PublicPortMax; n++ {
				if owner[n] == "" {
					pub = n
					break
				}
			}
			if pub == 0 {
				p.say(in.Name, "boxd: ports: no public port left for %s (%d-%d are taken)", in.Name, PublicPortMin, PublicPortMax)
				continue
			}
			if !p.setPublic(ctx, in.Name, pub) {
				continue
			}
			owner[pub] = in.Name
		}
		targets[pub] = "" // published, though nothing answers while the box is down
		if in.Status == "Running" {
			if addr := p.boxAddr(in); addr != "" {
				targets[pub] = net.JoinHostPort(addr, strconv.Itoa(want))
			}
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.open == nil {
		p.open, p.served = map[int]*http.Server{}, map[int]bool{}
	}
	p.targets = targets
	for pub := range targets {
		if p.open[pub] == nil {
			ln, err := p.listen("127.0.0.1:" + strconv.Itoa(pub))
			if err != nil {
				p.say(strconv.Itoa(pub), "boxd: ports: %v", err)
				continue
			}
			srv := &http.Server{Handler: Owners(p.Owners, p.proxy(pub)), ReadHeaderTimeout: 10 * time.Second}
			p.open[pub] = srv
			go srv.Serve(ln)
		}
		if !p.served[pub] {
			if err := p.serve(ctx, pub, true); err != nil {
				p.say(strconv.Itoa(pub), "boxd: ports: tailscale serve on %d: %v", pub, err)
				continue
			}
			p.served[pub] = true
			p.say(strconv.Itoa(pub), "boxd: ports: %d is on the tailnet for %s", pub, owner[pub])
		}
	}
	for pub, srv := range p.open {
		if _, ok := targets[pub]; ok {
			continue
		}
		if p.served[pub] {
			if err := p.serve(ctx, pub, false); err != nil {
				p.say(strconv.Itoa(pub), "boxd: ports: tailscale serve off on %d: %v", pub, err)
				continue
			}
			delete(p.served, pub)
		}
		srv.Close()
		delete(p.open, pub)
		p.say(strconv.Itoa(pub), "boxd: ports: closed %d", pub)
	}
}

// setPublic writes the box's public port, or clears it for 0, unless the box
// changed what it asks for meanwhile.
func (p *Ports) setPublic(ctx context.Context, name string, pub int) bool {
	val := ""
	if pub != 0 {
		val = strconv.Itoa(pub)
	}
	_, err := p.Config.SetConfigIf(ctx, name, func(in Instance) map[string]string {
		if (BoxPort(in.Config) != 0) != (pub != 0) || in.Config[jobrun.PublicPortKey] == val {
			return nil
		}
		return map[string]string{jobrun.PublicPortKey: val}
	})
	if err != nil {
		p.say(name, "boxd: ports: %s: %v", name, err)
	}
	return err == nil
}

// boxAddr is the box's IPv4 address on the bridge. A box is root in its own
// network namespace and can add any address to its interface, the host's
// included (tried on the PC, 2026-12-06), so an address the host itself holds
// is refused: forwarding there would reach the host's own ports.
func (p *Ports) boxAddr(in Instance) string {
	if in.State == nil {
		return ""
	}
	hostAddrs := p.HostAddrs
	if hostAddrs == nil {
		hostAddrs = net.InterfaceAddrs
	}
	host, err := hostAddrs()
	if err != nil {
		return ""
	}
	for _, a := range in.State.Network["eth0"].Addresses {
		ip := net.ParseIP(a.Address)
		if a.Family != "inet" || a.Scope != "global" || ip == nil || ip.IsLoopback() {
			continue
		}
		if slices.ContainsFunc(host, func(h net.Addr) bool {
			n, ok := h.(*net.IPNet)
			return ok && n.IP.Equal(ip)
		}) {
			p.say(in.Name, "boxd: ports: %s claims the host's address %s; not forwarding", in.Name, ip)
			continue
		}
		return ip.String()
	}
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
		target := p.targets[pub]
		p.mu.Unlock()
		if target == "" {
			http.Error(w, "the box that publishes this port isn't running", http.StatusBadGateway)
			return
		}
		rp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), targetKey{}, target)))
	})
}

type targetKey struct{}

func (p *Ports) listen(addr string) (net.Listener, error) {
	if p.Listen != nil {
		return p.Listen(addr)
	}
	return net.Listen("tcp", addr)
}

func (p *Ports) serve(ctx context.Context, port int, on bool) error {
	if p.Serve != nil {
		return p.Serve(ctx, port, on)
	}
	return TailscaleServe(ctx, port, on)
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

// TailscaleServe is Ports.Serve outside tests: HTTPS on the node's tailnet
// name at port, forwarded to the same port on loopback. Tailnet only: never
// Funnel.
func TailscaleServe(ctx context.Context, port int, on bool) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	n := strconv.Itoa(port)
	args := []string{"serve", "--bg", "--https=" + n, "http://127.0.0.1:" + n}
	if !on {
		args = []string{"serve", "--https=" + n, "off"}
	}
	out, err := exec.CommandContext(ctx, "tailscale", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
