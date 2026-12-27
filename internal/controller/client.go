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

	"github.com/a-Fig/agent-box/internal/dash"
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
	return c.doJSON(ctx, http.MethodPut, "/v1/hosts/"+url.PathEscape(id)+"/state", body, nil)
}

// Hosts calls GET /v1/hosts with the client bearer token.
func (c *Client) Hosts(ctx context.Context) (HostsResponse, error) {
	var out HostsResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/hosts", nil, &out); err != nil {
		return HostsResponse{}, err
	}
	return out, nil
}

// Usage calls GET /v1/usage with the client bearer token.
func (c *Client) Usage(ctx context.Context) (UsageResponse, error) {
	var out UsageResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/usage", nil, &out); err != nil {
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
	if err := c.doJSON(ctx, http.MethodGet, "/v1/hosts/"+url.PathEscape(id)+"/commands", nil, &out); err != nil {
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
	return c.doJSON(ctx, http.MethodPost, "/v1/hosts/"+url.PathEscape(id)+"/commands/"+url.PathEscape(cid)+"/result", body, nil)
}

// CloudPause calls GET /v1/cloud/pause with either bearer token.
func (c *Client) CloudPause(ctx context.Context) (CloudPause, error) {
	var out CloudPause
	if err := c.doJSON(ctx, http.MethodGet, "/v1/cloud/pause", nil, &out); err != nil {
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
	if err := c.doJSON(ctx, http.MethodPut, "/v1/cloud/pause", body, &out); err != nil {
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
	if err := c.doJSON(ctx, http.MethodGet, "/v1/fleet", nil, &out); err != nil {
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
	if err := c.doJSON(ctx, http.MethodPut, "/v1/fleet/priorities", body, &out); err != nil {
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
	if err := c.doJSON(ctx, http.MethodPut, "/v1/hosts/"+url.PathEscape(id)+"/off", body, &out); err != nil {
		return HostOffChange{}, err
	}
	return out, nil
}

// SetHostLimits calls PUT /v1/hosts/{id}/limits with the host bearer token (#564): the limits
// given are set and the others stay. A 404 is a manager from before limits.
func (c *Client) SetHostLimits(ctx context.Context, id string, l HostLimits) (HostLimits, error) {
	if id == "" {
		return HostLimits{}, errors.New("controller: host id is required")
	}
	body, err := json.Marshal(l)
	if err != nil {
		return HostLimits{}, fmt.Errorf("controller: encode host limits: %w", err)
	}
	var out HostLimits
	if err := c.doJSON(ctx, http.MethodPut, "/v1/hosts/"+url.PathEscape(id)+"/limits", body, &out); err != nil {
		return HostLimits{}, err
	}
	return out, nil
}

// AddTicket calls POST /v1/queue with the client bearer token (#844): the run joins the fleet's
// queue, and the answer is a host kept for it or its place. Sending it again only asks again. A 404
// is a manager from before the queue.
func (c *Client) AddTicket(ctx context.Context, t TicketRequest) (TicketAnswer, error) {
	return postQueue[TicketAnswer](ctx, c, "", t)
}

// CheckTickets calls POST /v1/queue/check with either token: a turn for each job named, and a
// minute more for each reservation.
func (c *Client) CheckTickets(ctx context.Context, jobs []string) ([]TicketAnswer, error) {
	out, err := postQueue[TicketAnswers](ctx, c, "/check", map[string]any{"jobs": jobs})
	return out.Tickets, err
}

// StartTicket calls POST /v1/queue/{job}/start with either token, right before the run starts on
// host. A 409 means its reservation ran out, so it must not start.
//
// spend is for a cloud host (#874): the job counts there from now on, unless the host is at its cap
// (409 cap) or its jobs at once (409 busy), and then the ticket waits again.
func (c *Client) StartTicket(ctx context.Context, job, host string, spend *SpendReport) (TicketAnswer, error) {
	body := map[string]any{"host": host}
	if spend != nil {
		body["spend"] = spend
	}
	return postQueue[TicketAnswer](ctx, c, "/"+url.PathEscape(job)+"/start", body)
}

// ReportSpend calls POST /v1/hosts/{id}/spend with the client bearer token (#874), and returns the
// host's month as the manager counts it. A 404 is a manager from before that.
func (c *Client) ReportSpend(ctx context.Context, id string, r SpendReport) (dash.CloudSpend, error) {
	var out dash.CloudSpend
	body, err := json.Marshal(r)
	if err != nil {
		return out, fmt.Errorf("controller: encode spend: %w", err)
	}
	err = c.doJSON(ctx, http.MethodPost, "/v1/hosts/"+url.PathEscape(id)+"/spend", body, &out)
	return out, err
}

// ReleaseTicket calls POST /v1/queue/{job}/release with either token: the host didn't take the run.
// The answer is its next turn.
func (c *Client) ReleaseTicket(ctx context.Context, job string, r TicketRelease) (TicketAnswer, error) {
	return postQueue[TicketAnswer](ctx, c, "/"+url.PathEscape(job)+"/release", r)
}

// FrontTicket calls POST /v1/queue/{job}/front with the host bearer token. A 404 with the code
// not_queued is a run that isn't waiting.
func (c *Client) FrontTicket(ctx context.Context, job, by string) (TicketAnswer, error) {
	return postQueue[TicketAnswer](ctx, c, "/"+url.PathEscape(job)+"/front", map[string]string{"by": by})
}

// DropTicket calls DELETE /v1/queue/{job}: the run is cancelled, or it ended. State is what the
// ticket was. With the host bearer token, one that started is a 409.
func (c *Client) DropTicket(ctx context.Context, job string) (TicketAnswer, error) {
	var out TicketAnswer
	err := c.doJSON(ctx, http.MethodDelete, "/v1/queue/"+url.PathEscape(job), nil, &out)
	return out, err
}

// EndTicket is DropTicket for boxd's own runs (#850): with the host bearer token it ends one that
// started too.
func (c *Client) EndTicket(ctx context.Context, job string) error {
	var out TicketAnswer
	return c.doJSON(ctx, http.MethodDelete, "/v1/queue/"+url.PathEscape(job)+"?ended=1", nil, &out)
}

func postQueue[T any](ctx context.Context, c *Client, path string, req any) (T, error) {
	var out T
	body, err := json.Marshal(req)
	if err != nil {
		return out, fmt.Errorf("controller: encode ticket: %w", err)
	}
	err = c.doJSON(ctx, http.MethodPost, "/v1/queue"+path, body, &out)
	return out, err
}

// Notes calls GET /v1/notes: every host's notes (#478).
func (c *Client) Notes(ctx context.Context) (NotesResponse, error) {
	var out NotesResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/notes", nil, &out); err != nil {
		return NotesResponse{}, err
	}
	return out, nil
}

// HostNotes calls GET /v1/hosts/{id}/notes: one host's notes, rev 0 when it has none. Either token reads them.
func (c *Client) HostNotes(ctx context.Context, id string) (HostNotes, error) {
	var out HostNotes
	if err := c.doJSON(ctx, http.MethodGet, "/v1/hosts/"+id+"/notes", nil, &out); err != nil {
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
	if err := c.doJSON(ctx, method, path, body, &out); err != nil {
		return HostNotes{}, err
	}
	return out, nil
}

// KeptUpload calls POST /v1/kept/{job} with the client bearer token (#855): the address job uploads
// its kept files to, which then last keepFor.
func (c *Client) KeptUpload(ctx context.Context, job string, keepFor time.Duration) (string, error) {
	body, err := json.Marshal(KeptRequest{KeepSec: int64(keepFor / time.Second)})
	if err != nil {
		return "", fmt.Errorf("controller: encode kept request: %w", err)
	}
	var out KeptUpload
	if err := c.doJSON(ctx, http.MethodPost, "/v1/kept/"+url.PathEscape(job), body, &out); err != nil {
		return "", err
	}
	if !strings.HasPrefix(out.Path, "/") {
		return "", errors.New("controller: no upload address in the answer")
	}
	return strings.TrimRight(strings.TrimSpace(c.URL), "/") + out.Path, nil
}

// Kept calls GET /v1/kept/{job} with the client bearer token: a cloud job's kept files, a gzipped
// tar, with dash.KeptUntilHeader. The caller closes the body. A 404 is a job with none. Only ctx
// limits how long it takes, since an archive can be 64 MiB.
func (c *Client) Kept(ctx context.Context, job string) (*http.Response, error) {
	resp, err := c.send(ctx, http.MethodGet, "/v1/kept/"+url.PathEscape(job), nil, true)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		return nil, apiError(resp.StatusCode, b)
	}
	return resp, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, reqBody []byte, dst any) error {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultTimeout)
		defer cancel()
	}
	resp, err := c.send(ctx, method, path, reqBody, false)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("controller: read %s %s: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return apiError(resp.StatusCode, respBytes)
	}

	if dst != nil {
		if err := json.Unmarshal(respBytes, dst); err != nil {
			return fmt.Errorf("controller: decode %s %s: %w", method, path, err)
		}
	}
	return nil
}

// send makes one request. slow lifts the HTTP client's own time limit.
func (c *Client) send(ctx context.Context, method, path string, reqBody []byte, slow bool) (*http.Response, error) {
	base := strings.TrimRight(strings.TrimSpace(c.URL), "/")
	if base == "" {
		return nil, errors.New("controller: URL is required")
	}
	var bodyReader io.Reader
	if reqBody != nil {
		bodyReader = bytes.NewReader(reqBody)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("controller: build request: %w", err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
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
	if slow {
		noRedirect.Timeout = 0
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		return nil, fmt.Errorf("controller: %s %s: %w", method, path, err)
	}
	return resp, nil
}

func apiError(status int, body []byte) error {
	var er ErrorResponse
	if json.Unmarshal(body, &er) == nil && (er.Error != "" || er.Message != "") {
		return &APIError{Status: status, Code: er.Error, Message: er.Message}
	}
	// A body that isn't the error envelope (a proxy's HTML page) is cut, since boxd logs it.
	msg := strings.TrimSpace(string(body))
	if len(msg) > maxErrorMessage {
		msg = msg[:maxErrorMessage] + "…"
	}
	return &APIError{Status: status, Message: msg}
}

var defaultHTTPClient = &http.Client{Timeout: DefaultTimeout}

// maxErrorMessage bounds a non-envelope error body kept in APIError.Message.
const maxErrorMessage = 512
