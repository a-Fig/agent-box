package boxd

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
)

// When a job ends boxd copies what it wrote and marks its box, and serves the copy once the box
// is gone. A box that has moved on to another job isn't marked.
func TestSavedFilesFreeTheBox(t *testing.T) {
	for _, tc := range []struct{ name, owner string }{{"its last job", ""}, {"another job since", "w.20261124-190000-ffff"}} {
		t.Run(tc.name, func(t *testing.T) {
			f, w, j := keptLogSetup(t, "output")
			job := j.Box + "." + j.ID
			owner, marked := job, true
			if tc.owner != "" {
				owner, marked = tc.owner, false
			}
			f.set(func() {
				f.ins[0].Config[jobrun.SetupKey] = jobrun.SetupValue(owner, t0)
				f.files = map[string]string{"w" + jobDir + "/" + job + ".saved.tgz": "archive"}
			})
			w.keepLog(j)
			f.mu.Lock()
			got := jobrun.FilesSaved(f.ins[0].Config)
			f.ins = nil
			f.mu.Unlock()
			if got != marked {
				t.Errorf("marked = %t, want %t", got, marked)
			}
			rec := httptest.NewRecorder()
			(&Server{W: w}).Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/jobs/"+url.PathEscape(j.Key)+"/saved", nil))
			if rec.Code != http.StatusOK || rec.Body.String() != "archive" {
				t.Errorf("saved: %d %q", rec.Code, rec.Body)
			}
		})
	}
}

// The test digest and timing outlive the box too, and a box whose report couldn't be read keeps
// its grace.
func TestSavedJobKeepsItsReport(t *testing.T) {
	for _, fail := range []bool{false, true} {
		f, w, j := keptLogSetup(t, "output")
		job := j.Box + "." + j.ID
		f.set(func() {
			f.ins[0].Config[jobrun.SetupKey] = jobrun.SetupValue(job, t0)
			f.files = map[string]string{"w" + jobDir + "/" + job + ".saved.tgz": "archive"}
			f.report = "1 2 3\nbWV0YQ==\n#box-digest go\n" + `{"Action":"fail","Package":"p","Test":"TestX"}` + "\n" + `{"Action":"fail","Package":"p"}` + "\n"
			if fail {
				f.reportErr = errors.New("exec failed")
			}
		})
		w.keepLog(j)
		f.mu.Lock()
		marked := jobrun.FilesSaved(f.ins[0].Config)
		f.mu.Unlock()
		if marked == fail {
			t.Errorf("fail %t: marked = %t", fail, marked)
		}
		if fail {
			continue
		}
		rec := httptest.NewRecorder()
		(&Server{W: w}).Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/jobs/"+url.PathEscape(j.Key)+"/report", nil))
		var got dash.JobReport
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Times != "1 2 3" || got.Meta != "bWV0YQ==" || !strings.Contains(got.Digest, "TestX") {
			t.Errorf("report: %d %s", rec.Code, rec.Body)
		}
	}
}

// A throwaway whose files are saved stops and gives its room at once; without the copy, or as a
// repo box, it waits.
func TestSavedThrowawayDoesNotWait(t *testing.T) {
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	now := r.c.now()
	in := idleFinished(t, r, "w", now.Add(-time.Second), false)
	in.Config[jobrun.ExpiresKey] = now.Add(jobrun.EndedKeep - time.Second).Format(time.RFC3339)
	if _, ok := r.w.idleStopJob(in, now); ok || len(r.w.spareBoxes([]Instance{in}, now)) != 0 {
		t.Fatal("a box without a saved copy lost its grace")
	}
	in.Config[jobrun.SetupKey] = jobrun.SetupUntil("w.1", now.Add(-time.Minute))
	in.Config[jobrun.SavedKey] = "w.1"
	if _, ok := r.w.idleStopJob(in, now); !ok {
		t.Error("a saved throwaway isn't stopped at once")
	}
	if len(r.w.spareBoxes([]Instance{in}, now)) != 1 {
		t.Error("a saved throwaway doesn't give its room")
	}
	delete(in.Config, jobrun.ThrowawayKey)
	if _, ok := r.w.idleStopJob(in, now); ok {
		t.Error("a repo box is stopped at once")
	}
}
