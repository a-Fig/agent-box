package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

const stoppedJob = "my-repo.20261123-110000-beef"

func stoppedJobFile(ext string) string { return "pc:my-repo" + workRoot + "/.box/" + stoppedJob + ext }

// boxd stops a box 3 minutes after its last job, one that died included
// (#384). box job then reads the log and any .exit from the stopped box's
// disk instead of saying to reattach, which can't work there (#389).
func TestJobOnAStoppedBox(t *testing.T) {
	t.Run("died", func(t *testing.T) {
		f := &fakePC{t: t, insts: []instance{{Name: "my-repo", Status: "Stopped"}},
			files: map[string]string{stoppedJobFile(".log"): "building\nkilled\n"}}
		a, out := testApp(f)
		r, err := a.Job(context.Background(), stoppedJob, 0)
		if err == nil || !strings.Contains(err.Error(), "died without an exit code") || r.State != jobDied || r.Code != 1 {
			t.Fatalf("Job = %+v, %v\n%s", r, err, out)
		}
		if s := out.String(); !strings.Contains(s, "building\nkilled\n") || strings.Contains(s, "reattach") || strings.Contains(err.Error(), "reattach") {
			t.Errorf("want the log and no reattach:\n%s", s)
		}
		if strings.Contains(f.callList(), "start") {
			t.Errorf("started the box to read a log: %s", f.callList())
		}
	})
	t.Run("ended before the box stopped", func(t *testing.T) {
		f := &fakePC{t: t, insts: []instance{{Name: "my-repo", Status: "Stopped"}},
			files: map[string]string{stoppedJobFile(".log"): "ok\n", stoppedJobFile(".exit"): "3\n"}}
		a, out := testApp(f)
		a.StateDir = t.TempDir()
		r, err := a.Job(context.Background(), stoppedJob, 0)
		if err != nil || r.State != stateDone || r.Code != 3 || !strings.Contains(out.String(), "ok\n") {
			t.Fatalf("Job = %+v, %v\n%s", r, err, out)
		}
		if end, ok := a.recordedEnd(stoppedJob); !ok || end.Code != 3 || end.Tail != "ok\n" {
			t.Errorf("recorded end = %+v, %t", end, ok)
		}
		if strings.Contains(f.callList(), "start") || strings.Contains(f.callList(), "delete") {
			t.Errorf("touched the box: %s", f.callList())
		}
	})
	t.Run("digest and timing from boxd", func(t *testing.T) {
		for _, gone := range []bool{false, true} {
			f := &fakePC{t: t, remotes: testRemotes, insts: []instance{{Name: "my-repo", Status: "Stopped"}},
				files: map[string]string{stoppedJobFile(".log"): "ok\n", stoppedJobFile(".exit"): "3\n"}}
			if gone {
				f.insts, f.files, f.gone = nil, nil, map[string]bool{"my-repo": true}
			}
			a, out := testApp(f)
			a.StateDir = t.TempDir()
			exit := 3
			a.HTTP = func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				switch req.URL.Path {
				case "/api/queue/" + stoppedJob:
					json.NewEncoder(rec).Encode(dash.Job{Box: "my-repo", ID: "20261123-110000-beef", Key: "k", State: dash.JobDone, Exit: &exit})
				case "/api/jobs/k/report":
					json.NewEncoder(rec).Encode(dash.JobReport{Times: "0 1000 2000", Digest: "FAIL: 1 test\n"})
				default:
					rec.WriteHeader(404)
				}
				return rec.Result(), nil
			}
			r, err := a.Job(context.Background(), stoppedJob, 0)
			if err != nil || r.Code != 3 || r.Digest != "FAIL: 1 test\n" || r.Timing == "" {
				t.Errorf("gone %t: Job = %+v, %v\n%s", gone, r, err, out)
			}
		}
	})
	t.Run("after a broken follow", func(t *testing.T) {
		f := &fakePC{t: t, insts: []instance{{Name: "my-repo", Status: "Running"}},
			files: map[string]string{stoppedJobFile(".log"): "building\nkilled\n"}}
		a, out := testApp(f)
		a.WatchPoll = time.Millisecond
		follows := 0
		a.R = lookupRunner(func(ctx context.Context, c Cmd) (Result, error) {
			if isScript(c, "# follow") {
				follows++
				if follows == 1 { // the connection drops, then boxd stops the box
					io.WriteString(c.Stdout, "building\n")
					return Result{}, errors.New("connection reset")
				}
				f.mu.Lock()
				f.insts[0].Status = "Stopped"
				f.mu.Unlock()
			}
			return f.Run(ctx, c)
		})
		r, err := a.Job(context.Background(), stoppedJob, 0)
		if err == nil || r.State != jobDied || strings.Count(out.String(), "building") != 1 || !strings.Contains(out.String(), "killed\n") {
			t.Fatalf("Job = %+v, %v\n%s", r, err, out)
		}
	})
	t.Run("box_job", func(t *testing.T) {
		f := &fakePC{t: t, insts: []instance{{Name: "my-repo", Status: "Stopped"}},
			files: map[string]string{stoppedJobFile(".log"): "killed\n"}}
		a, _ := testApp(f)
		a.HTTP = func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		}
		res := callTool(context.Background(), a, json.RawMessage(`{"name":"box_job","arguments":{"id":"`+stoppedJob+`"}}`), nil)
		b, _ := json.Marshal(res["structuredContent"])
		var sc struct {
			State, Tail, Error string
		}
		json.Unmarshal(b, &sc)
		if sc.State != jobDied || !strings.Contains(sc.Tail, "killed\n") || strings.Contains(sc.Error, "reattach") {
			t.Errorf("box_job = %s", b)
		}
	})
}

// A box that is running, or a PC out of reach, keeps attach's answer: the
// job may still be running, so its files aren't read as its end.
func TestJobOnAStoppedBoxLeavesARunningOrUnreachableJobAlone(t *testing.T) {
	files := map[string]string{stoppedJobFile(".log"): "partial\n"}
	t.Run("running", func(t *testing.T) {
		f := &fakePC{t: t, insts: []instance{{Name: "my-repo", Status: "Running"}}, block: true, files: files}
		a, out := testApp(f)
		r, err := a.Job(context.Background(), stoppedJob, 50*time.Millisecond)
		if err != nil || r.State != stateDetached || len(f.pulls) != 0 {
			t.Fatalf("Job = %+v, %v, pulls %q\n%s", r, err, f.pulls, out)
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		f := &fakePC{t: t, insts: []instance{{Name: "my-repo", Status: "Running"}}, listErr: true, followErr: 1000, files: files}
		a, out := testApp(f)
		a.WatchPoll = time.Millisecond
		r, err := a.Job(context.Background(), stoppedJob, 0)
		if err != nil || r.State == jobDied || r.State == stateDone || len(f.pulls) != 0 {
			t.Fatalf("Job = %+v, %v, pulls %q\n%s", r, err, f.pulls, out)
		}
	})
	t.Run("gone", func(t *testing.T) {
		f := &fakePC{t: t, gone: map[string]bool{"my-repo": true}, files: files}
		a, out := testApp(f)
		r, err := a.Job(context.Background(), stoppedJob, 0)
		if err == nil || r.State == jobDied || len(f.pulls) != 0 {
			t.Fatalf("Job = %+v, %v, pulls %q\n%s", r, err, f.pulls, out)
		}
	})
}

// boxd records a job as lost when its box stopped before boxd read the
// exit. The log page then takes the .exit on the stopped box's disk.
func TestStoppedJobLogPageUsesTheExitOnDisk(t *testing.T) {
	a, _, west, _ := lookupTestApp(t, "agents")
	id := requireQualifiedJobID(t, west, testBareJobID)
	_, suffix, _ := strings.Cut(id.Bare, ".")
	j := dash.Job{Box: id.Box, ID: suffix, BoxUID: "west-original", State: dash.JobLost, StartedAt: jobStart(id.Bare)}
	j.Key = dash.JobKey(j.Box, j.ID, j.StartedAt)
	a.R = lookupRunner(func(_ context.Context, c Cmd) (Result, error) {
		if len(c.Args) > 3 && c.Args[2] == "file" && strings.HasSuffix(c.Args[4], ".exit") {
			return Result{Stdout: "0\n"}, nil
		}
		return Result{Code: 1, Stderr: notRunning}, nil
	})
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		var body any = j
		if strings.HasSuffix(req.URL.Path, "/log") {
			body = dash.LogChunk{Stopped: true, Data: "ok\n", Offset: 3, LogBytes: 3, EOF: true}
		}
		raw, _ := json.Marshal(body)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	}
	lookup, err := a.lookupJob(id.ID)
	if err != nil {
		t.Fatal(err)
	}
	p, end, err := lookup.page(context.Background(), 0, 0)
	if err != nil || end != nil || p.State != jobDone || p.Code == nil || *p.Code != 0 || p.Text != "ok\n" {
		t.Fatalf("page = %+v, end %+v, %v", p, end, err)
	}
}
