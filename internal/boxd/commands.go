package boxd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
)

// The Cloudflare dashboard's controls (docs/dashboard-cloud.md, "From the
// controller to the host"): boxd collects them from the controller, checks
// them against its own list and owners, and runs them through its own handler
// as if pressed on its page.

const (
	defaultCommandPoll = 30 * time.Second
	minCommandPoll     = 3 * time.Second
	maxCommandPoll     = 60 * time.Second
	commandResultWait  = 10 * time.Second

	// cloudflareDevice is the device the history names for these controls.
	cloudflareDevice = "cloudflare"
)

// commandRoutes are the controls the controller may ask for: the page's own
// (docs/dashboard-cloud.md), all POST. The Worker passes on any path, so this
// is the only list. {name} is a box name, {key} a job key and {job} a queued
// job's name (<box>.<id>).
var commandRoutes = [][]string{
	{"api", "mode"},
	{"api", "machine", "name"},
	{"api", "machine", "updates"},
	{"api", "machine", "updates", "back"},
	{"api", "machine", "history"},
	{"api", "updates", "check"},
	{"api", "jobs", "{key}", "cancel"},
	{"api", "queue", "{job}", "cancel"},
	{"api", "queue", "{job}", "front"},
	{"api", "boxes", "{name}", "delete"},
	{"api", "boxes", "{name}", "extend"},
	{"api", "boxes", "{name}", "claim"},
	{"api", "boxes", "{name}", "evict-idle"},
	{"api", "boxes", "{name}", "evict-kept"},
	{"api", "boxes", "{name}", "pool-expiry"},
}

// allowedCommand reports whether method and path name one of commandRoutes,
// and returns the path rebuilt from its parts, so the handler sees exactly the
// route that was checked.
func allowedCommand(method, path string) (string, bool) {
	if method != http.MethodPost || !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "?#") {
		return "", false
	}
	segs := strings.Split(path[1:], "/")
	for _, route := range commandRoutes {
		if len(route) != len(segs) {
			continue
		}
		out := make([]string, len(route))
		ok := true
		for i, want := range route {
			switch want {
			case "{name}":
				v, err := url.PathUnescape(segs[i])
				ok = err == nil && validBoxName.MatchString(v)
				out[i] = v
			case "{job}":
				v, err := url.PathUnescape(segs[i])
				ok = err == nil && validJob.MatchString(v)
				out[i] = v
			case "{key}":
				v, err := url.PathUnescape(segs[i])
				ok = err == nil && validCommandJobKey(v)
				out[i] = url.PathEscape(v)
			default:
				ok = segs[i] == want
				out[i] = want
			}
			if !ok {
				break
			}
		}
		if ok {
			return "/" + strings.Join(out, "/"), true
		}
	}
	return "", false
}

// validCommandJobKey is the shape of dash.JobKey: box/id/started, with no
// empty, dot or control-character parts.
func validCommandJobKey(key string) bool {
	parts := strings.Split(key, "/")
	if len(parts) != 3 || !validBoxName.MatchString(parts[0]) {
		return false
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." || strings.IndexFunc(p, unicode.IsControl) >= 0 {
			return false
		}
	}
	return true
}

type controllerCtxKey struct{}

// fromController reports whether a request is a control CommandPoller runs.
// Only code in this process can mark one.
func fromController(ctx context.Context) bool {
	v, _ := ctx.Value(controllerCtxKey{}).(bool)
	return v
}

// CommandPoller collects the controller's queued controls and runs them.
type CommandPoller struct {
	Client  *controller.Client
	HostID  string
	Handler http.Handler // boxd's API: Owners(owners, Server.Handler())
	Owners  []string
	// BaseBackoff and MaxBackoff default to the Publisher's.
	BaseBackoff time.Duration
	MaxBackoff  time.Duration
	Logf        func(format string, args ...any)

	owners map[string]bool
}

// NewCommandPoller returns a poller when cfg.Controller.Commands is on and the
// Publisher pub was configured; it shares pub's client and host ID.
func NewCommandPoller(cfg Config, pub *Publisher, handler http.Handler, logf func(string, ...any)) *CommandPoller {
	if cfg.Controller == nil || !cfg.Controller.Commands || pub == nil {
		return nil
	}
	return &CommandPoller{Client: pub.Client, HostID: pub.HostID, Handler: handler, Owners: cfg.Owners, Logf: logf}
}

func (p *CommandPoller) logf(format string, args ...any) {
	if p.Logf != nil {
		p.Logf(format, args...)
	}
}

// Run polls until ctx is cancelled. Errors back off as the Publisher's do and
// are logged once per distinct error.
func (p *CommandPoller) Run(ctx context.Context) {
	if p.Client == nil || p.Handler == nil {
		return
	}
	p.owners = ownerSet(p.Owners)
	base, maxDelay := p.BaseBackoff, p.MaxBackoff
	if base <= 0 {
		base = defaultPublishBackoff
	}
	if maxDelay <= 0 {
		maxDelay = defaultPublishMaxBack
	}
	var failures int
	var lastErr string
	for {
		wait, err := p.pollOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			failures++
			wait = backoffDelay(base, maxDelay, failures)
			if msg := err.Error(); failures == 1 || msg != lastErr {
				p.logf("boxd: controller commands failed (retry in %s): %v", wait, err)
				lastErr = msg
			}
		} else if failures > 0 {
			p.logf("boxd: controller commands recovered after %d failure(s)", failures)
			failures, lastErr = 0, ""
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// pollOnce collects and runs the waiting controls, and returns when to ask next.
func (p *CommandPoller) pollOnce(ctx context.Context) (time.Duration, error) {
	resp, err := p.Client.Commands(ctx, p.HostID)
	if err != nil {
		return 0, err
	}
	for _, c := range resp.Commands {
		if ctx.Err() != nil {
			break
		}
		p.answer(ctx, c)
	}
	return pollInterval(resp.PollSec), nil
}

func pollInterval(sec int) time.Duration {
	if sec <= 0 {
		return defaultCommandPoll
	}
	return min(max(time.Duration(sec)*time.Second, minCommandPoll), maxCommandPoll)
}

// answer runs one control, or refuses it, and posts the result.
func (p *CommandPoller) answer(ctx context.Context, c controller.Command) {
	if c.ID == "" {
		p.logf("boxd: controller sent a control without an id; skipped")
		return
	}
	res := p.run(ctx, c)
	rctx, cancel := context.WithTimeout(ctx, commandResultWait)
	defer cancel()
	if err := p.Client.PostResult(rctx, p.HostID, c.ID, res); err != nil {
		p.logf("boxd: dashboard control %s: result not sent: %v", c.ID, err)
	}
}

func (p *CommandPoller) run(ctx context.Context, c controller.Command) controller.CommandResult {
	path, ok := allowedCommand(c.Method, c.Path)
	if !ok {
		p.logf("boxd: dashboard control %s refused: %s %q is not a control", c.ID, c.Method, c.Path)
		return refusal("boxd doesn't take that control from the controller")
	}
	by := strings.TrimSpace(c.By)
	if !p.owners[strings.ToLower(by)] {
		p.logf("boxd: dashboard control %s refused: %q is not an owner", c.ID, by)
		return refusal("this login may not use this host's dashboard")
	}
	body := []byte(c.Body)
	if len(bytes.TrimSpace(body)) == 0 || string(bytes.TrimSpace(body)) == "null" {
		body = []byte("{}")
	}
	req, err := http.NewRequestWithContext(context.WithValue(ctx, controllerCtxKey{}, true), http.MethodPost, "http://boxd"+path, bytes.NewReader(body))
	if err != nil {
		return refusal("bad control path")
	}
	req.RemoteAddr = "127.0.0.1:0"
	req.Header.Set(dash.ControlHeader, "1")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(LoginHeader, by)
	rec := httptest.NewRecorder()
	p.Handler.ServeHTTP(rec, req)
	p.logf("boxd: dashboard control %s: %s by %s answered %d", c.ID, path, by, rec.Code)
	return controller.CommandResult{Status: rec.Code, Body: resultBody(rec.Body.Bytes())}
}

func refusal(msg string) controller.CommandResult {
	b, _ := json.Marshal(dash.ErrorBody{Error: msg, Code: dash.CodeForbidden})
	return controller.CommandResult{Status: http.StatusForbidden, Body: b}
}

// resultBody is a reply as the result's body, at most MaxResultBodyBytes once
// encoded. A JSON reply that fits goes as it is; one that doesn't fit, or
// isn't JSON, goes as a JSON string of its text, cut to fit. An empty reply
// (204) has no body.
func resultBody(b []byte) json.RawMessage {
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return nil
	}
	if json.Valid(b) {
		// Encode as the result will be (compacted, HTML-escaped) to measure it.
		if enc, err := json.Marshal(json.RawMessage(b)); err == nil && len(enc) <= controller.MaxResultBodyBytes {
			return enc
		}
	}
	text := strings.ToValidUTF8(string(b), "")
	for {
		enc, _ := json.Marshal(text)
		if len(enc) <= controller.MaxResultBodyBytes {
			return enc
		}
		// Escapes make the encoding longer than the text: cut in proportion.
		n := min(len(text)-1, len(text)*controller.MaxResultBodyBytes/len(enc))
		text = strings.ToValidUTF8(text[:n], "")
	}
}
