package boxd

import (
	"context"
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
	"github.com/a-Fig/agent-box/internal/mode"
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

// A cancelled job saves nothing, and its box doesn't wait for a pull. A job that ended by itself
// without a saved copy leaves its box the grace.
func TestCancelledJobFreesTheBox(t *testing.T) {
	for exit, want := range map[int]bool{130: true, 1: false} {
		f, w, j := keptLogSetup(t, "output")
		j.Exit = &exit
		f.set(func() { f.ins[0].Config[jobrun.SetupKey] = jobrun.SetupValue(j.Box+"."+j.ID, t0) })
		w.keepLog(j)
		f.mu.Lock()
		got := jobrun.FilesSaved(f.ins[0].Config)
		f.mu.Unlock()
		if got != want {
			t.Errorf("exit %d: marked = %t, want %t", exit, got, want)
		}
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

// A launch reserves setup for 10 minutes. Once a throwaway's job is saved, its own reservation
// doesn't keep the box up; another job's does, also one made during the stop's checks. On a repo
// box the reservation's end can be another run's, so it still counts (#640).
func TestSavedThrowawayStopsInsideItsLaunchReservation(t *testing.T) {
	for _, tc := range []struct {
		name, want string
	}{{"its own", "Stopped"}, {"another job's", "Running"}, {"another job's during the checks", "Running"},
		{"not saved", "Running"}, {"a repo box", "Running"}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full", "limits.memory": "24GiB"})
			ctx := context.Background()
			sz, _ := mode.LookupSize("small")
			flags, _ := jobrun.LaunchFlags(sz, t0.Add(idleTTL), tc.name != "a repo box", "-c", jobrun.SetupKey+"="+jobrun.SetupValue(nowJob, t0))
			in := inst(nowBox, "Running", "small", t0)
			in.Config = map[string]string{"volatile.uuid": "u1"}
			for i := 1; i < len(flags); i++ {
				if key, value, ok := strings.Cut(flags[i], "="); ok && flags[i-1] == "-c" {
					in.Config[key] = value
				}
			}
			r.f.set(func() {
				r.f.ins = []Instance{in}
				r.f.jobs[nowBox] = []fakeJob{{name: nowJob, state: "running", log: "x", meta: metaJSON}}
			})
			r.poll()
			r.c.add(30 * time.Second)
			r.f.set(func() {
				j := &r.f.jobs[nowBox][0]
				j.state, j.exit, j.endedAt = "done", "0", r.c.now().Unix()
			})
			r.poll()
			for range 200 { // the end's own check replaces a throwaway's protected expiry
				if got, _ := r.f.instance(nowBox); tc.name == "a repo box" || got.Config[jobrun.ExpiresKey] != jobrun.ProtectedExpiry {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			j, ok := r.w.Hist.LastEnded(in)
			if !ok {
				t.Fatal("the job's end isn't recorded")
			}
			if tc.name != "its own" {
				r.c.add(idleStopAfter) // so only a reservation keeps it up
			}
			if tc.name == "a repo box" {
				// The reaper leaves a repo box's expiry alone while its setup is reserved, so set the idle one.
				r.f.set(func() { r.f.ins[0].Config[jobrun.ExpiresKey] = r.c.now().Add(idleTTL).Format(time.RFC3339) })
			}
			if tc.name != "not saved" {
				if err := r.w.markSaved(ctx, j); err != nil {
					t.Fatal(err)
				}
			}
			reserve := func() {
				r.f.set(func() { r.f.ins[0].Config[jobrun.SetupKey] = jobrun.SetupValue(nextJob, r.c.now()) })
			}
			switch tc.name {
			case "another job's":
				reserve()
			case "another job's during the checks":
				r.w.Incus = interceptFileRange{Incus: r.f, afterRead: reserve}
			}
			r.poll()
			r.w.coolIdleBoxes(ctx)
			got, _ := r.f.instance(nowBox)
			if got.Status != tc.want {
				t.Fatalf("%s, want %s: %v", got.Status, tc.want, got.Config)
			}
			if tc.want == "Running" && got.Config[jobrun.ThrowawayStopKey] != "" {
				t.Errorf("a stop reservation stayed: %v", got.Config)
			}
		})
	}
}
