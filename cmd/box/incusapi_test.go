package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeIncusAPI is an Incus server with one box, b1, that runs a "script" by its name.
type fakeIncusAPI struct {
	mu      sync.Mutex
	config  map[string]string
	etag    int
	racing  bool // another write lands between the read and the write
	refuse  bool // the stdout stream
	conns   map[string]*websocket.Conn
	joined  chan struct{} // closed once the four websockets are up
	script  string
	killed  chan struct{}
	queries []string
	files   map[string]string // what was pushed: "<type> <mode> <contents>" by path
	stdin   string            // what the last exec was given
	pulled  http.HandlerFunc  // answers reads of files instead, when set
}

func (f *fakeIncusAPI) answer(w http.ResponseWriter, status int, meta any, msg string) {
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"error": msg, "error_code": status, "metadata": meta})
}

func (f *fakeIncusAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.queries = append(f.queries, r.Method+" "+r.URL.RequestURI())
	f.mu.Unlock()
	box := map[string]any{"name": "b1", "status": "Running", "config": f.config}
	switch p := r.URL.Path; {
	case len(r.TLS.PeerCertificates) == 0:
		f.answer(w, 403, nil, "not authorized")
	case p == "/1.0/instances":
		f.answer(w, 200, []any{box}, "")
	case p == "/1.0/projects/agents":
		f.answer(w, 200, map[string]any{"config": map[string]string{"user.agent-box.mode": "full"}}, "")
	case p == "/1.0/instances/b1" && r.Method == "GET":
		w.Header().Set("ETag", fmt.Sprint(f.etag))
		if f.racing {
			f.etag++
		}
		f.answer(w, 200, box, "")
	case p == "/1.0/instances/b1" && r.Method == "PATCH":
		if r.Header.Get("If-Match") != fmt.Sprint(f.etag) {
			f.answer(w, 412, nil, "ETag doesn't match: 1 vs 2")
			return
		}
		var body struct{ Config map[string]string }
		json.NewDecoder(r.Body).Decode(&body)
		for k, v := range body.Config {
			f.config[k] = v
		}
		f.answer(w, 200, nil, "")
	case p == "/1.0/instances/b1/files" && r.Method != "POST" && f.pulled != nil:
		f.pulled(w, r)
	case p == "/1.0/instances/b1/files" && r.Method == "POST":
		path := r.URL.Query().Get("path")
		if dir := path[:strings.LastIndex(path, "/")]; dir != "" && f.files[dir] == "" {
			f.answer(w, 404, nil, "Not Found")
			return
		}
		b, _ := io.ReadAll(r.Body)
		f.files[path] = r.Header.Get("X-Incus-Type") + " " + r.Header.Get("X-Incus-Mode") + " " + string(b)
		f.answer(w, 200, nil, "")
	case p == "/1.0/instances/b1/state" && r.Method == "PUT":
		var body struct{ Action string }
		json.NewDecoder(r.Body).Decode(&body)
		f.answer(w, 202, map[string]any{"id": body.Action}, "")
	case p == "/1.0/operations/start/wait": // b1 runs already
		f.answer(w, 200, map[string]any{"status_code": 400, "err": "The instance is already running"}, "")
	case p == "/1.0/instances/b1/files":
		switch r.URL.Query().Get("path") {
		case "/work/a b":
			w.Header().Set("X-Incus-Type", "file")
			io.WriteString(w, "contents")
		case "/work/link":
			w.Header().Set("X-Incus-Type", "symlink")
			io.WriteString(w, "/work/a b")
		default:
			f.answer(w, 404, nil, "Not Found")
		}
	case p == "/1.0/instances/b1/exec":
		var body struct{ Command []string }
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.script, f.conns, f.joined, f.killed = body.Command[len(body.Command)-1], map[string]*websocket.Conn{}, make(chan struct{}), make(chan struct{})
		f.mu.Unlock()
		f.answer(w, 202, map[string]any{"id": "op1", "metadata": map[string]any{
			"fds": map[string]string{"0": "s0", "1": "s1", "2": "s2", "control": "sc"}}}, "")
	case p == "/1.0/operations/op1/websocket" && r.URL.Query().Get("secret") == "s1" && f.refuse:
		w.WriteHeader(403)
	case p == "/1.0/operations/op1/websocket":
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		c.SetReadLimit(-1) // as Incus's
		f.mu.Lock()
		if f.conns[r.URL.Query().Get("secret")] = c; len(f.conns) == 4 {
			close(f.joined)
		}
		killed := f.killed // this exec's: the next one may have begun when this connection ends
		f.mu.Unlock()
		if r.URL.Query().Get("secret") == "sc" { // gone when the client is
			c.Reader(context.Background())
			close(killed)
		}
	case p == "/1.0/operations/op1/wait":
		f.mu.Lock()
		script, conns, joined, killed := f.script, f.conns, f.joined, f.killed
		f.mu.Unlock()
		<-joined
		ctx := context.Background()
		op := map[string]any{"status_code": 200, "metadata": map[string]any{"return": 0}}
		switch script {
		case "read":
			f.stdin = ""
			for {
				kind, b, err := conns["s0"].Read(ctx)
				if err != nil || kind == websocket.MessageText {
					break
				}
				f.stdin += string(b)
				conns["s1"].Write(ctx, websocket.MessageBinary, b)
			}
		case "fail":
			conns["s1"].Write(ctx, websocket.MessageBinary, []byte("out\n"))
			conns["s1"].Write(ctx, websocket.MessageBinary, bytes.Repeat([]byte("x"), 200<<10))
			conns["s2"].Write(ctx, websocket.MessageBinary, []byte("err\n"))
			op["metadata"] = map[string]any{"return": 7}
		case "flood": // more than the connection buffers
			for range 64 {
				if conns["s1"].Write(ctx, websocket.MessageBinary, make([]byte, 1<<20)) != nil {
					break
				}
			}
		case "nocommand":
			op["metadata"], op["err"] = map[string]any{"return": 127}, "Command not found"
		case "hang":
			conns["s1"].Write(ctx, websocket.MessageBinary, []byte("started"))
			<-killed
			return
		}
		for _, s := range []string{"s1", "s2"} {
			conns[s].Write(ctx, websocket.MessageText, nil)
		}
		f.answer(w, 200, op, "")
	default:
		f.answer(w, 404, nil, `Failed to fetch instance "x" in project "agents": Instance not found`)
	}
}

// cliRunner stands in for the incus command: it knows the remotes, and records the rest.
type cliRunner struct {
	remotes string
	calls   []string
}

func (c *cliRunner) Run(_ context.Context, cmd Cmd) (Result, error) {
	args := strings.Join(cmd.Args[min(2, len(cmd.Args)):], " ")
	c.calls = append(c.calls, args)
	if args == "remote list --format json" {
		return Result{Stdout: c.remotes}, nil
	}
	return Result{Stdout: "from the cli"}, nil
}

func apiRunner(t *testing.T) (*incusRunner, *fakeIncusAPI, *cliRunner) {
	f := &fakeIncusAPI{config: map[string]string{"user.expires": "soon"}, etag: 1, files: map[string]string{}}
	srv := httptest.NewUnstartedServer(f)
	srv.TLS = &tls.Config{ClientAuth: tls.RequestClientCert}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	conf := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalPKCS8PrivateKey(key)
	put := func(name, kind string, b []byte) {
		p := filepath.Join(conf, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: b}), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("client.crt", "CERTIFICATE", der)
	put("client.key", "PRIVATE KEY", kb)
	put("clientcerts/own.crt", "CERTIFICATE", der)
	put("servercerts/pc.crt", "CERTIFICATE", srv.Certificate().Raw)
	put("servercerts/other.crt", "CERTIFICATE", der)
	os.WriteFile(filepath.Join(conf, "config.yml"), []byte("remotes: {}"), 0o600)
	tlsRemote := fmt.Sprintf(`{"Addrs":[%q],"AuthType":"tls","Protocol":"incus"}`, srv.URL)
	cli := &cliRunner{remotes: fmt.Sprintf(`{"pc":%s,"other":%s,"own":%s,"images":{"Addrs":["https://images.example"],"Protocol":"simplestreams","Public":true}}`, tlsRemote, tlsRemote, tlsRemote)}
	return &incusRunner{next: cli, conf: conf, cache: filepath.Join(conf, "kept.json")}, f, cli
}

func incusArgs(args ...string) Cmd {
	return Cmd{Name: "incus", Args: append([]string{"--project", "agents"}, args...)}
}

func TestIncusRunnerAnswersAsTheCommand(t *testing.T) {
	r, f, cli := apiRunner(t)
	for _, c := range []struct {
		args []string
		want Result
	}{
		{[]string{"config", "get", "pc:b1", "user.expires"}, Result{Stdout: "soon\n"}},
		{[]string{"config", "get", "pc:b1", "user.none"}, Result{Stdout: "\n"}},
		{[]string{"config", "get", "pc:gone", "k"}, Result{Code: 1, Stderr: "Error: Failed to fetch instance \"x\" in project \"agents\": Instance not found\n"}},
		{[]string{"config", "set", "pc:b1", "user.expires=later", "user.a=b=c"}, Result{}},
		{[]string{"project", "get", "pc:agents", "user.agent-box.mode"}, Result{Stdout: "full\n"}},
		{[]string{"list", "pc:", "^gone$", "--format", "json"}, Result{Stdout: "[]"}},
		{[]string{"file", "pull", "pc:b1/work/a b", "-"}, Result{Stdout: "contents"}},
		{[]string{"file", "pull", "pc:b1/work/none", "-"}, Result{Code: 1, Stderr: "Error: file does not exist\n"}},
		{[]string{"exec", "pc:b1", "--", "bash", "-c", "fail"}, Result{Code: 7, Stdout: "out\n" + strings.Repeat("x", 200<<10), Stderr: "err\n"}},
		{[]string{"start", "pc:b1"}, Result{Code: 1, Stderr: "Error: The instance is already running\n"}},
		{[]string{"start", "pc:gone"}, Result{Code: 1, Stderr: "Error: Failed to fetch instance \"x\" in project \"agents\": Instance not found\n"}},
		{[]string{"exec", "pc:b1", "--", "nocommand"}, Result{Code: 127, Stderr: "Error: Command not found\n"}},
	} {
		if res, err := r.Run(context.Background(), incusArgs(c.args...)); err != nil || res != c.want {
			t.Errorf("%v: %+v, %v; want %+v", c.args, res, err, c.want)
		}
	}
	if f.config["user.expires"] != "later" || f.config["user.a"] != "b=c" {
		t.Errorf("config set wrote %v", f.config)
	}
	for _, args := range [][]string{{"list", "pc:", "--format", "json"}, {"list", "pc:", "^b1$", "--format", "json"}} {
		res, err := r.Run(context.Background(), incusArgs(args...))
		var insts []instance
		if json.Unmarshal([]byte(res.Stdout), &insts); err != nil || len(insts) != 1 || insts[0].Status != "Running" {
			t.Errorf("%v: %+v, %v", args, res, err)
		}
	}
	f.racing = true
	if res, _ := r.Run(context.Background(), incusArgs("config", "set", "pc:b1", "k=v")); res.Code != 1 || !strings.Contains(res.Stderr, "ETag doesn't match") {
		t.Errorf("a lost write race: %+v", res)
	}
	c := incusArgs("exec", "pc:b1", "--", "flood")
	c.Stdout = writerFunc(func([]byte) (int, error) { return 0, io.ErrClosedPipe })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if res, err := r.Run(ctx, c); err != nil || res.Code != 0 {
		t.Errorf("a reader that went away: %+v, %v", res, err)
	}
	f.refuse = true
	if res, _ := r.Run(ctx, incusArgs("exec", "pc:b1", "--", "true")); res.Code != 1 || !strings.Contains(res.Stderr, "403") || strings.Contains(res.Stderr, "=s1") {
		t.Errorf("a refused stream: %+v", res)
	}
	if len(cli.calls) != 1 {
		t.Errorf("the incus command ran %q, want the remote list alone", cli.calls)
	}
}

func TestIncusRunnerSendsFilesAndInput(t *testing.T) {
	r, f, cli := apiRunner(t)
	local := filepath.Join(t.TempDir(), "job.meta")
	write(t, local, "contents")
	push := incusArgs("file", "push", "--create-dirs", local, "pc:b1/work/.box/b1.meta")
	for range 2 { // into a new box, then over the first
		if res, err := r.Run(context.Background(), push); err != nil || res != (Result{}) {
			t.Fatalf("push: %+v, %v", res, err)
		}
	}
	want := map[string]string{"/work": "directory 0755 ", "/work/.box": "directory 0755 ", "/work/.box/b1.meta": "file 0644 contents"}
	if !maps.Equal(f.files, want) {
		t.Errorf("pushed %q, want %q", f.files, want)
	}
	if n := len(f.queries); n != 5 {
		t.Errorf("%d calls, want 4 into the new box and 1 after: %q", n, f.queries)
	}
	res, err := r.Run(context.Background(), incusArgs("file", "push", "--create-dirs", local, "pc:gone/work/x"))
	if err != nil || res.Code != 1 || !strings.Contains(res.Stderr, "Instance not found") {
		t.Errorf("push to a box that is gone: %+v, %v", res, err)
	}

	in := strings.Repeat("0123456789abcdef\n", 8<<10) // more than the connection buffers, both ways
	c := incusArgs("exec", "pc:b1", "--", "read")
	c.Stdin = strings.NewReader(in)
	if res, err := r.Run(context.Background(), c); err != nil || res.Code != 0 || f.stdin != in || res.Stdout != in {
		t.Errorf("exec with input: code %d, %v; it read %d bytes and printed %d, want %d", res.Code, err, len(f.stdin), len(res.Stdout), len(in))
	}
	c = incusArgs("exec", "pc:b1", "--", "nocommand") // reads none of it
	c.Stdin = strings.NewReader(in)
	if res, err := r.Run(context.Background(), c); err != nil || res.Code != 127 {
		t.Errorf("exec that leaves its input: %+v, %v", res, err)
	}
	if len(cli.calls) != 1 {
		t.Errorf("the incus command ran %q, want the remote list alone", cli.calls)
	}
}

func TestIncusRunnerLeavesTheRestToTheCommand(t *testing.T) {
	r, _, cli := apiRunner(t)
	for _, args := range [][]string{
		{"launch", "pc:agent-base", "pc:b2"},
		{"delete", "pc:b1", "--force"},
		{"list", "pc:", "b1", "--format", "json"},
		{"file", "pull", "pc:b1/work/link", "-"},
		{"config", "get", "images:b1", "k"},
		{"config", "get", "nowhere:b1", "k"},
		{"config", "get", "own:b1", "k"},
	} {
		if res, err := r.Run(context.Background(), incusArgs(args...)); err != nil || res.Stdout != "from the cli" {
			t.Errorf("%v: %+v, %v", args, res, err)
		}
	}
	c := incusArgs("config", "get", "pc:b1", "k")
	c.Stdin = strings.NewReader("x")
	if res, _ := r.Run(context.Background(), c); res.Stdout != "from the cli" {
		t.Errorf("a command with stdin: %+v", res)
	}
	// The remotes are kept for the next process, until config.yml changes.
	n := len(cli.calls)
	again := &incusRunner{next: cli, conf: r.conf, cache: r.cache}
	if res, _ := again.Run(context.Background(), incusArgs("remote", "list", "--format", "json")); res.Stdout != cli.remotes || len(cli.calls) != n {
		t.Errorf("a second process asked again: %q", cli.calls[n:])
	}
	os.WriteFile(filepath.Join(r.conf, "config.yml"), []byte("remotes: {pc: }"), 0o600)
	if r.Run(context.Background(), incusArgs("remote", "list", "--format", "json")); len(cli.calls) != n+1 {
		t.Error("a changed config.yml was not read again")
	}
}

func TestIncusRunnerRefusesAnotherCertificate(t *testing.T) {
	r, f, _ := apiRunner(t)
	res, err := r.Run(context.Background(), incusArgs("config", "get", "other:b1", "k"))
	if err != nil || res.Code != 1 || !strings.Contains(res.Stderr, "certificate isn't the one kept") || len(f.queries) != 0 {
		t.Fatalf("%+v, %v; the server saw %q", res, err, f.queries)
	}
}

func TestIncusRunnerCancelEndsTheCommand(t *testing.T) {
	r, f, _ := apiRunner(t)
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	c := incusArgs("exec", "pc:b1", "--", "bash", "-c", "hang")
	c.Stdout = writerFunc(func(p []byte) (int, error) { close(started); return len(p), nil })
	go func() { <-started; cancel() }()
	if _, err := r.Run(ctx, c); err != context.Canceled {
		t.Fatalf("err %v", err)
	}
	select {
	case <-f.killed:
	case <-time.After(10 * time.Second):
		t.Fatal("the command's websockets stayed open, so Incus would leave it running")
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// TestIncusRunnerLive compares every answer with the incus command's, on a running box:
// BOX_LIVE_INCUS=pc:<box>. It writes a key and a few files there, and removes them (docs/testing.md).
func TestIncusRunnerLive(t *testing.T) {
	target := os.Getenv("BOX_LIVE_INCUS")
	if target == "" {
		t.Skip("BOX_LIVE_INCUS isn't set")
	}
	remote, _, _ := strings.Cut(target, ":")
	cli, api := Runner(execRunner{}), newIncusRunner(refuse{t})
	list, err := cli.Run(context.Background(), incusArgs("remote", "list", "--format", "json"))
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(filepath.Join(api.conf, "config.yml"))
	api.stamp, api.list, api.hosts = fmt.Sprintf("%s %d %d", api.conf, fi.ModTime().UnixNano(), fi.Size()), list.Stdout, map[string]*incusHost{}
	local := filepath.Join(t.TempDir(), "file")
	write(t, local, "contents\n")
	var pushed [2]string
	for i, r := range []Runner{cli, api} {
		began := time.Now()
		res, err := r.Run(context.Background(), incusArgs("file", "push", "--create-dirs", local, target+"/tmp/livetest/a/file"))
		t.Logf("push by %T: %v", r, time.Since(began).Round(time.Millisecond))
		if err != nil || res.Code != 0 {
			t.Fatalf("push by %T: %+v, %v", r, res, err)
		}
		// Not the file's mode: from Windows, which has none, the command makes it 666.
		res, _ = cli.Run(context.Background(), incusArgs("exec", target, "--", "bash", "-c",
			"cd /tmp/livetest; stat -c '%U %G %a %n' . a; stat -c '%U %G %F' a/file; cat a/file; rm -rf /tmp/livetest"))
		pushed[i] = res.Stdout
	}
	if pushed[0] != pushed[1] {
		t.Errorf("incus pushed:\n%sbox pushed:\n%s", pushed[0], pushed[1])
	}
	for _, args := range [][]string{
		{"file", "push", "--create-dirs", local, remote + ":nope/tmp/x"}, {"start", target}, {"start", remote + ":nope"},
		{"config", "get", target, "user.expires"}, {"config", "get", target, "user.none"}, {"config", "get", remote + ":nope", "k"},
		{"config", "set", target, "user.box.livetest=x"}, {"config", "get", target, "user.box.livetest"},
		{"config", "set", target, "user.box.livetest="}, {"config", "get", target, "user.box.livetest"},
		{"project", "get", remote + ":agents", "user.agent-box.mode"},
		{"file", "pull", target + "/etc/hostname", "-"}, {"file", "pull", target + "/nope", "-"}, {"file", "pull", remote + ":nope/x", "-"},
		{"exec", target, "--", "bash", "-c", "id; pwd; echo $HOME $PATH $LANG; cat; echo e >&2; exit 7"},
		{"exec", target, "--", "bash", "-c", "sleep 60 & head -c 3000000 /dev/zero | tr '\\0' x; kill -9 $$"},
		{"exec", target, "--", "nosuchcommand"}, {"exec", remote + ":nope", "--", "true"},
	} {
		began := time.Now()
		cmd := incusArgs(args...)
		if args[0] == "exec" {
			cmd.Stdin = strings.NewReader("input\n")
		}
		want, _ := cli.Run(context.Background(), cmd)
		cliTook := time.Since(began)
		if args[0] == "exec" {
			cmd.Stdin = strings.NewReader("input\n")
		}
		began = time.Now()
		got, err := api.Run(context.Background(), cmd)
		t.Logf("%v: incus %v, box %v", args, cliTook.Round(time.Millisecond), time.Since(began).Round(time.Millisecond))
		if err != nil || got != want {
			t.Errorf("%v:\n got %.300q %.300q %d %v\nwant %.300q %.300q %d", args, got.Stdout, got.Stderr, got.Code, err, want.Stdout, want.Stderr, want.Code)
		}
	}
	// A cancelled exec ends its command on the box.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	api.Run(ctx, incusArgs("exec", target, "--", "bash", "-c", "sleep 98765; true"))
	time.Sleep(2 * time.Second)
	left, _ := cli.Run(context.Background(), incusArgs("exec", target, "--", "bash", "-c", "ps -eo args | grep '^bash -c sleep 98765' || true"))
	if left.Stdout != "" {
		t.Errorf("a cancelled exec left %q running", left.Stdout)
	}
}

// refuse fails a test whose command reached the incus command.
type refuse struct{ t *testing.T }

func (r refuse) Run(_ context.Context, c Cmd) (Result, error) {
	r.t.Errorf("%v went to the incus command", c.Args)
	return Result{}, nil
}
