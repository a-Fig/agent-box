package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/mode"
)

const (
	daytonaTestKey = "dtn_SECRETKEY123"
	daytonaToolbox = "toolbox.test"
)

// fakeDaytona answers as Daytona's v2 API and toolbox proxy did on 2026-12-24.
type fakeDaytona struct {
	t  *testing.T
	mu sync.Mutex
	// images is each image's status; build is what a build turns into, by attempt.
	images  map[string]string
	builds  []string
	built   int
	created []map[string]any
	files   map[string][]byte
	starts  int // GETs until a sandbox runs
	gone    bool
	proc    []string // the answers to a command: the POST's, then each GET's
	calls   []string
	fail    map[string]int // "METHOD /path" to a status
	volume  bool           // the history volume exists
}

func (f *fakeDaytona) send(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := req.Method + " " + req.URL.Path
	f.calls = append(f.calls, call)
	w := httptest.NewRecorder()
	want := "Bearer " + daytonaTestKey
	if req.URL.Host == daytonaToolbox {
		want = "Bearer sandbox-token" // never the account's key
	}
	if req.URL.Scheme != "https" || req.URL.Host != daytonaToolbox && req.URL.Host != "api.daytona.com" {
		f.t.Errorf("a request to %s", req.URL)
	}
	switch status := f.fail[call]; {
	case req.Header.Get("Authorization") != want:
		f.error(w, 401, "UNAUTHORIZED", "bad key")
	case status != 0:
		f.error(w, status, "SOME_CODE", "no can do")
	case req.URL.Host == daytonaToolbox:
		f.toolbox(w, req)
	default:
		f.api(w, req)
	}
	return w.Result(), nil
}

func (f *fakeDaytona) error(w http.ResponseWriter, status int, code, msg string) {
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"code":%q,"message":%q}`, code, msg)
}

func (f *fakeDaytona) api(w http.ResponseWriter, req *http.Request) {
	p := req.URL.Path
	name := p[strings.LastIndex(p, "/")+1:]
	switch {
	case p == "/sandboxes/search" && req.URL.Query().Get("cursor") == "":
		io.WriteString(w, `{"sandboxes":[{"id":"s1","status":"running","labels":{"agent-box":"job","agent-box-job":"r.1"}},{"id":"s2","status":"deleting","labels":{}}],"next_cursor":"more"}`)
	case p == "/sandboxes/search":
		io.WriteString(w, `{"sandboxes":[{"id":"s3","status":"starting","labels":{"agent-box-job":"r.3"}}],"next_cursor":null}`)
	case p == "/sandboxes":
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			f.t.Error(err)
		}
		f.created = append(f.created, body)
		if body["volumes"] != nil && f.fail["volumes"] != 0 {
			f.error(w, f.fail["volumes"], "FORBIDDEN", "no can do")
			return
		}
		if body["volumes"] != nil && !f.volume {
			f.error(w, 404, "VOLUME_NOT_FOUND", "no such volume")
			return
		}
		w.WriteHeader(201)
		io.WriteString(w, `{"id":"s1","status":"starting","access_token":"sandbox-token","toolbox_proxy_url":"https://`+daytonaToolbox+`/toolbox/"}`)
	case strings.HasPrefix(p, "/sandboxes/") && req.Method == http.MethodGet:
		status := "running"
		if f.starts > 0 {
			f.starts--
			status = "starting"
		}
		if f.gone {
			status = "deleted"
		}
		fmt.Fprintf(w, `{"id":"s1","status":%q}`, status)
	case strings.HasPrefix(p, "/sandboxes/"):
		w.WriteHeader(202)
		io.WriteString(w, `{}`)
	case p == "/volumes":
		f.volume = true
		w.WriteHeader(201)
		io.WriteString(w, `{}`)
	case p == "/images":
		var body struct{ Name, Dockerfile string }
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || !strings.HasPrefix(body.Dockerfile, "FROM ubuntu:24.04\n") {
			f.t.Errorf("build %+v: %v", body, err)
		}
		f.images[body.Name] = f.builds[f.built]
		f.built++
		w.WriteHeader(202)
		io.WriteString(w, `{}`)
	case req.Method == http.MethodDelete:
		for n := range f.images {
			if "id-"+n == name {
				delete(f.images, n)
			}
		}
		io.WriteString(w, `{}`)
	default:
		status, ok := f.images[name]
		if !ok {
			f.error(w, 404, "NOT_FOUND", "no such image")
			return
		}
		fmt.Fprintf(w, `{"id":"id-%s","status":%q,"error":"apt broke"}`, name, status)
	}
}

func (f *fakeDaytona) toolbox(w http.ResponseWriter, req *http.Request) {
	path := req.URL.Query().Get("path")
	switch strings.TrimPrefix(req.URL.Path, "/toolbox/s1") {
	case "/files/upload":
		if req.ContentLength <= 0 {
			f.t.Error("an upload without its length")
		}
		file, _, err := req.FormFile("file")
		if err != nil {
			f.t.Fatal(err)
		}
		f.files[path], _ = io.ReadAll(file)
		io.WriteString(w, `{}`)
	case "/files/download":
		b, ok := f.files[path]
		if !ok {
			f.error(w, 404, "FILE_NOT_FOUND", "no such file")
			return
		}
		w.Write(b)
	default:
		if len(f.proc) == 0 {
			f.error(w, 404, "NOT_FOUND", "no such sandbox")
			return
		}
		io.WriteString(w, f.proc[0])
		f.proc = f.proc[1:]
	}
}

func newFakeDaytona(t *testing.T) (*fakeDaytona, *daytona) {
	f := &fakeDaytona{t: t, images: map[string]string{}, files: map[string][]byte{}, fail: map[string]int{}}
	k, _ := sandboxKindOf("daytona")
	return f, k.New(fleetHost{Endpoint: k.Endpoint}, k.Header(daytonaTestKey), f.send).(*daytona)
}

var daytonaRef = sandboxRef{ID: "s1", Host: "https://" + daytonaToolbox + "/toolbox", Token: "sandbox-token"}

func TestDaytonaCreate(t *testing.T) {
	f, d := newFakeDaytona(t)
	f.starts = 2
	sz, _ := mode.LookupSize("medium")
	ref, err := d.create(t.Context(), sandboxSpec{Job: "r.1", Size: sz, Image: "img", TTL: 30 * time.Minute})
	if err != nil || ref != daytonaRef {
		t.Fatalf("%+v, %v", ref, err)
	}
	body := f.created[0]
	life := body["lifecycle_policy"].(map[string]any)
	labels := body["labels"].(map[string]any)
	if body["image"] != "img" || body["region_id"] != "earth" || body["idempotency_key"] != "r.1" || body["cpu"] != float64(sz.CPUs)/2 || body["memory_mib"] != float64(sizeMiB(sz.Memory)) || body["disk_mib"] != float64(sizeMiB(sz.Disk)) ||
		life["timeout_seconds"] != 1800.0 || life["on_timeout"] != "delete" || labels["agent-box"] != "job" || labels["agent-box-job"] != "r.1" {
		t.Errorf("%v", body)
	}

	f.gone = true // it died while starting: the ref comes back, to be deleted
	if ref, err = d.create(t.Context(), sandboxSpec{Size: sz}); err == nil || ref.ID != "s1" {
		t.Errorf("%+v, %v", ref, err)
	}
	f.fail["POST /sandboxes"] = 402
	if _, err = d.create(t.Context(), sandboxSpec{Size: sz}); statusOf(err) != 402 || err.Error() != "Daytona: no can do" {
		t.Errorf("%v", err)
	}
}

// A repo's sandbox gets that repo's folder of the history volume, made the first time. Where it
// can't have one, it starts without.
func TestDaytonaCreateVolume(t *testing.T) {
	sz, _ := mode.LookupSize("small")
	for _, tc := range []struct {
		name     string
		volume   bool
		fail     map[string]int
		creates  int
		attached bool
	}{
		{"there", true, nil, 1, true},
		{"first time", false, nil, 2, true},

		{"can't make one", false, map[string]int{"POST /volumes": 403}, 2, false},
		{"can't use it", true, map[string]int{"volumes": 403}, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, d := newFakeDaytona(t)
			f.volume = tc.volume
			maps.Copy(f.fail, tc.fail)
			if _, err := d.create(t.Context(), sandboxSpec{Job: "r.1", Size: sz, Repo: "k1"}); err != nil {
				t.Fatal(err)
			}
			last := f.created[len(f.created)-1]
			got, _ := json.Marshal(last["volumes"])
			want := "null"
			if tc.attached {
				want = `[{"mount_path":"/box-history","subpath":"k1","volume":"agent-box-history"}]`
			}
			if len(f.created) != tc.creates || string(got) != want {
				t.Errorf("%d creates, volumes %s", len(f.created), got)
			}
			if tc.creates == 2 && last["idempotency_key"] == f.created[0]["idempotency_key"] {
				t.Error("the second try reused the first's idempotency key")
			}
		})
	}
}

func TestDaytonaRate(t *testing.T) {
	_, d := newFakeDaytona(t)
	for _, name := range d.limits().Sizes {
		sz, ok := mode.LookupSize(name)
		perHour := d.rate(sz) * 3600
		if !ok || perHour < 0.05 || perHour > 1 {
			t.Errorf("%s: $%.3f an hour", name, perHour)
		}
	}
	sz, _ := mode.LookupSize("medium") // the cost text says about $0.27
	if perHour := d.rate(sz) * 3600; perHour < 0.26 || perHour > 0.28 {
		t.Errorf("medium: $%.3f an hour", perHour)
	}
}

func TestDaytonaImage(t *testing.T) {
	for _, tc := range []struct {
		name, had string
		builds    []string
		built     int
		err       string
	}{
		{"there", "ready", nil, 0, ""},
		{"missing", "", []string{"ready"}, 1, ""},
		{"failed before", "failed", []string{"ready"}, 1, ""},
		{"fails", "", []string{"failed"}, 1, "apt broke"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, d := newFakeDaytona(t)
			f.builds = tc.builds
			if tc.had != "" { // learn the name first
				f.builds = append([]string{tc.had}, tc.builds...)
				d.image(t.Context(), mode.Size{})
				for n := range f.images {
					if strings.HasPrefix(n, "agent-box-") {
						f.images[n] = tc.had
					}
				}
				f.built, f.builds = 0, tc.builds
			}
			got, err := d.image(t.Context(), mode.Size{})
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Errorf("%v", err)
				}
			} else if err != nil || !strings.HasPrefix(got, "id-agent-box-") {
				t.Errorf("%q, %v", got, err)
			}
			if f.built != tc.built {
				t.Errorf("built %d times", f.built)
			}
		})
	}
}

func TestDaytonaExec(t *testing.T) {
	frame := func(channel, s string) string {
		return `{"channel":"` + channel + `","data":"` + base64.StdEncoding.EncodeToString([]byte(s)) + `"}`
	}
	for _, tc := range []struct {
		name string
		proc []string
		out  string
		exit int
	}{
		{"in one answer", []string{`{"id":"p1","state":"terminal","exitCode":3,"logs":{"frames":[` + frame("stdout", "a") + `,` + frame("stderr", "no") + `,` + frame("stdout", "b\n") + `],"eof":true}}`}, "ab\n", 3},
		{"slow, in pages", []string{
			`{"id":"p1","state":"running","logs":{"frames":[` + frame("stdout", "early") + `],"eof":false,"nextCursor":"1"}}`,
			`{"id":"p1","state":"terminal","exitCode":0}`,
			`{"frames":[` + frame("stdout", "early") + `],"eof":false,"nextCursor":"1"}`,
			`{"frames":[` + frame("stdout", " late") + `],"eof":true}`,
		}, "early late", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, d := newFakeDaytona(t)
			f.proc = tc.proc
			out, exit, err := d.exec(t.Context(), daytonaRef, "true")
			if err != nil || string(out) != tc.out || exit != tc.exit {
				t.Errorf("%q, %d, %v", out, exit, err)
			}
		})
	}
}

func TestDaytonaGone(t *testing.T) {
	f, d := newFakeDaytona(t)
	if _, _, err := d.exec(t.Context(), daytonaRef, "true"); err == nil || errors.Is(err, errSandboxGone) || statusOf(err) != 0 {
		t.Errorf("only the proxy forgot it: %v", err)
	}
	f.fail["POST /toolbox/s1/processes"] = 502
	if _, _, err := d.exec(t.Context(), daytonaRef, "true"); statusOf(err) != 502 {
		t.Errorf("a proxy failure: %v", err)
	}
	f.gone = true
	if _, _, err := d.exec(t.Context(), daytonaRef, "true"); !errors.Is(err, errSandboxGone) {
		t.Errorf("a proxy failure on a deleted sandbox: %v", err)
	}
	f.gone = false
	if _, err := d.read(t.Context(), daytonaRef, "/nope"); statusOf(err) != 404 {
		t.Errorf("a missing file: %v", err)
	}
	f.fail["DELETE /sandboxes/s1"] = 404
	if err := d.kill(t.Context(), daytonaRef); err != nil {
		t.Errorf("kill: %v", err)
	}
	f.fail["PATCH /sandboxes/s1/lifecycle-policy"] = 409
	if err := d.extend(t.Context(), daytonaRef, time.Minute); !errors.Is(err, errSandboxGone) {
		t.Errorf("extend: %v", err)
	}
}

func TestDaytonaFilesAndList(t *testing.T) {
	_, d := newFakeDaytona(t)
	data := bytes.Repeat([]byte("0123456789"), 1000)
	r := bytes.NewReader(data)
	r.Seek(7, io.SeekStart) // it writes the whole file whatever was read before
	if err := d.write(t.Context(), daytonaRef, "/work/a b", r); err != nil {
		t.Fatal(err)
	}
	rc, err := d.read(t.Context(), daytonaRef, "/work/a b")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if got, _ := io.ReadAll(rc); !bytes.Equal(got, data) {
		t.Errorf("%d bytes", len(got))
	}
	list, err := d.list(t.Context())
	if err != nil || len(list) != 2 || list[0].Ref.ID != "s1" || list[0].Job != "r.1" || list[1].Ref.ID != "s3" {
		t.Errorf("%+v, %v", list, err)
	}
}

func daytonaSetupApp(t *testing.T, hosts string) (*App, *fakeDaytona, string, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	a, dir, out, errb := connTestApp(t, hosts, nil)
	f, _ := newFakeDaytona(t)
	f.builds = []string{"ready"}
	a.HTTP, a.StateDir = f.send, t.TempDir()
	return a, f, dir, out, errb
}

func TestSetupDaytona(t *testing.T) {
	a, f, dir, out, errb := daytonaSetupApp(t, twoPCs)
	setup := func(args ...string) int {
		out.Reset()
		errb.Reset()
		return run(context.Background(), a, append([]string{"setup", "daytona", "--token-in", "-"}, args...), strings.NewReader(daytonaTestKey+"\n"))
	}
	if code := setup("--cap", "10"); code != 0 {
		t.Fatalf("exit %d: %s", code, errb)
	}
	if strings.Contains(out.String()+errb.String(), daytonaTestKey) {
		t.Error("it printed the key")
	}
	for _, want := range []string{"$10.00 a month", "monthly budget", "image: id-agent-box-", "4 at once"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	tokenFile := filepath.Join(dir, "daytona-token.json")
	assertMode0600(t, tokenFile)
	if h, err := loadCloudHeaders(tokenFile); err != nil || h["Authorization"] != "Bearer "+daytonaTestKey {
		t.Errorf("token file: %v", err)
	}
	top, hosts := readHostsJSON(t, dir)
	h := hosts[len(hosts)-1]
	if top["comment"] != "stays" || len(hosts) != 3 || h["name"] != "daytona" || h["kind"] != "daytona" || h["mode"] != "sandbox" || h["priority"] != -2.0 || h["endpoint"] != daytonaEndpoint {
		t.Errorf("%v", hosts)
	}
	if f.built != 1 {
		t.Errorf("built %d images", f.built)
	}

	// Again, with one setting: the others stay, and so does a pause.
	if code := run(context.Background(), a, []string{"cloud", "pause", "--host", "daytona"}, nil); code != 0 {
		t.Fatalf("pause: %s", errb)
	}
	if code := setup("--max-concurrent", "2"); code != 0 || !strings.Contains(out.String(), "budget: $10.00 a month, 2 at once") {
		t.Fatalf("exit %d: %s%s", code, out, errb)
	}
	hs, err := a.configuredHosts()
	if err != nil {
		t.Fatal(err)
	}
	ch, err := a.newCloudHost(hs[2])
	if err != nil {
		t.Fatal(err)
	}
	var p cloudProbeResponse
	if err := ch.doJSON(t.Context(), http.MethodGet, "/v1/probe", nil, &p); err != nil || !p.Paused || p.MaxConcurrent != 2 || p.Budget.CapUSD != 10 {
		t.Errorf("%+v, %v", p, err)
	}
	if code := setup("--name", "other"); code != 1 || !strings.Contains(errb.String(), "--name daytona") {
		t.Errorf("a second one: %d %s", code, errb)
	}

	out.Reset()
	if code := run(context.Background(), a, []string{"hosts", "set", "daytona", "--mode", "function"}, nil); code != 1 {
		t.Errorf("function mode was taken: %s", out)
	}
	if code := run(context.Background(), a, []string{"hosts", "remove", "daytona"}, nil); code != 0 || !strings.Contains(out.String(), "still in your Daytona account") || strings.Contains(out.String(), "Modal") {
		t.Errorf("remove: %s%s", out, errb)
	}
	if _, err := os.Stat(tokenFile); !os.IsNotExist(err) {
		t.Errorf("the token file is still there: %v", err)
	}
}

func TestSetupDaytonaStopsEarly(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		key  string
		fail map[string]int
		code int
		want string
	}{
		{"refused key", nil, daytonaTestKey, map[string]int{"GET /sandboxes/search": 401}, 1, "refused the key (401)"},
		{"no build permission", nil, daytonaTestKey, map[string]int{"POST /images": 403}, 1, "build box's image: Daytona: no can do"},
		{"no key", nil, " \n", nil, 1, "the key is empty"},
		{"two lines", nil, "a\nb\n", nil, 1, "on one line"},
		{"too long", []string{"--max-timeout", "25h"}, daytonaTestKey, nil, 1, "maxTimeoutSec"},
		{"dry run", []string{"--dry-run"}, daytonaTestKey, map[string]int{"GET /sandboxes/search": 500}, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, f, dir, out, errb := daytonaSetupApp(t, twoPCs)
			f.fail = tc.fail
			code := run(context.Background(), a, append([]string{"setup", "daytona", "--token-in", "-"}, tc.args...), strings.NewReader(tc.key))
			if code != tc.code || !strings.Contains(errb.String(), tc.want) {
				t.Errorf("exit %d: %s%s", code, out, errb)
			}
			if _, hosts := readHostsJSON(t, dir); len(hosts) != 2 {
				t.Errorf("hosts.json changed: %v", hosts)
			}
			if _, err := os.Stat(filepath.Join(dir, "daytona-token.json")); !os.IsNotExist(err) {
				t.Error("it wrote a token file")
			}
		})
	}
}

func TestDaytonaFromTheConnectionsPage(t *testing.T) {
	a, _, dir, _, _ := daytonaSetupApp(t, twoPCs)
	arg, _ := json.Marshal(map[string]any{"kind": "daytona", "values": map[string]string{"name": "daytona", "cap": "7", "keep": "2m"}, "secrets": map[string]string{"api-key": daytonaTestKey}})
	got, err := a.connectionsCall(context.Background())("add", string(arg))
	if err != nil {
		t.Fatal(err)
	}
	if res := got.(connResult); !res.OK || strings.Contains(res.Log, daytonaTestKey) || !strings.Contains(res.Log, "$7.00 a month, 4 at once, runs up to 1h0m0s, sandboxes kept 2m0s") {
		t.Errorf("%+v", res)
	}
	if _, hosts := readHostsJSON(t, dir); len(hosts) != 3 {
		t.Errorf("%v", hosts)
	}
}

func TestSandboxHostsInHostsJSON(t *testing.T) {
	entry := func(name, rest string) string {
		return `{"name":"` + name + `","kind":"daytona","endpoint":"https://api.daytona.com","token_file":"t.json"` + rest + `}`
	}
	for _, tc := range []struct{ name, hosts, err string }{
		{"one", entry("d", ""), ""},
		{"function mode", entry("d", `,"mode":"function"`), `mode must be "sandbox"`},
		{"two", entry("d", "") + "," + entry("e", ""), `hosts "d" and "e" are the same host`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _, _ := connTestApp(t, `{"hosts":[`+tc.hosts+`]}`, nil)
			hosts, err := a.configuredHosts()
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Errorf("%v", err)
				}
			} else if err != nil || hosts[0].Mode != cloudModeSandbox || hosts[0].Priority != cloudPriority {
				t.Errorf("%+v, %v", hosts, err)
			}
		})
	}
}
