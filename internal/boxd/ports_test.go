package boxd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
)

func portBox(name, status, addr, port string) Instance {
	in := Instance{Name: name, Status: status, CreatedAt: t0, Config: map[string]string{}}
	if port != "" {
		in.Config[jobrun.PortKey] = port
	}
	if addr != "" {
		json.Unmarshal([]byte(`{"network":{"eth0":{"addresses":[`+
			`{"family":"inet6","address":"fe80::1","scope":"link"},`+
			`{"family":"inet","address":"`+addr+`","scope":"global"}]}}}`), &in.State)
	}
	return in
}

// portRig is a Ports whose tailscale is a set of served ports.
type portRig struct {
	*Ports
	served   map[int]bool
	forwards map[int]bool // where TCP forwards go
	calls    []string
	serveErr error
}

func testPorts(t *testing.T, file string) *portRig {
	r := &portRig{served: map[int]bool{}}
	r.Ports = &Ports{
		Owners: []string{"owner@example.com"},
		File:   file,
		Logf:   t.Logf,
		Serve: func(_ context.Context, port int, on bool) error {
			if r.serveErr != nil {
				return r.serveErr
			}
			r.calls = append(r.calls, fmt.Sprintf("%d %v", port, on))
			if on {
				r.served[port] = true
				return nil
			}
			if !r.served[port] {
				return errors.New("no matching handler")
			}
			delete(r.served, port)
			return nil
		},
		Served: func(context.Context) (serveStatus, error) {
			return serveStatus{maps.Clone(r.served), r.forwards}, r.serveErr
		},
		Listen: func(string) (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") },
		BridgeAddrs: func() ([]net.Addr, error) {
			return []net.Addr{&net.IPNet{IP: net.ParseIP("10.22.127.1"), Mask: net.CIDRMask(24, 32)}}, nil
		},
		HostAddrs: func() ([]net.Addr, error) { return nil, nil },
	}
	t.Cleanup(func() {
		for _, srv := range r.open {
			srv.Close()
		}
	})
	return r
}

func (r *portRig) took() string {
	slices.Sort(r.calls)
	s := strings.Join(r.calls, ", ")
	r.calls = nil
	return s
}

func (r *portRig) targets() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var s []string
	for pub, rt := range r.routes {
		s = append(s, fmt.Sprintf("%d>%s", pub, rt.target))
	}
	slices.Sort(s)
	return strings.Join(s, " ")
}

func TestPortsSyncGivesEachPublishedBoxAPortOfItsOwn(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ports.json")
	r := testPorts(t, file)
	r.served[443], r.served[7850] = true, true // the dashboard, and an entry an earlier boxd left
	ctx := context.Background()
	boxes := []Instance{
		portBox("a", "Running", "10.22.127.5", "8080"),
		portBox("b", "Stopped", "", "3000"),
		portBox("c", "Running", "10.22.127.7", ""),
		portBox("d", "Frozen", "10.22.127.8", "9000"),
		portBox("e", "Running", "10.22.127.1", "7766"), // added the bridge gateway's address to its interface
		portBox("f", "Running", "192.168.1.1", "80"),   // and one that isn't on the bridge at all
		portBox("g", "Running", "10.22.127.9", "port"),
	}
	// A box can't choose its public port: this key means nothing.
	boxes[0].Config["user.box.public-port"] = "443"
	r.Sync(ctx, boxes)

	if got := r.targets(); got != "7800>10.22.127.5:8080 7801> 7802> 7803> 7804>" {
		t.Fatalf("routes: %s", got)
	}
	if got := r.took(); got != "7800 true, 7801 true, 7802 true, 7803 true, 7804 true, 7850 false" {
		t.Fatalf("tailscale serve calls: %s", got)
	}
	if r.PublicPort(Instance{Name: "a", CreatedAt: t0}, 8080) != 7800 || r.PublicPort(Instance{Name: "d", CreatedAt: t0}, 9000) != 7802 || r.PublicPort(Instance{Name: "c", CreatedAt: t0}, 0) != 0 || r.PublicPort(Instance{Name: "g", CreatedAt: t0}, 0) != 0 || r.PublicPort(Instance{Name: "a", CreatedAt: t0}, 80) != 0 {
		t.Fatalf("public ports: a %d, d %d, c %d, g %d", r.PublicPort(Instance{Name: "a", CreatedAt: t0}, 8080), r.PublicPort(Instance{Name: "d", CreatedAt: t0}, 9000), r.PublicPort(Instance{Name: "c", CreatedAt: t0}, 0), r.PublicPort(Instance{Name: "g", CreatedAt: t0}, 0))
	}

	// Nothing changed: a second pass calls tailscale for nothing.
	r.Sync(ctx, boxes)
	if got := r.took(); got != "" {
		t.Fatalf("second pass called tailscale serve: %s", got)
	}

	// An earlier-sorting box starts publishing: the others keep their ports.
	// a stops publishing, and b is deleted and made again under its name.
	delete(boxes[0].Config, jobrun.PortKey)
	boxes[1].CreatedAt = t0.Add(time.Hour)
	boxes = append(boxes, portBox("0early", "Running", "10.22.127.20", "5000"))
	r.Sync(ctx, boxes)
	if got := r.targets(); got != "7802> 7803> 7804> 7805>10.22.127.20:5000 7806>" {
		t.Fatalf("routes after the changes: %s", got)
	}
	if got := r.took(); got != "7800 false, 7801 false, 7805 true, 7806 true" {
		t.Fatalf("tailscale serve calls after the changes: %s", got)
	}
	if r.PublicPort(Instance{Name: "b", CreatedAt: t0}, 3000) != 0 { // the b that was deleted
		t.Fatal("the old b still has a port")
	}
	if r.PublicPort(Instance{Name: "a", CreatedAt: t0}, 0) != 0 || r.PublicPort(Instance{Name: "b", CreatedAt: t0.Add(time.Hour)}, 3000) != 7806 || len(r.open) != 5 {
		t.Fatalf("a %d, b %d, %d listeners", r.PublicPort(Instance{Name: "a", CreatedAt: t0}, 0), r.PublicPort(Instance{Name: "b", CreatedAt: t0.Add(time.Hour)}, 3000), len(r.open))
	}

	// A new boxd reads the file: the same boxes answer at the same ports, and
	// the entry of a box that went meanwhile is turned off.
	again := testPorts(t, file)
	again.served = map[int]bool{443: true, 7802: true, 7803: true, 7804: true, 7805: true, 7806: true}
	again.serveErr = errors.New("tailscaled isn't up")
	again.Sync(ctx, boxes[:7]) // 0early is gone
	if again.PublicPort(Instance{Name: "d", CreatedAt: t0}, 9000) != 0 || len(again.open) != 0 {
		t.Fatalf("before tailscaled is up: d %d, %d listeners", again.PublicPort(Instance{Name: "d", CreatedAt: t0}, 9000), len(again.open))
	}
	again.serveErr = nil
	again.Sync(ctx, boxes[:7])
	// An entry already on a port in use is written again: it may point elsewhere.
	if got := again.took(); got != "7802 false, 7802 true, 7803 false, 7803 true, 7804 false, 7804 true, 7805 false, 7806 false, 7806 true" {
		t.Fatalf("a new boxd's tailscale serve calls: %s", got)
	}
	if again.PublicPort(Instance{Name: "d", CreatedAt: t0}, 9000) != 7802 || again.PublicPort(Instance{Name: "b", CreatedAt: t0.Add(time.Hour)}, 3000) != 7806 || again.targets() != "7802> 7803> 7804> 7806>" {
		t.Fatalf("a new boxd: d %d, b %d, routes %s", again.PublicPort(Instance{Name: "d", CreatedAt: t0}, 9000), again.PublicPort(Instance{Name: "b", CreatedAt: t0.Add(time.Hour)}, 3000), again.targets())
	}
	// The next box gets the port after the last one given, not the freed 7800.
	again.Sync(ctx, append(boxes[:7:7], portBox("new", "Running", "10.22.127.30", "1")))
	if again.PublicPort(Instance{Name: "new", CreatedAt: t0}, 1) != 7807 {
		t.Fatalf("new box got %d", again.PublicPort(Instance{Name: "new", CreatedAt: t0}, 1))
	}
}

func TestPortsWaitForOldServeEntryToCloseBeforeListening(t *testing.T) {
	r := testPorts(t, filepath.Join(t.TempDir(), "ports.json"))
	r.served[7800] = true
	serve := r.Serve
	off := 0
	r.Serve = func(ctx context.Context, port int, on bool) error {
		if port == 7800 && !on {
			off++
			if off <= 2 {
				return errors.New("off failed")
			}
		}
		return serve(ctx, port, on)
	}
	listen := r.Listen
	listens := 0
	r.Listen = func(addr string) (net.Listener, error) {
		if addr == "127.0.0.1:7800" {
			listens++
		}
		return listen(addr)
	}
	web := portBox("a", "Running", "10.22.127.5", "8080")
	other := portBox("b", "Running", "10.22.127.6", "8080")
	ctx := context.Background()
	for range 2 {
		r.Sync(ctx, []Instance{web, other})
		if listens != 0 || r.PublicPort(web, 8080) != 0 || r.PublicPort(other, 8080) != 7801 {
			t.Fatalf("old entry remains: %d binds, ports %d and %d", listens, r.PublicPort(web, 8080), r.PublicPort(other, 8080))
		}
	}
	r.Sync(ctx, []Instance{web, other})
	if listens != 1 || r.PublicPort(web, 8080) != 7800 || !r.served[7800] {
		t.Fatalf("after cleanup: %d binds, port %d, served %v", listens, r.PublicPort(web, 8080), r.served[7800])
	}
}

func TestPortsOffErrorChecksWhetherEntryIsGone(t *testing.T) {
	for _, goneBeforeOff := range []bool{false, true} {
		t.Run(fmt.Sprint(goneBeforeOff), func(t *testing.T) {
			r := testPorts(t, filepath.Join(t.TempDir(), "ports.json"))
			web := portBox("web", "Running", "10.22.127.5", "8080")
			ctx := context.Background()
			r.Sync(ctx, []Instance{web})
			if goneBeforeOff {
				delete(r.served, 7800)
			}
			serve := r.Serve
			r.Serve = func(ctx context.Context, port int, on bool) error {
				if !on {
					if err := serve(ctx, port, on); err != nil {
						return err
					}
					return context.DeadlineExceeded
				}
				return serve(ctx, port, on)
			}
			delete(web.Config, jobrun.PortKey)
			r.Sync(ctx, []Instance{web})
			if _, served := r.Ports.served[7800]; served || r.PublicPort(web, 0) != 0 || r.open[7800] != nil {
				t.Fatal("confirmed absence did not clear the old publication")
			}
		})
	}
}

// A raw forward to boxd's listener gets past the owner check, so boxd doesn't listen behind one, nor
// when it can't tell.
func TestPortsDontListenBehindATCPForward(t *testing.T) {
	for name, tc := range map[string]struct{ set, clear func(r *portRig) }{
		"on its public port": {
			func(r *portRig) { r.served[7801] = true },
			func(r *portRig) { delete(r.served, 7801) },
		},
		"on another port": {
			func(r *portRig) { r.forwards = map[int]bool{7801: true} },
			func(r *portRig) { r.forwards = nil },
		},
		"status unreadable": {
			func(r *portRig) { r.serveErr = errors.New("tailscaled isn't up") },
			func(r *portRig) { r.serveErr = nil },
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := testPorts(t, filepath.Join(t.TempDir(), "ports.json"))
			ctx := context.Background()
			a, b := portBox("a", "Running", "10.22.127.5", "8080"), portBox("b", "Running", "10.22.127.6", "8080")
			r.Sync(ctx, []Instance{a}) // boxd has started, and cleared what was there
			tc.set(r)
			serve := r.Serve
			r.Serve = func(ctx context.Context, port int, on bool) error {
				if !on {
					return errors.New("cannot remove web handler; currently serving TCP")
				}
				return serve(ctx, port, on)
			}
			for range 2 {
				r.Sync(ctx, []Instance{a, b})
				if r.open[7801] != nil || r.PublicPort(b, 8080) != 0 || r.PublicPort(a, 8080) != 7800 {
					t.Fatalf("listening %v, ports %d and %d", r.open[7801] != nil, r.PublicPort(a, 8080), r.PublicPort(b, 8080))
				}
			}
			tc.clear(r)
			r.Sync(ctx, []Instance{a, b})
			if r.open[7801] == nil || r.PublicPort(b, 8080) != 7801 {
				t.Fatalf("once it is gone: listening %v, port %d", r.open[7801] != nil, r.PublicPort(b, 8080))
			}
		})
	}
}

func TestParseServeStatus(t *testing.T) {
	st, err := parseServeStatus([]byte(`{
		"TCP": {"443":{"HTTPS":true},"7443":{"TCPForward":"127.0.0.1:7802"},
			"7803":{"TCPForward":"localhost:7807","TerminateTLS":"node.example.ts.net"}},
		"Foreground":{"session":{"TCP":{"7805":{"TCPForward":"[::1]:7806"}}}},
		"Services":{"svc:test":{"TCP":{"444":{"TCPForward":"127.0.0.1:7808"}}}}
	}`))
	if want := map[int]bool{443: true, 7443: true, 7803: true, 7805: true}; err != nil || !maps.Equal(st.ports, want) {
		t.Errorf("ports %v, %v; want %v", st.ports, err, want)
	}
	if want := map[int]bool{7802: true, 7806: true, 7807: true, 7808: true}; !maps.Equal(st.forwards, want) {
		t.Errorf("forwards %v, want %v", st.forwards, want)
	}
}

func TestBoxAddrRejectsHostAddressesOnOverlappingSubnets(t *testing.T) {
	r := testPorts(t, filepath.Join(t.TempDir(), "ports.json"))
	r.BridgeAddrs = func() ([]net.Addr, error) {
		mask := net.CIDRMask(24, 32)
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("10.22.127.1"), Mask: mask},
			&net.IPNet{IP: net.ParseIP("10.22.127.2"), Mask: mask},
		}, nil
	}
	r.HostAddrs = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPAddr{IP: net.ParseIP("10.22.127.3")}}, nil
	}
	for _, ip := range []string{"10.22.127.1", "10.22.127.2", "10.22.127.3"} {
		if addr := r.boxAddr(portBox("web", "Running", ip, "8080")); addr != "" {
			t.Errorf("accepted host address %s", addr)
		}
	}
	if addr := r.boxAddr(portBox("web", "Running", "10.22.127.5", "8080")); addr != "10.22.127.5" {
		t.Errorf("valid box address: got %q", addr)
	}
}

func TestSessionsPairingKeepsPublicURL(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Host != "pc.example.ts.net:7800" || req.Header.Get("X-Forwarded-Host") != req.Host ||
			req.Header.Get("X-Forwarded-Proto") != "https" || req.Header.Get("DPoP") != "proof" {
			t.Errorf("pairing request reached %q with headers %v", req.Host, req.Header)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()

	r := testPorts(t, filepath.Join(t.TempDir(), "ports.json"))
	in := portBox("sessions", "Running", "10.22.127.5", "3773")
	in.Config[jobrun.SessionsKey] = "true"
	r.Sync(context.Background(), []Instance{in})
	// Send the synced route to the test server instead of the Incus address.
	r.routes[7800].target = backend.Listener.Addr().String()
	req := httptest.NewRequest("POST", "http://pc.example.ts.net:7800/oauth/token", nil)
	req.RemoteAddr = "127.0.0.1:5000"
	req.Header.Set(LoginHeader, "owner@example.com")
	req.Header.Set("DPoP", "proof")
	req.Header.Set("X-Forwarded-Host", "spoofed.invalid")
	req.Header.Set("X-Forwarded-Proto", "http")
	w := httptest.NewRecorder()
	Owners(r.Owners, r.proxy(7800)).ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("pairing: %d %s", w.Code, w.Body)
	}
}

func TestPortsProxyForwardsOwnersOnlyAndHidesWhoAsked(t *testing.T) {
	var seen *http.Request
	streaming, gone := make(chan struct{}), make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stream" {
			w.(http.Flusher).Flush()
			close(streaming)
			<-r.Context().Done()
			close(gone)
			return
		}
		seen = r
		w.Write([]byte("from the box"))
	}))
	defer backend.Close()
	_, backendPort, _ := net.SplitHostPort(backend.Listener.Addr().String())

	r := testPorts(t, filepath.Join(t.TempDir(), "ports.json"))
	live := &route{target: backend.Listener.Addr().String()}
	live.ctx, live.cancel = context.WithCancel(context.Background())
	r.routes = map[int]*route{7800: live, 7801: {}}
	do := func(pub int, remote, login, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "https://pc.example.ts.net:7800"+path, nil)
		req.RemoteAddr = remote
		if login != "" {
			req.Header.Set(LoginHeader, login)
		}
		req.Header.Set("Tailscale-User-Name", "Owner")
		req.Header.Set("Authorization", "Bearer the-service's-own")
		w := httptest.NewRecorder()
		Owners(r.Owners, r.proxy(pub)).ServeHTTP(w, req)
		return w
	}

	for name, w := range map[string]*httptest.ResponseRecorder{
		"another login":            do(7800, "127.0.0.1:5000", "someone@else.com", "/"),
		"no login (tagged device)": do(7800, "127.0.0.1:5000", "", "/"),
		"not through serve":        do(7800, "10.22.127.8:5000", "owner@example.com", "/"),
	} {
		if w.Code != http.StatusForbidden || seen != nil {
			t.Fatalf("%s: %d, reached the box: %v", name, w.Code, seen != nil)
		}
	}

	w := do(7800, "127.0.0.1:5000", "owner@example.com", "/mcp?x=1")
	if w.Code != 200 || w.Body.String() != "from the box" {
		t.Fatalf("owner: %d %q", w.Code, w.Body)
	}
	if seen.URL.RequestURI() != "/mcp?x=1" || seen.Host != "localhost:"+backendPort {
		t.Errorf("box saw %s on host %s", seen.URL.RequestURI(), seen.Host)
	}
	if seen.Header.Get("X-Forwarded-Host") != "pc.example.ts.net:7800" || seen.Header.Get("X-Forwarded-Proto") != "https" ||
		seen.Header.Get("Authorization") == "" {
		t.Errorf("box saw headers %v", seen.Header)
	}
	for name := range seen.Header {
		if strings.HasPrefix(name, "Tailscale-") {
			t.Errorf("box saw %s", name)
		}
	}
	if w.Header().Get("Content-Security-Policy") != "" {
		t.Errorf("the dashboard's CSP was put on the box's page")
	}

	if w := do(7801, "127.0.0.1:5000", "owner@example.com", "/"); w.Code != http.StatusBadGateway {
		t.Fatalf("a box that isn't running: %d", w.Code)
	}
	if w := do(7802, "127.0.0.1:5000", "owner@example.com", "/"); w.Code != http.StatusBadGateway {
		t.Fatalf("a port nothing publishes: %d", w.Code)
	}

	// A request still open when its route goes (box expose off) is cut.
	done := make(chan struct{})
	go func() {
		do(7800, "127.0.0.1:5000", "owner@example.com", "/stream")
		close(done)
	}()
	<-streaming
	live.cancel()
	for _, c := range []chan struct{}{done, gone} {
		select {
		case <-c:
		case <-time.After(5 * time.Second):
			t.Fatal("the open request outlived its route")
		}
	}

	r.routes[7800] = &route{target: "127.0.0.1:1", ctx: context.Background()} // nothing listens
	if w := do(7800, "127.0.0.1:5000", "owner@example.com", "/"); w.Code != http.StatusBadGateway {
		t.Fatalf("a box that doesn't answer: %d", w.Code)
	}
}

func TestPortsServeAPublishedPortEndToEnd(t *testing.T) {
	// Through a real loopback listener: Sync opens it, and it forwards.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "hi") }))
	defer backend.Close()
	host, port, _ := net.SplitHostPort(backend.Listener.Addr().String())
	r := testPorts(t, filepath.Join(t.TempDir(), "ports.json"))
	r.BridgeAddrs = func() ([]net.Addr, error) { // the test's "bridge" is loopback, with another address as the host's
		return []net.Addr{&net.IPNet{IP: net.ParseIP("127.0.0.2"), Mask: net.CIDRMask(8, 32)}}, nil
	}
	var ln net.Listener
	r.Listen = func(string) (net.Listener, error) {
		var err error
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		return ln, err
	}
	r.Sync(context.Background(), []Instance{portBox("web", "Running", host, port)})
	req, _ := http.NewRequest("GET", "http://"+ln.Addr().String()+"/", nil)
	req.Header.Set(LoginHeader, "owner@example.com")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "hi" || r.PublicPort(Instance{Name: "web", CreatedAt: t0}, backendPort(port)) != 7800 {
		t.Fatalf("%d %q, public port %d", resp.StatusCode, body, r.PublicPort(Instance{Name: "web", CreatedAt: t0}, backendPort(port)))
	}
}

func backendPort(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// What boxd reports is what took effect: box expose prints an address, or
// says a port is closed, on its word.
func TestPortsReportAChangeOnlyOnceItTookEffect(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r := testPorts(t, filepath.Join(dir, "state", "ports.json")) // a folder that isn't there yet
	web := portBox("web", "Running", "10.22.127.5", "5173")
	r.Sync(ctx, []Instance{web})
	if r.PublicPort(Instance{Name: "web", CreatedAt: t0}, 5173) != 0 || r.targets() != "" || r.took() != "" {
		t.Fatalf("published a port that isn't written down: %d, routes %q", r.PublicPort(Instance{Name: "web", CreatedAt: t0}, 5173), r.targets())
	}
	if err := os.Mkdir(filepath.Join(dir, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	r.Sync(ctx, []Instance{web})
	if r.PublicPort(Instance{Name: "web", CreatedAt: t0}, 5173) != 7800 {
		t.Fatalf("once the file can be written: %d", r.PublicPort(Instance{Name: "web", CreatedAt: t0}, 5173))
	}

	// The box asks for another port: the old answer isn't given for the new one.
	web.Config = map[string]string{jobrun.PortKey: "8080"}
	if r.PublicPort(Instance{Name: "web", CreatedAt: t0}, 8080) != 0 {
		t.Fatal("8080 reported before a sync")
	}
	r.Sync(ctx, []Instance{web})
	if r.PublicPort(Instance{Name: "web", CreatedAt: t0}, 8080) != 7800 || r.targets() != "7800>10.22.127.5:8080" {
		t.Fatalf("after the change: %d, routes %s", r.PublicPort(Instance{Name: "web", CreatedAt: t0}, 8080), r.targets())
	}

	// Incus lists the box with no config while it stops: it keeps its port,
	// which answers nothing meanwhile.
	r.Sync(ctx, []Instance{{Name: "web", Status: "Stopped", CreatedAt: t0}})
	if r.PublicPort(Instance{Name: "web", CreatedAt: t0}, 8080) != 7800 || r.targets() != "7800>" {
		t.Fatalf("a box listed without config: %d, routes %s", r.PublicPort(Instance{Name: "web", CreatedAt: t0}, 8080), r.targets())
	}
	r.Sync(ctx, []Instance{web})
	if r.PublicPort(Instance{Name: "web", CreatedAt: t0}, 8080) != 7800 || r.targets() != "7800>10.22.127.5:8080" {
		t.Fatalf("once its config is back: %d, routes %s", r.PublicPort(Instance{Name: "web", CreatedAt: t0}, 8080), r.targets())
	}

	// The box asks for none while tailscale can't be reached: forwarding
	// stops at once, and the port counts as open until its entry is off.
	web.Config = map[string]string{}
	r.serveErr = errors.New("tailscaled is down")
	r.Sync(ctx, []Instance{web})
	if r.targets() != "" || r.PublicPort(Instance{Name: "web", CreatedAt: t0}, 0) != 7800 {
		t.Fatalf("off with tailscale down: routes %q, still open %d", r.targets(), r.PublicPort(Instance{Name: "web", CreatedAt: t0}, 0))
	}
	r.serveErr = nil
	r.Sync(ctx, []Instance{web})
	if r.PublicPort(Instance{Name: "web", CreatedAt: t0}, 0) != 0 || len(r.open) != 0 || r.took() != "7800 false, 7800 true" {
		t.Fatalf("off: still open %d, %d listeners", r.PublicPort(Instance{Name: "web", CreatedAt: t0}, 0), len(r.open))
	}
}

func TestBoxPortTakesOnlyAPlainPortNumber(t *testing.T) {
	for raw, want := range map[string]int{"8080": 8080, "0": 0, "65536": 0, "08080": 0, " 80": 0, "": 0} {
		if got := BoxPort(map[string]string{jobrun.PortKey: raw}); got != want {
			t.Errorf("BoxPort(%q) = %d, want %d", raw, got, want)
		}
	}
}
