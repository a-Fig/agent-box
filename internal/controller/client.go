package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultTimeout bounds controller HTTP requests when the caller's context has no deadline.
const DefaultTimeout = 10 * time.Second

const maxResponseBytes = 4 << 20

// Client talks to a controller-v1 server over HTTP+JSON.
type Client struct {
	URL   string
	Token string
	HTTP  *http.Client
}

// Health calls GET /v1/health.
func (c *Client) Health(ctx context.Context) (HealthResponse, error) {
	var out HealthResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/health", false, nil, &out); err != nil {
		return HealthResponse{}, err
	}
	return out, nil
}

// PutState calls PUT /v1/hosts/{id}/state with the host bearer token.
func (c *Client) PutState(ctx context.Context, id string, req PutStateRequest) error {
	if id == "" {
		return errors.New("controller: host id is required")
	}
	if req.ID == "" {
		req.ID = id
	}
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("controller: encode put state: %w", err)
	}
	return c.doJSON(ctx, http.MethodPut, "/v1/hosts/"+url.PathEscape(id)+"/state", true, body, nil)
}

// Hosts calls GET /v1/hosts with the client bearer token.
func (c *Client) Hosts(ctx context.Context) (HostsResponse, error) {
	var out HostsResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/hosts", true, nil, &out); err != nil {
		return HostsResponse{}, err
	}
	return out, nil
}

// Usage calls GET /v1/usage with the client bearer token.
func (c *Client) Usage(ctx context.Context) (UsageResponse, error) {
	var out UsageResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/usage", true, nil, &out); err != nil {
		return UsageResponse{}, err
	}
	return out, nil
}

// Commands calls GET /v1/hosts/{id}/commands with the host bearer token. The
// controller marks the returned commands collected.
func (c *Client) Commands(ctx context.Context, id string) (CommandsResponse, error) {
	if id == "" {
		return CommandsResponse{}, errors.New("controller: host id is required")
	}
	var out CommandsResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/hosts/"+url.PathEscape(id)+"/commands", true, nil, &out); err != nil {
		return CommandsResponse{}, err
	}
	return out, nil
}

// PostResult calls POST /v1/hosts/{id}/commands/{cid}/result with the host bearer token.
func (c *Client) PostResult(ctx context.Context, id, cid string, res CommandResult) error {
	if id == "" || cid == "" {
		return errors.New("controller: host id and command id are required")
	}
	body, err := json.Marshal(res)
	if err != nil {
		return fmt.Errorf("controller: encode command result: %w", err)
	}
	return c.doJSON(ctx, http.MethodPost, "/v1/hosts/"+url.PathEscape(id)+"/commands/"+url.PathEscape(cid)+"/result", true, body, nil)
}

// CloudPause calls GET /v1/cloud/pause with either bearer token.
func (c *Client) CloudPause(ctx context.Context) (CloudPause, error) {
	var out CloudPause
	if err := c.doJSON(ctx, http.MethodGet, "/v1/cloud/pause", true, nil, &out); err != nil {
		return CloudPause{}, err
	}
	return out, nil
}

// SetCloudPause calls PUT /v1/cloud/pause with the host bearer token and
// returns the pause as the controller now holds it.
func (c *Client) SetCloudPause(ctx context.Context, paused bool, by string) (CloudPause, error) {
	body, err := json.Marshal(CloudPause{Paused: paused, By: by})
	if err != nil {
		return CloudPause{}, fmt.Errorf("controller: encode cloud pause: %w", err)
	}
	var out CloudPause
	if err := c.doJSON(ctx, http.MethodPut, "/v1/cloud/pause", true, body, &out); err != nil {
		return CloudPause{}, err
	}
	return out, nil
}

// Fleet calls GET /v1/fleet with either bearer token: the cloud pause and the
// tier list (#537). A 404 or 405 is a manager from before #537: read the pause
// from CloudPause then. Any other error means neither can be trusted, so the
// pause is taken as on, as CloudPause's errors are.
func (c *Client) Fleet(ctx context.Context) (Fleet, error) {
	var out Fleet
	if err := c.doJSON(ctx, http.MethodGet, "/v1/fleet", true, nil, &out); err != nil {
		return Fleet{}, err
	}
	return out, nil
}

// PutPriorities calls PUT /v1/fleet/priorities with the host bearer token. hosts
// replaces the whole list (nil clears it, as an empty map does), and the
// answer is the list as the manager now holds it.
func (c *Client) PutPriorities(ctx context.Context, hosts map[string]int, by string) (Priorities, error) {
	if hosts == nil {
		hosts = map[string]int{}
	}
	body, err := json.Marshal(Priorities{Hosts: hosts, By: by})
	if err != nil {
		return Priorities{}, fmt.Errorf("controller: encode priorities: %w", err)
	}
	var out Priorities
	if err := c.doJSON(ctx, http.MethodPut, "/v1/fleet/priorities", true, body, &out); err != nil {
		return Priorities{}, err
	}
	return out, nil
}

// SetHostOff calls PUT /v1/hosts/{id}/off with the host bearer token (#567).
// A 404 is a manager from before #567.
func (c *Client) SetHostOff(ctx context.Context, id string, off bool, by string) (HostOffChange, error) {
	if id == "" {
		return HostOffChange{}, errors.New("controller: host id is required")
	}
	body, err := json.Marshal(HostOffChange{Off: &off, By: by})
	if err != nil {
		return HostOffChange{}, fmt.Errorf("controller: encode host off: %w", err)
	}
	var out HostOffChange
	if err := c.doJSON(ctx, http.MethodPut, "/v1/hosts/"+url.PathEscape(id)+"/off", true, body, &out); err != nil {
		return HostOffChange{}, err
	}
	return out, nil
}

// Notes calls GET /v1/notes: every host's notes (#478).
func (c *Client) Notes(ctx context.Context) (NotesResponse, error) {
	var out NotesResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/notes", true, nil, &out); err != nil {
		return NotesResponse{}, err
	}
	return out, nil
}

// HostNotes calls GET /v1/hosts/{id}/notes: one host's notes, rev 0 when it has none. Either token reads them.
func (c *Client) HostNotes(ctx context.Context, id string) (HostNotes, error) {
	var out HostNotes
	if err := c.doJSON(ctx, http.MethodGet, "/v1/hosts/"+id+"/notes", true, nil, &out); err != nil {
		return HostNotes{}, err
	}
	return out, nil
}

// PutNotes calls PUT /v1/hosts/{id}/notes with the client token. A notes
// change since req.Rev is an *APIError with status 409.
func (c *Client) PutNotes(ctx context.Context, id string, req PutNotesRequest) (HostNotes, error) {
	return c.writeNotes(ctx, http.MethodPut, "/v1/hosts/"+id+"/notes", req)
}

// AppendNote calls POST /v1/hosts/{id}/notes/log with the client token.
func (c *Client) AppendNote(ctx context.Context, id string, req AppendNoteRequest) (HostNotes, error) {
	return c.writeNotes(ctx, http.MethodPost, "/v1/hosts/"+id+"/notes/log", req)
}

func (c *Client) writeNotes(ctx context.Context, method, path string, req any) (HostNotes, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return HostNotes{}, fmt.Errorf("controller: encode notes: %w", err)
	}
	var out HostNotes
	if err := c.doJSON(ctx, method, path, true, body, &out); err != nil {
		return HostNotes{}, err
	}
	return out, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, auth bool, reqBody []byte, dst any) error {
	base := strings.TrimRight(strings.TrimSpace(c.URL), "/")
	if base == "" {
		return errors.New("controller: URL is required")
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultTimeout)
		defer cancel()
	}

	var bodyReader io.Reader
	if reqBody != nil {
		bodyReader = bytes.NewReader(reqBody)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, bodyReader)
	if err != nil {
		return fmt.Errorf("controller: build request: %w", err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth && c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = defaultHTTPClient
	}
	// Never follow a redirect: Go keeps Authorization on a same-host redirect even from https to
	// http, which would send the token in cleartext. A 3xx comes back as an error below, as the
	// cloud runner's client does (cmd/box/cloudhost.go).
	noRedirect := *httpClient
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := noRedirect.Do(req)
	if err != nil {
		return fmt.Errorf("controller: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		if err != nil {
			return fmt.Errorf("controller: read %s %s: %w", method, path, err)
		}
		var er ErrorResponse
		if json.Unmarshal(respBytes, &er) == nil && (er.Error != "" || er.Message != "") {
			return &APIError{Status: resp.StatusCode, Code: er.Error, Message: er.Message}
		}
		// A body that isn't the error envelope (a proxy's HTML page) is cut, since boxd logs it.
		msg := strings.TrimSpace(string(respBytes))
		if len(msg) > maxErrorMessage {
			msg = msg[:maxErrorMessage] + "…"
		}
		return &APIError{Status: resp.StatusCode, Message: msg}
	}

	if dst != nil {
		respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		if err != nil {
			return fmt.Errorf("controller: read %s %s: %w", method, path, err)
		}
		if err := json.Unmarshal(respBytes, dst); err != nil {
			return fmt.Errorf("controller: decode %s %s: %w", method, path, err)
		}
	} else {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	}
	return nil
}

var defaultHTTPClient = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 8
	return &http.Client{Timeout: DefaultTimeout, Transport: tr}
}()

// maxErrorMessage bounds a non-envelope error body kept in APIError.Message.
const maxErrorMessage = 512
