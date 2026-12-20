// Package boxd is the dashboard server that runs in the agents distro on the
// PC (docs/ui.md). It listens on 127.0.0.1 only; `tailscale serve` puts it on
// the tailnet with HTTPS and says who is asking.
package boxd

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/dash/static"
)

// ControllerConfig enables optional state publishing to a fleet controller
// (docs/controller-protocol.md). Nil or empty URL disables publishing.
type ControllerConfig struct {
	URL       string `json:"url"`
	TokenFile string `json:"token_file"`
	ID        string `json:"id"`
	// Commands collects the Cloudflare dashboard's controls and runs them
	// (docs/dashboard-cloud.md, phase B). Off by default: it lets a page outside
	// the tailnet change this host.
	Commands bool `json:"commands"`
}

// ManagerConfig is the fleet manager's tokens: the same HOST_TOKEN and
// CLIENT_TOKEN the Cloudflare Worker takes (docs/controller-protocol.md).
type ManagerConfig struct {
	HostTokenFile   string `json:"host_token_file"`
	ClientTokenFile string `json:"client_token_file"`
	// PauseFile keeps the cloud pause across restarts.
	PauseFile string `json:"pause_file"`
	// NotesFile keeps host notes (#478).
	NotesFile string `json:"notes_file"`
	// PrioritiesFile keeps the fleet's tier list (#537).
	PrioritiesFile string `json:"priorities_file"`
	// OffFile keeps which hosts the owner turned off (#567).
	OffFile string `json:"off_file"`
}

// Config is /etc/agent-box/boxd.json, written by provision/setup-host.sh.
type Config struct {
	// Owners are the tailnet logins (Tailscale-User-Login) allowed in. Empty
	// lets nobody in: the check fails closed.
	Owners []string `json:"owners"`
	// Listen is the loopback address `tailscale serve` proxies to.
	Listen string `json:"listen"`
	// HistoryDir holds the JSON-lines history.
	HistoryDir string `json:"historyDir"`
	// QueueDir holds the queued jobs and their snapshots.
	QueueDir string `json:"queueDir"`
	// MachineID and MachineName are this PC on the page: "pc" and "PC"
	// unless set.
	MachineID   string `json:"machineId"`
	MachineName string `json:"machineName"`
	// ReuseThrowaways enables pooling after all clients on this host are upgraded.
	ReuseThrowaways bool `json:"reuseThrowaways"`
	// CoolIdleThrowaways stops boxes, repo boxes too, that have run no job
	// for idleStopAfter. On unless set to false; the key keeps the name it had
	// when only throwaways were cooled.
	CoolIdleThrowaways bool `json:"coolIdleThrowaways"`
	// Controller optionally publishes trimmed host state to a fleet controller.
	Controller *ControllerConfig `json:"controller,omitempty"`
	// Manager makes this boxd the fleet manager (#357): it serves the
	// controller's /v1/* itself, for hosts and box on the tailnet.
	Manager *ManagerConfig `json:"manager,omitempty"`
	// Priority is this host's scheduling priority reported in /api/state
	// (higher wins; nil when unset, meaning default 0).
	Priority *int `json:"priority,omitempty"`
	// Role is "" (always-on, like the PC) or RoleOverflow: a machine its owner
	// also uses, where a finished box is kept only overflowKeep (#439).
	Role string `json:"role,omitempty"`
}

// DefaultListen is the port docs/ui.md picked, so nothing else on the
// distro takes it.
const DefaultListen = "127.0.0.1:7766"

// LoadConfig reads the config file and fills in defaults.
func LoadConfig(path string) (Config, error) {
	var c Config
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	c.CoolIdleThrowaways = true
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	if c.Role == "always-on" {
		c.Role = ""
	}
	if c.Role != "" && c.Role != RoleOverflow {
		return c, fmt.Errorf("%s: role must be %q or left out (always-on)", path, RoleOverflow)
	}
	if c.Listen == "" {
		c.Listen = DefaultListen
	}
	if c.HistoryDir == "" {
		c.HistoryDir = "/var/lib/agent-box/history"
	}
	if c.QueueDir == "" {
		c.QueueDir = "/var/lib/agent-box/queue"
	}
	if c.MachineID == "" {
		c.MachineID = "pc"
	}
	if c.MachineName == "" {
		c.MachineName = "PC"
	}
	if c.Manager != nil && c.Manager.PauseFile == "" {
		c.Manager.PauseFile = "/var/lib/agent-box/cloud-pause.json"
	}
	if c.Manager != nil && c.Manager.NotesFile == "" {
		c.Manager.NotesFile = "/var/lib/agent-box/notes.json"
	}
	if c.Manager != nil && c.Manager.PrioritiesFile == "" {
		c.Manager.PrioritiesFile = "/var/lib/agent-box/priorities.json"
	}
	if c.Manager != nil && c.Manager.OffFile == "" {
		c.Manager.OffFile = "/var/lib/agent-box/hosts-off.json"
	}
	if c.Controller != nil {
		c.Controller.URL = strings.TrimSpace(c.Controller.URL)
		c.Controller.TokenFile = strings.TrimSpace(c.Controller.TokenFile)
		c.Controller.ID = strings.TrimSpace(c.Controller.ID)
		if c.Controller.URL == "" && c.Controller.TokenFile == "" && c.Controller.ID == "" {
			c.Controller = nil
		} else if c.Controller.URL != "" && c.Controller.ID == "" {
			c.Controller.ID = controller.SanitizeHostID(c.MachineID)
		}
	}
	return c, nil
}

// LoginHeader is the header `tailscale serve` sets to the caller's tailnet
// login. It strips any copy the client sent; tagged devices and Funnel
// traffic get none.
const LoginHeader = "Tailscale-User-Login"

// Owners lets a request through only when it came over loopback (from
// `tailscale serve`) with a login on the owner list. Everything else gets 403
// with code forbidden.
func Owners(owners []string, next http.Handler) http.Handler {
	allowed := ownerSet(owners)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !fromLoopback(r.RemoteAddr) {
			writeError(w, http.StatusForbidden, dash.CodeForbidden, "boxd answers only through tailscale serve")
			return
		}
		login := strings.ToLower(strings.TrimSpace(r.Header.Get(LoginHeader)))
		if login == "" || !allowed[login] {
			writeError(w, http.StatusForbidden, dash.CodeForbidden, "this tailnet login may not use the dashboard")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ownerSet is the owner list as Owners matches it: trimmed, any case.
func ownerSet(owners []string) map[string]bool {
	allowed := map[string]bool{}
	for _, o := range owners {
		if o = strings.TrimSpace(o); o != "" {
			allowed[strings.ToLower(o)] = true
		}
	}
	return allowed
}

func fromLoopback(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, dash.ErrorBody{Error: msg, Code: code})
}

var gzipWriterPool = sync.Pool{
	New: func() any {
		gw, _ := gzip.NewWriterLevel(nil, gzip.BestSpeed)
		return gw
	},
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// writeJSONReq serializes v as JSON with ETag/If-None-Match (304 Not Modified)
// and optional gzip compression when the client advertises Accept-Encoding: gzip.
func writeJSONReq(w http.ResponseWriter, r *http.Request, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		writeJSON(w, status, v)
		return
	}
	raw = append(raw, '\n')
	h := w.Header()
	if status == http.StatusOK && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		sum := sha256.Sum256(raw)
		etag := `"` + hex.EncodeToString(sum[:8]) + `"`
		h.Set("ETag", etag)
		h.Set("Vary", "Accept-Encoding")
		if inm := r.Header.Get("If-None-Match"); inm == etag || inm == "W/"+etag || inm == "*" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	h.Set("Content-Type", "application/json")
	if len(raw) >= 512 && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		var buf bytes.Buffer
		gw := gzipWriterPool.Get().(*gzip.Writer)
		gw.Reset(&buf)
		_, werr := gw.Write(raw)
		cerr := gw.Close()
		gzipWriterPool.Put(gw)
		if werr == nil && cerr == nil && buf.Len() < len(raw) {
			h.Set("Content-Encoding", "gzip")
			h.Set("Content-Length", strconv.Itoa(buf.Len()))
			w.WriteHeader(status)
			if r.Method != http.MethodHead {
				_, _ = w.Write(buf.Bytes())
			}
			return
		}
	}
	h.Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(raw)
	}
}

// SecurityHeaders sets the page's strict CSP on every answer, the API's too
// (agents' text is shown, never run), and keeps the page out of frames.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", static.CSP)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}
