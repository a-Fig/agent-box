package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

func TestParseKeepFor(t *testing.T) {
	for s, want := range map[string]time.Duration{"7d": jobrun.KeptFor, "1d": 24 * time.Hour, "48h": 48 * time.Hour, "168h": jobrun.KeptFor, "1h30m": 90 * time.Minute} {
		if got, err := parseKeepFor(s); err != nil || got != want {
			t.Errorf("%q = %v, %v; want %v", s, got, err, want)
		}
	}
	for _, s := range []string{"", "8d", "169h", "0d", "0", "-1d", "-1h", "5s", "7", "week", "d", "99999999999d", "1.5d"} {
		if got, err := parseKeepFor(s); err == nil {
			t.Errorf("%q = %v, want an error", s, got)
		}
	}
}

// A run's own time, else keep_for in hosts.json, else 48 hours.
func TestRunKeepFor(t *testing.T) {
	keep := []string{"out"}
	check := func(o RunOpts, want time.Duration, wantErr string) {
		t.Helper()
		got, err := runKeepFor(o)
		if got != want || (err == nil) != (wantErr == "") || err != nil && !strings.Contains(err.Error(), wantErr) {
			t.Errorf("runKeepFor(%+v) = %v, %v; want %v, %q", o, got, err, want, wantErr)
		}
	}
	p := hostsTestPath(t)
	check(RunOpts{Keep: keep}, 48*time.Hour, "")
	check(RunOpts{}, 0, "")
	check(RunOpts{KeepFor: time.Hour}, 0, "needs a path")

	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, p, `{"hosts":[],"keep_for":"3d"}`)
	check(RunOpts{Keep: keep}, 72*time.Hour, "")
	check(RunOpts{Keep: keep, KeepFor: time.Hour}, time.Hour, "")
	write(t, p, `{"hosts":[]}`)
	check(RunOpts{Keep: keep}, 48*time.Hour, "")
	write(t, p, `{"keep_for":"30d"}`)
	check(RunOpts{Keep: keep}, 0, "keep_for in "+p)
	check(RunOpts{}, 0, "") // a run that keeps nothing isn't stopped by it
}

// keptController answers as the fleet controller does for kept files.
type keptController struct {
	has     bool // it has a bucket
	refuse  bool
	away    bool              // it answers nothing
	asked   []string          // the jobs an address was asked for, and for how long
	archive map[string][]byte // by job
}

func (k *keptController) do(next func(*http.Request) (*http.Response, error)) func(*http.Request) (*http.Response, error) {
	return func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "ctrl.test" {
			return next(req)
		}
		if k.away {
			return nil, errors.New("connection refused")
		}
		rec := httptest.NewRecorder()
		job, kept := strings.CutPrefix(req.URL.Path, "/v1/kept/")
		switch {
		case req.URL.Path == "/v1/fleet":
			json.NewEncoder(rec).Encode(controller.Fleet{KeptFiles: k.has})
		case req.URL.Path == "/v1/cloud/pause":
			io.WriteString(rec, `{"paused":false}`)
		case kept && req.Method == http.MethodPost && k.refuse:
			rec.WriteHeader(500)
		case kept && req.Method == http.MethodPost:
			var b controller.KeptRequest
			json.NewDecoder(req.Body).Decode(&b)
			k.asked = append(k.asked, job+" "+(time.Duration(b.KeepSec)*time.Second).String())
			json.NewEncoder(rec).Encode(controller.KeptUpload{Path: "/v1/kept/" + job + "?sig=abc"})
		case kept && k.archive[job] != nil:
			rec.Header().Set(dash.KeptUntilHeader, "2026-11-29T15:04:05Z")
			rec.Write(k.archive[job])
		default:
			rec.WriteHeader(404)
		}
		return rec.Result(), nil
	}
}

// addController names the controller beside the test's hosts.json.
func addController(t *testing.T) {
	t.Helper()
	dir, err := agentBoxConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	writeControllerConfigInDir(t, dir, "https://ctrl.test", "client-secret")
}

func keepCloudApp(t *testing.T, k *keptController, cloudMode string) (*App, *fakeRunnerV1, *bytes.Buffer, string) {
	t.Helper()
	srv := newFakeRunnerV1(t)
	host := fleetHost{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: srv.writeTokenFile(t, t.TempDir(), "modal.json"), Mode: cloudMode}
	a, _, errOut, dir := cloudDispatchTestApp(t, newFakeFleet(t), []fleetHost{host}, nil)
	a.HTTP = k.do(srv.doHTTP)
	return a, srv, errOut, dir
}

// A run that keeps files goes to a cloud host when the controller keeps them, with an address to
// upload them to and time to do it (#855).
func TestKeepRunsOnACloudHost(t *testing.T) {
	k := &keptController{has: true}
	a, srv, _, dir := keepCloudApp(t, k, "function")
	addController(t)
	r, err := a.Run(context.Background(), RunOpts{Dir: dir, Cmd: []string{"make report"}, Keep: []string{"out"}, Timeout: 10 * time.Minute, Reason: testReason})
	if err != nil || r.State != stateDone {
		t.Fatalf("run = %+v, %v", r, err)
	}
	if len(k.asked) != 1 || !strings.HasSuffix(k.asked[0], " 48h0m0s") {
		t.Errorf("asked %q", k.asked)
	}
	spec := srv.jobs[srv.jobOrder[0]].spec
	if spec.TimeoutSec != 14*60 || !strings.Contains(spec.Cmd[0], "https://ctrl.test/v1/kept/"+spec.ID+"?sig=abc") {
		t.Errorf("spec: %d s, %q", spec.TimeoutSec, spec.Cmd)
	}
	// The runner's longest run is the most a job gets, and without a timeout it stays the runner's.
	for timeout, want := range map[time.Duration]int{time.Duration(srv.maxTimeoutSec-60) * time.Second: srv.maxTimeoutSec, 0: 0} {
		a.Rand = func() string { return map[bool]string{true: "c3d4", false: "e5f6"}[timeout == 0] }
		if _, err := a.Run(context.Background(), RunOpts{Dir: dir, Cmd: []string{"true"}, Keep: []string{"out"}, KeepFor: jobrun.KeptFor, Timeout: timeout, Reason: testReason}); err != nil {
			t.Fatal(err)
		}
		if got := srv.jobs[srv.jobOrder[0]].spec.TimeoutSec; got != want {
			t.Errorf("timeout %v sent as %d s, want %d", timeout, got, want)
		}
	}
	if last := k.asked[len(k.asked)-1]; !strings.HasSuffix(last, " 168h0m0s") {
		t.Errorf("asked %q", last)
	}
}

// Without a controller that keeps cloud files nothing starts there, and the refusal says what would.
func TestKeepNeedsAControllerForCloud(t *testing.T) {
	o := RunOpts{Cmd: []string{"true"}, Keep: []string{"out"}, Reason: testReason}
	for name, tc := range map[string]struct {
		k      *keptController
		config bool
		want   string
		code   int
	}{
		"no controller": {&keptController{}, false, "box setup cloudflare", 2},
		"no bucket":     {&keptController{}, true, "--redeploy", 2},
		"away":          {&keptController{away: true}, true, "connection refused", exitPaused},
	} {
		a, srv, _, dir := keepCloudApp(t, tc.k, "function")
		if tc.config {
			addController(t)
		}
		o.Dir = dir
		if r, err := a.Run(context.Background(), o); err == nil || !strings.Contains(err.Error(), tc.want) || r.Code != tc.code || srv.startHits != 0 {
			t.Errorf("%s: %+v, %v, %d starts", name, r, err, srv.startHits)
		}
	}
	// One that has a bucket and can't give an address: nothing starts, and the run says so.
	k := &keptController{has: true, refuse: true}
	a, srv, errOut, dir := keepCloudApp(t, k, "function")
	addController(t)
	o.Dir = dir
	if r, err := a.Run(context.Background(), o); err != nil || r.State != statePaused || srv.startHits != 0 || !strings.Contains(errOut.String(), "nowhere to keep this run's files") {
		t.Errorf("no address: %+v, %v, %d starts, %s", r, err, srv.startHits, errOut)
	}
}

func TestApplyListKeepsCloudHostsOnlyWithABucket(t *testing.T) {
	both := func() []fleetHost { return []fleetHost{{Name: "pc"}, {Name: "modal", Kind: "modal"}} }
	keep := RunOpts{Keep: []string{"out"}}
	for name, tc := range map[string]struct {
		o    RunOpts
		list fleetOrder
		want int
	}{
		"no keep":   {RunOpts{}, fleetOrder{}, 2},
		"no bucket": {keep, fleetOrder{}, 1},
		"bucket":    {keep, fleetOrder{KeptFiles: true}, 2},
	} {
		if got, err := tc.o.applyList(tc.list, both()); err != nil || len(got) != tc.want || got[0].Name != "pc" {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
	if _, err := keep.applyList(fleetOrder{unread: true, unreadWhy: errors.New("bad token")}, []fleetHost{{Kind: "modal"}}); err == nil || !strings.Contains(err.Error(), "can't be read, so nothing started: bad token") {
		t.Errorf("controller away: %v", err)
	}
}

// box pull gets a cloud job's kept files from the controller, in either mode.
func TestCloudPullFallsBackToKeptFiles(t *testing.T) {
	for _, cloudMode := range []string{"function", "sandbox"} {
		k := &keptController{has: true, archive: map[string][]byte{}}
		a, srv, errOut, dir := keepCloudApp(t, k, cloudMode)
		addController(t)
		r, err := a.Run(context.Background(), RunOpts{Dir: dir, Cmd: []string{"make report"}, Keep: []string{"out"}, Reason: testReason})
		if err != nil {
			t.Fatal(err)
		}
		local := t.TempDir()
		if _, err := a.Pull(context.Background(), r.Job, "out/report.txt", local); err == nil {
			t.Fatalf("%s: pulled what nobody kept", cloudMode)
		}
		k.archive[srv.jobOrder[0]] = keptArchive(t, map[string]string{"out/report.txt": "report\n"}, "out")
		dest, err := a.Pull(context.Background(), r.Job, "out/report.txt", local)
		if err != nil {
			t.Fatalf("%s: %v", cloudMode, err)
		}
		if b, _ := os.ReadFile(dest); string(b) != "report\n" {
			t.Errorf("%s: pulled %q", cloudMode, b)
		}
		if !strings.Contains(errOut.String(), "came from the copy the fleet controller kept of the job's files, kept until 2026-11-29 15:04 UTC") {
			t.Errorf("%s: said %s", cloudMode, errOut)
		}
		if _, err := a.Pull(context.Background(), r.Job, "other.txt", local); err == nil || !strings.Contains(err.Error(), "holds only out") {
			t.Errorf("%s: a path not kept: %v", cloudMode, err)
		}
	}
}

// A pull that couldn't ask the controller says so, not that the files are gone.
func TestCloudPullSaysWhyThereIsNoKeptCopy(t *testing.T) {
	k := &keptController{has: true}
	a, _, _, dir := keepCloudApp(t, k, "function")
	r, err := a.Run(context.Background(), RunOpts{Dir: dir, Cmd: []string{"true"}, Reason: testReason})
	if err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		if _, err := a.Pull(context.Background(), r.Job, "out", t.TempDir()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want %q", err, want)
		}
	}
	check("fleet controller, if it has one")
	addController(t)
	check("has none of this job's")
	k.away = true
	check("can't be read")
	cfg, err := agentBoxConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(cfg, "controller.json"), "{")
	check("can't be asked")
}

// The command a cloud job that keeps files gets, run as the Modal runner runs it: the archive goes
// up whatever the command came to, and the exit code stays the command's.
func TestCloudCommandUploadsKeptFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the runner is Linux")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not found")
	}
	for name, tc := range map[string]struct {
		cmd     string
		timeout time.Duration
		status  []int // the controller's answers
		code    int
		log     []string
		files   string // what the archive holds, "" for no upload
	}{
		"passes":        {cmd: "mkdir out; echo hi > out/a; echo ran", status: []int{201}, log: []string{"ran", "nothing at gone to keep", "box: kept out (1KiB): box_pull gets them by job ID until 20"}, files: "out/a"},
		"fails":         {cmd: "mkdir out; echo hi > out/a; exit 3", status: []int{201}, code: 3, log: []string{"box: kept out"}, files: "out/a"},
		"bad syntax":    {cmd: "mkdir out; echo hi > out/a\necho 'oops", status: []int{201}, code: 2, log: []string{"box: kept out"}, files: "out/a"},
		"pipefail":      {cmd: "false | true", code: 1, log: []string{"nothing at out to keep"}},
		"moves away":    {cmd: "mkdir out; echo hi > out/a; cd /", status: []int{201}, log: []string{"box: kept out"}, files: "out/a"},
		"times out":     {cmd: "mkdir out; echo hi > out/a; sleep 30", timeout: time.Second, status: []int{201}, code: 124, log: []string{"[box] timed out after 1s", "box: kept out"}, files: "out/a"},
		"lost answer":   {cmd: "mkdir out; echo hi > out/a", status: []int{503, 409}, log: []string{"box: kept out"}, files: "out/a"},
		"upload fails":  {cmd: "mkdir out; echo hi > out/a; exit 4", status: []int{403}, code: 4, log: []string{"couldn't be uploaded (HTTP 403), so none were kept"}, files: "out/a"},
		"quoted 'args'": {cmd: `mkdir out; echo "it's" > out/a; cat out/a`, status: []int{201}, log: []string{"it's"}, files: "out/a"},
	} {
		t.Run(name, func(t *testing.T) {
			var got []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPut || r.URL.RawQuery != "exp=1&sig=a" || r.ContentLength <= 0 {
					t.Errorf("%s %s, %d bytes", r.Method, r.URL, r.ContentLength)
				}
				b, _ := io.ReadAll(r.Body)
				list := exec.Command("tar", "-tz")
				list.Stdin = bytes.NewReader(b)
				names, err := list.Output()
				if err != nil {
					t.Error(err)
				}
				got = append(got, string(names))
				w.WriteHeader(tc.status[min(len(got), len(tc.status))-1])
				io.WriteString(w, "the controller's answer")
			}))
			defer srv.Close()
			dir := filepath.Join(t.TempDir(), "work", "lantern")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			o := RunOpts{Cmd: []string{tc.cmd}, Keep: []string{"out", "gone"}, KeepFor: jobrun.KeepDefault, Timeout: tc.timeout}
			c := exec.Command("bash", "-c", "set -o pipefail; "+cloudCommand(o, srv.URL+"/v1/kept/j?exp=1&sig=a")[0])
			c.Dir = dir
			out, _ := c.CombinedOutput()
			if c.ProcessState.ExitCode() != tc.code {
				t.Errorf("exit %d, want %d", c.ProcessState.ExitCode(), tc.code)
			}
			for _, want := range tc.log {
				if !strings.Contains(string(out), want) {
					t.Errorf("log lacks %q", want)
				}
			}
			if strings.Contains(string(out), "sig=a") || strings.Contains(string(out), "controller's answer") {
				t.Error("the log shows the address or the answer")
			}
			if len(got) != len(tc.status) || tc.files != "" && !strings.Contains(got[0], tc.files) {
				t.Errorf("uploads %q", got)
			}
			if t.Failed() {
				t.Logf("log:\n%s", out)
			}
		})
	}
}

// The .meta tells boxd how long to keep the files, and the log says it.
func TestRunInfoCarriesKeepFor(t *testing.T) {
	a := newApp()
	a.R = newFakeFleet(t)
	sz, _ := lookupSize("")
	if m := a.runInfo(context.Background(), repo{}, RunOpts{Keep: []string{"out"}, KeepFor: jobrun.KeepDefault}, sz); m.KeepSec != 172800 {
		t.Errorf("keepSec = %d", m.KeepSec)
	}
	if b, _ := json.Marshal(a.runInfo(context.Background(), repo{}, RunOpts{}, mode.Size{})); strings.Contains(string(b), "keepSec") {
		t.Errorf("a run that keeps nothing says %s", b)
	}
}
