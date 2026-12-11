package main

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a-Fig/agent-box/internal/controller"
)

// orderEditApp is a laptop with two PCs and a manager whose list is have. token is whether it
// has the host token.
func orderEditApp(t *testing.T, have map[string]int, token bool) (a *App, dir string, out, errb interface{ String() string }, ms *controller.MemServer, url string) {
	t.Helper()
	a, dir, o, e := connTestApp(t, `{"hosts":[{"name":"pc","remote":"pc","controller_id":"main-pc"},{"name":"Den 2","remote":"den","priority":4}]}`, nil)
	a.R = noIncus{}
	a.StateDir = t.TempDir()
	ms = &controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret"}
	srv := httptest.NewServer(ms)
	t.Cleanup(srv.Close)
	a.HTTP = http.DefaultClient.Do
	if have != nil {
		if _, err := (&controller.Client{URL: srv.URL, Token: "host-secret"}).PutPriorities(context.Background(), have, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	writeControllerConfigInDir(t, dir, srv.URL, "client-secret")
	if token {
		if err := os.WriteFile(filepath.Join(dir, "controller-host-token"), []byte("host-secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return a, dir, o, e, ms, srv.URL
}

func managerList(t *testing.T, url string) map[string]int {
	t.Helper()
	f, err := (&controller.Client{URL: url, Token: "client-secret"}).Fleet(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return f.Priorities.Hosts
}

// box hosts set --priority writes the manager's list, and leaves the other hosts in it and this
// laptop's hosts.json as they were.
func TestHostsSetPriorityWritesTheManagersList(t *testing.T) {
	a, dir, out, errb, _, url := orderEditApp(t, map[string]int{"main-pc": 1, "lab": 2}, true)
	if c := run(context.Background(), a, []string{"hosts", "set", "Den 2", "--priority", "3"}, nil); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	if got, want := managerList(t, url), map[string]int{"main-pc": 1, "lab": 2, "den-2": 3}; !maps.Equal(got, want) {
		t.Fatalf("list %v, want %v", got, want)
	}
	if _, hosts := readHostsJSON(t, dir); hosts[1]["priority"] != 4.0 {
		t.Fatalf("hosts.json changed: %v", hosts)
	}
	if !strings.Contains(out.String(), "Den 2: priority 3 in the fleet controller's tier list, for every laptop") {
		t.Fatalf("output %q", out)
	}
	// The host's controller ID is its key, not its name. The role still goes to hosts.json.
	if c := run(context.Background(), a, []string{"hosts", "set", "pc", "--priority", "5", "--role", "overflow"}, nil); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	if got := managerList(t, url); got["main-pc"] != 5 || len(got) != 3 {
		t.Fatalf("list %v", got)
	}
	if _, hosts := readHostsJSON(t, dir); hosts[0]["role"] != "overflow" || hosts[0]["priority"] != nil {
		t.Fatalf("hosts.json: %v", hosts)
	}
	if c := run(context.Background(), a, []string{"hosts", "set", "pc", "--priority", "1001"}, nil); c != 1 || !strings.Contains(errb.String(), "from -1000 to 1000") {
		t.Fatalf("out of range: exit %d: %s", c, errb)
	}
}

// Without the host token the list can't be changed here, so hosts.json takes the number, and a
// host the list names is said to ignore it.
func TestHostsSetPriorityWithoutTheHostToken(t *testing.T) {
	a, dir, out, errb, _, url := orderEditApp(t, map[string]int{"main-pc": 1}, false)
	if c := run(context.Background(), a, []string{"hosts", "set", "pc", "--priority", "3"}, nil); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	if got := managerList(t, url); got["main-pc"] != 1 {
		t.Fatalf("list %v", got)
	}
	if _, hosts := readHostsJSON(t, dir); hosts[0]["priority"] != 3.0 {
		t.Fatalf("hosts.json: %v", hosts)
	}
	if !strings.Contains(out.String(), "has pc at 1, which wins over hosts.json") {
		t.Fatalf("output %q", out)
	}
}

// A manager that doesn't answer may hold a list, so nothing is written; one from before the list
// (#537) leaves hosts.json as the place.
func TestHostsSetPriorityManagerDownOrOld(t *testing.T) {
	a, dir, _, errb, _, _ := orderEditApp(t, nil, true)
	writeControllerConfigInDir(t, dir, "http://127.0.0.1:1", "client-secret")
	if c := run(context.Background(), a, []string{"hosts", "set", "pc", "--priority", "3"}, nil); c != 1 || !strings.Contains(errb.String(), "nothing was changed") {
		t.Fatalf("down: exit %d: %s", c, errb)
	}
	if _, hosts := readHostsJSON(t, dir); hosts[0]["priority"] != nil {
		t.Fatalf("hosts.json changed: %v", hosts)
	}
	old := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(old.Close)
	writeControllerConfigInDir(t, dir, old.URL, "client-secret")
	if c := run(context.Background(), a, []string{"hosts", "set", "pc", "--priority", "3"}, nil); c != 0 {
		t.Fatalf("old: exit %d: %s", c, errb)
	}
	if _, hosts := readHostsJSON(t, dir); hosts[0]["priority"] != 3.0 {
		t.Fatalf("hosts.json: %v", hosts)
	}
}

// The page gets the list with the hosts' keys in it, and its order op replaces the whole list.
func TestConnectionsOrder(t *testing.T) {
	a, _, _, _, _, url := orderEditApp(t, map[string]int{"main-pc": 2, "lab": 1}, true)
	call := a.connectionsCall(context.Background())
	list := func() connList {
		t.Helper()
		got, err := call("list", "")
		if err != nil {
			t.Fatal(err)
		}
		return got.(connList)
	}
	l := list()
	if l.Order == nil || l.Order.Why != "" || l.Order.By != "owner" || l.Order.At == nil || !maps.Equal(l.Order.Hosts, map[string]int{"main-pc": 2, "lab": 1}) {
		t.Fatalf("order %+v", l.Order)
	}
	ids := map[string]string{}
	for _, c := range l.Connections {
		ids[c.Name] = c.ID
	}
	if ids["pc"] != "main-pc" || ids["Den 2"] != "den-2" || ids["controller"] != "" {
		t.Fatalf("ids %v", ids)
	}
	got, err := call("order", `{"hosts":{"main-pc":1,"den-2":2}}`)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]int{"main-pc": 1, "den-2": 2}; !maps.Equal(got.(*orderInfo).Hosts, want) || !maps.Equal(managerList(t, url), want) {
		t.Fatalf("saved %+v, manager %v", got, managerList(t, url))
	}
	if _, err := call("order", `{}`); err == nil {
		t.Fatal("an order with no hosts was taken: it would clear the list")
	}
}

// The host token is looked for beside the client token, which needn't be where controller.json is.
func TestHostTokenIsBesideTheClientToken(t *testing.T) {
	a, dir, _, _, _, url := orderEditApp(t, nil, false)
	tokens := t.TempDir()
	for name, token := range map[string]string{"controller-client-token": "client-secret", "controller-host-token": "host-secret"} {
		if err := os.WriteFile(filepath.Join(tokens, name), []byte(token), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := json.Marshal(controllerConfig{URL: url, TokenFile: filepath.Join(tokens, "controller-client-token")})
	if err := os.WriteFile(filepath.Join(dir, "controller.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if o, _ := a.pageOrder(context.Background()); o == nil || o.Why != "" {
		t.Fatalf("order %+v", o)
	}
	if _, err := a.saveOrder(context.Background(), map[string]int{"pc": 1}); err != nil {
		t.Fatal(err)
	}
}

func TestConnectionsOrderSaysWhyItCantChange(t *testing.T) {
	a, dir, _, _, _, _ := orderEditApp(t, map[string]int{"main-pc": 2}, false)
	if o, _ := a.pageOrder(context.Background()); o == nil || o.Hosts["main-pc"] != 2 || !strings.Contains(o.Why, "controller-host-token") {
		t.Fatalf("no token: %+v", o)
	}
	if _, err := a.saveOrder(context.Background(), map[string]int{}); err == nil {
		t.Fatal("saved without the host token")
	}
	writeControllerConfigInDir(t, dir, "http://127.0.0.1:1", "client-secret")
	if o, _ := a.pageOrder(context.Background()); o != nil {
		t.Fatalf("down: %+v", o)
	}
	os.Remove(filepath.Join(dir, "controller.json"))
	if o, _ := a.pageOrder(context.Background()); o != nil {
		t.Fatalf("no manager: %+v", o)
	}
}
