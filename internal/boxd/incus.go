package boxd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
)

// Incus is what boxd needs from Incus, all of it in project agents. The real
// one is Socket; tests use a fake.
type Incus interface {
	// Instances lists the project's instances with their state.
	Instances(ctx context.Context) ([]Instance, error)
	// InstanceUIDs maps each instance's name to its boxUID, without reading
	// state: Incus reads every instance's state for Instances, stopped ones
	// too, which made it about six times the cost on the PC (#243).
	InstanceUIDs(ctx context.Context) (map[string]string, error)
	// Project reads the project's config and its resource counters.
	Project(ctx context.Context) (Project, error)
	// Exec runs a bash script in a running instance and returns its stdout.
	// A non-zero exit is an *ExitError.
	Exec(ctx context.Context, name, script string, args ...string) ([]byte, error)
	// FileRange reads a bounded byte range without starting the instance.
	// It returns the full file size, including when offset is past EOF.
	FileRange(ctx context.Context, name, path string, offset, limit int64) ([]byte, int64, error)
	// FileStream reads a whole file without starting the instance (#461). The caller closes it.
	FileStream(ctx context.Context, name, path string) (io.ReadCloser, error)
	// InstanceBusy reports whether Incus has a pending operation for the instance.
	InstanceBusy(ctx context.Context, name string) (bool, error)
	// CLI runs `incus <args...>` in the project, with stdin (often ""), for
	// what starting a queued job takes: launch, file push, config set, exec.
	CLI(ctx context.Context, stdin string, args ...string) ([]byte, error)
	// SetConfigIf merges the chosen config keys while the instance's ETag
	// matches the read. It reads and decides again on a conflict. A nil map
	// or a missing instance skips the write.
	SetConfigIf(ctx context.Context, name string, decide func(Instance) map[string]string) (bool, error)
}

// Instance is the part of GET /1.0/instances?recursion=1 or 2 boxd reads (State only with 2).
type Instance struct {
	Name           string            `json:"name"`
	Status         string            `json:"status"` // Running, Frozen, Stopped, ...
	Config         map[string]string `json:"config"`
	ExpandedConfig map[string]string `json:"expanded_config"`
	CreatedAt      time.Time         `json:"created_at"`
	State          *InstanceState    `json:"state"`
}

// InstanceState is the instance's state in that listing; Incus gives none for one it can't read.
type InstanceState struct {
	Pid    int64 `json:"pid"`
	Memory struct {
		Usage int64 `json:"usage"`
	} `json:"memory"`
	CPU struct {
		Usage int64 `json:"usage"` // nanoseconds of CPU time
	} `json:"cpu"`
	Network map[string]struct {
		Addresses []struct {
			Family  string `json:"family"` // inet, inet6
			Address string `json:"address"`
			Scope   string `json:"scope"` // global, link, local
		} `json:"addresses"`
	} `json:"network"`
}

// Project is the project's config and GET /1.0/projects/agents/state.
type Project struct {
	Config    map[string]string
	Resources map[string]struct {
		Limit int64 `json:"limit"`
		Usage int64 `json:"usage"`
	}
}

// ExitError is a script that exited non-zero.
type ExitError struct {
	Code   int
	Stderr string
}

func (e *ExitError) Error() string {
	return fmt.Sprintf("exit %d: %s", e.Code, strings.TrimSpace(e.Stderr))
}

// Socket talks to Incus's REST API on its unix socket, and runs exec through
// the incus command: exec over REST needs a WebSocket client, which the
// standard library doesn't have (docs/ui.md, "Watching Incus").
type Socket struct {
	Path         string // /var/lib/incus/unix.socket
	Proj         string // the project, agents
	client       *http.Client
	streamClient *http.Client
}

// singleInstanceIncus is implemented by Socket so single-box lookups can use
// GET /1.0/instances/{name} instead of listing all instances with recursion=2.
type singleInstanceIncus interface {
	Instance(ctx context.Context, name string) (Instance, bool, error)
}

func getInstance(ctx context.Context, inc Incus, name string) (Instance, bool, error) {
	if s, ok := inc.(singleInstanceIncus); ok {
		return s.Instance(ctx, name)
	}
	ins, err := inc.Instances(ctx)
	if err != nil {
		return Instance{}, false, err
	}
	for _, in := range ins {
		if in.Name == name {
			return in, true, nil
		}
	}
	return Instance{}, false, nil
}

func drainAndClose(r io.ReadCloser) {
	if r == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(r, 64<<10))
	_ = r.Close()
}

// NewSocket makes a client for the socket at path.
func NewSocket(path, project string) *Socket {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
		MaxIdleConns:        32,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true,
	}
	return &Socket{
		Path:         path,
		Proj:         project,
		client:       &http.Client{Timeout: 10 * time.Second, Transport: tr},
		streamClient: &http.Client{Transport: tr},
	}
}

func (s *Socket) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", "http://incus"+path, nil)
	if err != nil {
		return err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode != http.StatusOK {
		var errEnv struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&errEnv)
		return fmt.Errorf("incus %s: %s: %s", path, resp.Status, errEnv.Error)
	}
	env := struct {
		Metadata any `json:"metadata"`
	}{Metadata: out}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return fmt.Errorf("incus %s: %w", path, err)
	}
	return nil
}

func (s *Socket) Instance(ctx context.Context, name string) (Instance, bool, error) {
	path := "/1.0/instances/" + url.PathEscape(name) + "?recursion=1&project=" + url.QueryEscape(s.Proj)
	req, err := http.NewRequestWithContext(ctx, "GET", "http://incus"+path, nil)
	if err != nil {
		return Instance{}, false, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return Instance{}, false, err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return Instance{}, false, nil
	}
	var env struct {
		Error    string   `json:"error"`
		Metadata Instance `json:"metadata"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return Instance{}, false, fmt.Errorf("incus %s: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return Instance{}, false, fmt.Errorf("incus %s: %s: %s", path, resp.Status, env.Error)
	}
	return env.Metadata, true, nil
}

func (s *Socket) Instances(ctx context.Context) ([]Instance, error) {
	var ins []Instance
	err := s.get(ctx, "/1.0/instances?recursion=2&project="+url.QueryEscape(s.Proj), &ins)
	return ins, err
}

func (s *Socket) InstanceUIDs(ctx context.Context) (map[string]string, error) {
	var ins []Instance // recursion=1 has the config and created_at boxUID reads, but no state
	if err := s.get(ctx, "/1.0/instances?recursion=1&project="+url.QueryEscape(s.Proj), &ins); err != nil {
		return nil, err
	}
	uids := make(map[string]string, len(ins))
	for _, in := range ins {
		uids[in.Name] = boxUID(in)
	}
	return uids, nil
}

func (s *Socket) InstanceBusy(ctx context.Context, name string) (bool, error) {
	var ops map[string][]struct {
		Resources map[string][]string `json:"resources"`
	}
	if err := s.get(ctx, "/1.0/operations?recursion=1&project="+url.QueryEscape(s.Proj), &ops); err != nil {
		return false, err
	}
	if ops == nil {
		return false, errors.New("Incus did not return an operation list")
	}
	for status, group := range ops {
		if status == "success" || status == "failure" || status == "cancelled" {
			continue
		}
		for _, op := range group {
			for _, resource := range op.Resources["instances"] {
				u, err := url.Parse(resource)
				if err != nil {
					return false, err
				}
				if u.Path == "/1.0/instances/"+name {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

func (s *Socket) Project(ctx context.Context) (Project, error) {
	var p Project
	var cfg struct {
		Config map[string]string `json:"config"`
	}
	if err := s.get(ctx, "/1.0/projects/"+url.PathEscape(s.Proj), &cfg); err != nil {
		return p, err
	}
	var st struct {
		Resources map[string]struct {
			Limit int64 `json:"limit"`
			Usage int64 `json:"usage"`
		} `json:"resources"`
	}
	if err := s.get(ctx, "/1.0/projects/"+url.PathEscape(s.Proj)+"/state", &st); err != nil {
		return p, err
	}
	p.Config, p.Resources = cfg.Config, st.Resources
	return p, nil
}

// CacheUsage reads the project's shared cache volume usage and quota from Incus.
// ok is false when the volume does not exist or reports no quota.
func (s *Socket) CacheUsage(ctx context.Context) (used, total int64, ok bool, err error) {
	path := "/1.0/storage-pools/default/volumes/custom/cache/state?project=" + url.QueryEscape(s.Proj)
	req, err := http.NewRequestWithContext(ctx, "GET", "http://incus"+path, nil)
	if err != nil {
		return 0, 0, false, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, 0, false, err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return 0, 0, false, nil
	}
	var env struct {
		Error    string `json:"error"`
		Metadata struct {
			Usage struct {
				Used  int64 `json:"used"`
				Total int64 `json:"total"`
			} `json:"usage"`
		} `json:"metadata"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return 0, 0, false, fmt.Errorf("incus %s: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return 0, 0, false, fmt.Errorf("incus %s: %s: %s", path, resp.Status, env.Error)
	}
	if env.Metadata.Usage.Total <= 0 {
		return 0, 0, false, nil
	}
	return env.Metadata.Usage.Used, env.Metadata.Usage.Total, true, nil
}

func (s *Socket) Exec(ctx context.Context, name, script string, args ...string) ([]byte, error) {
	argv := append([]string{"exec", "--project", s.Proj, name, "--", "bash", "-c", script, "boxd"}, args...)
	cmd := exec.CommandContext(ctx, "incus", argv...)
	stdout, stderr := &capped{max: maxExecOut}, &capped{max: 64 << 10}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, stdout, stderr
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) && ctx.Err() == nil {
		return stdout.Bytes(), &ExitError{Code: ee.ExitCode(), Stderr: string(stderr.Bytes())}
	}
	if err != nil {
		return stdout.Bytes(), fmt.Errorf("incus exec %s: %w", name, err)
	}
	return stdout.Bytes(), nil
}

// errStale is a write Incus refused with 412: the instance changed since it
// was read.
var errStale = errors.New("ETag doesn't match")

func (s *Socket) SetConfigIf(ctx context.Context, name string, decide func(Instance) map[string]string) (bool, error) {
	path := "/1.0/instances/" + url.PathEscape(name) + "?project=" + url.QueryEscape(s.Proj)
	var wrote bool
	err := jobrun.RetryETag(ctx, func() error {
		wrote = false
		req, err := http.NewRequestWithContext(ctx, "GET", "http://incus"+path, nil)
		if err != nil {
			return err
		}
		resp, err := s.client.Do(req)
		if err != nil {
			return err
		}
		var env struct {
			Error    string   `json:"error"`
			Metadata Instance `json:"metadata"`
		}
		derr := json.NewDecoder(resp.Body).Decode(&env)
		drainAndClose(resp.Body)
		switch {
		case resp.StatusCode == http.StatusNotFound:
			return nil
		case resp.StatusCode != http.StatusOK:
			return fmt.Errorf("incus GET %s: %s: %s", name, resp.Status, env.Error)
		case derr != nil:
			return fmt.Errorf("incus GET %s: %w", name, derr)
		}
		config := decide(env.Metadata)
		if len(config) == 0 {
			return nil
		}
		etag := resp.Header.Get("ETag")
		if etag == "" {
			return fmt.Errorf("incus GET %s: missing ETag", name)
		}
		body, _ := json.Marshal(map[string]any{"config": config})
		patch, err := http.NewRequestWithContext(ctx, "PATCH", "http://incus"+path, bytes.NewReader(body))
		if err != nil {
			return err
		}
		patch.Header.Set("Content-Type", "application/json")
		patch.Header.Set("If-Match", etag)
		presp, err := s.client.Do(patch)
		if err != nil {
			return err
		}
		var penv struct {
			Error string `json:"error"`
		}
		json.NewDecoder(presp.Body).Decode(&penv)
		drainAndClose(presp.Body)
		switch presp.StatusCode {
		case http.StatusOK:
			wrote = true
			return nil
		case http.StatusPreconditionFailed:
			return fmt.Errorf("incus PATCH %s: %w", name, errStale)
		case http.StatusNotFound:
			return nil
		}
		return fmt.Errorf("incus PATCH %s: %s: %s", name, presp.Status, penv.Error)
	})
	return wrote, err
}

// maxExecOut bounds what boxd reads from a box: a scan of maxScanJobs jobs
// with their meta and tails, or a log chunk, is well under it.
const maxExecOut = 8 << 20

// capped keeps the first max bytes written and drops the rest, so a box
// can't make boxd hold more.
type capped struct {
	bytes.Buffer
	max int
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - c.Len(); room > 0 {
		c.Buffer.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (s *Socket) CLI(ctx context.Context, stdin string, args ...string) ([]byte, error) {
	if len(args) == 0 {
		return nil, errors.New("no incus command")
	}
	argv := append([]string{args[0], "--project", s.Proj}, args[1:]...)
	cmd := exec.CommandContext(ctx, "incus", argv...)
	stdout, stderr := &capped{max: maxExecOut}, &capped{max: 64 << 10}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin) // else /dev/null, so incus never waits on YAML
	}
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), fmt.Errorf("incus %s: %v: %s", args[0], err, strings.TrimSpace(string(stderr.Bytes())))
	}
	return stdout.Bytes(), nil
}
