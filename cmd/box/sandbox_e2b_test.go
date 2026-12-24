package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/mode"
	"github.com/a-Fig/agent-box/provision/sandbox"
)

const fakeE2BKey = "e2b_test-key"

// fakeE2B is E2B's control API and every sandbox's envd, on one server. Its sandboxes are this
// machine: its files, and its bash.
type fakeE2B struct {
	t   *testing.T
	srv *httptest.Server
	// bash runs the commands: gitBash's, set by the test that needs it.
	bash string

	mu        sync.Mutex
	sandboxes []*fakeE2BSandbox
	byKey     map[string]*fakeE2BSandbox
	templates map[string]map[string]any // name: its POST /v3/templates body
	building  map[string]int            // name: status polls left before it is ready
	waiting   map[string]bool           // name: registered, and its build not started
	polls     int                       // that a new build takes
	starts    []map[string]any          // POST /v2/templates/.../builds bodies
	buildFail string
	refuse    []int // statuses the next control calls answer, one each
	calls     []string
}

type fakeE2BSandbox struct {
	id, state string
	body      map[string]any
	retention float64
	timeout   float64
	token     string
	resumes   int
}

func newFakeE2B(t *testing.T) (*fakeE2B, *e2bProvider) {
	f := &fakeE2B{t: t, byKey: map[string]*fakeE2BSandbox{}, templates: map[string]map[string]any{}, building: map[string]int{}, waiting: map[string]bool{}, polls: 2}
	m := http.NewServeMux()
	m.HandleFunc("GET /v2/sandboxes", f.list)
	m.HandleFunc("POST /v2/sandboxes", f.create)
	m.HandleFunc("GET /sandboxes/{id}", f.box(func(w http.ResponseWriter, r *http.Request, b *fakeE2BSandbox) { f.json(w, 200, b.detail(true)) }))
	m.HandleFunc("DELETE /sandboxes/{id}", f.box(func(w http.ResponseWriter, r *http.Request, b *fakeE2BSandbox) {
		f.sandboxes = slices.DeleteFunc(f.sandboxes, func(o *fakeE2BSandbox) bool { return o == b })
		w.WriteHeader(204)
	}))
	m.HandleFunc("POST /sandboxes/{id}/pause", f.box(func(w http.ResponseWriter, r *http.Request, b *fakeE2BSandbox) {
		if b.state == "paused" {
			f.json(w, 409, map[string]any{"code": 409, "message": "already paused"})
			return
		}
		b.state = "paused"
		w.WriteHeader(204)
	}))
	m.HandleFunc("PUT /sandboxes/{id}/paused-retention", f.box(func(w http.ResponseWriter, r *http.Request, b *fakeE2BSandbox) {
		b.retention = f.body(r)["pausedRetentionSeconds"].(float64)
		w.WriteHeader(204)
	}))
	m.HandleFunc("POST /sandboxes/{id}/timeout", f.box(func(w http.ResponseWriter, r *http.Request, b *fakeE2BSandbox) {
		b.timeout = f.body(r)["timeout"].(float64)
		w.WriteHeader(204)
	}))
	m.HandleFunc("POST /v2/sandboxes/{id}/connect", f.box(func(w http.ResponseWriter, r *http.Request, b *fakeE2BSandbox) {
		b.state = "running"
		b.timeout = f.body(r)["timeout"].(float64)
		b.resumes++
		b.token += "'"
		f.json(w, 201, b.detail(true))
	}))
	m.HandleFunc("GET /v2/templates/{name}", f.template)
	m.HandleFunc("POST /v3/templates", func(w http.ResponseWriter, r *http.Request) {
		if !f.admit(w, r) {
			return
		}
		defer f.mu.Unlock()
		b := f.body(r)
		f.templates[b["name"].(string)] = b
		f.building[b["name"].(string)] = f.polls
		f.waiting[b["name"].(string)] = true
		f.json(w, 202, map[string]any{"templateID": b["name"], "buildID": "b1"})
	})
	m.HandleFunc("POST /v2/templates/{name}/builds/b1", func(w http.ResponseWriter, r *http.Request) {
		if !f.admit(w, r) {
			return
		}
		defer f.mu.Unlock()
		f.starts = append(f.starts, f.body(r))
		f.waiting[r.PathValue("name")] = false
		w.WriteHeader(202)
	})
	m.HandleFunc("GET /templates/{name}/builds/b1/status", func(w http.ResponseWriter, r *http.Request) {
		if !f.admit(w, r) {
			return
		}
		defer f.mu.Unlock()
		switch {
		case f.tick(r.PathValue("name")):
			f.json(w, 200, map[string]any{"status": "building"})
		case f.buildFail != "":
			f.json(w, 200, map[string]any{"status": "error", "reason": map[string]any{"message": f.buildFail}})
		default:
			f.json(w, 200, map[string]any{"status": "ready"})
		}
	})
	m.HandleFunc("GET /envd/{id}/files", f.envd(func(w http.ResponseWriter, r *http.Request, b *fakeE2BSandbox) {
		data, err := os.ReadFile(r.FormValue("path"))
		if err != nil {
			f.json(w, 404, map[string]any{"message": "no such file"})
			return
		}
		w.Write(data)
	}))
	m.HandleFunc("POST /envd/{id}/files", f.envd(func(w http.ResponseWriter, r *http.Request, b *fakeE2BSandbox) {
		if ct := r.Header.Get("Content-Type"); ct != "application/octet-stream" {
			f.t.Errorf("file sent as %q", ct)
		}
		file := r.URL.Query().Get("path")
		data, err := io.ReadAll(r.Body)
		if err := errors.Join(err, os.MkdirAll(filepath.Dir(file), 0o755), os.WriteFile(file, data, 0o644)); err != nil {
			f.t.Error(err)
		}
		f.json(w, 200, []any{})
	}))
	m.HandleFunc("POST /envd/{id}/process.Process/Start", f.envd(f.start))
	f.srv = httptest.NewServer(m)
	t.Cleanup(f.srv.Close)

	p := newE2B(fleetHost{Endpoint: f.srv.URL}, map[string]string{"X-API-Key": fakeE2BKey}, f.srv.Client().Do).(*e2bProvider)
	p.pause1 = time.Millisecond
	p.envdURL = func(ref sandboxRef) string { return f.srv.URL + "/envd/" + ref.ID }
	return f, p
}

func (f *fakeE2B) json(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func (f *fakeE2B) body(r *http.Request) map[string]any {
	m := map[string]any{}
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		f.t.Errorf("%s %s: %v", r.Method, r.URL.Path, err)
	}
	return m
}

// admit checks a control call's key and answers any refusal lined up. When true, f.mu is held.
func (f *fakeE2B) admit(w http.ResponseWriter, r *http.Request) bool {
	f.mu.Lock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	code := 0
	if r.Header.Get("X-API-Key") != fakeE2BKey {
		code = 401
	} else if len(f.refuse) > 0 {
		code, f.refuse = f.refuse[0], f.refuse[1:]
	}
	if code == 0 {
		return true
	}
	f.mu.Unlock()
	answer := map[string]any{"code": code, "message": "refused by the test"}
	if code == 409 && r.Header.Get("Idempotency-Key") != "" {
		answer["error_code"] = "idempotency_in_progress"
	}
	f.json(w, code, answer)
	return false
}

func (f *fakeE2B) find(id string) *fakeE2BSandbox {
	for _, b := range f.sandboxes {
		if b.id == id {
			return b
		}
	}
	return nil
}

func (f *fakeE2B) box(h func(http.ResponseWriter, *http.Request, *fakeE2BSandbox)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !f.admit(w, r) {
			return
		}
		defer f.mu.Unlock()
		if b := f.find(r.PathValue("id")); b != nil {
			h(w, r, b)
			return
		}
		f.json(w, 404, map[string]any{"code": 404, "message": "sandbox not found"})
	}
}

func (f *fakeE2B) envd(h func(http.ResponseWriter, *http.Request, *fakeE2BSandbox)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		b := f.find(r.PathValue("id"))
		live, token := b != nil && b.state == "running", ""
		if b != nil {
			token = b.token
		}
		f.mu.Unlock()
		user, _, _ := r.BasicAuth()
		switch {
		case r.Header.Get("X-API-Key") != "":
			f.t.Error("the account's key was sent into a sandbox")
		case !live:
			f.json(w, 502, map[string]any{"message": "sandbox not running"})
			return
		case r.Header.Get("X-Access-Token") != token:
			f.json(w, 401, map[string]any{"message": "bad token"})
			return
		case user != "root":
			f.t.Errorf("envd asked as %q", user)
		}
		h(w, r, b)
	}
}

func (b *fakeE2BSandbox) detail(token bool) map[string]any {
	d := map[string]any{
		"sandboxID": b.id, "state": b.state, "metadata": b.body["metadata"], "domain": nil,
		"startedAt": "2026-12-24T10:00:00Z", "endAt": "2026-12-24T11:00:00Z",
	}
	if token {
		d["envdAccessToken"] = b.token
	}
	return d
}

func (f *fakeE2B) create(w http.ResponseWriter, r *http.Request) {
	if !f.admit(w, r) {
		return
	}
	defer f.mu.Unlock()
	key := r.Header.Get("Idempotency-Key")
	if key == "" || strings.Trim(key, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
		f.t.Errorf("E2B doesn't take the idempotency key %q", key)
	}
	b := f.byKey[key]
	if b == nil {
		in := f.body(r)
		b = &fakeE2BSandbox{id: fmt.Sprintf("sb%d", len(f.byKey)+1), state: "running", token: "token", body: in, timeout: in["timeout"].(float64)}
		f.byKey[key] = b
		f.sandboxes = append(f.sandboxes, b)
	}
	f.json(w, 201, map[string]any{"sandboxID": b.id, "envdAccessToken": b.token, "templateID": b.body["templateID"]})
}

// list answers one sandbox a page.
func (f *fakeE2B) list(w http.ResponseWriter, r *http.Request) {
	if !f.admit(w, r) {
		return
	}
	defer f.mu.Unlock()
	if r.FormValue("limit") != "1" && (r.FormValue("metadata") != "agent-box=1" || r.FormValue("state") != "running,paused") {
		f.t.Errorf("listed with %s", r.URL.RawQuery)
	}
	i := 0
	fmt.Sscan(r.FormValue("nextToken"), &i)
	page := []any{}
	if i < len(f.sandboxes) {
		page = append(page, f.sandboxes[i].detail(false))
		if i+1 < len(f.sandboxes) {
			w.Header().Set("X-Next-Token", fmt.Sprint(i+1))
		}
	}
	f.json(w, 200, page)
}

// tick says whether name is still building, one poll nearer ready.
func (f *fakeE2B) tick(name string) bool {
	f.building[name]--
	return f.building[name] >= 0
}

func (f *fakeE2B) template(w http.ResponseWriter, r *http.Request) {
	if !f.admit(w, r) {
		return
	}
	defer f.mu.Unlock()
	name := r.PathValue("name")
	switch {
	case f.templates[name] == nil:
		f.json(w, 404, map[string]any{"code": 404, "message": "template not found"})
	case f.waiting[name]:
		f.json(w, 200, map[string]any{"templateID": name, "buildStatus": "waiting"})
	case f.tick(name):
		f.json(w, 200, map[string]any{"templateID": name, "buildStatus": "building"})
	default:
		f.json(w, 200, map[string]any{"templateID": name, "buildStatus": "ready", "defaultBuild": map[string]any{"status": "ready"}})
	}
}

func (f *fakeE2B) start(w http.ResponseWriter, r *http.Request, b *fakeE2BSandbox) {
	if ct, v := r.Header.Get("Content-Type"), r.Header.Get("Connect-Protocol-Version"); ct != "application/connect+json" || v != "1" {
		f.t.Errorf("Start sent as %q, version %q", ct, v)
	}
	raw, _ := io.ReadAll(r.Body)
	var in struct {
		Process struct {
			Cmd  string
			Args []string
		}
	}
	if len(raw) < 5 || int(binary.BigEndian.Uint32(raw[1:5])) != len(raw)-5 || json.Unmarshal(raw[5:], &in) != nil {
		f.t.Errorf("not one Connect message: %q", raw)
		return
	}
	send := func(flags byte, v any) {
		m, _ := json.Marshal(v)
		w.Write(append(binary.BigEndian.AppendUint32([]byte{flags}, uint32(len(m))), m...))
	}
	event := func(kind string, v any) { send(0, map[string]any{"event": map[string]any{kind: v}}) }
	script := in.Process.Args[len(in.Process.Args)-1]
	switch script {
	case "envd-refuses":
		send(2, map[string]any{"error": map[string]any{"code": "resource_exhausted", "message": "no more processes"}})
		return
	case "envd-stops":
		event("start", map[string]any{"pid": 7})
		return
	}
	cmd := exec.Command(f.bash, in.Process.Args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	event("start", map[string]any{"pid": 7})
	event("keepalive", map[string]any{})
	// In two events, as a long output comes.
	half := stdout.Len() / 2
	event("data", map[string]any{"stdout": base64.StdEncoding.EncodeToString(stdout.Bytes()[:half])})
	event("data", map[string]any{"stdout": base64.StdEncoding.EncodeToString(stdout.Bytes()[half:])})
	event("data", map[string]any{"stderr": base64.StdEncoding.EncodeToString(stderr.Bytes())})
	// Proto JSON leaves a zero out.
	end := map[string]any{"exited": true, "status": "exit"}
	var x *exec.ExitError
	if errors.As(err, &x) {
		end["exitCode"] = x.ExitCode()
	} else if err != nil {
		f.t.Error(err)
	}
	event("end", end)
	send(2, map[string]any{})
}

func e2bSizeNamed(t *testing.T, name string) mode.Size {
	t.Helper()
	sz, ok := mode.LookupSize(name)
	if !ok {
		t.Fatalf("no size %s", name)
	}
	return sz
}

func e2bCreate(t *testing.T, p *e2bProvider, job string) sandboxRef {
	t.Helper()
	ref, err := p.create(context.Background(), sandboxSpec{Job: job, Size: e2bSizeNamed(t, "small"), Image: "img", TTL: 10 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func TestE2BBuildsATemplateOnce(t *testing.T) {
	f, p := newFakeE2B(t)
	name, err := p.image(context.Background(), e2bSizeNamed(t, "medium"))
	if err != nil {
		t.Fatal(err)
	}
	tpl := f.templates[name]
	if tpl == nil || tpl["cpuCount"] != 4.0 || tpl["memoryMB"] != 4096.0 || tpl["minFreeDiskMb"] != 25600.0 {
		t.Errorf("%s was made as %v", name, tpl)
	}
	step := f.starts[0]["steps"].([]any)[0].(map[string]any)
	args := step["args"].([]any)
	b64 := strings.TrimSuffix(strings.TrimPrefix(args[0].(string), "echo "), " | base64 -d | bash")
	if script, _ := base64.StdEncoding.DecodeString(b64); step["type"] != "RUN" || args[1] != "root" || string(script) != sandbox.Toolchain {
		t.Errorf("the build runs %v", step)
	}
	if again, err := p.image(context.Background(), e2bSizeNamed(t, "medium")); again != name || err != nil || len(f.starts) != 1 {
		t.Errorf("the second time: %s, %v, %d builds", again, err, len(f.starts))
	}
	if other, err := p.image(context.Background(), e2bSizeNamed(t, "large")); err != nil || other == name || len(f.starts) != 2 {
		t.Errorf("another size: %s, %v, %d builds", other, err, len(f.starts))
	}
}

func TestE2BWaitsForAnotherBoxsBuild(t *testing.T) {
	f, p := newFakeE2B(t)
	name, err := p.image(context.Background(), e2bSizeNamed(t, "mini"))
	if err != nil {
		t.Fatal(err)
	}
	f.building[name] = 3
	if again, err := p.image(context.Background(), e2bSizeNamed(t, "mini")); again != name || err != nil || len(f.starts) != 1 {
		t.Errorf("%s, %v, %d builds", again, err, len(f.starts))
	}
}

// A box that goes between registering a build and starting it leaves one nobody will start.
func TestE2BBuildsAgainWhenNobodyStartedTheBuild(t *testing.T) {
	f, p := newFakeE2B(t)
	f.refuse = []int{0, 0, 400} // the look, the registration, the start
	if _, err := p.image(context.Background(), e2bSizeNamed(t, "mini")); e2bStatus(err) != http.StatusBadRequest {
		t.Fatalf("err = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := p.image(ctx, e2bSizeNamed(t, "mini")); err != nil || len(f.starts) != 1 {
		t.Errorf("%v, %d builds", err, len(f.starts))
	}
}

func TestE2BSaysWhyABuildFailed(t *testing.T) {
	f, p := newFakeE2B(t)
	f.buildFail = "apt-get: exit 100"
	if _, err := p.image(context.Background(), e2bSizeNamed(t, "mini")); err == nil || !strings.Contains(err.Error(), "apt-get: exit 100") {
		t.Errorf("err = %v", err)
	}
}

func TestE2BMakesOneSandboxPerJob(t *testing.T) {
	f, p := newFakeE2B(t)
	a, again, b := e2bCreate(t, p, "h1.job-A"), e2bCreate(t, p, "h1.job-A"), e2bCreate(t, p, "h1.job-B")
	if a.ID != again.ID || a.ID == b.ID || len(f.sandboxes) != 2 {
		t.Errorf("got %s, %s and %s", a.ID, again.ID, b.ID)
	}
	in := f.find(a.ID).body
	if in["timeout"] != 600.0 || in["autoPause"] != true || in["pausedRetentionSeconds"] != 3600.0 || in["templateID"] != "img" {
		t.Errorf("made with %v", in)
	}
	got, err := p.list(context.Background())
	if err != nil || len(got) != 2 {
		t.Fatalf("list = %v, %v", got, err)
	}
	if s := got[0]; s.Job != "h1.job-A" || s.Ref.ID != a.ID {
		t.Errorf("listed as %+v", s)
	}
	for range 2 { // the second time it is gone already
		if err := p.kill(context.Background(), a); err != nil {
			t.Error(err)
		}
	}
	if got, _ := p.list(context.Background()); len(got) != 1 {
		t.Errorf("%d left", len(got))
	}
}

func TestE2BRunsCommands(t *testing.T) {
	f, p := newFakeE2B(t)
	f.bash = gitBash(t)
	ref := e2bCreate(t, p, "j")
	for _, c := range []struct {
		script, out string
		code        int
	}{
		{"printf hello; echo noise >&2", "hello", 0},
		{"printf hello; printf why >&2; exit 3", "hello", 3},
	} {
		out, code, err := p.exec(context.Background(), ref, c.script)
		if string(out) != c.out || code != c.code || err != nil {
			t.Errorf("%s: %q, %d, %v", c.script, out, code, err)
		}
	}
	// A command whose end never came must not read as one that passed.
	for script, want := range map[string]string{"envd-refuses": "no more processes", "envd-stops": "EOF"} {
		if _, _, err := p.exec(context.Background(), ref, script); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", script, err)
		}
	}
}

func TestE2BKeepsFilesPausedAndWakesToReadThem(t *testing.T) {
	f, p := newFakeE2B(t)
	ctx := context.Background()
	ref := e2bCreate(t, p, "j")
	box := f.find(ref.ID)
	file := filepath.ToSlash(t.TempDir()) + "/new/a b.bin"
	want := []byte("a\x00b\r\n")
	if err := p.write(ctx, ref, file, bytes.NewReader(want)); err != nil {
		t.Fatal(err)
	}
	if err := p.extend(ctx, ref, time.Hour); err != nil || box.timeout != 3600 {
		t.Errorf("extend: %v, %v", box.timeout, err)
	}
	for range 2 { // the second time it is paused already
		if err := p.keep(ctx, ref, 5*time.Minute); err != nil {
			t.Error(err)
		}
	}
	if box.state != "paused" || box.retention != 0 {
		t.Errorf("kept %s for %v", box.state, box.retention)
	}
	for range 2 { // the second time it is awake, with another token
		r, err := p.read(ctx, ref, file)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(r)
		r.Close()
		if !bytes.Equal(got, want) || box.resumes != 1 || box.timeout != 600 {
			t.Errorf("read %q after %d resumes, for %vs", got, box.resumes, box.timeout)
		}
	}
	if err := p.keep(ctx, ref, 2*time.Hour); err != nil || box.retention != 7200 {
		t.Errorf("kept for %v, %v", box.retention, err)
	}
	// Sent again after waking it, the body has to go from its start.
	if err := p.write(ctx, ref, file, bytes.NewReader([]byte("second"))); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(file); string(got) != "second" {
		t.Errorf("wrote %q", got)
	}
	if _, err := p.read(ctx, ref, file+".none"); e2bStatus(err) != http.StatusNotFound {
		t.Errorf("a missing file: %v", err)
	}
}

func TestE2BSaysASandboxIsGone(t *testing.T) {
	_, p := newFakeE2B(t)
	ctx := context.Background()
	ref := e2bCreate(t, p, "j")
	if err := p.kill(ctx, ref); err != nil {
		t.Fatal(err)
	}
	_, _, execErr := p.exec(ctx, ref, "true")
	_, readErr := p.read(ctx, ref, "/x")
	for what, err := range map[string]error{
		"exec": execErr, "read": readErr, "write": p.write(ctx, ref, "/x", strings.NewReader("")),
		"keep": p.keep(ctx, ref, time.Minute), "extend": p.extend(ctx, ref, time.Minute),
	} {
		if !errors.Is(err, errSandboxGone) {
			t.Errorf("%s: %v", what, err)
		}
	}
}

// TestE2BRunsAJob is a job through the runner in this process and E2B's API, to box pull.
func TestE2BRunsAJob(t *testing.T) {
	needSandboxShell(t)
	f, p := newFakeE2B(t)
	f.bash = gitBash(t)
	s := newSandboxTest(t)
	s.h.p = p
	spec := s.spec("cat README.md; echo made >made; exit 3")
	s.mustSubmit(spec)
	if j := s.wait(spec.ID); j.State != "done" || j.Exit == nil || *j.Exit != 3 || s.logText(spec.ID) != "hello\n" {
		t.Fatalf("job = %+v, log %q", j, s.logText(spec.ID))
	}
	box := f.sandboxes[0]
	if box.state != "paused" || box.body["templateID"] == "" {
		t.Errorf("after the job its sandbox is %s, from %v", box.state, box.body["templateID"])
	}
	got, err := s.c.pullToDir(t.Context(), spec.ID, "made", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(got); string(raw) != "made\n" || box.resumes != 1 || box.state != "paused" {
		t.Errorf("pulled %q after %d resumes; now %s", raw, box.resumes, box.state)
	}
}

// TestE2BReportsAJobNobodyWatched is a job that ended while this machine was asleep, and whose
// sandbox E2B then paused at its time limit.
func TestE2BReportsAJobNobodyWatched(t *testing.T) {
	needSandboxShell(t)
	f, p := newFakeE2B(t)
	f.bash = gitBash(t)
	s := newSandboxTest(t)
	s.h.p = p
	spec := s.spec("cat README.md; exit 3")
	s.mustSubmit(spec)
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(s.h.control("exit")); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the job didn't end")
		}
	}
	f.sandboxes[0].state = "paused"
	s.skew = 90 * time.Minute
	j := s.wait(spec.ID)
	if j.State != "done" || j.Exit == nil || *j.Exit != 3 || s.logText(spec.ID) != "hello\n" {
		t.Errorf("job = %+v, log %q", j, s.logText(spec.ID))
	}
	// Its limit was 36 minutes, a minute's timeout and what box adds, and read at 90.
	if mins := j.Cost.USD / p.rate(e2bSizeNamed(t, "small")) / 60; mins < 35 || mins > 38 {
		t.Errorf("billed for %.0f minutes", mins)
	}
}

func TestE2BRetries(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		refuse []int
		do     func(p *e2bProvider, ref sandboxRef) error
		ok     bool
		calls  int
	}{
		{"a read past a limit and an outage", []int{429, 503}, func(p *e2bProvider, ref sandboxRef) error { return p.check(ctx) }, true, 3},
		{"a read that stays down", []int{503, 503, 503, 503, 503}, func(p *e2bProvider, ref sandboxRef) error { return p.check(ctx) }, false, 4},
		{"a create, which has a key", []int{503}, func(p *e2bProvider, ref sandboxRef) error {
			_, err := p.create(ctx, sandboxSpec{Job: "k", Image: "i", TTL: time.Minute})
			return err
		}, true, 2},
		{"a create still running from the first try", []int{504, 409}, func(p *e2bProvider, ref sandboxRef) error {
			_, err := p.create(ctx, sandboxSpec{Job: "k", Image: "i", TTL: time.Minute})
			return err
		}, true, 3},
		{"a post past a limit", []int{429}, func(p *e2bProvider, ref sandboxRef) error { return p.extend(ctx, ref, time.Minute) }, true, 2},
		{"a pause whose node is busy", []int{503}, func(p *e2bProvider, ref sandboxRef) error { return p.keep(ctx, ref, time.Minute) }, true, 2},
		{"a create that never says how it went", []int{504, 409, 409, 409}, func(p *e2bProvider, ref sandboxRef) error {
			_, err := p.create(ctx, sandboxSpec{Job: "k", Image: "i", TTL: time.Minute})
			if !unanswered(err) {
				t.Errorf("a create that may have worked counts as refused: %v", err)
			}
			return err
		}, false, 4},
		{"a bad key", []int{401}, func(p *e2bProvider, ref sandboxRef) error { return p.check(ctx) }, false, 1},
	} {
		f, p := newFakeE2B(t)
		ref := e2bCreate(t, p, "j")
		f.refuse, f.calls = c.refuse, nil
		if err := c.do(p, ref); (err == nil) != c.ok || len(f.calls) != c.calls {
			t.Errorf("%s: %v after %d calls, want ok %v after %d", c.name, err, len(f.calls), c.ok, c.calls)
		}
	}
}

func TestE2BErrorsNeverHoldTheKey(t *testing.T) {
	f, p := newFakeE2B(t)
	key := "e2b_wrong-secret"
	p.headers = map[string]string{"X-API-Key": key}
	err := p.check(context.Background())
	if err == nil || strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "refused the API key") {
		t.Errorf("err = %v", err)
	}
	f.srv.Close()
	if err := p.check(context.Background()); err == nil || strings.Contains(err.Error(), key) {
		t.Errorf("err = %v", err)
	}
}

func TestSetupE2B(t *testing.T) {
	a, dir, out, errb := connTestApp(t, twoPCs, nil)
	f, _ := newFakeE2B(t)
	f.polls = 0 // setup waits seconds between them
	fake, err := url.Parse(f.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	a.StateDir = t.TempDir()
	a.HTTP = func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.e2b.app" {
			t.Errorf("asked %s", r.URL.Host)
		}
		r.URL.Scheme, r.URL.Host = fake.Scheme, fake.Host
		return f.srv.Client().Do(r)
	}
	setup := func(key string, args ...string) int {
		out.Reset()
		errb.Reset()
		return run(context.Background(), a, append([]string{"setup", "e2b", "--token-in", "-"}, args...), strings.NewReader(key))
	}
	if code := setup("e2b_wrong"); code != 1 || !strings.Contains(errb.String(), "refused the key (401)") || strings.Contains(errb.String(), "e2b_wrong") {
		t.Errorf("a wrong key: %d %s", code, errb)
	}
	if code := setup(fakeE2BKey, "--max-timeout", "1h"); code != 1 || !strings.Contains(errb.String(), "at most 3000") {
		t.Errorf("a longer job than a sandbox lives: %d %s", code, errb)
	}
	if code := setup(fakeE2BKey); code != 0 || strings.Contains(out.String(), fakeE2BKey) {
		t.Fatalf("exit %d: %s%s", code, out, errb)
	}
	for _, want := range []string{"$25.00 a month, 4 at once, runs up to 50m0s, sandboxes kept 5m0s", "at no cost", "image: agent-box-large-"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if len(f.templates) != 4 {
		t.Errorf("made %d templates", len(f.templates))
	}
	if h, err := loadCloudHeaders(filepath.Join(dir, "e2b-token.json")); err != nil || h["X-API-Key"] != fakeE2BKey {
		t.Errorf("token file: %v", err)
	}
	if hosts, err := a.configuredHosts(); err != nil || len(hosts) != 3 || hosts[2].Kind != "e2b" || hosts[2].Mode != cloudModeSandbox {
		t.Errorf("%+v, %v", hosts, err)
	}
}

func TestE2BRates(t *testing.T) {
	_, p := newFakeE2B(t)
	got := map[string]string{}
	for _, s := range p.limits().Sizes {
		got[s] = fmt.Sprintf("%.4f", p.rate(e2bSizeNamed(t, s))*3600)
	}
	want := map[string]string{"mini": "0.0666", "small": "0.1332", "medium": "0.2664", "large": "0.5328"}
	if !maps.Equal(got, want) {
		t.Errorf("an hour costs %v, want %v", got, want)
	}
}
