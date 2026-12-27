package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/controller"
	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

// What a passing go test leaves for a job's reportCmd to print, and its digest.
var (
	passReport = packReport("#box-digest go\n" + `{"Action":"box-count","Package":"p","Pass":1}` + "\n")
	passDigest = "PASS: 1 tests passed (go test)\n"
)

// packReport packs a report as cloudReportCmd does.
func packReport(s string) string {
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	z.Write([]byte(s))
	z.Close()
	return base64.StdEncoding.EncodeToString(b.Bytes())
}

type fakeCloudJob struct {
	spec     cloudJobSpec
	bundle   []byte
	job      cloudJob
	log      []byte
	doneAt   time.Time
	fileGone bool
	fileTar  []byte
}

type fakeRunnerV1 struct {
	t   *testing.T
	srv *httptest.Server

	mu            sync.Mutex
	wantHeaders   map[string]string
	sizes         []string
	maxConcurrent int
	paused        bool
	maxTimeoutSec int
	budget        cloudBudget
	mode          string
	keepSec       int
	spentAdjust   *dash.SpentAdjust
	configPuts    []map[string]any
	jobs          map[string]*fakeCloudJob
	jobOrder      []string

	probeHits    int
	startHits    int
	startStatus  int
	startErrCode string
	startErrMsg  string
	startNetErr  error
	jobDelay     time.Duration
	jobState     string // the state a started job is left in, instead of its own
	startLost    int    // answer this after starting the job, as a lost reply does
	noHold       bool   // answer a read of a job at once, whatever its wait
	noTail       bool   // leave a job's tail out, so its output comes only from the log
	failJobGets  []int  // answer these to the next reads of a job, before any that works
	failLogGets  []int  // the same for its log
	// history is the commits POST /v1/history says the runner has of the repo with the key asked
	// about; nil is a runner from before #876, which has no such endpoint.
	history map[string][]string
}

func newFakeRunnerV1(t *testing.T) *fakeRunnerV1 {
	t.Helper()
	f := &fakeRunnerV1{
		t:             t,
		wantHeaders:   map[string]string{"X-Runner-Key": "test-key", "X-Runner-Secret": "test-secret"},
		sizes:         []string{"small", "medium", "large", "gpu"},
		maxConcurrent: 4,
		maxTimeoutSec: 3600,
		mode:          "function",
		budget: cloudBudget{
			Month:      "2026-11",
			SpentUSD:   3.12,
			RunningUSD: 0.04,
			CapUSD:     25,
			CreditUSD:  30,
			WarnAt:     0.75,
		},
		jobs: make(map[string]*fakeCloudJob),
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeRunnerV1) endpoint() string {
	return f.srv.URL
}

func (f *fakeRunnerV1) writeTokenFile(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(cloudTokenFile{Headers: f.wantHeaders})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func (f *fakeRunnerV1) doHTTP(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	if req.Method == http.MethodPost && req.URL.Path == "/v1/jobs" && f.startNetErr != nil {
		err := f.startNetErr
		f.startHits++
		f.mu.Unlock()
		return nil, err
	}
	f.mu.Unlock()
	return http.DefaultClient.Do(req)
}

func (f *fakeRunnerV1) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeRunnerV1) writeError(w http.ResponseWriter, status int, code, msg string) {
	f.writeJSON(w, status, cloudErrorEnvelope{Error: code, Message: msg})
}

func (f *fakeRunnerV1) runningCountLocked() int {
	n := 0
	for _, j := range f.jobs {
		if j.job.State == "queued" || j.job.State == "running" {
			n++
		}
	}
	return n
}

func (f *fakeRunnerV1) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	for k, want := range f.wantHeaders {
		if r.Header.Get(k) != want {
			f.mu.Unlock()
			f.writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid auth headers")
			return
		}
	}
	f.mu.Unlock()

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/probe":
		f.mu.Lock()
		f.probeHits++
		running := f.runningCountLocked()
		resp := struct {
			Protocol      int               `json:"protocol"`
			Sizes         []string          `json:"sizes"`
			Running       int               `json:"running"`
			MaxConcurrent int               `json:"maxConcurrent"`
			Paused        bool              `json:"paused"`
			MaxTimeoutSec int               `json:"maxTimeoutSec"`
			KeepSec       int               `json:"keepSec"`
			SpentAdjust   *dash.SpentAdjust `json:"spentAdjust,omitempty"`
			Budget        *cloudBudget      `json:"budget"`
		}{
			Protocol:      1,
			Sizes:         slices.Clone(f.sizes),
			Running:       running,
			MaxConcurrent: f.maxConcurrent,
			Paused:        f.paused,
			MaxTimeoutSec: f.maxTimeoutSec,
			KeepSec:       f.keepSec,
			SpentAdjust:   f.spentAdjust,
			Budget:        &f.budget,
		}
		f.mu.Unlock()
		f.writeJSON(w, http.StatusOK, resp)

	case r.Method == http.MethodPost && r.URL.Path == "/v1/history" && f.history != nil:
		var ask struct {
			Key     string   `json:"key"`
			Commits []string `json:"commits"`
		}
		if err := json.NewDecoder(r.Body).Decode(&ask); err != nil || ask.Key == "" || len(ask.Commits) == 0 {
			f.writeError(w, http.StatusBadRequest, "invalid", "no key or commits")
			return
		}
		have := []string{}
		for _, c := range ask.Commits {
			if slices.Contains(f.history[ask.Key], c) {
				have = append(have, c)
			}
		}
		f.writeJSON(w, http.StatusOK, map[string]any{"have": have})

	case r.Method == http.MethodPost && r.URL.Path == "/v1/jobs":
		mr, err := r.MultipartReader()
		if err != nil {
			f.writeError(w, http.StatusBadRequest, "invalid", "expected multipart/form-data")
			return
		}
		var spec cloudJobSpec
		var gotSpec bool
		var bundle []byte
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				f.writeError(w, http.StatusBadRequest, "invalid", err.Error())
				return
			}
			switch part.FormName() {
			case "spec":
				if err := json.NewDecoder(part).Decode(&spec); err != nil {
					f.writeError(w, http.StatusBadRequest, "invalid", "bad spec JSON: "+err.Error())
					return
				}
				gotSpec = true
			case "bundle":
				bundle, err = io.ReadAll(part)
				if err != nil {
					f.writeError(w, http.StatusBadRequest, "invalid", err.Error())
					return
				}
			default:
				_, _ = io.Copy(io.Discard, part)
			}
		}

		f.mu.Lock()
		f.startHits++
		if f.startStatus != 0 {
			status, code, msg := f.startStatus, f.startErrCode, f.startErrMsg
			f.mu.Unlock()
			f.writeError(w, status, code, msg)
			return
		}
		if !gotSpec || !validJob.MatchString(spec.ID) || len(bundle) == 0 {
			f.mu.Unlock()
			f.writeError(w, http.StatusBadRequest, "invalid", "missing spec, valid id, or bundle")
			return
		}
		if f.maxTimeoutSec > 0 && spec.TimeoutSec > f.maxTimeoutSec {
			f.mu.Unlock()
			f.writeError(w, http.StatusBadRequest, "timeout_cap", "timeoutSec exceeds maxTimeoutSec")
			return
		}
		if existing, ok := f.jobs[spec.ID]; ok {
			j := existing.job
			f.mu.Unlock()
			f.writeJSON(w, http.StatusOK, j)
			return
		}
		if f.paused {
			f.mu.Unlock()
			f.writeError(w, http.StatusLocked, "paused", "Runner is paused; not accepting new jobs.")
			return
		}
		if f.budget.CapUSD >= 0 && f.budget.SpentUSD+f.budget.RunningUSD >= f.budget.CapUSD {
			msg := fmt.Sprintf("Monthly spend cap ($%.2f) reached.", f.budget.CapUSD)
			f.mu.Unlock()
			f.writeError(w, http.StatusPaymentRequired, "budget", msg)
			return
		}
		if f.runningCountLocked() >= f.maxConcurrent {
			msg := fmt.Sprintf("Runner is at maxConcurrent (%d/%d).", f.maxConcurrent, f.maxConcurrent)
			f.mu.Unlock()
			f.writeError(w, http.StatusConflict, "busy", msg)
			return
		}

		now := time.Now().UTC()
		var doneAt time.Time
		if f.jobDelay > 0 {
			doneAt = now.Add(f.jobDelay)
		}
		logBytes := []byte("cloud-ok: " + spec.ID + "\n")
		zero := 0
		fj := &fakeCloudJob{
			spec:   spec,
			bundle: bundle,
			log:    logBytes,
			doneAt: doneAt,
			job: cloudJob{
				ID:        spec.ID,
				State:     "running",
				Attempt:   1,
				StartedAt: &now,
				LogBytes:  int64(len(logBytes)),
				Tail:      string(logBytes),
				Mode:      f.mode,
				Cost:      &cloudJobCost{USD: 0.012, CPUSec: 4.0},
				Budget:    &f.budget,
			},
		}
		if f.jobDelay == 0 {
			ended := now
			fj.job.State = "done"
			fj.job.Exit = &zero
			fj.job.EndedAt = &ended
		}
		if f.noTail {
			fj.job.Tail = ""
		}
		if f.jobState != "" {
			fj.job.State = f.jobState
		}
		f.jobs[spec.ID] = fj
		f.jobOrder = append([]string{spec.ID}, f.jobOrder...)
		lost := f.startLost
		f.mu.Unlock()

		if lost != 0 {
			w.WriteHeader(lost)
			return
		}
		f.writeJSON(w, http.StatusCreated, map[string]string{"id": spec.ID, "state": "queued"})

	case r.Method == http.MethodGet && r.URL.Path == "/v1/jobs":
		limit := 20
		if raw := r.URL.Query().Get("limit"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				limit = n
			}
		}
		f.mu.Lock()
		jobs := make([]cloudJob, 0, min(limit, len(f.jobOrder)))
		for _, id := range f.jobOrder {
			if len(jobs) >= limit {
				break
			}
			jobs = append(jobs, f.jobs[id].job)
		}
		f.mu.Unlock()
		f.writeJSON(w, http.StatusOK, cloudJobList{Jobs: jobs})

	case r.Method == http.MethodPost && r.URL.Path == "/v1/pause":
		var req cloudPauseState
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			f.writeError(w, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		f.mu.Lock()
		f.paused = req.Paused
		f.mu.Unlock()
		f.writeJSON(w, http.StatusOK, cloudPauseState{Paused: req.Paused})

	case r.Method == http.MethodPut && r.URL.Path == "/v1/config":
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			f.writeError(w, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		f.mu.Lock()
		f.configPuts = append(f.configPuts, req)
		if v, ok := req["capUSD"].(float64); ok {
			f.budget.CapUSD = v
		}
		if v, ok := req["maxConcurrent"].(float64); ok {
			f.maxConcurrent = int(v)
		}
		if v, ok := req["maxTimeoutSec"].(float64); ok {
			f.maxTimeoutSec = int(v)
		}
		if v, ok := req["keepSec"].(float64); ok {
			f.keepSec = int(v)
		}
		if v, ok := req["spentAdjust"].(map[string]any); ok {
			next := dash.SpentAdjust{Month: v["month"].(string), USD: v["usd"].(float64)}
			f.budget.SpentUSD += next.USD - f.spentAdjust.USD
			f.spentAdjust = &next
		}
		if v, ok := req["mode"].(string); ok {
			f.mode = v
		}
		resp := map[string]any{"capUSD": f.budget.CapUSD, "maxConcurrent": f.maxConcurrent, "maxTimeoutSec": f.maxTimeoutSec, "keepSec": f.keepSec, "mode": f.mode}
		f.mu.Unlock()
		f.writeJSON(w, http.StatusOK, resp)

	case r.Method == http.MethodPost && r.URL.Path == "/v1/stop":
		f.mu.Lock()
		stopped := 0
		code := 137
		now := time.Now().UTC()
		for _, fj := range f.jobs {
			if fj.job.State == "queued" || fj.job.State == "running" {
				fj.job.State = "cancelled"
				fj.job.Exit = &code
				fj.job.EndedAt = &now
				stopped++
			}
		}
		f.mu.Unlock()
		f.writeJSON(w, http.StatusOK, cloudStopResponse{Stopped: stopped})

	case strings.HasPrefix(r.URL.Path, "/v1/jobs/"):
		rest := strings.TrimPrefix(r.URL.Path, "/v1/jobs/")
		id, tail, hasTail := strings.Cut(rest, "/")
		if r.Method == http.MethodGet {
			fails := &f.failJobGets
			if tail == "log" {
				fails = &f.failLogGets
			}
			f.mu.Lock()
			status := 0
			if len(*fails) > 0 {
				status, *fails = (*fails)[0], (*fails)[1:]
			}
			f.mu.Unlock()
			if status != 0 {
				w.WriteHeader(status)
				return
			}
		}
		if !hasTail && r.Method == http.MethodGet {
			waitSec, _ := strconv.Atoi(r.URL.Query().Get("wait"))
			if f.noHold {
				waitSec = 0
			}
			deadline := time.Now().Add(time.Duration(min(waitSec, 25)) * time.Second)
			for {
				f.mu.Lock()
				fj, ok := f.jobs[id]
				if !ok {
					f.mu.Unlock()
					f.writeError(w, http.StatusNotFound, "not_found", "unknown job "+id)
					return
				}
				if (fj.job.State == "running" || fj.job.State == "queued") && !fj.doneAt.IsZero() && !time.Now().Before(fj.doneAt) {
					zero := 0
					now := time.Now().UTC()
					fj.job.State = "done"
					fj.job.Exit = &zero
					fj.job.EndedAt = &now
				}
				j := fj.job
				f.mu.Unlock()
				if waitSec <= 0 || (j.State != "queued" && j.State != "running") || !time.Now().Before(deadline) {
					f.writeJSON(w, http.StatusOK, j)
					return
				}
				select {
				case <-r.Context().Done():
					return
				case <-time.After(10 * time.Millisecond):
				}
			}
		}
		if tail == "log" && r.Method == http.MethodGet {
			offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
			limit, _ := strconv.ParseInt(r.URL.Query().Get("limit"), 10, 64)
			if limit <= 0 || limit > dash.MaxLogChunk {
				limit = dash.MaxLogChunk
			}
			f.mu.Lock()
			fj, ok := f.jobs[id]
			if !ok {
				f.mu.Unlock()
				f.writeError(w, http.StatusNotFound, "not_found", "unknown job "+id)
				return
			}
			raw := slices.Clone(fj.log)
			stopped := fj.job.State != "queued" && fj.job.State != "running"
			f.mu.Unlock()

			total := int64(len(raw))
			if offset < 0 {
				offset = 0
			}
			if offset > total {
				offset = total
			}
			end := min(total, offset+limit)
			slice := raw[offset:end]
			chunk := dash.LogChunk{
				Offset:   end,
				Data:     strings.ToValidUTF8(string(slice), ""),
				EOF:      end >= total,
				Stopped:  stopped,
				LogBytes: total,
			}
			if chunk.Data != string(slice) {
				chunk.DataBase64 = base64.StdEncoding.EncodeToString(slice)
			}
			f.writeJSON(w, http.StatusOK, chunk)
			return
		}
		if tail == "cancel" && r.Method == http.MethodPost {
			f.mu.Lock()
			fj, ok := f.jobs[id]
			if !ok {
				f.mu.Unlock()
				f.writeError(w, http.StatusNotFound, "not_found", "unknown job "+id)
				return
			}
			cancelled := fj.job.State == "queued" || fj.job.State == "running"
			code := 137
			if fj.job.Exit != nil {
				code = *fj.job.Exit
			}
			if cancelled {
				now := time.Now().UTC()
				fj.job.State = "cancelled"
				fj.job.Exit = &code
				fj.job.EndedAt = &now
			}
			f.mu.Unlock()
			f.writeJSON(w, http.StatusOK, cloudCancelResponse{Cancelled: cancelled, Exit: code})
			return
		}
		if tail == "file" && r.Method == http.MethodGet {
			f.mu.Lock()
			fj, ok := f.jobs[id]
			if !ok {
				f.mu.Unlock()
				f.writeError(w, http.StatusNotFound, "not_found", "unknown job "+id)
				return
			}
			if fj.fileGone || f.mode == "function" {
				f.mu.Unlock()
				f.writeError(w, http.StatusConflict, "gone", "Sandbox is no longer kept; files are unavailable.")
				return
			}
			tarData := slices.Clone(fj.fileTar)
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/x-tar")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(tarData)
			return
		}
		http.NotFound(w, r)

	default:
		http.NotFound(w, r)
	}
}

func readRunnerFixture(t *testing.T, name string) []byte {
	t.Helper()
	path := filepath.Join("..", "..", "docs", "protocol", "runner-v1", name)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return raw
}

func TestRunnerV1GoldenFixturesDecode(t *testing.T) {
	var probe cloudProbeResponse
	if err := json.Unmarshal(readRunnerFixture(t, "probe.json"), &probe); err != nil || probe.Protocol != 1 || len(probe.Sizes) != 5 {
		t.Fatalf("probe.json decode = %+v, %v", probe, err)
	}
	var spec cloudJobSpec
	if err := json.Unmarshal(readRunnerFixture(t, "job-spec.json"), &spec); err != nil || spec.ID != "lantern.20261127-150405-a1b2" || !spec.Source.Valid() {
		t.Fatalf("job-spec.json decode = %+v, %v", spec, err)
	}
	var queued cloudJob
	if err := json.Unmarshal(readRunnerFixture(t, "job-queued.json"), &queued); err != nil || queued.State != "queued" {
		t.Fatalf("job-queued.json decode = %+v, %v", queued, err)
	}
	var done cloudJob
	if err := json.Unmarshal(readRunnerFixture(t, "job-done.json"), &done); err != nil || done.State != "done" || done.Exit == nil || *done.Exit != 0 || done.Cost == nil {
		t.Fatalf("job-done.json decode = %+v, %v", done, err)
	}
	var list cloudJobList
	if err := json.Unmarshal(readRunnerFixture(t, "job-list.json"), &list); err != nil || len(list.Jobs) != 2 {
		t.Fatalf("job-list.json decode = %+v, %v", list, err)
	}
	var chunk dash.LogChunk
	if err := json.Unmarshal(readRunnerFixture(t, "log-chunk.json"), &chunk); err != nil || !chunk.EOF || !chunk.Stopped || chunk.LogBytes != 1842 {
		t.Fatalf("log-chunk.json decode = %+v, %v", chunk, err)
	}
	var cancel cloudCancelResponse
	if err := json.Unmarshal(readRunnerFixture(t, "cancel.json"), &cancel); err != nil || !cancel.Cancelled || cancel.Exit != 137 {
		t.Fatalf("cancel.json decode = %+v, %v", cancel, err)
	}
	var pause cloudPauseState
	if err := json.Unmarshal(readRunnerFixture(t, "pause.json"), &pause); err != nil || !pause.Paused {
		t.Fatalf("pause.json decode = %+v, %v", pause, err)
	}
	var stop cloudStopResponse
	if err := json.Unmarshal(readRunnerFixture(t, "stop.json"), &stop); err != nil || stop.Stopped != 2 {
		t.Fatalf("stop.json decode = %+v, %v", stop, err)
	}
	for _, name := range []string{"error-budget.json", "error-busy.json", "error-gone.json", "error-paused.json"} {
		var env cloudErrorEnvelope
		if err := json.Unmarshal(readRunnerFixture(t, name), &env); err != nil || env.Error == "" || env.Message == "" {
			t.Fatalf("%s decode = %+v, %v", name, env, err)
		}
	}
}

func TestCloudConfiguredHostsValidationAndDefaults(t *testing.T) {
	for _, tc := range []struct {
		name    string
		data    string
		wantErr string
		check   func(t *testing.T, hosts []fleetHost, configDir string)
	}{
		{
			name: "cloud defaults priority -2 (after an overflow host's -1), mode function, resolves relative token_file",
			data: `{"hosts":[{"name":"cloud","kind":"modal","endpoint":"https://runner.example.com","token_file":"tokens/modal.json"}]}`,
			check: func(t *testing.T, hosts []fleetHost, configDir string) {
				want := fleetHost{
					Name:      "cloud",
					Kind:      "modal",
					Endpoint:  "https://runner.example.com",
					TokenFile: filepath.Join(configDir, "tokens", "modal.json"),
					Mode:      "function",
					Priority:  cloudPriority,
				}
				if len(hosts) != 1 || hosts[0] != want {
					t.Fatalf("hosts = %+v, want [%+v]", hosts, want)
				}
			},
		},
		{
			name: "explicit priority 0 preserved for cloud host and sandbox mode allowed",
			data: `{"hosts":[{"name":"cloud","kind":"modal","endpoint":"https://runner.example.com","token_file":"/abs/tok.json","mode":"sandbox","priority":0}]}`,
			check: func(t *testing.T, hosts []fleetHost, _ string) {
				if len(hosts) != 1 || hosts[0].Priority != 0 || hosts[0].Mode != "sandbox" {
					t.Fatalf("hosts = %+v, want priority 0 and mode sandbox", hosts)
				}
			},
		},
		{
			name: "loopback http endpoints allowed for tests",
			data: `{"hosts":[
				{"name":"c1","kind":"modal","endpoint":"http://127.0.0.1:8080","token_file":"a.json"},
				{"name":"c2","kind":"modal","endpoint":"http://localhost:8081","token_file":"b.json"},
				{"name":"c3","kind":"modal","endpoint":"http://[::1]:8082","token_file":"c.json"}
			]}`,
			check: func(t *testing.T, hosts []fleetHost, _ string) {
				if len(hosts) != 3 {
					t.Fatalf("len(hosts) = %d, want 3", len(hosts))
				}
			},
		},
		{name: "unknown kind", data: `{"hosts":[{"name":"c","kind":"aws","endpoint":"https://runner.example.com","token_file":"t.json"}]}`, wantErr: `unknown kind "aws"`},
		{name: "non-https non-loopback endpoint", data: `{"hosts":[{"name":"c","kind":"modal","endpoint":"http://runner.example.com","token_file":"t.json"}]}`, wantErr: "endpoint"},
		{name: "endpoint with credentials", data: `{"hosts":[{"name":"c","kind":"modal","endpoint":"https://user:pw@runner.example.com","token_file":"t.json"}]}`, wantErr: "endpoint"},
		{name: "endpoint with query", data: `{"hosts":[{"name":"c","kind":"modal","endpoint":"https://runner.example.com?x=1","token_file":"t.json"}]}`, wantErr: "endpoint"},
		{name: "endpoint with fragment", data: `{"hosts":[{"name":"c","kind":"modal","endpoint":"https://runner.example.com#x","token_file":"t.json"}]}`, wantErr: "endpoint"},
		{name: "cloud host with remote", data: `{"hosts":[{"name":"c","kind":"modal","remote":"pc","endpoint":"https://runner.example.com","token_file":"t.json"}]}`, wantErr: "cannot set remote or project"},
		{name: "cloud host with project", data: `{"hosts":[{"name":"c","kind":"modal","project":"agents","endpoint":"https://runner.example.com","token_file":"t.json"}]}`, wantErr: "cannot set remote or project"},
		{name: "missing token_file", data: `{"hosts":[{"name":"c","kind":"modal","endpoint":"https://runner.example.com"}]}`, wantErr: "requires token_file"},
		{name: "invalid mode", data: `{"hosts":[{"name":"c","kind":"modal","endpoint":"https://runner.example.com","token_file":"t.json","mode":"vm"}]}`, wantErr: "cloud mode"},
		{name: "same runner twice", data: `{"hosts":[{"name":"c1","kind":"modal","endpoint":"https://runner.example.com","token_file":"t.json","priority":0},{"name":"c2","kind":"modal","endpoint":"https://runner.example.com/","token_file":"t.json"}]}`, wantErr: `hosts "c1" and "c2" are the same host`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := hostsTestPath(t)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.data), 0o600); err != nil {
				t.Fatal(err)
			}
			a := &App{Project: mode.Project}
			hosts, err := a.configuredHosts()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("configuredHosts() = %+v, %v; want error containing %q", hosts, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("configuredHosts() error = %v", err)
			}
			tc.check(t, hosts, filepath.Dir(path))
		})
	}
}

func TestCloudIdentityTagStabilityAndPropagation(t *testing.T) {
	c1 := fleetHost{Name: "cloud-a", Kind: "modal", Endpoint: "https://runner.example.com", TokenFile: "/tmp/a.json", Mode: "function", Priority: -1}
	c2 := fleetHost{Name: "cloud-b", Kind: "modal", Endpoint: "https://runner.example.com/", TokenFile: "/tmp/a.json", Mode: "function", Priority: -1}
	cOther := fleetHost{Name: "cloud-other", Kind: "modal", Endpoint: "https://other.example.com", TokenFile: "/tmp/b.json", Mode: "sandbox", Priority: -1}

	id1 := requireQualifiedJobID(t, c1, testBareJobID)
	id2 := requireQualifiedJobID(t, c2, testBareJobID)
	idOther := requireQualifiedJobID(t, cOther, testBareJobID)
	if id1.ID != id2.ID {
		t.Fatalf("trailing slash changed cloud tag: %s vs %s", id1.ID, id2.ID)
	}
	if id1.ID == idOther.ID {
		t.Fatalf("distinct cloud endpoints collided: %s", id1.ID)
	}

	// Incus tag must stay byte-for-byte identical to existing S1 expectation.
	incus := fleetHost{Name: "West", Remote: "west", Project: "agents"}
	if got := requireQualifiedJobID(t, incus, testBareJobID).ID; got != "h1-230811a1fc37a254d30a5e16d2edf57b~"+testBareJobID {
		t.Fatalf("Incus tag changed: %s", got)
	}

	// A job record keeps all cloud fields.
	gotWatch, err := (jobRecord{Host: &cOther}).watchHost(idOther)
	if err != nil || gotWatch != cOther {
		t.Fatalf("watchHost round-trip = %+v, %v; want %+v", gotWatch, err, cOther)
	}
}

func TestCloudProbeMappingAndPick(t *testing.T) {
	srv := newFakeRunnerV1(t)
	tok := srv.writeTokenFile(t, t.TempDir(), "modal.json")
	host := fleetHost{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tok, Mode: "function", Priority: -1}

	a := newApp()
	a.HTTP = srv.doHTTP
	ch, err := a.newCloudHost(host)
	if err != nil {
		t.Fatal(err)
	}

	// Healthy probe: full mode, GPU available, Fits = maxConcurrent - running.
	cand, _ := ch.probeStatus(context.Background())
	if !cand.Reachable || cand.Error != "" || cand.Mode != "full" || cand.BoxdAvailable || !cand.HasGPU || cand.Unavailable != "" {
		t.Fatalf("healthy probe = %+v", cand)
	}
	if !sizeFits(cand.Sizes, "medium") || cand.Sizes[0].Fits != 4 {
		t.Fatalf("sizes = %+v, want Fits=4", cand.Sizes)
	}

	// A run that may take longer than the runner allows goes elsewhere: with an owned host full, to
	// its queue. One that sets no timeout still starts here.
	busyPC := fleetCandidate{Host: fleetHost{Name: "pc", Remote: "pc", Project: "agents"}, Reachable: true, Mode: "full", BoxdAvailable: true, Queued: intPtr(0)}
	cands := []fleetCandidate{busyPC, cand}
	for timeout, want := range map[time.Duration]pickAction{0: pickStart, time.Hour: pickStart, 2 * time.Hour: pickQueue} {
		pick := pickFleetHost(cands, pickRequest{Queue: true, Timeout: timeout})
		if pick.Action != want || (want == pickQueue) != (pick.Host.Name == "pc") {
			t.Errorf("timeout %s: pick = %+v, want %v", timeout, pick, want)
		}
	}
	if pick := pickFleetHost([]fleetCandidate{cand}, pickRequest{Timeout: 2 * time.Hour}); pick.Action != pickRefuse || !strings.Contains(pick.Reason, "its longest run is 1h") {
		t.Errorf("only the cloud host: pick = %+v", pick)
	}

	// Paused.
	srv.mu.Lock()
	srv.paused = true
	srv.mu.Unlock()
	cand, _ = ch.probeStatus(context.Background())
	if cand.Unavailable != "cloud paused" {
		t.Fatalf("paused Unavailable = %q", cand.Unavailable)
	}
	if pick := pickFleetHost([]fleetCandidate{cand}, pickRequest{}); pick.Action != pickRefuse || !strings.Contains(pick.Reason, "cloud paused") {
		t.Fatalf("paused pick = %+v", pick)
	}

	// Budget cap reached.
	srv.mu.Lock()
	srv.paused = false
	srv.budget.SpentUSD = 24.98
	srv.budget.RunningUSD = 0.05
	srv.budget.CapUSD = 25.00
	srv.mu.Unlock()
	cand, _ = ch.probeStatus(context.Background())
	if cand.Unavailable != "monthly cap reached (~$25.03 of $25.00)" {
		t.Fatalf("budget Unavailable = %q", cand.Unavailable)
	}
	if pick := pickFleetHost([]fleetCandidate{cand}, pickRequest{}); pick.Action != pickRefuse || !strings.Contains(pick.Reason, "monthly cap reached") {
		t.Fatalf("budget pick = %+v", pick)
	}

	// Busy (running >= maxConcurrent).
	srv.mu.Lock()
	srv.budget.SpentUSD = 1.0
	srv.budget.RunningUSD = 0.0
	srv.jobs["repo.20261127-120000-0001"] = &fakeCloudJob{job: cloudJob{ID: "repo.20261127-120000-0001", State: "running"}}
	srv.jobs["repo.20261127-120000-0002"] = &fakeCloudJob{job: cloudJob{ID: "repo.20261127-120000-0002", State: "running"}}
	srv.jobs["repo.20261127-120000-0003"] = &fakeCloudJob{job: cloudJob{ID: "repo.20261127-120000-0003", State: "running"}}
	srv.jobs["repo.20261127-120000-0004"] = &fakeCloudJob{job: cloudJob{ID: "repo.20261127-120000-0004", State: "running"}}
	srv.mu.Unlock()
	cand, _ = ch.probeStatus(context.Background())
	if cand.Unavailable != "cloud busy (4/4 running)" {
		t.Fatalf("busy Unavailable = %q", cand.Unavailable)
	}
	if pick := pickFleetHost([]fleetCandidate{cand}, pickRequest{}); pick.Action != pickRefuse || !strings.Contains(pick.Reason, "cloud busy (4/4 running)") {
		t.Fatalf("busy pick = %+v", pick)
	}

	// Missing budget (nil) and explicit capUSD <= 0 should not falsely claim cap reached.
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "missing budget", body: `{"protocol":1,"sizes":["medium"],"running":0,"maxConcurrent":2,"paused":false}`},
		{name: "zero capUSD", body: `{"protocol":1,"sizes":["medium"],"running":0,"maxConcurrent":2,"paused":false,"budget":{"month":"2026-11","spentUSD":0,"runningUSD":0,"capUSD":0}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			noBudget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer noBudget.Close()
			c := &cloudHost{
				host:    fleetHost{Name: "cloud", Kind: "modal", Endpoint: noBudget.URL, TokenFile: tok, Priority: -1},
				do:      cloudHTTPClient.Do,
				headers: map[string]string{},
			}
			got, _ := c.probeStatus(context.Background())
			if !got.Reachable || got.Error != "" || got.Unavailable != "" {
				t.Fatalf("%s probe = %+v, want reachable and available", tc.name, got)
			}
		})
	}
}

func cloudDispatchTestApp(t *testing.T, ff *fakeFleet, hosts []fleetHost, httpDo func(*http.Request) (*http.Response, error)) (*App, *bytes.Buffer, *bytes.Buffer, string) {
	t.Helper()
	path := hostsTestPath(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	rawHosts := make([]rawFleetHost, len(hosts))
	for i, h := range hosts {
		p := h.Priority
		rawHosts[i] = rawFleetHost{fleetHost: h, Priority: &p}
	}
	raw, err := json.Marshal(map[string][]rawFleetHost{"hosts": rawHosts})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "lantern")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "init", "-q")
	write(t, filepath.Join(dir, "a.txt"), "hi\n")
	gitT(t, dir, "add", "a.txt")
	gitT(t, dir, "commit", "-q", "-m", "init")
	out := new(bytes.Buffer)
	errOut := new(bytes.Buffer)
	a := newApp()
	a.Remote, a.Project = "pc", mode.Project
	a.Out, a.Err = out, errOut
	a.StateDir = t.TempDir()
	a.Push, a.Post = nil, nil
	a.PausePoll = time.Hour
	a.WatchPoll = time.Millisecond
	a.R = ff
	a.HTTP = httpDo
	a.Now = func() time.Time { return time.Date(2026, 11, 27, 15, 4, 5, 0, time.UTC) }
	a.Rand = func() string { return "a1b2" }
	return a, out, errOut, dir
}

func TestCloudStartTurnAwayAndErrorSemantics(t *testing.T) {
	ctx := context.Background()

	t.Run("402, 409, and 423 turn away and fall back to next cloud host", func(t *testing.T) {
		for _, tc := range []struct {
			status int
			code   string
			msg    string
		}{
			{http.StatusPaymentRequired, "budget", "Monthly spend cap ($25.00) reached."},
			{http.StatusConflict, "busy", "Runner is at maxConcurrent (4/4)."},
			{http.StatusLocked, "paused", "Runner is paused; not accepting new jobs."},
		} {
			t.Run(tc.code, func(t *testing.T) {
				primary := newFakeRunnerV1(t)
				backup := newFakeRunnerV1(t)
				primary.startStatus, primary.startErrCode, primary.startErrMsg = tc.status, tc.code, tc.msg

				tmp := t.TempDir()
				hosts := []fleetHost{
					{Name: "primary-cloud", Kind: "modal", Endpoint: primary.endpoint(), TokenFile: primary.writeTokenFile(t, tmp, "p.json"), Mode: "function", Priority: 0},
					{Name: "backup-cloud", Kind: "modal", Endpoint: backup.endpoint(), TokenFile: backup.writeTokenFile(t, tmp, "b.json"), Mode: "function", Priority: -1},
				}
				ff := newFakeFleet(t)
				a, out, _, dir := cloudDispatchTestApp(t, ff, hosts, func(req *http.Request) (*http.Response, error) {
					if strings.HasPrefix(req.URL.String(), primary.endpoint()) {
						return primary.doHTTP(req)
					}
					return backup.doHTTP(req)
				})
				r, err := a.Run(ctx, RunOpts{Dir: dir, Cmd: []string{"go", "test", "./..."}, Reason: "Turn away fallback test."})
				if err != nil || r.State != stateDone || r.Code != 0 || r.Host != "backup-cloud" || !strings.Contains(out.String(), "cloud-ok:") {
					t.Fatalf("Run = %+v, err=%v, out=%q", r, err, out.String())
				}
				if primary.startHits != 1 || backup.startHits != 1 {
					t.Fatalf("startHits = primary:%d backup:%d, want 1, 1", primary.startHits, backup.startHits)
				}
			})
		}
	})

	t.Run("400 returns Code 2 without turning away", func(t *testing.T) {
		primary := newFakeRunnerV1(t)
		backup := newFakeRunnerV1(t)
		primary.startStatus, primary.startErrCode, primary.startErrMsg = http.StatusBadRequest, "timeout_cap", "timeout exceeds cap"

		tmp := t.TempDir()
		hosts := []fleetHost{
			{Name: "primary-cloud", Kind: "modal", Endpoint: primary.endpoint(), TokenFile: primary.writeTokenFile(t, tmp, "p.json"), Mode: "function", Priority: 0},
			{Name: "backup-cloud", Kind: "modal", Endpoint: backup.endpoint(), TokenFile: backup.writeTokenFile(t, tmp, "b.json"), Mode: "function", Priority: -1},
		}
		a, _, _, dir := cloudDispatchTestApp(t, newFakeFleet(t), hosts, primary.doHTTP)
		r, err := a.Run(ctx, RunOpts{Dir: dir, Cmd: []string{"go", "test"}, Reason: "Bad request test."})
		if err == nil || r.Code != 2 || backup.probeHits != 0 || backup.startHits != 0 {
			t.Fatalf("Run = %+v, err=%v, backup probe=%d start=%d", r, err, backup.probeHits, backup.startHits)
		}
	})

	t.Run("500 and network error return unconfirmed error without retrying another host", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			netErr error
		}{
			{name: "500", status: http.StatusInternalServerError},
			{name: "408", status: http.StatusRequestTimeout},
			{name: "network", netErr: io.ErrUnexpectedEOF},
		} {
			t.Run(tc.name, func(t *testing.T) {
				primary := newFakeRunnerV1(t)
				backup := newFakeRunnerV1(t)
				primary.startStatus = tc.status
				primary.startErrMsg = "internal failure"
				primary.startNetErr = tc.netErr

				tmp := t.TempDir()
				hosts := []fleetHost{
					{Name: "primary-cloud", Kind: "modal", Endpoint: primary.endpoint(), TokenFile: primary.writeTokenFile(t, tmp, "p.json"), Mode: "function", Priority: 0},
					{Name: "backup-cloud", Kind: "modal", Endpoint: backup.endpoint(), TokenFile: backup.writeTokenFile(t, tmp, "b.json"), Mode: "function", Priority: -1},
				}
				a, _, _, dir := cloudDispatchTestApp(t, newFakeFleet(t), hosts, func(req *http.Request) (*http.Response, error) {
					if strings.HasPrefix(req.URL.String(), primary.endpoint()) {
						return primary.doHTTP(req)
					}
					return backup.doHTTP(req)
				})
				r, err := a.Run(ctx, RunOpts{Dir: dir, Cmd: []string{"go", "test"}, Reason: "Unconfirmed submit test."})
				if err == nil || !strings.Contains(err.Error(), "submission could not be confirmed; check box jobs") || backup.startHits != 0 || backup.probeHits != 0 || r.Job == "" {
					t.Fatalf("Run = %+v, err=%v, backup probe=%d start=%d", r, err, backup.probeHits, backup.startHits)
				}
			})
		}
	})
}

// The runner, or the proxy in front of it, can fail a request about a job that runs on (#635).
func TestCloudPassingFailuresDontEndTheRun(t *testing.T) {
	newRun := func(t *testing.T) (*fakeRunnerV1, *App, *bytes.Buffer, string) {
		srv := newFakeRunnerV1(t)
		hosts := []fleetHost{{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: srv.writeTokenFile(t, t.TempDir(), "modal.json"), Mode: "function"}}
		a, out, _, dir := cloudDispatchTestApp(t, newFakeFleet(t), hosts, srv.doHTTP)
		return srv, a, out, dir
	}
	for _, tc := range []struct {
		name  string
		setup func(*fakeRunnerV1)
	}{
		{"start answers 500", func(f *fakeRunnerV1) { f.startLost = 500 }},
		{"start answers 408", func(f *fakeRunnerV1) { f.startLost = 408 }},
		{"start answers 303, before the job can be seen", func(f *fakeRunnerV1) { f.startLost, f.failJobGets = 303, []int{404, 404, 500} }},
		{"job reads fail", func(f *fakeRunnerV1) { f.failJobGets = []int{408, 500, 502} }},
		{"a log read of a running job fails", func(f *fakeRunnerV1) {
			f.jobDelay, f.noHold, f.noTail, f.failLogGets = 200*time.Millisecond, true, true, []int{408, 500}
		}},
		{"the last log read fails", func(f *fakeRunnerV1) { f.noTail, f.failLogGets = true, []int{408, 500} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, a, out, dir := newRun(t)
			tc.setup(srv)
			r, err := a.Run(context.Background(), RunOpts{Dir: dir, Cmd: []string{"go", "test"}, Reason: "Passing failure test."})
			if err != nil || r.State != stateDone || r.Code != 0 || strings.Count(out.String(), "cloud-ok:") != 1 || srv.startHits != 1 {
				t.Fatalf("Run = %+v, err=%v, out=%q, starts=%d", r, err, out.String(), srv.startHits)
			}
		})
	}

	t.Run("a job the runner couldn't start is still an error", func(t *testing.T) {
		srv, a, _, dir := newRun(t)
		srv.startLost, srv.jobState = 500, "lost"
		r, err := a.Run(context.Background(), RunOpts{Dir: dir, Cmd: []string{"go", "test"}, Reason: "Spawn failure test."})
		if err == nil || !strings.Contains(err.Error(), "could not be confirmed") || r.Job == "" {
			t.Fatalf("Run = %+v, err=%v", r, err)
		}
	})

	t.Run("a job that never turns up after a 303 is an error", func(t *testing.T) {
		old := cloudRetryFor
		cloudRetryFor = 20 * time.Millisecond
		t.Cleanup(func() { cloudRetryFor = old })
		srv, a, _, dir := newRun(t)
		srv.startLost, srv.failJobGets = 303, slices.Repeat([]int{404}, 100000)
		r, err := a.Run(context.Background(), RunOpts{Dir: dir, Cmd: []string{"go", "test"}, Reason: "Vanished job test."})
		if err == nil || !strings.Contains(err.Error(), "could not be confirmed") || srv.startHits != 1 {
			t.Fatalf("Run = %+v, err=%v, starts=%d", r, err, srv.startHits)
		}
		if said := fmt.Sprint(a.Err); r.Job == "" || !strings.Contains(said, "looking for job "+r.Job) {
			t.Errorf("nothing says which job is looked for: %q", said)
		}
	})

	t.Run("a job the runner lost says to run it again", func(t *testing.T) {
		srv, a, _, dir := newRun(t)
		srv.jobState = "lost"
		r, err := a.Run(context.Background(), RunOpts{Dir: dir, Cmd: []string{"go", "test"}, Reason: "Lost job test."})
		if err == nil || !strings.Contains(err.Error(), " lost job "+r.Job+": it ended without an exit code") {
			t.Fatalf("Run = %+v, err=%v", r, err)
		}
	})

	t.Run("box_run still failing at its wait returns running", func(t *testing.T) {
		srv, a, _, dir := newRun(t)
		srv.failJobGets = slices.Repeat([]int{408}, 100000)
		r, err := a.Run(context.Background(), RunOpts{Dir: dir, Cmd: []string{"go", "test"}, Wait: 50 * time.Millisecond, Reason: "Wait test."})
		if err != nil || r.State != stateDetached || r.Job == "" {
			t.Fatalf("Run = %+v, err=%v", r, err)
		}
	})

	t.Run("gives up in time and names the job", func(t *testing.T) {
		old := cloudRetryFor
		cloudRetryFor = 20 * time.Millisecond
		t.Cleanup(func() { cloudRetryFor = old })
		srv, a, _, dir := newRun(t)
		srv.failJobGets = slices.Repeat([]int{500}, 100000)
		r, err := a.Run(context.Background(), RunOpts{Dir: dir, Cmd: []string{"go", "test"}, Reason: "Give up test."})
		if err == nil || r.Job == "" || !strings.Contains(err.Error(), "job "+r.Job+" may still be running") {
			t.Fatalf("Run = %+v, err=%v", r, err)
		}
	})
}

func TestCloudInlineFollowAndLookupPaging(t *testing.T) {
	srv := newFakeRunnerV1(t)
	srv.jobDelay = 120 * time.Millisecond
	tok := srv.writeTokenFile(t, t.TempDir(), "modal.json")
	hosts := []fleetHost{
		{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tok, Mode: "function", Priority: -1},
	}
	a, out, _, dir := cloudDispatchTestApp(t, newFakeFleet(t), hosts, srv.doHTTP)

	// Short inline wait detaches cleanly.
	r, err := a.Run(context.Background(), RunOpts{
		Dir:    dir,
		Cmd:    []string{"go", "test", "./..."},
		Wait:   30 * time.Millisecond,
		Reason: "Inline detach and follow test.",
	})
	if err != nil || r.State != stateDetached || r.Code != exitDetached || r.Host != "cloud" {
		t.Fatalf("detached Run = %+v, err=%v", r, err)
	}

	// Reattach via lookupJob (box job <qualified id>).
	lookup, err := a.lookupJob(r.Job)
	if err != nil {
		t.Fatal(err)
	}
	if _, queued, qerr := lookup.queued(context.Background()); queued || qerr != nil {
		t.Fatalf("cloud queued() = %v, %v, want false, nil", queued, qerr)
	}

	// Verify multipart spec sent on POST /v1/jobs matches runner-v1 schema.
	srv.mu.Lock()
	sentSpec := srv.jobs[lookup.id.Bare].spec
	sentBundle := srv.jobs[lookup.id.Bare].bundle
	srv.mu.Unlock()
	if sentSpec.ID != lookup.id.Bare || sentSpec.Repo != "lantern" || sentSpec.Ref == "" || len(sentSpec.Cmd) != 1 || !strings.HasSuffix(sentSpec.Cmd[0], "'go' 'test' './...'") ||
		sentSpec.Size != "medium" || sentSpec.Reason == "" || sentSpec.Source == nil || !sentSpec.Source.Valid() || len(sentBundle) == 0 {
		t.Fatalf("sent spec = %+v, bundleLen=%d", sentSpec, len(sentBundle))
	}

	// Simulate streaming chunks with invalid UTF-8 split / raw bytes.
	srv.mu.Lock()
	fj := srv.jobs[lookup.id.Bare]
	fj.log = []byte("line-1\xffline-2\n")
	fj.job.LogBytes = int64(len(fj.log))
	fj.job.Report = passReport
	srv.mu.Unlock()

	out.Reset()
	res, err := lookup.job(context.Background(), 0)
	if err != nil || res.State != stateDone || res.Code != 0 || res.Digest != passDigest || res.Host != "cloud" || out.String() != "line-1\xffline-2\n" {
		t.Fatalf("lookup.job = %+v, err=%v, out=%q", res, err, out.String())
	}

	// Log paging via lookup.page.
	p1, end, err := lookup.page(context.Background(), 0, 6)
	if err != nil || end != nil || p1.Text != "line-1" || p1.NextOffset != 6 || !p1.More || p1.Host != "cloud" || p1.Job != r.Job {
		t.Fatalf("page 1 = %+v, end=%+v, err=%v", p1, end, err)
	}
	p2, end, err := lookup.page(context.Background(), p1.NextOffset, 64)
	if err != nil || end != nil || p2.Text != "\xffline-2\n" || p2.More || p2.LogBytes != int64(len("line-1\xffline-2\n")) {
		t.Fatalf("page 2 = %+v, end=%+v, err=%v", p2, end, err)
	}
}

// A report over the runner's cap arrives cut short, and still gives a digest of what came.
func TestCloudDigestOfACutReport(t *testing.T) {
	r := "#box-digest go\n" + `{"Action":"fail","Package":"p","Test":"TestA"}` + "\n"
	for i := range 5000 {
		r += fmt.Sprintf(`{"Action":"output","Package":"p","Test":"TestA","Output":"%x"}`+"\n", sha256.Sum256([]byte{byte(i), byte(i >> 8)}))
	}
	packed := packReport(r)
	if got := cloudDigest(packed[:64<<10]); !strings.HasPrefix(got, "FAIL: 1 of 1 tests failed") {
		t.Errorf("digest of a cut report = %q", got)
	}
	for _, s := range []string{"", "not base64!", packReport("")} {
		if got := cloudDigest(s); got != "" {
			t.Errorf("cloudDigest(%q) = %q, want none", s, got)
		}
	}
}

// The command and report command a cloud job is sent with, run as the Modal runner runs them, give
// a failing go test its digest.
func TestCloudCommandLeavesADigest(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the runner is Linux")
	}
	for _, x := range []string{"bash", "jq", "go"} {
		if _, err := exec.LookPath(x); err != nil {
			t.Skip(x + " not found")
		}
	}
	dir := filepath.Join(t.TempDir(), "work", "lantern")
	if err := os.CopyFS(dir, os.DirFS("../../internal/digest/testdata/gofail")); err != nil {
		t.Fatal(err)
	}
	run := func(script string) string {
		c := exec.Command("bash", "-c", script)
		c.Dir = dir
		out, _ := c.CombinedOutput() // the tests fail
		return string(out)
	}
	log := run("set -o pipefail; " + cloudCommand(RunOpts{Cmd: []string{"go test ./..."}}, "")[0])
	got := cloudDigest(run(cloudReportCmd()))
	if !strings.HasPrefix(got, "FAIL: ") || !strings.Contains(got, "TestAssert  fail_test.go:12:") {
		t.Fatalf("digest %q, log:\n%s", got, log)
	}
}

func TestCloudRefusesExplicitBoxFlag(t *testing.T) {
	srv := newFakeRunnerV1(t)
	tok := srv.writeTokenFile(t, t.TempDir(), "modal.json")
	hosts := []fleetHost{
		{Name: "pc", Remote: "pc", Project: mode.Project},
		{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tok, Mode: "function", Priority: -1},
	}
	a, _, _, dir := cloudDispatchTestApp(t, newFakeFleet(t), hosts, srv.doHTTP)
	r, err := a.Run(context.Background(), RunOpts{
		Dir:    dir,
		Host:   "cloud",
		Box:    "mybox",
		Cmd:    []string{"echo", "hi"},
		Reason: "Verify --box is refused on cloud host.",
	})
	if err == nil || r.Code != 2 || err.Error() != "--box needs an Incus host" {
		t.Fatalf("Run = %+v, err=%v, want Code 2 and --box refusal", r, err)
	}
	if srv.probeHits != 0 || srv.startHits != 0 {
		t.Fatalf("cloud server was contacted (%d probes, %d starts) despite --box refusal", srv.probeHits, srv.startHits)
	}
}

func TestMixedPCAndCloudFleetTieringAndSpillover(t *testing.T) {
	ctx := context.Background()

	t.Run("PC wins and cloud receives 0 probe requests", func(t *testing.T) {
		srv := newFakeRunnerV1(t)
		tok := srv.writeTokenFile(t, t.TempDir(), "modal.json")
		pc := &fakeFleetHost{remote: "pc", project: mode.Project, mode: "full", queueCapable: true, execStdout: "pc-ok\n"}
		ff := newFakeFleet(t, pc)
		ff.dashHosts["https://pc.example.com"] = pc
		hosts := []fleetHost{
			{Name: "pc", Remote: "pc", Project: mode.Project, DashboardURL: "https://pc.example.com"},
			{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tok, Mode: "function", Priority: -1},
		}
		a, out, _, dir := cloudDispatchTestApp(t, ff, hosts, func(req *http.Request) (*http.Response, error) {
			if strings.HasPrefix(req.URL.String(), srv.endpoint()) {
				return srv.doHTTP(req)
			}
			return ff.httpDo(req)
		})
		r, err := a.Run(ctx, RunOpts{Dir: dir, Cmd: []string{"go", "test"}, Reason: "PC preferred over cloud overflow.", Queue: true})
		if err != nil || r.State != stateDone || r.Code != 0 || r.Host != "pc" || !strings.Contains(out.String(), "pc-ok") {
			t.Fatalf("Run = %+v, err=%v, out=%q", r, err, out.String())
		}
		if srv.probeHits != 0 || srv.startHits != 0 {
			t.Fatalf("cloud received %d probes and %d starts; want 0 when PC can start", srv.probeHits, srv.startHits)
		}
	})

	t.Run("spills over to cloud when PC is unavailable or full", func(t *testing.T) {
		srv := newFakeRunnerV1(t)
		tok := srv.writeTokenFile(t, t.TempDir(), "modal.json")
		pc := &fakeFleetHost{
			remote:       "pc",
			project:      mode.Project,
			mode:         "mypc",
			queueCapable: true,
		}
		ff := newFakeFleet(t, pc)
		ff.dashHosts["https://pc.example.com"] = pc
		hosts := []fleetHost{
			{Name: "pc", Remote: "pc", Project: mode.Project, DashboardURL: "https://pc.example.com"},
			{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tok, Mode: "function", Priority: -1},
		}
		a, out, _, dir := cloudDispatchTestApp(t, ff, hosts, func(req *http.Request) (*http.Response, error) {
			if strings.HasPrefix(req.URL.String(), srv.endpoint()) {
				return srv.doHTTP(req)
			}
			return ff.httpDo(req)
		})
		r, err := a.Run(ctx, RunOpts{Dir: dir, Cmd: []string{"go", "test"}, Reason: "Spill over to cloud when PC is in My PC mode.", Queue: true})
		if err != nil || r.State != stateDone || r.Code != 0 || r.Host != "cloud" || !strings.Contains(out.String(), "cloud-ok:") {
			t.Fatalf("Run = %+v, err=%v, out=%q", r, err, out.String())
		}
		if srv.probeHits != 1 || srv.startHits != 1 {
			t.Fatalf("cloud hits = probe:%d start:%d, want 1, 1", srv.probeHits, srv.startHits)
		}
	})
}

// A cloud run leaves out the commits the runner has in the repo's history, and sends them all to a
// runner that has none of them or is from before it kept any (#876).
func TestCloudSendsOnlyMissingCommits(t *testing.T) {
	oldMin := jobrun.HistoryMin
	jobrun.HistoryMin = 0
	defer func() { jobrun.HistoryMin = oldMin }()
	for _, tc := range []struct {
		name        string
		origin, out bool
		history     func(key, head string) map[string][]string
	}{
		{"the runner has HEAD", true, true, func(key, head string) map[string][]string { return map[string][]string{key: {head}} }},
		{"it has another repo's", true, false, func(_, head string) map[string][]string { return map[string][]string{"other": {head}} }},
		{"an older runner", true, false, func(_, _ string) map[string][]string { return nil }},
		{"a repo without an origin", false, false, func(_, head string) map[string][]string { return map[string][]string{"": {head}} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeRunnerV1(t)
			tokenFile := srv.writeTokenFile(t, t.TempDir(), "modal.json")
			hosts := []fleetHost{{Name: "modal", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tokenFile, Priority: 90}}
			a, _, _, dir := cloudDispatchTestApp(t, newFakeFleet(t), hosts, srv.doHTTP)
			if tc.origin {
				gitT(t, dir, "remote", "add", "origin", "https://example.com/lantern.git")
			}
			rp, err := openRepo(context.Background(), execRunner{}, dir)
			if err != nil {
				t.Fatal(err)
			}
			srv.history = tc.history(rp.OriginKey, gitT(t, dir, "rev-parse", "HEAD"))
			r, err := a.Run(context.Background(), RunOpts{Dir: dir, Cmd: []string{"true"}, Reason: "Missing commits test."})
			if err != nil || r.Code != 0 || len(srv.jobs) != 1 {
				t.Fatalf("Run = %+v, %v, %d jobs", r, err, len(srv.jobs))
			}
			for _, j := range srv.jobs {
				header, _, _ := bytes.Cut(j.bundle, []byte("\n\n"))
				if bytes.Contains(header, []byte("\n-")) != tc.out || j.spec.HistoryKey != rp.OriginKey {
					t.Errorf("leaves commits out = %v, key %q, header %q", !tc.out, j.spec.HistoryKey, header)
				}
			}
		})
	}
}

func TestCloudRedirectRefusedWithoutForwardingHeaders(t *testing.T) {
	old := cloudRetryFor
	cloudRetryFor = 0
	t.Cleanup(func() { cloudRetryFor = old })
	var targetHits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/leak", http.StatusSeeOther)
	}))
	defer redirector.Close()

	tokPath := filepath.Join(t.TempDir(), "modal.json")
	if err := os.WriteFile(tokPath, []byte(`{"headers":{"X-Runner-Secret":"top-secret"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	host := fleetHost{Name: "cloud", Kind: "modal", Endpoint: redirector.URL, TokenFile: tokPath, Mode: "sandbox", Priority: -1}

	a := newApp()
	a.Out, a.Err = io.Discard, io.Discard
	// a.HTTP is intentionally nil so newCloudHost uses cloudHTTPClient.
	ch, err := a.newCloudHost(host)
	if err != nil {
		t.Fatal(err)
	}

	if cand, _ := ch.probeStatus(context.Background()); cand.Reachable || !strings.Contains(cand.Error, "redirect") {
		t.Fatalf("probe on 303 = %+v, want unreachable redirect error", cand)
	}
	if _, err := ch.pull(context.Background(), "lantern.20261127-150405-a1b2", "out.txt"); err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("pull on 303 err = %v, want redirect error", err)
	}

	dir := filepath.Join(t.TempDir(), "lantern")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "init", "-q")
	write(t, filepath.Join(dir, "a.txt"), "hi\n")
	gitT(t, dir, "add", "a.txt")
	gitT(t, dir, "commit", "-q", "-m", "init")
	snap, err := snapshot(context.Background(), execRunner{}, dir, "20261127-150405-a1b2")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Dir(snap.bundle))

	prep := &fleetRun{repo: repo{Top: dir, Name: "lantern"}, ref: "20261127-150405-a1b2", snap: snap}
	if _, away, err := ch.start(context.Background(), RunOpts{Cmd: []string{"echo"}, Reason: "Redirect safety test."}, pickTestSize(t, "medium"), prep, 0); err == nil || away != nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("start on 303 = away:%v err:%v, want redirect error", away, err)
	}
	if targetHits != 0 {
		t.Fatalf("redirect target received %d requests; auth headers leaked across redirect!", targetHits)
	}
}

func TestCloudCancelAndPull(t *testing.T) {
	srv := newFakeRunnerV1(t)
	srv.jobDelay = 2 * time.Second
	srv.mode = "sandbox"
	tok := srv.writeTokenFile(t, t.TempDir(), "modal.json")

	fnHost := fleetHost{Name: "fn-cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tok, Mode: "function", Priority: -1}
	hosts := []fleetHost{fnHost}
	a, _, _, dir := cloudDispatchTestApp(t, newFakeFleet(t), hosts, srv.doHTTP)

	posts := &usagePosts{}
	a.Post, a.dashboardURL = posts.post, "https://pc.example.com"

	// Start a slow job and cancel it via CancelAny.
	r, err := a.Run(context.Background(), RunOpts{
		Dir:    dir,
		Cmd:    []string{"sleep", "10"},
		Wait:   20 * time.Millisecond,
		Reason: "Test CancelAny on cloud job ID.",
	})
	if err != nil || r.State != stateDetached {
		t.Fatalf("Run = %+v, err=%v", r, err)
	}
	removed, cancelled, code, err := a.CancelAny(context.Background(), r.Job)
	if err != nil || removed || !cancelled || code != 137 {
		t.Fatalf("CancelAny = removed:%v cancelled:%v code:%d err:%v", removed, cancelled, code, err)
	}
	js := posts.jobs()
	if len(js) != 2 || js[1].Key != js[0].Key || js[1].Result() != dash.ResultCancelled {
		t.Fatalf("job reports = %+v, want its start and a cancelled end", js)
	}

	// Function-mode pull refuses cleanly without hitting Incus or runner.
	if _, err := a.Pull(context.Background(), r.Job, "coverage", t.TempDir()); err == nil || !strings.Contains(err.Error(), "box hosts set fn-cloud --mode sandbox --keep 10m") {
		t.Fatalf("function-mode Pull err = %v", err)
	}

	// Switch hosts.json to sandbox mode and verify Pull extracts tar safely (dropping symlinks).
	sbHost := fleetHost{Name: "fn-cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tok, Mode: "sandbox", Priority: -1}
	a, _, _, _ = cloudDispatchTestApp(t, newFakeFleet(t), []fleetHost{sbHost}, srv.doHTTP)
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	content := []byte("report-ok\n")
	if err := tw.WriteHeader(&tar.Header{Name: "coverage/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "coverage/out.txt", Typeflag: tar.TypeReg, Size: int64(len(content)), Mode: 0o644}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "coverage/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd", Mode: 0o777}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	lookup, err := a.lookupJob(r.Job)
	if err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	srv.jobs[lookup.id.Bare].fileTar = tarBuf.Bytes()
	srv.mu.Unlock()

	localDir := t.TempDir()
	dest, err := a.Pull(context.Background(), r.Job, "coverage", localDir)
	if err != nil {
		t.Fatalf("sandbox Pull err = %v", err)
	}
	gotBytes, err := os.ReadFile(filepath.Join(dest, "out.txt"))
	if err != nil || string(gotBytes) != "report-ok\n" {
		t.Fatalf("pulled file = %q, err=%v", gotBytes, err)
	}
	if _, err := os.Lstat(filepath.Join(dest, "link")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("symlink was not dropped: %v", err)
	}

	// 409 gone from runner surfaces runner's message.
	srv.mu.Lock()
	srv.jobs[lookup.id.Bare].fileGone = true
	srv.mu.Unlock()
	if _, err := a.Pull(context.Background(), r.Job, "coverage", t.TempDir()); err == nil || !strings.Contains(err.Error(), "Sandbox is no longer kept") {
		t.Fatalf("gone Pull err = %v", err)
	}
}

// A runner names what it packs by its base name, and a Modal one deployed before #801 by its whole
// path. Both land at local/<base name>, and a name that leaves it writes nothing.
func TestCloudPullOfANestedPath(t *testing.T) {
	for _, tc := range []struct {
		remote string
		names  []string
		want   string // the file under local, or "" for an error
	}{
		{"out/a.txt", []string{"a.txt"}, "a.txt"},
		{"out/a.txt", []string{"out/a.txt"}, "a.txt"},
		{"out/deep", []string{"deep/", "deep/a.txt"}, "deep/a.txt"},
		{"out/deep", []string{"out/deep/", "out/deep/a.txt"}, "deep/a.txt"},
		{"out/out", []string{"out/", "out/out"}, "out/out"},
		{"out/out", []string{"out/out/", "out/out/out"}, "out/out"},
		{"out/a.txt", []string{"b.txt"}, ""},
		{"out/a.txt", []string{"../a.txt"}, ""},
		{"out/a.txt", []string{"/out/a.txt/../../../a.txt"}, ""},
	} {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, name := range tc.names {
			h := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: 3}
			if strings.HasSuffix(name, "/") {
				h.Typeflag, h.Size = tar.TypeDir, 0
			}
			if err := tw.WriteHeader(h); err != nil {
				t.Fatal(err)
			}
			if h.Size > 0 {
				tw.Write([]byte("hi\n"))
			}
		}
		tw.Close()
		c := &cloudHost{
			host: fleetHost{Name: "cloud", Kind: "modal", Endpoint: "https://runner.invalid", Mode: cloudModeSandbox},
			app:  &App{Warn: func(m string) { t.Log(m) }},
			do: func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(&buf)}, nil
			},
		}
		parent := t.TempDir()
		local := filepath.Join(parent, "local")
		dest, err := c.pullToDir(t.Context(), "repo.20261127-150405-a1b2", tc.remote, local)
		if tc.want == "" {
			left, _ := os.ReadDir(local)
			around, _ := os.ReadDir(parent)
			if err == nil || len(left) != 0 || len(around) != 1 {
				t.Errorf("%s from %q = %q, %v; left %v", tc.remote, tc.names, dest, err, left)
			}
			continue
		}
		if err != nil || dest != filepath.Join(local, path.Base(tc.remote)) {
			t.Errorf("%s from %q = %q, %v", tc.remote, tc.names, dest, err)
			continue
		}
		if raw, err := os.ReadFile(filepath.Join(local, filepath.FromSlash(tc.want))); string(raw) != "hi\n" {
			t.Errorf("%s from %q: %s = %q, %v", tc.remote, tc.names, tc.want, raw, err)
		}
	}
}

func TestCloudMCPBoxRunLongJobSpawnsWatcherAndDeliversCostNotice(t *testing.T) {
	srv := newFakeRunnerV1(t)
	srv.jobDelay = 120 * time.Millisecond
	tok := srv.writeTokenFile(t, t.TempDir(), "modal.json")
	hosts := []fleetHost{
		{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tok, Mode: "function", Priority: -1},
	}
	a, _, _, dir := cloudDispatchTestApp(t, newFakeFleet(t), hosts, srv.doHTTP)
	pusher := &fakePusher{}
	a.Getenv = func(k string) string {
		if k == "T3CODE_THREAD_ID" {
			return "t3-thread-1"
		}
		return ""
	}
	a.Push = pusher
	posts := &usagePosts{}
	a.Post, a.dashboardURL = posts.post, "https://pc.example.com"
	var spawned []string
	a.Spawn = func(_, job string) error {
		spawned = append(spawned, job)
		return nil
	}
	a.InlineWait = 25 * time.Millisecond

	callRun := func(pushArg *bool) (map[string]any, map[string]any) {
		args := map[string]any{
			"dir":     dir,
			"command": "go test ./...",
			"reason":  "Verify long cloud MCP run watcher and push delivery.",
		}
		if pushArg != nil {
			args["push"] = *pushArg
		}
		params, err := json.Marshal(map[string]any{
			"name":      "box_run",
			"arguments": args,
		})
		if err != nil {
			t.Fatal(err)
		}
		res := callTool(context.Background(), a, params, nil)
		rawSC, err := json.Marshal(res["structuredContent"])
		if err != nil {
			t.Fatal(err)
		}
		var sc map[string]any
		if err := json.Unmarshal(rawSC, &sc); err != nil {
			t.Fatal(err)
		}
		return res, sc
	}

	// Default push=true spawns watcher and returns running with push:true.
	res, sc := callRun(nil)
	if res["isError"] != false || sc["state"] != stateRunning || sc["push"] != true || sc["exitCode"] != nil {
		t.Fatalf("box_run >InlineWait = %+v", res)
	}
	jobID, _ := sc["job"].(string)
	if !slices.Equal(spawned, []string{jobID}) {
		t.Fatalf("spawned = %v, want [%s]", spawned, jobID)
	}

	srv.mu.Lock()
	for _, fj := range srv.jobs {
		fj.job.Report = passReport
	}
	srv.mu.Unlock()

	// Run Watch to completion; verify .ended has cloud Locator + Cost and notice includes cost line.
	if err := a.Watch(context.Background(), jobID); err != nil {
		t.Fatalf("Watch(%s) = %v", jobID, err)
	}
	if pusher.count() != 1 {
		t.Fatalf("pusher sent %d messages, want 1", pusher.count())
	}
	// The watcher saw the end, so it is the one to tell boxd (#753).
	if js := posts.jobs(); len(js) != 2 || js[0].State != dash.JobRunning || js[1].Key != js[0].Key ||
		js[1].State != dash.JobDone || js[1].Exit == nil || *js[1].Exit != 0 {
		t.Fatalf("job reports = %+v, want its start and its end", js)
	}
	notice := pusher.sent[0].msg
	if !strings.Contains(notice, "box: job "+jobID+" on cloud ended, exit 0") ||
		strings.Contains(notice, "cap left") || // box_job has the spend
		!strings.Contains(notice, "source ") || !strings.Contains(notice, strings.TrimSpace(passDigest)) ||
		strings.Contains(notice, "box_pull") {
		t.Fatalf("completion notice = %q", notice)
	}
	id, err := parseJobID(jobID)
	if err != nil {
		t.Fatal(err)
	}
	end, ok := a.readJobEnd(id, ".ended")
	if !ok || end.Locator == nil || end.Locator.Kind != "modal" || end.Locator.Endpoint != srv.endpoint() || end.Cost == nil || end.Cost.Host != "cloud" {
		t.Fatalf("saved .ended = %+v, ok=%v", end, ok)
	}

	// safetyNet and Hook handle cloud .ended notices seamlessly and validate cloud Locator.
	if err := os.Remove(a.statePath(jobID, ".notified")); err != nil {
		t.Fatal(err)
	}
	if net := a.safetyNet(""); !strings.Contains(net, jobID+" exit 0") {
		t.Fatalf("safetyNet = %q, want %s exit 0", net, jobID)
	}
	var hookOut bytes.Buffer
	a.Hook(strings.NewReader(`{"session_id":"s1"}`), &hookOut)
	if !strings.Contains(hookOut.String(), jobID+" on cloud ended, exit 0") || !a.exists(jobID, ".notified") {
		t.Fatalf("Hook output = %q, notified=%v", hookOut.String(), a.exists(jobID, ".notified"))
	}

	// Mismatched endpoint in Locator is rejected by readJobEnd / safetyNet / Hook.
	if err := os.Remove(a.statePath(jobID, ".notified")); err != nil {
		t.Fatal(err)
	}
	badEnd := end
	badEnd.Locator = &fleetHost{Kind: "modal", Endpoint: "https://other.example.com"}
	if err := writeJSON(a.statePath(jobID, ".ended"), badEnd); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.readJobEnd(id, ".ended"); ok {
		t.Fatal("readJobEnd accepted mismatched cloud Locator endpoint")
	}

	// Explicit push=false still avoids spawning watcher and box_job returns cost.
	// Mark job 1 delivered so the safety net leaves it alone, and give job 2
	// its own ID (the fake runner returns an existing job for a reused ID).
	a.markNotified(jobID, "test")
	a.Rand = func() string { return "c3d4" }
	spawned = nil
	falseVal := false
	res, sc = callRun(&falseVal)
	if res["isError"] != false || sc["state"] != stateRunning || sc["push"] != false || sc["exitCode"] != nil || len(spawned) != 0 {
		t.Fatalf("box_run push=false = %+v, spawned=%v", res, spawned)
	}
	jobID2, _ := sc["job"].(string)
	jobRes, jobData := lookupTool(t, a, jobID2, false)
	if jobRes["isError"] != false || jobData["state"] != stateDone || jobData["exitCode"] != 0.0 || jobData["cost"] == nil {
		t.Fatalf("box_job follow-up = %+v", jobRes)
	}
	if text := jobRes["content"].([]map[string]any)[0]["text"].(string); !strings.Contains(text, "cloud · ~$0.01 · ~$21.88 of $25.00 cap left") {
		t.Fatalf("box_job text missing cost line:\n%s", text)
	}
}

// A runner gives the GPU at one size, so any GPU run asks for that one and never lands on a CPU box.
func TestCloudStartAsksForTheGPUSize(t *testing.T) {
	srv := newFakeRunnerV1(t)
	host := fleetHost{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: srv.writeTokenFile(t, t.TempDir(), "modal.json"), Mode: "function"}
	a, _, _, dir := cloudDispatchTestApp(t, newFakeFleet(t), []fleetHost{host}, nil)
	ch, err := a.newCloudHost(host)
	if err != nil {
		t.Fatal(err)
	}
	for size, want := range map[string]string{"small+gpu": "gpu", "gpu": "gpu", "small": "small"} {
		ref := "20261127-150405-" + map[string]string{"small+gpu": "aaaa", "gpu": "bbbb", "small": "cccc"}[size]
		snap, err := snapshot(context.Background(), execRunner{}, dir, ref)
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(filepath.Dir(snap.bundle))
		prep := &fleetRun{repo: repo{Top: dir, Name: "lantern"}, ref: ref, snap: snap}
		if _, _, err := ch.start(context.Background(), RunOpts{Cmd: []string{"echo"}, Reason: testReason}, pickTestSize(t, size), prep, 0); err != nil {
			t.Fatal(err)
		}
		if got := srv.jobs["lantern."+ref].spec.Size; got != want {
			t.Errorf("a %s run asks the runner for %q, want %q", size, got, want)
		}
	}
}

func TestCloudStartContextCancelledMidUploadPreservesJobID(t *testing.T) {
	srv := newFakeRunnerV1(t)
	tok := srv.writeTokenFile(t, t.TempDir(), "modal.json")
	host := fleetHost{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tok, Mode: "function", Priority: -1}
	a, _, _, dir := cloudDispatchTestApp(t, newFakeFleet(t), []fleetHost{host}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		cancel()
		return nil, context.Canceled
	}
	ch, err := a.newCloudHost(host)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := snapshot(context.Background(), execRunner{}, dir, "20261127-150405-a1b2")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Dir(snap.bundle))

	wantID := requireQualifiedJobID(t, host, "lantern.20261127-150405-a1b2").ID
	prep := &fleetRun{repo: repo{Top: dir, Name: "lantern"}, ref: "20261127-150405-a1b2", snap: snap}
	r, away, err := ch.start(ctx, RunOpts{Cmd: []string{"echo"}, Reason: "Mid-upload cancel preserves job ID."}, pickTestSize(t, "medium"), prep, 0)
	if !errors.Is(err, context.Canceled) || away != nil || r.Job != wantID {
		t.Fatalf("start on ctx cancel = r:%+v away:%v err:%v (want Job=%s)", r, away, err, wantID)
	}
}

func TestCloudCostLineAndStructuredCost(t *testing.T) {
	for _, tc := range []struct {
		name string
		cost *cloudCost
		want string
	}{
		{
			name: "nil",
			cost: nil,
			want: "",
		},
		{
			name: "normal",
			cost: &cloudCost{Host: "cloud", Kind: "modal", USD: 0.012, MonthUSD: 3.12, CapUSD: 25, WarnAt: 0.75},
			want: "cloud · ~$0.01 · ~$21.88 of $25.00 cap left",
		},
		{
			name: "warning at warnAt",
			cost: &cloudCost{Host: "cloud", Kind: "modal", USD: 0.012, MonthUSD: 20.50, CapUSD: 25, WarnAt: 0.75},
			want: "warning: cloud · ~$0.01 · ~$4.50 of $25.00 cap left",
		},
		{
			name: "cap reached",
			cost: &cloudCost{Host: "cloud", Kind: "modal", USD: 0.012, MonthUSD: 25.00, CapUSD: 25, WarnAt: 0.75},
			want: "warning: cloud · ~$0.01 · monthly cap reached (~$25.00 of $25.00)",
		},
		{
			name: "uncapped",
			cost: &cloudCost{Host: "cloud", Kind: "modal", USD: 0.012, MonthUSD: 3.12},
			want: "cloud · ~$0.01 · ~$3.12 this month",
		},
	} {
		if got := costLine(tc.cost); got != tc.want {
			t.Errorf("%s: costLine = %q, want %q", tc.name, got, tc.want)
		}
	}

	// A sandbox notice has the box_pull guidance, and the cost only once it nears the cap.
	rec := jobRecord{Job: "h1~j", Host: &fleetHost{Name: "cloud", Kind: "modal", Mode: "sandbox"}}
	end := jobEnd{Code: 0, Cost: &cloudCost{Host: "cloud", Kind: "modal", USD: 0.012, MonthUSD: 3.12, CapUSD: 25, WarnAt: 0.75}}
	if msg := endMessage(rec, end); !strings.Contains(msg, "box_pull while the sandbox is kept") || strings.Contains(msg, "cap left") {
		t.Fatalf("sandbox endMessage = %q", msg)
	}
	end.Cost.MonthUSD = 20.5
	if msg := endMessage(rec, end); !strings.Contains(msg, "warning: cloud · ~$0.01 · ~$4.50 of $25.00 cap left") {
		t.Fatalf("sandbox endMessage near the cap = %q", msg)
	}

	// Verify Incus MCP box_run omits structured cost while cloud MCP box_run includes it,
	// and CLI box run prints the cost line.
	srv := newFakeRunnerV1(t)
	tok := srv.writeTokenFile(t, t.TempDir(), "modal.json")
	pc := &fakeFleetHost{remote: "pc", project: mode.Project, mode: "full", queueCapable: true, execStdout: "pc-ok\n"}
	ff := newFakeFleet(t, pc)
	ff.dashHosts["https://pc.example.com"] = pc
	httpRouter := func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.String(), srv.endpoint()) {
			return srv.doHTTP(req)
		}
		return ff.httpDo(req)
	}

	// Incus run: no cost in structuredContent.
	a, _, _, dir := cloudDispatchTestApp(t, ff, []fleetHost{
		{Name: "pc", Remote: "pc", Project: mode.Project, DashboardURL: "https://pc.example.com"},
	}, httpRouter)
	params, _ := json.Marshal(map[string]any{"name": "box_run", "arguments": map[string]any{"dir": dir, "command": "true", "reason": "Verify Incus omits cost."}})
	res := callTool(context.Background(), a, params, nil)
	rawSC, _ := json.Marshal(res["structuredContent"])
	if strings.Contains(string(rawSC), `"cost"`) {
		t.Fatalf("Incus structuredContent unexpectedly included cost: %s", rawSC)
	}

	// Cloud run via MCP and CLI: includes cost line and structuredContent.cost.
	a, out, errOut, dir := cloudDispatchTestApp(t, ff, []fleetHost{
		{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tok, Mode: "function", Priority: -1},
	}, httpRouter)
	params, _ = json.Marshal(map[string]any{"name": "box_run", "arguments": map[string]any{"dir": dir, "command": "true", "reason": "Verify cloud includes cost."}})
	res = callTool(context.Background(), a, params, nil)
	rawSC, _ = json.Marshal(res["structuredContent"])
	if !strings.Contains(string(rawSC), `"monthUSD":3.12`) {
		t.Fatalf("cloud structuredContent missing cost: %s", rawSC)
	}
	if text := res["content"].([]map[string]any)[0]["text"].(string); !strings.Contains(text, "cloud · ~$0.01 · ~$21.88 of $25.00 cap left") {
		t.Fatalf("cloud MCP text missing cost line:\n%s", text)
	}
	out.Reset()
	errOut.Reset()
	wd, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(wd)
	if c := run(context.Background(), a, []string{"run", "--reason", "Verify CLI prints cloud cost line.", "--", "true"}, nil); c != 0 {
		t.Fatalf("CLI box run exited %d: %s", c, errOut.String())
	}
	if !strings.Contains(errOut.String(), "box: cloud · ~$0.01 · ~$21.88 of $25.00 cap left") {
		t.Fatalf("CLI stderr missing cost line:\n%s", errOut.String())
	}
}

func TestCloudFleetJobsListingAndFollowUp(t *testing.T) {
	srv := newFakeRunnerV1(t)
	srv.mode = "sandbox"
	tok := srv.writeTokenFile(t, t.TempDir(), "modal.json")
	pcJobID := "lantern.20261127-140000-0001"

	cloudHostCfg := fleetHost{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tok, Mode: "sandbox", Priority: -1}
	pcHostCfg := fleetHost{Name: "pc", Remote: "pc", Project: mode.Project, DashboardURL: "https://pc.example.com"}

	// Seed a running and a done cloud job directly on fakeRunnerV1.
	tRun := time.Date(2026, 11, 27, 15, 10, 0, 0, time.UTC)
	tDone := time.Date(2026, 11, 27, 15, 4, 5, 0, time.UTC)
	zero := 0
	cloudRunID := "lantern.20261127-151000-c3d4"
	cloudDoneID := "lantern.20261127-150405-a1b2"
	srv.mu.Lock()
	srv.jobs[cloudRunID] = &fakeCloudJob{job: cloudJob{ID: cloudRunID, State: "running", StartedAt: &tRun, LogBytes: 120}}
	srv.jobs[cloudDoneID] = &fakeCloudJob{
		log: []byte("done-log\n"),
		job: cloudJob{ID: cloudDoneID, State: "done", Exit: &zero, StartedAt: &tDone, LogBytes: 9, Cost: &cloudJobCost{USD: 0.012}, Budget: &srv.budget},
	}
	srv.jobOrder = []string{cloudRunID, cloudDoneID}
	srv.mu.Unlock()

	ff := newFakeFleet(t)
	a, out, errOut, _ := cloudDispatchTestApp(t, ff, []fleetHost{pcHostCfg, cloudHostCfg}, func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.String(), srv.endpoint()) {
			return srv.doHTTP(req)
		}
		return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader("offline"))}, nil
	})
	a.R = lookupRunner(func(_ context.Context, cmd Cmd) (Result, error) {
		if len(cmd.Args) >= 3 && cmd.Args[2] == "list" {
			return Result{Stdout: `[{"name":"lantern","status":"Running"}]`}, nil
		}
		if len(cmd.Args) >= 3 && cmd.Args[2] == "exec" {
			return Result{Stdout: pcJobID + " done 0 12\n"}, nil
		}
		return Result{}, fmt.Errorf("unexpected Incus args %q", cmd.Args)
	})

	if c := run(context.Background(), a, []string{"jobs"}, nil); c != 0 {
		t.Fatalf("box jobs exited %d: %s", c, errOut.String())
	}
	wantCloudRunQ := requireQualifiedJobID(t, cloudHostCfg, cloudRunID).ID
	wantCloudDoneQ := requireQualifiedJobID(t, cloudHostCfg, cloudDoneID).ID
	wantPCQ := requireQualifiedJobID(t, pcHostCfg, pcJobID).ID
	cli := out.String()
	for _, want := range []string{"HOST", "cloud", "pc", wantCloudRunQ, wantCloudDoneQ, wantPCQ} {
		if !strings.Contains(cli, want) {
			t.Fatalf("box jobs output missing %q:\n%s", want, cli)
		}
	}

	// MCP box_job without id returns cloud + PC jobs with qualified IDs.
	res := callTool(context.Background(), a, json.RawMessage(`{"name":"box_job"}`), nil)
	text := res["content"].([]map[string]any)[0]["text"].(string)
	if res["isError"] != false || !strings.Contains(text, wantCloudRunQ+" on cloud running") || !strings.Contains(text, wantCloudDoneQ+" on cloud done (exit 0)") {
		t.Fatalf("MCP box_job list = %s", text)
	}

	// A follow-up box_job works directly with a qualified cloud ID.
	doneRes, doneData := lookupTool(t, a, wantCloudDoneQ, false)
	if doneRes["isError"] != false || doneData["state"] != stateDone || doneData["exitCode"] != 0.0 {
		t.Fatalf("follow-up box_job(%s) = %+v", wantCloudDoneQ, doneRes)
	}

	// --box skips cloud hosts and queries the default host only.
	out.Reset()
	if c := run(context.Background(), a, []string{"jobs", "--box", "lantern"}, nil); c != 0 {
		t.Fatalf("box jobs --box exited %d: %s", c, errOut.String())
	}
	if strings.Contains(out.String(), wantCloudDoneQ) || !strings.Contains(out.String(), pcJobID) {
		t.Fatalf("box jobs --box output = %q", out.String())
	}
}

func TestCloudStatusLinesAndWriteFleet(t *testing.T) {
	t.Run("writeFleet formats all cloud states and priority rules", func(t *testing.T) {
		var out strings.Builder
		writeFleet(&out, []fleetHostStatus{
			{
				Name: "pc", Remote: "pc", Project: "agents", Priority: 0,
				Reachable: true, Available: true, Mode: "full", Room: "2 medium", GPU: "free",
			},
			{
				Name: "cloud-ok", Kind: "modal", CloudMode: "function", Priority: -1,
				Reachable: true, Available: true, Running: 1, MaxConcurrent: 4,
				Budget: &cloudBudget{SpentUSD: 3.12, CapUSD: 25, WarnAt: 0.75},
			},
			{
				Name: "cloud-warn", Kind: "modal", CloudMode: "sandbox", Priority: -1,
				Reachable: true, Available: true, Running: 2, MaxConcurrent: 4,
				Budget: &cloudBudget{SpentUSD: 20.50, CapUSD: 25, WarnAt: 0.75},
			},
			{
				Name: "cloud-paused", Kind: "modal", CloudMode: "function", Priority: -1,
				Reachable: true, Available: false, Running: 0, MaxConcurrent: 4, Paused: true,
				Budget: &cloudBudget{SpentUSD: 3.12, CapUSD: 25, WarnAt: 0.75},
			},
			{
				Name: "cloud-capped", Kind: "modal", CloudMode: "function", Priority: -1,
				Reachable: true, Available: false, Running: 0, MaxConcurrent: 4,
				Budget: &cloudBudget{SpentUSD: 25.00, CapUSD: 25, WarnAt: 0.75},
			},
			{
				Name: "cloud-down", Kind: "modal", CloudMode: "function", Priority: -2,
				Reachable: false, Error: "dial tcp: connection refused",
			},
		})
		want := "hosts: 3 available, 5 of 6 reachable\n" +
			"  pc (pc/agents): priority 0, full, room 2 medium, GPU free, queue unknown\n" +
			"  cloud-ok (modal, function): priority -1, 1/4 running · ~$3.12 of $25.00 this month\n" +
			"  cloud-warn (modal, sandbox): priority -1, 2/4 running · ~$20.50 of $25.00 this month · warning\n" +
			"  cloud-paused (modal, function): priority -1, 0/4 running · ~$3.12 of $25.00 this month · paused\n" +
			"  cloud-capped (modal, function): priority -1, 0/4 running · ~$25.00 of $25.00 this month · cap reached\n" +
			"  cloud-down (modal, function): priority -2, unavailable (dial tcp: connection refused)\n"
		if out.String() != want {
			t.Fatalf("writeFleet:\n%s\nwant:\n%s", out.String(), want)
		}

		// Priority omitted when all hosts have priority 0.
		out.Reset()
		writeFleet(&out, []fleetHostStatus{
			{
				Name: "cloud", Kind: "modal", CloudMode: "function", Priority: 0,
				Reachable: true, Available: true, Running: 1, MaxConcurrent: 4,
				Budget: &cloudBudget{SpentUSD: 3.12, CapUSD: 25, WarnAt: 0.75},
			},
		})
		wantZero := "hosts: 1 available, 1 of 1 reachable\n" +
			"  cloud (modal, function): 1/4 running · ~$3.12 of $25.00 this month\n"
		if out.String() != wantZero {
			t.Fatalf("writeFleet zero priority:\n%s\nwant:\n%s", out.String(), wantZero)
		}
	})

	t.Run("box hosts, box status, and MCP box_status probe live cloud host", func(t *testing.T) {
		srv := newFakeRunnerV1(t)
		srv.mu.Lock()
		srv.jobs["lantern.20261127-150000-0001"] = &fakeCloudJob{job: cloudJob{ID: "lantern.20261127-150000-0001", State: "running"}}
		srv.mu.Unlock()
		tok := srv.writeTokenFile(t, t.TempDir(), "modal.json")
		pc := &fakeFleetHost{remote: "pc", project: mode.Project, mode: "full", queueCapable: true}
		ff := newFakeFleet(t, pc)
		ff.dashHosts["https://pc.example.com"] = pc
		hosts := []fleetHost{
			{Name: "pc", Remote: "pc", Project: mode.Project, DashboardURL: "https://pc.example.com"},
			{Name: "overflow", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tok, Mode: "function", Priority: -1},
		}
		a, out, _, _ := cloudDispatchTestApp(t, ff, hosts, func(req *http.Request) (*http.Response, error) {
			if strings.HasPrefix(req.URL.String(), srv.endpoint()) {
				return srv.doHTTP(req)
			}
			return ff.httpDo(req)
		})

		if c := run(context.Background(), a, []string{"hosts"}, nil); c != 0 {
			t.Fatalf("box hosts exited %d", c)
		}
		wantCloud := "  overflow (modal, function): priority -1, 1/4 running · ~$3.12 of $25.00 this month"
		if !strings.Contains(out.String(), wantCloud) {
			t.Fatalf("box hosts = %q, want %q", out.String(), wantCloud)
		}

		out.Reset()
		if c := run(context.Background(), a, []string{"status"}, nil); c != 0 {
			t.Fatalf("box status exited %d", c)
		}
		if !strings.Contains(out.String(), wantCloud) {
			t.Fatalf("box status = %q, want %q", out.String(), wantCloud)
		}

		res := callTool(context.Background(), a, json.RawMessage(`{"name":"box_status","arguments":{}}`), nil)
		text := res["content"].([]map[string]any)[0]["text"].(string)
		if res["isError"] != false || !strings.Contains(text, wantCloud) {
			t.Fatalf("MCP box_status = %s", text)
		}
	})
}

func TestCloudPauseResumeStopCLI(t *testing.T) {
	t.Run("pause, resume, and stop (pause before stop) on single cloud host", func(t *testing.T) {
		srv := newFakeRunnerV1(t)
		srv.mu.Lock()
		srv.jobs["repo.20261127-120000-0001"] = &fakeCloudJob{job: cloudJob{ID: "repo.20261127-120000-0001", State: "running"}}
		srv.jobs["repo.20261127-120000-0002"] = &fakeCloudJob{job: cloudJob{ID: "repo.20261127-120000-0002", State: "queued"}}
		srv.mu.Unlock()
		tok := srv.writeTokenFile(t, t.TempDir(), "modal.json")
		hosts := []fleetHost{
			{Name: "pc", Remote: "pc", Project: mode.Project},
			{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tok, Mode: "function", Priority: -1},
		}
		var order []string
		a, out, errOut, _ := cloudDispatchTestApp(t, newFakeFleet(t), hosts, func(req *http.Request) (*http.Response, error) {
			order = append(order, req.Method+" "+req.URL.Path)
			return srv.doHTTP(req)
		})

		if c := run(context.Background(), a, []string{"cloud", "pause"}, nil); c != 0 || strings.TrimSpace(out.String()) != "paused cloud" {
			t.Fatalf("pause = code:%d out:%q err:%q", c, out.String(), errOut.String())
		}
		srv.mu.Lock()
		pausedAfterPause := srv.paused
		srv.mu.Unlock()
		if !pausedAfterPause {
			t.Fatal("fake runner was not paused")
		}

		out.Reset()
		if c := run(context.Background(), a, []string{"cloud", "resume"}, nil); c != 0 || strings.TrimSpace(out.String()) != "resumed cloud" {
			t.Fatalf("resume = code:%d out:%q err:%q", c, out.String(), errOut.String())
		}
		srv.mu.Lock()
		pausedAfterResume := srv.paused
		srv.mu.Unlock()
		if pausedAfterResume {
			t.Fatal("fake runner stayed paused after resume")
		}

		order = nil
		out.Reset()
		if c := run(context.Background(), a, []string{"cloud", "stop"}, nil); c != 0 || strings.TrimSpace(out.String()) != "paused cloud and stopped 2 jobs" {
			t.Fatalf("stop = code:%d out:%q err:%q", c, out.String(), errOut.String())
		}
		if !slices.Equal(order, []string{"POST /v1/pause", "POST /v1/stop"}) {
			t.Fatalf("stop call order = %v, want [POST /v1/pause POST /v1/stop]", order)
		}
		srv.mu.Lock()
		pausedAfterStop := srv.paused
		runningAfterStop := srv.runningCountLocked()
		srv.mu.Unlock()
		if !pausedAfterStop || runningAfterStop != 0 {
			t.Fatalf("after stop: paused=%v running=%d, want true, 0", pausedAfterStop, runningAfterStop)
		}
	})

	t.Run("host selection errors and --host flag", func(t *testing.T) {
		// 0 cloud hosts.
		a, out, errOut, _ := cloudDispatchTestApp(t, newFakeFleet(t), []fleetHost{{Name: "pc", Remote: "pc", Project: mode.Project}}, nil)
		if c := run(context.Background(), a, []string{"cloud", "pause"}, nil); c != 1 || !strings.Contains(errOut.String(), "no cloud host configured") {
			t.Fatalf("0 cloud hosts = code:%d err:%q", c, errOut.String())
		}

		// >1 cloud hosts requires --host.
		s1 := newFakeRunnerV1(t)
		s2 := newFakeRunnerV1(t)
		tmp := t.TempDir()
		hosts := []fleetHost{
			{Name: "pc", Remote: "pc", Project: mode.Project},
			{Name: "cloud-a", Kind: "modal", Endpoint: s1.endpoint(), TokenFile: s1.writeTokenFile(t, tmp, "a.json"), Mode: "function", Priority: -1},
			{Name: "cloud-b", Kind: "modal", Endpoint: s2.endpoint(), TokenFile: s2.writeTokenFile(t, tmp, "b.json"), Mode: "function", Priority: -2},
		}
		a, out, errOut, _ = cloudDispatchTestApp(t, newFakeFleet(t), hosts, func(req *http.Request) (*http.Response, error) {
			if strings.HasPrefix(req.URL.String(), s1.endpoint()) {
				return s1.doHTTP(req)
			}
			return s2.doHTTP(req)
		})
		if c := run(context.Background(), a, []string{"cloud", "pause"}, nil); c != 1 || !strings.Contains(errOut.String(), "multiple cloud hosts configured") {
			t.Fatalf("multi cloud without --host = code:%d err:%q", c, errOut.String())
		}
		errOut.Reset()
		if c := run(context.Background(), a, []string{"cloud", "pause", "--host", "pc"}, nil); c != 1 || !strings.Contains(errOut.String(), "not a cloud host") {
			t.Fatalf("non-cloud --host = code:%d err:%q", c, errOut.String())
		}
		errOut.Reset()
		if c := run(context.Background(), a, []string{"cloud", "pause", "--host", "cloud-b"}, nil); c != 0 || strings.TrimSpace(out.String()) != "paused cloud-b" {
			t.Fatalf("--host cloud-b = code:%d out:%q err:%q", c, out.String(), errOut.String())
		}
		s1.mu.Lock()
		p1 := s1.paused
		s1.mu.Unlock()
		s2.mu.Lock()
		p2 := s2.paused
		s2.mu.Unlock()
		if p1 || !p2 {
			t.Fatalf("paused = s1:%v s2:%v, want false, true", p1, p2)
		}
	})
}

// usagePosts records box's best-effort POSTs to boxd's /api/cloud/usage.
type usagePosts struct {
	mu        sync.Mutex
	bodies    []dash.CloudUsageBody
	deadlines []time.Duration
	err       error
}

func (u *usagePosts) post(ctx context.Context, url string, body []byte) error {
	if !strings.HasSuffix(url, "/api/cloud/usage") {
		return nil
	}
	var b dash.CloudUsageBody
	if err := json.Unmarshal(body, &b); err != nil {
		return err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.bodies = append(u.bodies, b)
	if d, ok := ctx.Deadline(); ok {
		u.deadlines = append(u.deadlines, time.Until(d))
	}
	return u.err
}

func (u *usagePosts) got() []dash.CloudUsageBody {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.bodies)
}

func (u *usagePosts) jobs() []dash.Job {
	var js []dash.Job
	for _, b := range u.got() {
		if b.Job != nil {
			js = append(js, *b.Job)
		}
	}
	return js
}

func TestCloudUsageReportedToBoxdBestEffort(t *testing.T) {
	srv := newFakeRunnerV1(t)
	tok := srv.writeTokenFile(t, t.TempDir(), "modal.json")
	hosts := []fleetHost{{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tok, Mode: "sandbox", Priority: -1}}
	a, _, _, dir := cloudDispatchTestApp(t, newFakeFleet(t), hosts, srv.doHTTP)
	posts := &usagePosts{err: errors.New("boxd is down")}
	a.Post, a.dashboardURL = posts.post, "https://pc.example.com"

	// A failing boxd changes nothing about the run: the probe's report and the job end's are
	// both sent, and the job still passes.
	r, err := a.Run(context.Background(), RunOpts{Dir: dir, Cmd: []string{"go", "test"}, Reason: "Usage reports after a probe and a job end."})
	if err != nil || r.State != stateDone || r.Code != 0 || r.Host != "cloud" {
		t.Fatalf("Run = %+v, err=%v", r, err)
	}
	got := posts.got()
	if len(got) != 4 {
		t.Fatalf("posts = %d, want 4 (probe, job start, job end, usage after it)", len(got))
	}
	start, end := got[1].Job, got[2].Job
	if start == nil || end == nil || got[1].Validate() != nil || got[2].Validate() != nil {
		t.Fatalf("job posts = %+v, %+v", got[1], got[2])
	}
	if start.State != dash.JobRunning || start.Machine != "cloud/cloud" || start.Command != "go test" ||
		start.Reason != "Usage reports after a probe and a job end." || start.Size == "" || start.Agent.Session == "" {
		t.Fatalf("start = %+v", start)
	}
	if end.Key != start.Key || end.State != dash.JobDone || end.Exit == nil || *end.Exit != 0 || end.Machine != start.Machine {
		t.Fatalf("end = %+v, want %s done with exit 0", end, start.Key)
	}
	for _, b := range []dash.CloudUsageBody{got[0], got[3]} {
		h := b.Host
		if h == nil || h.Name != "cloud" || h.Kind != "modal" || h.Mode != "sandbox" || h.MaxConcurrent != 4 ||
			h.Budget == nil || h.Budget.CapUSD != 25 || h.Budget.CreditUSD != 30 || h.Budget.WarnAt != 0.75 || b.Validate() != nil {
			t.Fatalf("usage body = %+v (host %+v)", b, h)
		}
	}
	for _, d := range posts.deadlines {
		if d <= 0 || d > cloudUsageTimeout {
			t.Fatalf("usage post deadline %v, want within %v", d, cloudUsageTimeout)
		}
	}
	if len(posts.deadlines) != 4 {
		t.Fatalf("usage posts without a deadline: %v", posts.deadlines)
	}

	// No boxd to post to: nothing is sent and the probe is unchanged.
	a.Post = nil
	srv.mu.Lock()
	hits := srv.probeHits
	srv.mu.Unlock()
	ch, _ := a.newCloudHost(hosts[0])
	ch.reportUsage(context.Background(), "")
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.probeHits != hits {
		t.Fatal("reportUsage probed the runner with nowhere to report")
	}
}

func TestCloudPausedFromDashboardSkipsCloud(t *testing.T) {
	ctx := context.Background()
	srv := newFakeRunnerV1(t)
	tok := srv.writeTokenFile(t, t.TempDir(), "modal.json")
	pc := &fakeFleetHost{remote: "pc", project: mode.Project, mode: "mypc", queueCapable: true, cloudPaused: true}
	ff := newFakeFleet(t, pc)
	ff.dashHosts["https://pc.example.com"] = pc
	hosts := []fleetHost{
		{Name: "pc", Remote: "pc", Project: mode.Project, DashboardURL: "https://pc.example.com"},
		{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tok, Mode: "function", Priority: -1},
	}
	a, _, errOut, dir := cloudDispatchTestApp(t, ff, hosts, func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.String(), srv.endpoint()) {
			return srv.doHTTP(req)
		}
		return ff.httpDo(req)
	})
	r, err := a.Run(ctx, RunOpts{Dir: dir, Cmd: []string{"go", "test"}, Reason: "Cloud paused from the page must not launch."})
	srv.mu.Lock()
	starts := srv.startHits
	srv.mu.Unlock()
	if starts != 0 || r.Host == "cloud" {
		t.Fatalf("Run = %+v, err=%v: cloud started %d jobs while paused from the dashboard", r, err, starts)
	}
	if !strings.Contains(errOut.String(), cloudPausedWhy) {
		t.Fatalf("stderr %q doesn't say the cloud is paused from the dashboard", errOut.String())
	}
	// A run pinned to the cloud host probes no boxd host, and is paused all the same (#536).
	errOut.Reset()
	r, err = a.Run(ctx, RunOpts{Dir: dir, Host: "cloud", Cmd: []string{"go", "test"}, Reason: "A pinned cloud run must not launch while paused."})
	srv.mu.Lock()
	starts = srv.startHits
	srv.mu.Unlock()
	if starts != 0 || !strings.Contains(errOut.String(), cloudPausedWhy) {
		t.Fatalf("pinned Run = %+v, err=%v: cloud started %d jobs while paused; stderr %q", r, err, starts, errOut.String())
	}
	// box status agrees.
	if rep, err := a.fleetStatus(ctx, "", true); err != nil || len(rep.Hosts) != 2 || rep.Hosts[1].Available || rep.Hosts[1].Unavailable != cloudPausedWhy {
		t.Fatalf("status while paused from the page: %+v, %v", rep.Hosts, err)
	}

	// Resumed, the same fleet spills over to the cloud.
	pc.mu.Lock()
	pc.cloudPaused = false
	pc.mu.Unlock()
	r, err = a.Run(ctx, RunOpts{Dir: dir, Cmd: []string{"go", "test"}, Reason: "Cloud resumed from the page launches again."})
	if err != nil || r.Host != "cloud" || r.Code != 0 {
		t.Fatalf("resumed Run = %+v, err=%v", r, err)
	}

	// With a controller, box reads the pause there: boxd's copy, which can lag the controller
	// by a minute, is only for its page.
	pc.mu.Lock()
	pc.cloudPaused = true
	pc.mu.Unlock()
	ctl := httptest.NewServer(&controller.MemServer{HostToken: "host-secret", ClientToken: "client-secret"})
	t.Cleanup(ctl.Close)
	cfg, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	writeControllerConfigInDir(t, filepath.Join(cfg, "agent-box"), ctl.URL, "client-secret")
	viaFleet := a.HTTP
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.String(), ctl.URL) {
			return http.DefaultTransport.RoundTrip(req)
		}
		return viaFleet(req)
	}
	r, err = a.Run(ctx, RunOpts{Dir: dir, Cmd: []string{"go", "test"}, Reason: "The controller isn't paused, whatever boxd's copy says."})
	if err != nil || r.Host != "cloud" || r.Code != 0 {
		t.Fatalf("Run with a controller = %+v, err=%v", r, err)
	}
}

// Without a controller any boxd host's pause counts, whichever hosts the run may use.
func TestCloudPausedFromAHostTheRunLeavesOut(t *testing.T) {
	srv := newFakeRunnerV1(t)
	tok := srv.writeTokenFile(t, t.TempDir(), "modal.json")
	pc := &fakeFleetHost{remote: "pc", project: mode.Project, mode: "full", queueCapable: true, cloudPaused: true}
	pc2 := &fakeFleetHost{remote: "pc2", project: mode.Project, mode: "mypc", queueCapable: true}
	ff := newFakeFleet(t, pc, pc2)
	ff.dashHosts["https://pc.example.com"], ff.dashHosts["https://pc2.example.com"] = pc, pc2
	a, _, errOut, dir := cloudDispatchTestApp(t, ff, []fleetHost{
		{Name: "pc", Remote: "pc", Project: mode.Project, DashboardURL: "https://pc.example.com"},
		{Name: "pc2", Remote: "pc2", Project: mode.Project, DashboardURL: "https://pc2.example.com"},
		{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tok, Mode: "function", Priority: -1},
	}, func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.String(), srv.endpoint()) {
			return srv.doHTTP(req)
		}
		return ff.httpDo(req)
	})
	r, err := a.Run(context.Background(), RunOpts{Dir: dir, Host: "pc2,cloud", Cmd: []string{"go", "test"}, Reason: "A pin that leaves out the paused host must not launch."})
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if err != nil || r.Code != exitPaused || srv.startHits != 0 || !strings.Contains(errOut.String(), cloudPausedWhy) {
		t.Fatalf("Run = %+v, err=%v: cloud started %d jobs while paused; stderr %q", r, err, srv.startHits, errOut.String())
	}
}

// pcsDropAtLaunch turns hosts off when a run launches a box.
type pcsDropAtLaunch struct {
	Runner
	pcs []*fakeFleetHost
}

func (d pcsDropAtLaunch) Run(ctx context.Context, c Cmd) (Result, error) {
	if slices.Contains(c.Args, "launch") {
		for _, pc := range d.pcs {
			pc.mu.Lock()
			pc.unreachable = true
			pc.mu.Unlock()
		}
	}
	return d.Runner.Run(ctx, c)
}

// A pause the run has read holds for the rest of it. Here the PC that said so has room, drops off
// as the run starts there, and says nothing when the run turns to the cloud.
func TestCloudPauseHoldsForTheRun(t *testing.T) {
	for _, paused := range []bool{true, false} {
		t.Run(fmt.Sprintf("paused %v", paused), func(t *testing.T) {
			srv := newFakeRunnerV1(t)
			tok := srv.writeTokenFile(t, t.TempDir(), "modal.json")
			pc := &fakeFleetHost{remote: "pc", project: mode.Project, mode: "full", queueCapable: true, cloudPaused: paused}
			ff := newFakeFleet(t, pc)
			ff.dashHosts["https://pc.example.com"] = pc
			a, _, errOut, dir := cloudDispatchTestApp(t, ff, []fleetHost{
				{Name: "pc", Remote: "pc", Project: mode.Project, DashboardURL: "https://pc.example.com"},
				{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tok, Mode: "function", Priority: -2},
			}, func(req *http.Request) (*http.Response, error) {
				if strings.HasPrefix(req.URL.String(), srv.endpoint()) {
					return srv.doHTTP(req)
				}
				pc.mu.Lock()
				down := pc.unreachable
				pc.mu.Unlock()
				if down {
					return nil, errors.New("connection refused")
				}
				return ff.httpDo(req)
			})
			a.R = pcsDropAtLaunch{a.R, []*fakeFleetHost{pc}}
			r, err := a.Run(context.Background(), RunOpts{Dir: dir, Cmd: []string{"go", "test"}, Reason: "The pause was read before the PC dropped off."})
			srv.mu.Lock()
			defer srv.mu.Unlock()
			if want := map[bool]int{true: 0, false: 1}[paused]; !pc.unreachable || srv.startHits != want {
				t.Fatalf("Run = %+v, err=%v: PC off %v, cloud started %d jobs, want %d; stderr %q", r, err, pc.unreachable, srv.startHits, want, errOut.String())
			}
		})
	}
}

// The same, when the PC that said so isn't one the run may use, so only the run remembers it. It
// is read for the first cloud host, and is gone when the run turns to the second.
func TestCloudPauseFromOutsideThePinHoldsForTheRun(t *testing.T) {
	srv, srv2 := newFakeRunnerV1(t), newFakeRunnerV1(t)
	pc := &fakeFleetHost{remote: "pc", project: mode.Project, mode: "full", queueCapable: true, cloudPaused: true}
	pc2 := &fakeFleetHost{remote: "pc2", project: mode.Project, mode: "full", queueCapable: true}
	ff := newFakeFleet(t, pc, pc2)
	ff.dashHosts["https://pc.example.com"], ff.dashHosts["https://pc2.example.com"] = pc, pc2
	a, _, errOut, dir := cloudDispatchTestApp(t, ff, []fleetHost{
		{Name: "pc", Remote: "pc", Project: mode.Project, DashboardURL: "https://pc.example.com"},
		{Name: "pc2", Remote: "pc2", Project: mode.Project, DashboardURL: "https://pc2.example.com"},
		{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: srv.writeTokenFile(t, t.TempDir(), "modal.json"), Mode: "function"},
		{Name: "cloud2", Kind: "modal", Endpoint: srv2.endpoint(), TokenFile: srv2.writeTokenFile(t, t.TempDir(), "modal.json"), Mode: "function", Priority: -2},
	}, func(req *http.Request) (*http.Response, error) {
		for _, s := range []*fakeRunnerV1{srv, srv2} {
			if strings.HasPrefix(req.URL.String(), s.endpoint()) {
				return s.doHTTP(req)
			}
		}
		h := ff.dashHosts["https://"+req.URL.Host]
		h.mu.Lock()
		down := h.unreachable
		h.mu.Unlock()
		if down {
			return nil, errors.New("connection refused")
		}
		return ff.httpDo(req)
	})
	a.R = pcsDropAtLaunch{a.R, []*fakeFleetHost{pc, pc2}}
	r, err := a.Run(context.Background(), RunOpts{Dir: dir, Host: "pc2,cloud,cloud2", Cmd: []string{"go", "test"}, Reason: "The PC that paused the cloud is outside the pin."})
	if !pc.unreachable || srv.startHits+srv2.startHits != 0 || !strings.Contains(errOut.String(), "cloud2: "+cloudPausedWhy) {
		t.Fatalf("Run = %+v, err=%v: PC off %v, cloud started %d and %d jobs while paused; stderr %q", r, err, pc.unreachable, srv.startHits, srv2.startHits, errOut.String())
	}
}

// A PC whose Incus doesn't answer still has its say when its boxd does.
func TestCloudPausedFromAHostWithoutIncus(t *testing.T) {
	srv := newFakeRunnerV1(t)
	tok := srv.writeTokenFile(t, t.TempDir(), "modal.json")
	pc := &fakeFleetHost{remote: "pc", project: mode.Project, mode: "full", queueCapable: true, cloudPaused: true, unreachable: true}
	ff := newFakeFleet(t, pc)
	ff.dashHosts["https://pc.example.com"] = pc
	a, _, errOut, dir := cloudDispatchTestApp(t, ff, []fleetHost{
		{Name: "pc", Remote: "pc", Project: mode.Project, DashboardURL: "https://pc.example.com"},
		{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tok, Mode: "function", Priority: -2},
	}, func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.String(), srv.endpoint()) {
			return srv.doHTTP(req)
		}
		return ff.httpDo(req)
	})
	r, err := a.Run(context.Background(), RunOpts{Dir: dir, Cmd: []string{"go", "test"}, Reason: "Paused on a PC whose Incus is down."})
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.startHits != 0 || !strings.Contains(errOut.String(), cloudPausedWhy) {
		t.Fatalf("Run = %+v, err=%v: cloud started %d jobs while paused; stderr %q", r, err, srv.startHits, errOut.String())
	}
}

// A run that starts on a PC asks no other PC about the pause: one that is off takes 10 s to say
// nothing.
func TestCloudPauseIsAskedOnlyForACloudHost(t *testing.T) {
	srv := newFakeRunnerV1(t)
	tok := srv.writeTokenFile(t, t.TempDir(), "modal.json")
	pc := &fakeFleetHost{remote: "pc", project: mode.Project, mode: "full", queueCapable: true}
	ff := newFakeFleet(t, pc)
	ff.dashHosts["https://pc.example.com"] = pc
	var pc2Asked atomic.Int32
	a, _, errOut, dir := cloudDispatchTestApp(t, ff, []fleetHost{
		{Name: "pc", Remote: "pc", Project: mode.Project, DashboardURL: "https://pc.example.com"},
		{Name: "pc2", Remote: "pc2", Project: mode.Project, DashboardURL: "https://pc2.example.com"},
		{Name: "cloud", Kind: "modal", Endpoint: srv.endpoint(), TokenFile: tok, Mode: "function", Priority: -2},
	}, func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasPrefix(req.URL.String(), srv.endpoint()):
			return srv.doHTTP(req)
		case req.URL.Host == "pc2.example.com":
			pc2Asked.Add(1)
			return nil, errors.New("connection refused")
		}
		return ff.httpDo(req)
	})
	r, err := a.Run(context.Background(), RunOpts{Dir: dir, Host: "pc,cloud", Cmd: []string{"go", "test"}, Reason: "Starts on the PC it is pinned to."})
	if err != nil || r.Host != "pc" || pc2Asked.Load() != 0 {
		t.Fatalf("Run = %+v, err=%v: asked pc2 %d times; stderr %q", r, err, pc2Asked.Load(), errOut.String())
	}
}
