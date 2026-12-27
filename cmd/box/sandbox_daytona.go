package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/mode"
	"github.com/a-Fig/agent-box/provision/sandbox"
)

// daytonaEndpoint is Daytona's v2 API. v0, at app.daytona.io, is being retired and takes other keys.
const daytonaEndpoint = "https://api.daytona.com"

// Daytona's pay-as-you-go prices for a sandbox that names no CPU type, checked 2026-12-24
// (daytona.com/docs, Pricing). A core is two of a box's CPUs, and the disk is free. They are for the
// region "earth", which is anywhere; a narrower one costs up to twice as much (Regions).
const (
	daytonaCoreHourUSD = 0.101
	daytonaGiBHourUSD  = 0.0162
)

// daytonaLabel marks our sandboxes; daytonaJobLabel holds the job's ID.
const (
	daytonaLabel    = "agent-box"
	daytonaJobLabel = "agent-box-job"
)

// daytonaVolume keeps each repo's commits between sandboxes, a folder a repo. It is a bucket: every
// sandbox sees a file as soon as it is written, and an account needs no approval for one, as it did
// for a disk volume (2026-12-27).
const daytonaVolume = "agent-box-history"

// daytona is the Daytona provider. Its API creates and deletes sandboxes with the account's key.
// Commands and files go to each sandbox's toolbox, at the address (sandboxRef.Host) and with the
// token that creating it returned, so the account's key only ever goes to the API.
type daytona struct {
	endpoint string
	headers  map[string]string
	send     func(*http.Request) (*http.Response, error)
}

func newDaytona(host fleetHost, headers map[string]string, send func(*http.Request) (*http.Response, error)) sandboxProvider {
	return &daytona{endpoint: strings.TrimRight(host.Endpoint, "/"), headers: headers, send: send}
}

// The Starter plan's limits, which are the lowest (daytona.com/docs, Limits, 2026-12-24).
func (d *daytona) limits() sandboxLimits {
	return sandboxLimits{Sizes: []string{"mini", "small", "medium", "large"}, MaxLife: 24 * time.Hour, MaxSandboxes: 100}
}

func (d *daytona) rate(sz mode.Size) float64 {
	return (daytonaCoreHourUSD*float64(sz.CPUs)/2 + daytonaGiBHourUSD*float64(sizeMiB(sz.Memory))/1024) / 3600
}

func sizeMiB(v string) int64 {
	n, _ := mode.ParseBytes(v)
	return n >> 20
}

// call sends one request and returns its successful response. Errors carry Daytona's own message.
func (d *daytona) call(ctx context.Context, headers map[string]string, method, u, contentType string, body io.Reader, size int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
		req.ContentLength = size
	}
	resp, err := d.send(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 == 2 {
		return resp, nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, cloudMaxBodyBytes))
	var e struct{ Code, Message string }
	if json.Unmarshal(raw, &e) != nil || e.Message == "" {
		e.Message = fmt.Sprintf("no message with status %d", resp.StatusCode)
	}
	return nil, &cloudHTTPStatusError{status: resp.StatusCode, code: e.Code, msg: "Daytona: " + e.Message}
}

func (d *daytona) callJSON(ctx context.Context, headers map[string]string, method, u string, in, out any) error {
	var body io.Reader
	var contentType string
	var size int64
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, contentType, size = bytes.NewReader(raw), "application/json", int64(len(raw))
	}
	resp, err := d.call(ctx, headers, method, u, contentType, body, size)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (d *daytona) api(ctx context.Context, method, reqPath string, in, out any) error {
	return d.callJSON(ctx, d.headers, method, d.endpoint+reqPath, in, out)
}

func statusOf(err error) int {
	var se *cloudHTTPStatusError
	if errors.As(err, &se) {
		return se.status
	}
	return 0
}

func (d *daytona) check(ctx context.Context) error {
	return d.api(ctx, http.MethodGet, "/sandboxes/search?limit=1", nil, nil)
}

// daytonaDockerfile carries the toolchain script inside, since an inline Dockerfile can't COPY.
func daytonaDockerfile() string {
	return "FROM ubuntu:24.04\nRUN echo " + base64.StdEncoding.EncodeToString([]byte(sandbox.Toolchain)) +
		" | base64 -d >/tmp/toolchain.sh && bash /tmp/toolchain.sh && rm /tmp/toolchain.sh\n"
}

// image finds the account's image by a name that says what is in it, so a box release with another
// toolchain builds its own. It returns the image's ID: one name can hold a different copy in each
// region, and Daytona then refuses to start it in "earth", the cheapest.
func (d *daytona) image(ctx context.Context, _ mode.Size) (string, error) {
	dockerfile := daytonaDockerfile()
	name := fmt.Sprintf("agent-box-%x", sha256.Sum256([]byte(dockerfile)))[:len("agent-box-")+12]
	built := false
	for {
		var img struct {
			ID, Status string
			Error      *string
		}
		err := d.api(ctx, http.MethodGet, "/images/"+name+"?wait=ready&timeout_ms=30000", nil, &img)
		switch {
		case statusOf(err) == http.StatusNotFound && !built:
		case err != nil:
			return "", fmt.Errorf("find box's image: %w", err)
		case img.Status == "ready":
			return img.ID, nil
		case img.Status == "failed" && built:
			reason := "no reason given"
			if img.Error != nil {
				reason = *img.Error
			}
			return "", fmt.Errorf("building box's image %s failed: %s", name, reason)
		case img.Status == "failed":
			if err := d.api(ctx, http.MethodDelete, "/images/"+img.ID, nil, nil); err != nil {
				return "", fmt.Errorf("remove the image whose build failed: %w", err)
			}
		default:
			continue // the server waited its 30 s
		}
		built = true
		err = d.api(ctx, http.MethodPost, "/images", map[string]any{"name": name, "cpu_arch": "amd64", "dockerfile": dockerfile}, nil)
		if err != nil && statusOf(err) != http.StatusConflict { // another machine started it first
			return "", fmt.Errorf("build box's image: %w", err)
		}
	}
}

func (d *daytona) create(ctx context.Context, spec sandboxSpec) (sandboxRef, error) {
	cores := float64(spec.Size.CPUs) / 2
	mem, disk := sizeMiB(spec.Size.Memory), sizeMiB(spec.Size.Disk)
	var sb struct {
		ID, Status      string
		AccessToken     string `json:"access_token"`
		ToolboxProxyURL string `json:"toolbox_proxy_url"`
	}
	body := map[string]any{
		"image": spec.Image, "cpu_arch": "amd64", "region_id": "earth",
		"idempotency_key": spec.Job, // Daytona wants one from whoever names a region
		"cpu":             cores, "cores_max": cores, "memory_mib": mem, "memory_max_mib": mem, "disk_mib": disk, "disk_max_mib": disk,
		"labels":                 map[string]string{daytonaLabel: "job", daytonaJobLabel: spec.Job},
		"lifecycle_policy":       map[string]any{"timeout_seconds": int(spec.TTL.Seconds()), "on_timeout": "delete"},
		"create_timeout_seconds": 300,
		"wait_seconds":           3, // its most
	}
	if spec.Repo != "" {
		body["volumes"] = []map[string]any{{"volume": daytonaVolume, "mount_path": sandboxHistory, "subpath": spec.Repo}}
	}
	err := d.api(ctx, http.MethodPost, "/sandboxes", body, &sb)
	if s := statusOf(err); spec.Repo != "" && (s == http.StatusNotFound || s == http.StatusForbidden) {
		// No volume yet, or a key that can't use one. Without it a job only uploads more.
		verr := d.api(ctx, http.MethodPost, "/volumes", map[string]any{"name": daytonaVolume, "type": "bucket"}, nil)
		if s == http.StatusForbidden || verr != nil && statusOf(verr) != http.StatusConflict { // 409: another run made it
			delete(body, "volumes")
		}
		body["idempotency_key"] = spec.Job + "-2" // Daytona ties the first to the request that failed
		err = d.api(ctx, http.MethodPost, "/sandboxes", body, &sb)
	}
	if err != nil {
		return sandboxRef{}, err
	}
	ref := sandboxRef{ID: sb.ID, Host: strings.TrimRight(sb.ToolboxProxyURL, "/"), Token: sb.AccessToken}
	if u, err := url.Parse(ref.Host); err != nil || u.Host == "" || u.Scheme != "https" && !net.ParseIP(u.Hostname()).IsLoopback() || ref.Token == "" {
		return ref, fmt.Errorf("Daytona gave no usable address and token for sandbox %s (address %q)", sb.ID, sb.ToolboxProxyURL)
	}
	for sb.Status != "running" {
		if daytonaEnded(sb.Status) {
			return ref, fmt.Errorf("Daytona's sandbox %s ended up %s instead of running", sb.ID, sb.Status)
		}
		if err := d.api(ctx, http.MethodGet, "/sandboxes/"+url.PathEscape(sb.ID)+"?wait=running&timeout_ms=30000", nil, &sb); err != nil {
			return ref, err
		}
	}
	return ref, nil
}

// daytonaEnded: our sandboxes aren't persistent, so none comes back from these.
func daytonaEnded(status string) bool {
	switch status {
	case "stopping", "stopped", "deleting", "deleted", "failed", "lost":
		return true
	}
	return false
}

func (d *daytona) list(ctx context.Context) ([]sandboxInfo, error) {
	var out []sandboxInfo
	q := url.Values{"labels": {`{"` + daytonaLabel + `":"job"}`}, "limit": {"200"}}
	for {
		var page struct {
			Sandboxes []struct {
				ID, Status string
				Labels     map[string]string
			}
			NextCursor *string `json:"next_cursor"`
		}
		if err := d.api(ctx, http.MethodGet, "/sandboxes/search?"+q.Encode(), nil, &page); err != nil {
			return nil, err
		}
		for _, s := range page.Sandboxes {
			if !daytonaEnded(s.Status) {
				out = append(out, sandboxInfo{Ref: sandboxRef{ID: s.ID}, Job: s.Labels[daytonaJobLabel]})
			}
		}
		if page.NextCursor == nil || *page.NextCursor == "" {
			return out, nil
		}
		q.Set("cursor", *page.NextCursor)
	}
}

func (d *daytona) extend(ctx context.Context, ref sandboxRef, life time.Duration) error {
	err := d.api(ctx, http.MethodPatch, "/sandboxes/"+url.PathEscape(ref.ID)+"/lifecycle-policy",
		map[string]any{"timeout_seconds": max(1, int(life.Seconds())), "on_timeout": "delete"}, nil)
	if s := statusOf(err); s == http.StatusNotFound || s == http.StatusConflict { // 409: it is being deleted
		return errSandboxGone
	}
	return err
}

func (d *daytona) keep(ctx context.Context, ref sandboxRef, life time.Duration) error {
	return d.extend(ctx, ref, life)
}

func (d *daytona) kill(ctx context.Context, ref sandboxRef) error {
	err := d.api(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(ref.ID), nil, nil)
	if statusOf(err) == http.StatusNotFound {
		return nil
	}
	return err
}

func (d *daytona) toolbox(ref sandboxRef, reqPath string) (string, map[string]string) {
	return ref.Host + "/" + url.PathEscape(ref.ID) + reqPath, map[string]string{"Authorization": "Bearer " + ref.Token}
}

// toolboxError tells a sandbox that is gone from a toolbox that failed. The API knows; the proxy's word
// alone isn't enough to give up a job that may be running.
func (d *daytona) toolboxError(ctx context.Context, ref sandboxRef, err error) error {
	var se *cloudHTTPStatusError
	if !errors.As(err, &se) {
		return err
	}
	var sb struct{ Status string }
	if aerr := d.api(ctx, http.MethodGet, "/sandboxes/"+url.PathEscape(ref.ID), nil, &sb); statusOf(aerr) == http.StatusNotFound || aerr == nil && daytonaEnded(sb.Status) {
		return errSandboxGone
	}
	if se.status == http.StatusNotFound && se.code == "NOT_FOUND" {
		return fmt.Errorf("Daytona's proxy can't find sandbox %s, which Daytona didn't say is gone", ref.ID) // it may pass
	}
	return err
}

type daytonaProcess struct {
	ID       string
	State    string
	ExitCode *int
	Logs     *daytonaLogs
}

type daytonaLogs struct {
	Frames []struct {
		Channel string
		Data    []byte
	}
	EOF           bool
	TruncatedHead bool
	NextCursor    string
}

func (d *daytona) exec(ctx context.Context, ref sandboxRef, script string) ([]byte, int, error) {
	var p daytonaProcess
	u, headers := d.toolbox(ref, "/processes")
	err := d.callJSON(ctx, headers, http.MethodPost, u+"?waitMs=25000&logs=base64", map[string]any{"argv": []string{"bash", "-c", script}}, &p)
	if err != nil {
		return nil, 0, d.toolboxError(ctx, ref, err)
	}
	proc := u + "/" + url.PathEscape(p.ID)
	for p.State != "terminal" {
		p.Logs = nil
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-time.After(time.Second):
		}
		if err := d.callJSON(ctx, headers, http.MethodGet, proc, nil, &p); err != nil {
			return nil, 0, d.toolboxError(ctx, ref, err)
		}
	}
	if p.ExitCode == nil {
		return nil, 0, errors.New("Daytona ended a command without an exit code")
	}
	var out []byte
	for page := p.Logs; ; {
		if page == nil {
			page = &daytonaLogs{}
			if err := d.callJSON(ctx, headers, http.MethodGet, proc+"/logs?encoding=base64", nil, page); err != nil {
				return nil, 0, d.toolboxError(ctx, ref, err)
			}
		}
		if page.TruncatedHead {
			return nil, 0, errors.New("Daytona dropped the start of a command's output")
		}
		for _, f := range page.Frames {
			if f.Channel == "stdout" {
				out = append(out, f.Data...)
			}
		}
		if page.EOF || page.NextCursor == "" || len(page.Frames) == 0 {
			return out, *p.ExitCode, nil
		}
		next := &daytonaLogs{}
		if err := d.callJSON(ctx, headers, http.MethodGet, proc+"/logs?encoding=base64&cursor="+url.QueryEscape(page.NextCursor), nil, next); err != nil {
			return nil, 0, d.toolboxError(ctx, ref, err)
		}
		page = next
	}
}

func (d *daytona) write(ctx context.Context, ref sandboxRef, p string, body io.ReadSeeker) error {
	size, err := body.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		return err
	}
	// The multipart form is written around the body, so its length is known before it is sent.
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	if _, err := mw.CreateFormFile("file", "file"); err != nil {
		return err
	}
	head := form.Len()
	if err := mw.Close(); err != nil {
		return err
	}
	raw := form.Bytes()
	u, headers := d.toolbox(ref, "/files/upload?path="+url.QueryEscape(p))
	resp, err := d.call(ctx, headers, http.MethodPost, u, mw.FormDataContentType(),
		io.MultiReader(bytes.NewReader(raw[:head]), body, bytes.NewReader(raw[head:])), size+int64(len(raw)))
	if err != nil {
		return d.toolboxError(ctx, ref, err)
	}
	return resp.Body.Close()
}

func (d *daytona) read(ctx context.Context, ref sandboxRef, p string) (io.ReadCloser, error) {
	u, headers := d.toolbox(ref, "/files/download?path="+url.QueryEscape(p))
	resp, err := d.call(ctx, headers, http.MethodGet, u, "", nil, 0)
	if err != nil {
		return nil, d.toolboxError(ctx, ref, err)
	}
	return resp.Body, nil
}
