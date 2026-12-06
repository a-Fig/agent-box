package boxd

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/a-Fig/agent-box/internal/jobrun"
)

// portBoxes is the Incus side of Ports: the boxes and their config.
type portBoxes struct{ ins []Instance }

func (b *portBoxes) SetConfigIf(_ context.Context, name string, decide func(Instance) map[string]string) (bool, error) {
	for i := range b.ins {
		if b.ins[i].Name != name {
			continue
		}
		set := decide(b.ins[i])
		for k, v := range set {
			if v == "" {
				delete(b.ins[i].Config, k)
			} else {
				b.ins[i].Config[k] = v
			}
		}
		return len(set) > 0, nil
	}
	return false, nil
}

func portBox(name, status, addr string, config map[string]string) Instance {
	in := Instance{Name: name, Status: status, Config: config}
	if addr != "" {
		json.Unmarshal([]byte(`{"network":{"eth0":{"addresses":[`+
			`{"family":"inet6","address":"fe80::1","scope":"link"},`+
			`{"family":"inet","address":"`+addr+`","scope":"global"}]}}}`), &in.State)
	}
	return in
}

func testPorts(boxes *portBoxes) (*Ports, *[]string) {
	var calls []string
	return &Ports{
		Owners: []string{"owner@example.com"},
		Config: boxes,
		Serve: func(_ context.Context, port int, on bool) error {
			calls = append(calls, fmt.Sprintf("%d %v", port, on))
			return nil
		},
		Listen: func(string) (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") },
		HostAddrs: func() ([]net.Addr, error) {
			return []net.Addr{&net.IPNet{IP: net.ParseIP("10.22.127.1"), Mask: net.CIDRMask(24, 32)}}, nil
		},
	}, &calls
}

func TestPortsSyncGivesEachPublishedBoxAPortOfItsOwn(t *testing.T) {
	boxes := &portBoxes{ins: []Instance{
		portBox("a", "Running", "10.22.127.5", map[string]string{jobrun.PortKey: "8080", jobrun.PublicPortKey: "7800"}),
		portBox("b", "Stopped", "", map[string]string{jobrun.PortKey: "3000"}),
		portBox("c", "Running", "10.22.127.7", map[string]string{jobrun.PublicPortKey: "7850"}),
		// d wrote a's public port onto itself: a keeps it.
		portBox("d", "Running", "10.22.127.8", map[string]string{jobrun.PortKey: "9000", jobrun.PublicPortKey: "7800"}),
		// e added the host's address to its interface.
		portBox("e", "Running", "10.22.127.1", map[string]string{jobrun.PortKey: "7766"}),
		portBox("f", "Running", "10.22.127.9", map[string]string{jobrun.PortKey: "port"}),
		// g asks for the dashboard's port on the tailnet: outside the range, so it gets a new one.
		portBox("g", "Frozen", "10.22.127.10", map[string]string{jobrun.PortKey: "80", jobrun.PublicPortKey: "443"}),
	}}
	p, calls := testPorts(boxes)
	p.Sync(context.Background(), boxes.ins)

	got := map[string]string{}
	for _, in := range boxes.ins {
		got[in.Name] = in.Config[jobrun.PublicPortKey]
	}
	want := map[string]string{"a": "7800", "b": "7801", "c": "", "d": "7802", "e": "7803", "f": "", "g": "7804"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("public ports %v, want %v", got, want)
	}
	wantTargets := map[int]string{7800: "10.22.127.5:8080", 7801: "", 7802: "10.22.127.8:9000", 7803: "", 7804: ""}
	if fmt.Sprint(p.targets) != fmt.Sprint(wantTargets) {
		t.Fatalf("targets %v, want %v", p.targets, wantTargets)
	}
	slices.Sort(*calls)
	if s := strings.Join(*calls, ", "); s != "7800 true, 7801 true, 7802 true, 7803 true, 7804 true" {
		t.Fatalf("tailscale serve calls: %s", s)
	}

	// Nothing changed: a second pass serves nothing again.
	*calls = nil
	p.Sync(context.Background(), boxes.ins)
	if len(*calls) != 0 {
		t.Fatalf("second pass called tailscale serve: %v", *calls)
	}

	// a stops publishing and d is deleted: both ports close, and a's key goes.
	delete(boxes.ins[0].Config, jobrun.PortKey)
	boxes.ins = slices.Delete(boxes.ins, 3, 4)
	p.Sync(context.Background(), boxes.ins)
	slices.Sort(*calls)
	if s := strings.Join(*calls, ", "); s != "7800 false, 7802 false" {
		t.Fatalf("tailscale serve calls after unpublishing: %s", s)
	}
	if v, ok := boxes.ins[0].Config[jobrun.PublicPortKey]; ok {
		t.Fatalf("a kept public port %q", v)
	}
	if len(p.open) != 3 {
		t.Fatalf("%d listeners left, want 3", len(p.open))
	}
	for _, srv := range p.open {
		srv.Close()
	}
}

func TestPortsProxyForwardsOwnersOnlyAndHidesWhoAsked(t *testing.T) {
	var seen *http.Request
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r
		w.Write([]byte("from the box"))
	}))
	defer backend.Close()
	_, backendPort, _ := net.SplitHostPort(backend.Listener.Addr().String())

	p, _ := testPorts(&portBoxes{})
	p.targets = map[int]string{7800: backend.Listener.Addr().String(), 7801: ""}
	do := func(pub int, remote, login string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "https://pc.example.ts.net:7800/mcp?x=1", nil)
		r.RemoteAddr = remote
		if login != "" {
			r.Header.Set(LoginHeader, login)
		}
		r.Header.Set("Tailscale-User-Name", "Owner")
		r.Header.Set("Authorization", "Bearer the-service's-own")
		w := httptest.NewRecorder()
		Owners(p.Owners, p.proxy(pub)).ServeHTTP(w, r)
		return w
	}

	for name, w := range map[string]*httptest.ResponseRecorder{
		"another login":            do(7800, "127.0.0.1:5000", "someone@else.com"),
		"no login (tagged device)": do(7800, "127.0.0.1:5000", ""),
		"not through serve":        do(7800, "10.22.127.8:5000", "owner@example.com"),
	} {
		if w.Code != http.StatusForbidden || seen != nil {
			t.Fatalf("%s: %d, reached the box: %v", name, w.Code, seen != nil)
		}
	}

	w := do(7800, "127.0.0.1:5000", "owner@example.com")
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

	if w := do(7801, "127.0.0.1:5000", "owner@example.com"); w.Code != http.StatusBadGateway {
		t.Fatalf("a box that isn't running: %d", w.Code)
	}
	p.targets[7800] = "127.0.0.1:1" // nothing listens
	if w := do(7800, "127.0.0.1:5000", "owner@example.com"); w.Code != http.StatusBadGateway {
		t.Fatalf("a box that doesn't answer: %d", w.Code)
	}
}

func TestBoxPublishedPortsReachTheState(t *testing.T) {
	for raw, want := range map[string]int{"8080": 8080, "0": 0, "65536": 0, "08080": 0, " 80": 0, "": 0} {
		if got := BoxPort(map[string]string{jobrun.PortKey: raw}); got != want {
			t.Errorf("BoxPort(%q) = %d, want %d", raw, got, want)
		}
	}
	// A public port without a port asked for, or outside the range, is none.
	if PublicPort(map[string]string{jobrun.PublicPortKey: "7800"}) != 0 ||
		PublicPort(map[string]string{jobrun.PortKey: "80", jobrun.PublicPortKey: "443"}) != 0 ||
		PublicPort(map[string]string{jobrun.PortKey: "80", jobrun.PublicPortKey: "7899"}) != 7899 {
		t.Error("PublicPort accepts a port it shouldn't, or refuses one in range")
	}
}
