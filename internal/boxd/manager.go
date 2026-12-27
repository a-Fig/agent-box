package boxd

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/a-Fig/agent-box/internal/controller"
)

// The fleet manager on a host (#357). A fleet's hosts push their state to one controller and box
// reads the cloud pause from it (docs/controller-protocol.md). The Cloudflare Worker is one;
// boxd can be another, serving the same /v1/* from internal/controller's MemServer. Hosts and
// box then set their controller URL to this host's tailnet address and change nothing else.
// Unlike the Worker, it doesn't serve the dashboard's /api/* or queue its controls yet.
//
// /v1/* takes the controller's bearer tokens, not the owner check: hosts push with HOST_TOKEN
// and have no tailnet login of their own when they are tagged devices. Only the cloud pause, host
// notes, the tier list, which hosts are off and the fleet's queue are kept on disk; hosts push their state again within about five
// minutes of a restart.

// NewManager is the controller's /v1/* for cfg.Manager, keeping its files in dir, or an error
// naming the token file that can't be used. Nil config is nil, nil.
func NewManager(cfg *ManagerConfig, dir string) (http.Handler, error) {
	if cfg == nil {
		return nil, nil
	}
	host, err := readTokenFile("host_token_file", cfg.HostTokenFile)
	if err != nil {
		return nil, err
	}
	client, err := readTokenFile("client_token_file", cfg.ClientTokenFile)
	if err != nil {
		return nil, err
	}
	if host == client {
		return nil, fmt.Errorf("manager: host_token_file and client_token_file hold the same token")
	}
	return &controller.MemServer{HostToken: host, ClientToken: client,
		PauseFile:      filepath.Join(dir, "cloud-pause.json"),
		NotesFile:      filepath.Join(dir, "notes.json"),
		PrioritiesFile: filepath.Join(dir, "priorities.json"),
		OffFile:        filepath.Join(dir, "hosts-off.json"),
		LimitsFile:     filepath.Join(dir, "limits.json"),
		SpendFile:      filepath.Join(dir, "spend.json"),
		QueueFile:      filepath.Join(dir, "queue.json"),
	}, nil
}

// WithManager sends /v1/* to manager and everything else to next. A nil manager is next.
func WithManager(manager, next http.Handler) http.Handler {
	if manager == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			manager.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func readTokenFile(key, path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("manager: %s is required", key)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("manager: %s: %w", key, err)
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", fmt.Errorf("manager: %s %s is empty", key, path)
	}
	return tok, nil
}
