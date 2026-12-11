package boxd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
)

func writeToken(t *testing.T, dir, name, tok string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// boxd as the fleet manager (#357): hosts push and box reads the pause over /v1/* with the
// controller's tokens, while the rest of boxd stays behind the owner check.
func TestManagerServesControllerBesideTheDashboard(t *testing.T) {
	dir := t.TempDir()
	cfg := &ManagerConfig{
		HostTokenFile:   writeToken(t, dir, "host", "host-secret"),
		ClientTokenFile: writeToken(t, dir, "client", "client-secret"),
		PauseFile:       filepath.Join(dir, "cloud-pause.json"),
		PrioritiesFile:  filepath.Join(dir, "priorities.json"),
	}
	manager, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dashboard := Owners([]string{"owner@example.com"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	srv := httptest.NewServer(WithManager(manager, dashboard))
	defer srv.Close()

	host := &controller.Client{URL: srv.URL, Token: "host-secret"}
	if err := host.PutState(context.Background(), "laptop", controller.PutStateRequest{Name: "Laptop", SentAt: time.Now().UTC()}); err != nil {
		t.Fatalf("host push: %v", err)
	}
	if _, err := host.SetCloudPause(context.Background(), true, "owner@example.com"); err != nil {
		t.Fatalf("set pause: %v", err)
	}
	client := &controller.Client{URL: srv.URL, Token: "client-secret"}
	hosts, err := client.Hosts(context.Background())
	if err != nil || len(hosts.Hosts) != 1 || hosts.Hosts[0].ID != "laptop" {
		t.Fatalf("hosts = %+v, %v", hosts, err)
	}
	if p, err := client.CloudPause(context.Background()); err != nil || !p.Paused {
		t.Fatalf("pause = %+v, %v", p, err)
	}
	// The tier list goes to priorities_file.
	if _, err := host.PutPriorities(context.Background(), map[string]int{"pc": 10}, "owner@example.com"); err != nil {
		t.Fatalf("put priorities: %v", err)
	}
	if b, err := os.ReadFile(cfg.PrioritiesFile); err != nil || !strings.Contains(string(b), `"pc":10`) {
		t.Fatalf("priorities_file = %q, %v", b, err)
	}

	// A request without a tailnet owner login still gets the owner check off /v1/*.
	resp, err := http.Get(srv.URL + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("/api/state without a login = %d, want 403", resp.StatusCode)
	}
}

func TestNewManagerRefusesBadTokens(t *testing.T) {
	dir := t.TempDir()
	same := writeToken(t, dir, "same", "one-token")
	empty := writeToken(t, dir, "empty", "")
	for _, tc := range []struct {
		name string
		cfg  ManagerConfig
		want string
	}{
		{"missing host token", ManagerConfig{ClientTokenFile: same}, "host_token_file is required"},
		{"unreadable", ManagerConfig{HostTokenFile: filepath.Join(dir, "nope"), ClientTokenFile: same}, "host_token_file"},
		{"empty", ManagerConfig{HostTokenFile: same, ClientTokenFile: empty}, "is empty"},
		{"same token", ManagerConfig{HostTokenFile: same, ClientTokenFile: same}, "same token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewManager(&tc.cfg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("NewManager error = %v, want %q", err, tc.want)
			}
		})
	}
	if h, err := NewManager(nil); h != nil || err != nil {
		t.Fatalf("NewManager(nil) = %v, %v", h, err)
	}
}

func TestLoadConfigManagerPauseFileDefault(t *testing.T) {
	p := filepath.Join(t.TempDir(), "boxd.json")
	if err := os.WriteFile(p, []byte(`{"manager":{"host_token_file":"/h","client_token_file":"/c"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Manager == nil || c.Manager.PauseFile != "/var/lib/agent-box/cloud-pause.json" || c.Manager.NotesFile != "/var/lib/agent-box/notes.json" || c.Manager.PrioritiesFile != "/var/lib/agent-box/priorities.json" || c.Manager.OffFile != "/var/lib/agent-box/hosts-off.json" {
		t.Fatalf("manager = %+v", c.Manager)
	}
}
