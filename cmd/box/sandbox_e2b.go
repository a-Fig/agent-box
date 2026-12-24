package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/mode"
	"github.com/a-Fig/agent-box/provision/sandbox"
)

// E2B (https://e2b.dev) as a sandboxProvider (#772), over its HTTP API: api.e2b.app makes and ends
// sandboxes, and envd, a daemon inside each one, runs commands and holds files. Its own SDKs are
// JavaScript and Python; box needs a dozen calls of theirs. Facts are from its OpenAPI spec and SDK
// source, read 2026-12-24.

const (
	e2bEndpoint = "https://api.e2b.app"
	e2bEnvdPort = 49983

	// Per second a sandbox runs, for the CPUs and memory it was made with. Paused costs nothing.
	// https://e2b.dev/pricing, 2026-12-24.
	e2bUSDPerCPUSec = 0.000014
	e2bUSDPerGiBSec = 0.0000045

	// e2bMaxLife is how long a sandbox may run after its job's upload. Hobby ends one an hour after it
	// started, so this leaves five minutes for the upload. Pro allows a day, and nothing in the API
	// says which plan a key is on.
	e2bMaxLife = 55 * time.Minute
	// e2bRetention is how long a paused sandbox keeps its files: the least E2B takes is an hour.
	e2bRetention = time.Hour
	// e2bResume is how long a paused sandbox runs again when something reads from it, if keep
	// doesn't pause it sooner.
	e2bResume = 10 * time.Minute

	e2bLabel    = "agent-box"
	e2bJobLabel = "agent-box-job"

	// e2bMaxDiskGiB is the most free disk Hobby allows, less than a medium or large box has on the PC.
	e2bMaxDiskGiB = 25
)

type e2bProvider struct {
	endpoint string
	headers  map[string]string // the account's API key
	send     func(*http.Request) (*http.Response, error)
	envdURL  func(ref sandboxRef) string // tests point it at a fake
	pause1   time.Duration               // between polls and retries; tests shorten it
}

func newE2B(host fleetHost, headers map[string]string, send func(*http.Request) (*http.Response, error)) sandboxProvider {
	return &e2bProvider{
		endpoint: strings.TrimRight(host.Endpoint, "/"), headers: headers, send: send, pause1: 2 * time.Second,
		envdURL: func(ref sandboxRef) string {
			return fmt.Sprintf("https://%d-%s.%s", e2bEnvdPort, ref.ID, cmp.Or(ref.Host, "e2b.app"))
		},
	}
}

func (p *e2bProvider) limits() sandboxLimits {
	return sandboxLimits{
		Sizes: []string{"mini", "small", "medium", "large"}, MaxLife: e2bMaxLife, MaxSandboxes: 10,
		KeepFree: true, ReadableAfter: e2bRetention,
	}
}

func e2bStatus(err error) int {
	var e *cloudHTTPStatusError
	if errors.As(err, &e) {
		return e.status
	}
	return 0
}

// e2bCode is the error_code E2B gave with err.
func e2bCode(err error) string {
	var e *cloudHTTPStatusError
	if errors.As(err, &e) {
		return e.code
	}
	return ""
}

// e2bGone is err, or errSandboxGone when it says E2B has no such sandbox.
func e2bGone(err error) error {
	if e2bStatus(err) == http.StatusNotFound {
		return errSandboxGone
	}
	return err
}

// call is one request to the control API: in, when not nil, goes as JSON, and the answer comes back
// into out. A 429, 502, 503 or 504 is tried again, because every call here is harmless to repeat:
// starting a build or a sandbox has an idempotency key, registering a build replaces one nobody
// started, and the other POSTs only set a state. A pause answers 503 when its node is busy. Sent
// again with its key, a request that is still running answers 409.
func (p *e2bProvider) call(ctx context.Context, method, path string, header map[string]string, in, out any) (http.Header, error) {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return nil, err
		}
	}
	for try := 0; ; try++ {
		req, err := http.NewRequestWithContext(ctx, method, p.endpoint+path, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		for k, v := range p.headers {
			req.Header.Set(k, v)
		}
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range header {
			req.Header.Set(k, v)
		}
		res, err := p.send(req)
		if err != nil {
			return nil, fmt.Errorf("E2B: %w", err)
		}
		err = e2bAnswer(res, out)
		code := e2bStatus(err)
		if code == http.StatusUnauthorized {
			err = &cloudHTTPStatusError{status: code, msg: "E2B refused the API key; box setup e2b takes a new one"}
		}
		if try == 3 || !(code == http.StatusTooManyRequests || code >= 502 && code <= 504 || e2bCode(err) == "idempotency_in_progress") {
			return res.Header, err
		}
		wait := p.pause1 << try
		if s, aerr := strconv.Atoi(res.Header.Get("Retry-After")); aerr == nil {
			wait = min(time.Duration(s)*time.Second, 30*time.Second)
		}
		if serr := sleepCtx(ctx, wait); serr != nil {
			return res.Header, err
		}
	}
}

// e2bAnswer reads res into out, or as the error it is, and closes it.
func e2bAnswer(res *http.Response, out any) error {
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		var e struct {
			Code    string `json:"error_code"`
			Message string `json:"message"`
		}
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		if json.Unmarshal(b, &e) != nil {
			e.Message = strings.TrimSpace(string(b[:min(len(b), 300)]))
		}
		msg := fmt.Sprintf("E2B answered %d: %s", res.StatusCode, cmp.Or(e.Message, http.StatusText(res.StatusCode)))
		return &cloudHTTPStatusError{status: res.StatusCode, code: e.Code, msg: msg}
	}
	if out == nil {
		_, err := io.Copy(io.Discard, res.Body)
		return err
	}
	return json.NewDecoder(res.Body).Decode(out)
}

func (p *e2bProvider) check(ctx context.Context) error {
	_, err := p.call(ctx, http.MethodGet, "/v2/sandboxes?limit=1", nil, nil, nil)
	return err
}

func (p *e2bProvider) rate(size mode.Size) float64 {
	return float64(size.CPUs)*e2bUSDPerCPUSec + float64(e2bGiB(size.Memory))*e2bUSDPerGiBSec
}

// e2bGiB reads the size table's "4GiB".
func e2bGiB(s string) int64 {
	n, _ := mode.ParseBytes(s)
	return n >> 30
}

type e2bTemplate struct {
	TemplateID  string `json:"templateID"`
	BuildID     string `json:"buildID"`
	BuildStatus string `json:"buildStatus"`
	// DefaultBuild is there once a build is ready to start sandboxes from.
	DefaultBuild *struct{} `json:"defaultBuild"`
}

type e2bStep struct {
	Type string   `json:"type"`
	Args []string `json:"args"`
}

// image is the name of size's template, built first when this account hasn't got it. A template
// fixes the CPUs and memory (resizable ones are a private beta), so each size has its own, and
// its name holds a hash of what went into it: a box that installs something else builds another.
func (p *e2bProvider) image(ctx context.Context, size mode.Size) (string, error) {
	// As base64, so how the builder's shell reads a script of many lines doesn't matter.
	script := base64.StdEncoding.EncodeToString([]byte(sandbox.Toolchain))
	start := map[string]any{
		"fromImage": "ubuntu:24.04",
		"steps":     []e2bStep{{Type: "RUN", Args: []string{"echo " + script + " | base64 -d | bash", "root"}}},
	}
	create := map[string]any{
		"cpuCount": size.CPUs, "memoryMB": e2bGiB(size.Memory) << 10, "minFreeDiskMb": min(e2bGiB(size.Disk), e2bMaxDiskGiB) << 10,
	}
	recipe, err := json.Marshal([]any{start, create})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(recipe)
	name := "agent-box-" + size.Name + "-" + hex.EncodeToString(sum[:6])

	var t e2bTemplate
	for {
		t = e2bTemplate{}
		if _, err := p.call(ctx, http.MethodGet, "/v2/templates/"+name, nil, nil, &t); err != nil && e2bStatus(err) != http.StatusNotFound {
			return "", err
		}
		if t.DefaultBuild != nil {
			return name, nil
		}
		// Another box's build is waited for, as a second one of the same name cancels it. One that is
		// only registered ("waiting") isn't: its box may have gone before starting it.
		if t.BuildStatus != "building" {
			break
		}
		if err := sleepCtx(ctx, p.pause1); err != nil {
			return "", err
		}
	}

	create["name"] = name
	if _, err := p.call(ctx, http.MethodPost, "/v3/templates", nil, create, &t); err != nil {
		return "", fmt.Errorf("making the %s template: %w", size.Name, err)
	}
	build := url.PathEscape(t.TemplateID) + "/builds/" + url.PathEscape(t.BuildID)
	key := map[string]string{"Idempotency-Key": "agent-box-" + t.BuildID}
	if _, err := p.call(ctx, http.MethodPost, "/v2/templates/"+build, key, start, nil); err != nil {
		return "", fmt.Errorf("building the %s template: %w", size.Name, err)
	}
	for {
		var b struct {
			Status string `json:"status"`
			Reason struct {
				Message string `json:"message"`
			} `json:"reason"`
		}
		if _, err := p.call(ctx, http.MethodGet, "/templates/"+build+"/status?limit=0", nil, nil, &b); err != nil {
			return "", fmt.Errorf("building the %s template: %w", size.Name, err)
		}
		switch b.Status {
		case "ready":
			return name, nil
		case "error":
			return "", fmt.Errorf("E2B couldn't build the %s template: %s", size.Name, cmp.Or(b.Reason.Message, "it gave no reason"))
		}
		if err := sleepCtx(ctx, p.pause1); err != nil {
			return "", err
		}
	}
}

// e2bSandbox is a sandbox as E2B's create, get, list and connect answer it, each with a part.
type e2bSandbox struct {
	SandboxID string            `json:"sandboxID"`
	Token     string            `json:"envdAccessToken"`
	Domain    string            `json:"domain"`
	Metadata  map[string]string `json:"metadata"`
	State     string            `json:"state"`
}

func (s e2bSandbox) ref() sandboxRef {
	return sandboxRef{ID: s.SandboxID, Host: s.Domain, Token: s.Token}
}

// create starts a job's sandbox. Its idempotency key lets call send it again after an outage without
// starting two. At its TTL the sandbox pauses rather than going, so how a job ended can be read for
// e2bRetention more, and then E2B deletes it.
func (p *e2bProvider) create(ctx context.Context, s sandboxSpec) (sandboxRef, error) {
	in := map[string]any{
		"templateID": s.Image, "timeout": int(s.TTL.Seconds()),
		"metadata":  map[string]string{e2bLabel: "1", e2bJobLabel: s.Job},
		"autoPause": true, "pausedRetentionSeconds": int(e2bRetention.Seconds()),
	}
	sum := sha256.Sum256([]byte(s.Job)) // a key is [a-z0-9-], a job ID isn't
	key := map[string]string{"Idempotency-Key": "agent-box-" + hex.EncodeToString(sum[:])}
	var got e2bSandbox
	if _, err := p.call(ctx, http.MethodPost, "/v2/sandboxes", key, in, &got); err != nil {
		if strings.HasPrefix(e2bCode(err), "idempotency_") {
			// An earlier try is still running, or ended nobody knows how: not a refusal, so not a status.
			err = fmt.Errorf("E2B may have started the sandbox: %v", err)
		}
		return sandboxRef{}, err
	}
	return got.ref(), nil
}

// list is every sandbox box made on this account, running and paused.
func (p *e2bProvider) list(ctx context.Context) ([]sandboxInfo, error) {
	q := url.Values{"metadata": {e2bLabel + "=1"}, "state": {"running,paused"}, "limit": {"100"}}
	var out []sandboxInfo
	for {
		var page []e2bSandbox
		h, err := p.call(ctx, http.MethodGet, "/v2/sandboxes?"+q.Encode(), nil, nil, &page)
		if err != nil {
			return nil, err
		}
		for _, s := range page {
			out = append(out, sandboxInfo{Ref: s.ref(), Job: s.Metadata[e2bJobLabel]})
		}
		next := h.Get("X-Next-Token")
		if next == "" || len(page) == 0 {
			return out, nil
		}
		q.Set("nextToken", next)
	}
}

func (p *e2bProvider) kill(ctx context.Context, ref sandboxRef) error {
	_, err := p.call(ctx, http.MethodDelete, e2bPath(ref), nil, nil, nil)
	if e2bStatus(err) == http.StatusNotFound {
		return nil
	}
	return err
}

func e2bPath(ref sandboxRef) string { return "/sandboxes/" + url.PathEscape(ref.ID) }

// keep pauses the sandbox, which ends its cost, and leaves its files for d, or for the hour that is
// the least E2B takes. One that is paused already answers 409.
func (p *e2bProvider) keep(ctx context.Context, ref sandboxRef, d time.Duration) error {
	if d > e2bRetention {
		in := map[string]any{"pausedRetentionSeconds": int(d.Seconds())}
		if _, err := p.call(ctx, http.MethodPut, e2bPath(ref)+"/paused-retention", nil, in, nil); err != nil {
			return e2bGone(err)
		}
	}
	_, err := p.call(ctx, http.MethodPost, e2bPath(ref)+"/pause", nil, map[string]any{}, nil)
	if e2bStatus(err) == http.StatusConflict {
		return nil
	}
	return e2bGone(err)
}

func (p *e2bProvider) extend(ctx context.Context, ref sandboxRef, d time.Duration) error {
	_, err := p.call(ctx, http.MethodPost, e2bPath(ref)+"/timeout", nil, map[string]any{"timeout": int(d.Seconds())}, nil)
	return e2bGone(err)
}

// wake is where the sandbox is now, resumed for e2bResume if it was paused.
func (p *e2bProvider) wake(ctx context.Context, ref sandboxRef) (sandboxRef, error) {
	var s e2bSandbox
	if _, err := p.call(ctx, http.MethodGet, e2bPath(ref), nil, nil, &s); err != nil {
		return ref, e2bGone(err)
	}
	if s.State == "paused" {
		in := map[string]any{"timeout": int(e2bResume.Seconds())}
		if _, err := p.call(ctx, http.MethodPost, "/v2"+e2bPath(ref)+"/connect", nil, in, &s); err != nil {
			return ref, e2bGone(err)
		}
		return s.ref(), nil
	}
	if now := s.ref(); now.Token != ref.Token || p.envdURL(now) != p.envdURL(ref) {
		return now, nil
	}
	return ref, errE2BSame
}

var errE2BSame = errors.New("the sandbox is running where it was")

// envd is one request to a sandbox's envd, as root: a sandbox runs one job, as root like a box on
// the PC. The caller closes the answer, which is a 200. One that fails is sent once more if the
// sandbox turns out to be paused, or to have moved.
func (p *e2bProvider) envd(ctx context.Context, ref sandboxRef, method, path, contentType string, body io.ReadSeeker) (*http.Response, error) {
	res, err := p.envdOnce(ctx, ref, method, path, contentType, body)
	if err == nil || ctx.Err() != nil {
		return res, err
	}
	ref, werr := p.wake(ctx, ref)
	if errors.Is(werr, errE2BSame) {
		return nil, err
	}
	if werr != nil {
		return nil, werr
	}
	if body != nil {
		if _, err := body.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
	}
	return p.envdOnce(ctx, ref, method, path, contentType, body)
}

func (p *e2bProvider) envdOnce(ctx context.Context, ref sandboxRef, method, path, contentType string, body io.ReadSeeker) (*http.Response, error) {
	var send io.Reader
	if body != nil {
		send = io.NopCloser(body) // the client would close a file, which may be needed again
	}
	req, err := http.NewRequestWithContext(ctx, method, p.envdURL(ref)+path, send)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Access-Token", ref.Token)
	req.SetBasicAuth("root", "")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if strings.HasPrefix(contentType, "application/connect+") {
		req.Header.Set("Connect-Protocol-Version", "1")
	}
	res, err := p.send(req)
	if err != nil {
		return nil, fmt.Errorf("E2B sandbox %s: %w", ref.ID, err)
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sandbox %s: %w", ref.ID, e2bAnswer(res, nil))
	}
	return res, nil
}

func (p *e2bProvider) read(ctx context.Context, ref sandboxRef, path string) (io.ReadCloser, error) {
	res, err := p.envd(ctx, ref, http.MethodGet, e2bFile(path), "", nil)
	if err != nil {
		return nil, err
	}
	return res.Body, nil
}

func (p *e2bProvider) write(ctx context.Context, ref sandboxRef, path string, body io.ReadSeeker) error {
	res, err := p.envd(ctx, ref, http.MethodPost, e2bFile(path), "application/octet-stream", body)
	if err != nil {
		return err
	}
	return e2bAnswer(res, nil)
}

func e2bFile(path string) string {
	return "/files?" + url.Values{"path": {path}, "username": {"root"}}.Encode()
}

// exec runs script in bash and waits for it. envd speaks Connect
// (https://connectrpc.com/docs/protocol): the request and each event of the answer is a flags byte,
// a length and that much JSON.
func (p *e2bProvider) exec(ctx context.Context, ref sandboxRef, script string) ([]byte, int, error) {
	msg, err := json.Marshal(map[string]any{
		"process": map[string]any{"cmd": "/bin/bash", "args": []string{"-c", script}, "cwd": "/"},
		"stdin":   false,
	})
	if err != nil {
		return nil, 0, err
	}
	body := binary.BigEndian.AppendUint32([]byte{0}, uint32(len(msg)))
	res, err := p.envd(ctx, ref, http.MethodPost, "/process.Process/Start", "application/connect+json", bytes.NewReader(append(body, msg...)))
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	fail := func(err error) ([]byte, int, error) {
		return nil, 0, fmt.Errorf("sandbox %s: running a command: %w", ref.ID, err)
	}
	var stdout []byte
	for {
		var head [5]byte
		if _, err := io.ReadFull(res.Body, head[:]); err != nil {
			return fail(err)
		}
		n := binary.BigEndian.Uint32(head[1:])
		if n > 16<<20 {
			return fail(fmt.Errorf("envd sent a %d-byte event", n))
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(res.Body, b); err != nil {
			return fail(err)
		}
		if head[0]&2 != 0 { // the stream's last message, before any end event
			var end struct {
				Error *struct{ Code, Message string }
			}
			if json.Unmarshal(b, &end) == nil && end.Error != nil {
				return fail(fmt.Errorf("%s: %s", end.Error.Code, end.Error.Message))
			}
			return fail(io.ErrUnexpectedEOF)
		}
		var m struct {
			Event struct {
				Data struct{ Stdout []byte }
				End  *struct {
					ExitCode int
					Exited   bool
					Status   string
				}
			}
		}
		if err := json.Unmarshal(b, &m); err != nil {
			return fail(err)
		}
		stdout = append(stdout, m.Event.Data.Stdout...)
		if end := m.Event.End; end != nil {
			if !end.Exited {
				return fail(fmt.Errorf("it was ended: %s", end.Status))
			}
			return stdout, end.ExitCode, nil
		}
	}
}
