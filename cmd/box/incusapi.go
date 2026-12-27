package main

// box used to start incus for every question it asks a host. On a laptop that was 113 incus.exe a
// minute, each about 28 MB with its console host, most of them the look every follow takes every
// 5 seconds, and one more held open for each followed job (2026-12-22). incusRunner answers those
// commands itself over Incus's REST API, on connections it keeps, with the remotes and client
// certificate the incus command already set up. Whatever it doesn't know goes to the incus command:
// launch and delete run seldom and do more than one call.
//
// From a laptop 100 ms away, the incus command takes 2 seconds for what takes a tenth to a third of
// that here: it opens a connection for each request it makes (2026-12-23).

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// incusRunner is a Runner that answers the common incus commands in process. What it returns is
// what the command would: the same output, the same "Error: ..." on stderr, and code 1 for one.
type incusRunner struct {
	next  Runner
	conf  string // the incus command's config directory
	cache string // file that keeps `incus remote list` between processes; "" keeps none

	mu    sync.Mutex
	stamp string // of the config.yml that list and hosts are from
	list  string // `incus remote list --format json`
	hosts map[string]*incusHost
}

// incusHost is one remote's API.
type incusHost struct {
	addr   string
	client *http.Client
}

func newIncusRunner(next Runner) *incusRunner {
	return &incusRunner{next: next, conf: incusConfDir(), cache: filepath.Join(filepath.Dir(defaultStateDir()), "incus-remotes.json")}
}

// incusConfDir is the incus command's config directory.
func incusConfDir() string {
	if d := os.Getenv("INCUS_CONF"); d != "" {
		return d
	}
	d, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(d, "incus")
}

func (r *incusRunner) Run(ctx context.Context, c Cmd) (Result, error) {
	if c.Name != "incus" || len(c.Args) < 4 || c.Args[0] != "--project" || c.Stdin != nil && c.Args[2] != "exec" {
		return r.next.Run(ctx, c)
	}
	project, args := c.Args[1], c.Args[2:]
	if strings.Join(args, " ") == "remote list --format json" {
		return r.remoteList(ctx, c)
	}
	call, remote := incusCall(project, args, c)
	if call == nil {
		return r.next.Run(ctx, c)
	}
	h := r.host(ctx, project, remote)
	if h == nil {
		return r.next.Run(ctx, c)
	}
	var out, errb bytes.Buffer
	stdout, stderr := io.Writer(&out), io.Writer(&errb)
	if c.Stdout != nil {
		stdout = c.Stdout
	}
	if c.Stderr != nil {
		stderr = c.Stderr
	}
	code, err := call(ctx, h, stdout, stderr)
	if errors.Is(err, errUseCLI) {
		return r.next.Run(ctx, c)
	}
	if err != nil && ctx.Err() == nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		code = max(code, 1)
	}
	return Result{Stdout: out.String(), Stderr: errb.String(), Code: code}, ctx.Err()
}

// errUseCLI is a call that turned out to need the incus command. Nothing was written yet.
var errUseCLI = errors.New("needs the incus command")

// incusFunc makes one command's API calls. Like exec's, its code can be nonzero without an error.
type incusFunc func(ctx context.Context, h *incusHost, stdout, stderr io.Writer) (int, error)

// incusCall is the API call for an incus command and the remote it names, or nil for a command
// that is the incus command's. Only exec reads c's stdin.
func incusCall(project string, args []string, c Cmd) (incusFunc, string) {
	in := "?project=" + url.QueryEscape(project)
	// raw prints an answer's metadata, as --format json does.
	raw := func(path string) incusFunc {
		return func(ctx context.Context, h *incusHost, stdout, _ io.Writer) (int, error) {
			b, _, err := h.do(ctx, "GET", path, nil, "")
			if err == nil {
				stdout.Write(b)
			}
			return 0, err
		}
	}
	configKey := func(path, key string) incusFunc {
		return func(ctx context.Context, h *incusHost, stdout, _ io.Writer) (int, error) {
			b, _, err := h.do(ctx, "GET", path, nil, "")
			var v struct {
				Config map[string]string `json:"config"`
			}
			if err == nil {
				err = json.Unmarshal(b, &v)
			}
			if err == nil {
				fmt.Fprintln(stdout, v.Config[key])
			}
			return 0, err
		}
	}
	jsonOut := len(args) > 2 && strings.Join(args[len(args)-2:], " ") == "--format json"
	target := func(i int) (remote, name string) {
		remote, name, _ = strings.Cut(args[i], ":")
		return remote, name
	}
	switch {
	case args[0] == "list" && jsonOut && len(args) == 4:
		remote, name := target(1)
		if name != "" {
			return nil, ""
		}
		return raw("/1.0/instances" + in + "&recursion=2"), remote
	case args[0] == "list" && jsonOut && len(args) == 5: // one box: ^name$ (App.listBox)
		remote, _ := target(1)
		name := strings.TrimSuffix(strings.TrimPrefix(args[2], "^"), "$")
		if "^"+name+"$" != args[2] || !validBox.MatchString(name) {
			return nil, ""
		}
		return func(ctx context.Context, h *incusHost, stdout, _ io.Writer) (int, error) {
			b, _, err := h.do(ctx, "GET", "/1.0/instances/"+name+in+"&recursion=1", nil, "")
			if isGoneAPI(err) {
				fmt.Fprint(stdout, "[]")
				return 0, nil
			}
			if err == nil {
				fmt.Fprintf(stdout, "[%s]", b)
			}
			return 0, err
		}, remote
	case args[0] == "project" && len(args) == 4 && args[1] == "get":
		remote, name := target(2)
		return configKey("/1.0/projects/"+url.PathEscape(name), args[3]), remote
	case args[0] == "project" && len(args) == 5 && args[1] == "info" && jsonOut:
		remote, name := target(2)
		return raw("/1.0/projects/" + url.PathEscape(name) + "/state"), remote
	case args[0] == "project" && len(args) == 5 && args[1] == "list" && jsonOut:
		remote, _ := target(2)
		return raw("/1.0/projects?recursion=1"), remote
	case args[0] == "config" && len(args) == 4 && args[1] == "get":
		remote, name := target(2)
		return configKey("/1.0/instances/"+url.PathEscape(name)+in, args[3]), remote
	case args[0] == "config" && len(args) > 3 && args[1] == "set":
		remote, name := target(2)
		set := map[string]string{}
		for _, kv := range args[3:] {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || strings.HasPrefix(k, "-") {
				return nil, ""
			}
			set[k] = v
		}
		return setConfig("/1.0/instances/"+url.PathEscape(name)+in, set), remote
	case args[0] == "exec" && len(args) > 3 && args[2] == "--":
		remote, name := target(1)
		return execIn("/1.0/instances/"+url.PathEscape(name)+"/exec"+in, args[3:], c.Stdin), remote
	case args[0] == "start" && len(args) == 2:
		remote, name := target(1)
		return startBox("/1.0/instances/" + url.PathEscape(name) + "/state" + in), remote
	case args[0] == "file" && len(args) == 5 && args[1] == "push" && args[2] == "--create-dirs":
		remote, rest := target(4)
		name, path, _ := strings.Cut(rest, "/")
		return pushFile("/1.0/instances/"+url.PathEscape(name)+"/files"+in+"&path=", args[3], "/"+path), remote
	case args[0] == "file" && len(args) == 4 && args[1] == "pull" && args[3] == "-":
		remote, rest := target(2)
		name, path, _ := strings.Cut(rest, "/")
		return readFile("/1.0/instances/" + url.PathEscape(name) + "/files" + in + "&path=" + url.QueryEscape("/"+path)), remote
	case args[0] == "file" && len(args) == 5 && args[1] == "pull" && args[2] == "-r":
		remote, rest := target(3)
		name, path, _ := strings.Cut(rest, "/")
		return pullTree("/1.0/instances/"+url.PathEscape(name)+"/files"+in+"&path=", "/"+path, args[4], c.Progress), remote
	}
	return nil, ""
}

// setConfig merges set into an instance's config under the ETag it was read with, so a write that
// lost a race says "ETag doesn't match", which jobrun.RetryETag tries again.
func setConfig(path string, set map[string]string) incusFunc {
	return func(ctx context.Context, h *incusHost, _, _ io.Writer) (int, error) {
		_, etag, err := h.do(ctx, "GET", path, nil, "")
		if err != nil {
			return 0, err
		}
		_, _, err = h.do(ctx, "PATCH", path, map[string]any{"config": set}, etag)
		return 0, err
	}
}

// readFile prints one file of an instance, running or not.
func readFile(path string) incusFunc {
	return func(ctx context.Context, h *incusHost, stdout, _ io.Writer) (int, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", h.addr+path, nil)
		if err != nil {
			return 0, err
		}
		resp, err := h.client.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			_, _, err := envelope(resp)
			if resp.StatusCode == http.StatusNotFound && !isGoneAPI(err) {
				err = errors.New("file does not exist") // as the incus command says it (checkFileOwner)
			}
			return 0, err
		}
		if resp.Header.Get("X-Incus-Type") != "file" {
			return 0, errUseCLI // a link, which the incus command follows, or a directory
		}
		_, err = io.Copy(stdout, resp.Body)
		return 0, err
	}
}

// pushFile writes the file local to path in an instance, running or not, and makes the directories
// it lacks. files is the API's path up to the file's.
func pushFile(files, local, path string) incusFunc {
	return func(ctx context.Context, h *incusHost, _, _ io.Writer) (int, error) {
		post := func(path, kind, mode string, body io.Reader) error {
			req, err := http.NewRequestWithContext(ctx, "POST", h.addr+files+url.QueryEscape(path), body)
			if err != nil {
				return err
			}
			req.Header.Set("X-Incus-Type", kind)
			req.Header.Set("X-Incus-Mode", mode)
			resp, err := h.client.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			_, _, err = envelope(resp)
			return err
		}
		push := func() error {
			f, err := os.Open(local)
			if err != nil {
				return err
			}
			defer f.Close()
			return post(path, "file", "0644", f)
		}
		err := push()
		var e *apiError
		if !errors.As(err, &e) || e.status != http.StatusNotFound || isGoneAPI(err) {
			return 0, err
		}
		for i, c := range path {
			if c == '/' && i > 0 {
				if err := post(path[:i], "directory", "0755", nil); err != nil { // fine if it's there
					return 0, err
				}
			}
		}
		return 0, push()
	}
}

// startBox starts an instance and waits until it runs.
func startBox(path string) incusFunc {
	return func(ctx context.Context, h *incusHost, _, _ io.Writer) (int, error) {
		b, _, err := h.do(ctx, "PUT", path, map[string]any{"action": "start", "timeout": -1}, "")
		var op struct {
			ID string `json:"id"`
		}
		if err == nil {
			err = json.Unmarshal(b, &op)
		}
		if err != nil {
			return 0, err
		}
		end, err := h.wait(ctx, op.ID)
		if err == nil {
			err = end.err()
		}
		return 0, err
	}
}

// execIn runs command in an instance, gives it stdin (nil is none) and streams its output. Incus
// carries each of the command's streams on a websocket and kills the command when they close, so a
// cancelled ctx ends it.
func execIn(path string, command []string, stdin io.Reader) incusFunc {
	return func(ctx context.Context, h *incusHost, stdout, stderr io.Writer) (int, error) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		b, _, err := h.do(ctx, "POST", path, map[string]any{
			"command": command, "wait-for-websocket": true, "interactive": false,
			"environment": map[string]string{"TERM": env("TERM", "dumb")},
		}, "")
		var op struct {
			ID       string `json:"id"`
			Metadata struct {
				FDs map[string]string `json:"fds"`
			} `json:"metadata"`
		}
		if err == nil {
			err = json.Unmarshal(b, &op)
		}
		if err != nil {
			return 0, err
		}
		// All at once: each is a connection of its own, and Incus gives them 5 seconds.
		conns := map[string]*websocket.Conn{}
		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, fd := range []string{"0", "1", "2", "control"} {
			wg.Go(func() {
				conn, _, derr := websocket.Dial(ctx, h.addr+"/1.0/operations/"+op.ID+"/websocket?secret="+url.QueryEscape(op.Metadata.FDs[fd]),
					&websocket.DialOptions{HTTPClient: h.client})
				mu.Lock()
				defer mu.Unlock()
				if derr != nil {
					if err == nil { // the others then fail with the cancel
						err = errors.New(strings.ReplaceAll(derr.Error(), op.Metadata.FDs[fd], "..."))
					}
					cancel()
					return
				}
				conn.SetReadLimit(-1)
				conns[fd] = conn
			})
		}
		wg.Wait()
		defer func() {
			for _, c := range conns {
				c.CloseNow()
			}
		}()
		if err != nil {
			return 0, err
		}
		// Reading is also what answers the pings Incus sends on the two nothing is read from.
		conns["0"].CloseRead(ctx)
		conns["control"].CloseRead(ctx)
		wg.Go(func() {
			if stdin != nil {
				io.Copy(stdinWriter{ctx, conns["0"]}, stdin)
			}
			conns["0"].Write(ctx, websocket.MessageText, nil) // stdin's end
		})
		wg.Go(func() { copyStream(ctx, stdout, conns["1"]) })
		wg.Go(func() { copyStream(ctx, stderr, conns["2"]) })
		end, err := h.wait(ctx, op.ID)
		if err != nil {
			cancel()
		}
		conns["0"].CloseNow() // the command may have ended without reading it all
		wg.Wait()
		if err != nil {
			return 0, err
		}
		code := 1
		if end.Metadata.Return != nil {
			code = *end.Metadata.Return
		}
		return code, end.err()
	}
}

// stdinWriter sends what is written to it to a command's stdin.
type stdinWriter struct {
	ctx  context.Context
	conn *websocket.Conn
}

func (w stdinWriter) Write(p []byte) (int, error) {
	return len(p), w.conn.Write(w.ctx, websocket.MessageBinary, p)
}

// copyStream copies one of a command's streams until its end, which Incus marks with a text
// message. When w takes no more (box job | head), it closes the stream, as the incus command does:
// left open and unread, it would hold the command up.
func copyStream(ctx context.Context, w io.Writer, conn *websocket.Conn) {
	for {
		kind, r, err := conn.Reader(ctx)
		if err != nil || kind == websocket.MessageText {
			return
		}
		if _, err := io.Copy(w, r); err != nil {
			conn.CloseNow()
			return
		}
	}
}

// apiError is an answer that is an error, in Incus's words.
type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string { return e.msg }

// isGoneAPI says whether err is Incus not having the instance.
func isGoneAPI(err error) bool {
	var e *apiError
	return errors.As(err, &e) && e.status == http.StatusNotFound && strings.Contains(e.msg, "Instance not found")
}

// do makes one call and returns its metadata and ETag. A nil body sends none.
func (h *incusHost) do(ctx context.Context, method, path string, body any, ifMatch string) (json.RawMessage, string, error) {
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, "", err
		}
		in = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, h.addr+path, in)
	if err != nil {
		return nil, "", err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	return envelope(resp)
}

// operation is something Incus did in the background, once it has ended.
type operation struct {
	Err      string `json:"err"`
	Metadata struct {
		Return *int `json:"return"` // an exec's exit code
	} `json:"metadata"`
}

func (o operation) err() error {
	if o.Err == "" {
		return nil
	}
	return errors.New(o.Err)
}

// wait waits for an operation to end. Its error says that the call failed, not the operation.
func (h *incusHost) wait(ctx context.Context, id string) (o operation, err error) {
	b, _, err := h.do(ctx, "GET", "/1.0/operations/"+id+"/wait?timeout=-1", nil, "")
	if err == nil {
		err = json.Unmarshal(b, &o)
	}
	return o, err
}

// envelope reads what wraps every answer of Incus's.
func envelope(resp *http.Response) (json.RawMessage, string, error) {
	var env struct {
		Error    string          `json:"error"`
		Metadata json.RawMessage `json:"metadata"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return nil, "", fmt.Errorf("incus answered %s: %w", resp.Status, err)
	}
	io.Copy(io.Discard, resp.Body) // to its end, so the connection is kept
	if resp.StatusCode >= 400 {
		return nil, "", &apiError{resp.StatusCode, env.Error}
	}
	return env.Metadata, resp.Header.Get("ETag"), nil
}

// remoteList answers `incus remote list --format json` from what was kept of it, while config.yml
// hasn't changed since.
func (r *incusRunner) remoteList(ctx context.Context, c Cmd) (Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fi, err := os.Stat(filepath.Join(r.conf, "config.yml"))
	if err != nil {
		return r.next.Run(ctx, c)
	}
	stamp := fmt.Sprintf("%s %d %d", r.conf, fi.ModTime().UnixNano(), fi.Size())
	if r.stamp == stamp {
		return Result{Stdout: r.list}, nil
	}
	type kept struct {
		Stamp string `json:"stamp"`
		List  string `json:"list"`
	}
	var k kept
	if b, err := os.ReadFile(r.cache); err != nil || json.Unmarshal(b, &k) != nil || k.Stamp != stamp {
		res, err := r.next.Run(ctx, c)
		if err != nil || res.Code != 0 {
			return res, err
		}
		k = kept{stamp, res.Stdout}
		if r.cache != "" {
			b, _ := json.Marshal(k)
			os.MkdirAll(filepath.Dir(r.cache), 0o755)
			writeFile(r.cache, b)
		}
	}
	r.stamp, r.list, r.hosts = stamp, k.List, map[string]*incusHost{}
	return Result{Stdout: k.List}, nil
}

// host is remote's API, or nil when only the incus command can talk to it: a remote that isn't an
// Incus server signed in to with the client certificate, or one with several addresses to try.
func (r *incusRunner) host(ctx context.Context, project, remote string) *incusHost {
	res, err := r.remoteList(ctx, Cmd{Name: "incus", Args: []string{"--project", project, "remote", "list", "--format", "json"}})
	if err != nil || res.Code != 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if h, ok := r.hosts[remote]; ok {
		return h
	}
	var remotes map[string]struct {
		incusRemote
		AuthType, Protocol string
		Public             bool
	}
	json.Unmarshal([]byte(res.Stdout), &remotes)
	m := remotes[remote]
	addr := m.Addr
	if addr == "" && len(m.Addrs) == 1 {
		addr = m.Addrs[0]
	}
	if _, err := os.Stat(filepath.Join(r.conf, "clientcerts", remote+".crt")); err == nil {
		return nil // a certificate for this remote alone
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(r.conf, "client.crt"), filepath.Join(r.conf, "client.key"))
	if err != nil || len(m.Addrs) > 1 || !strings.HasPrefix(addr, "https://") ||
		m.Protocol != "incus" || m.AuthType != "tls" || m.Public {
		return nil
	}
	conf := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	// A certificate no authority signed was accepted at `incus remote add`, which kept it here:
	// the server must present that very one.
	if b, err := os.ReadFile(filepath.Join(r.conf, "servercerts", remote+".crt")); err == nil {
		pin, _ := pem.Decode(b)
		if pin == nil {
			return nil
		}
		conf.InsecureSkipVerify = true // VerifyConnection checks it instead
		conf.VerifyConnection = func(cs tls.ConnectionState) error {
			if !bytes.Equal(cs.PeerCertificates[0].Raw, pin.Bytes) {
				return fmt.Errorf("%s's certificate isn't the one kept for it", remote)
			}
			return nil
		}
	}
	h := &incusHost{addr: strings.TrimSuffix(addr, "/"), client: &http.Client{Transport: &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSClientConfig:     conf,
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     20 * time.Second, // Incus closes one idle for 30, and a POST sent then fails
		MaxIdleConnsPerHost: pullConns,
	}}}
	if r.hosts != nil {
		r.hosts[remote] = h
	}
	return h
}
