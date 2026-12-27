package boxd

import (
	"context"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
)

// A job's kept files are served by its key after its box is replaced by one running another job,
// and never the new job's (#258).
func TestKeptFilesServeAfterTheBoxIsReused(t *testing.T) {
	f, w, j := keptLogSetup(t, "output")
	f.set(func() {
		f.files = map[string]string{"w" + jobDir + "/w." + j.ID + ".files.tgz": "the old job's archive"}
	})
	if err := w.Logs.KeepFiles(context.Background(), f, j, keptArchive); err != nil {
		t.Fatal(err)
	}
	f.set(func() {
		f.ins[0].Config["volatile.uuid"] = "replacement"
		f.files["w"+jobDir+"/w."+j.ID+".files.tgz"] = "the new box's archive"
	})
	h := (&Server{W: w}).Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/jobs/"+url.PathEscape(j.Key)+"/kept", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "the old job's archive" {
		t.Fatalf("kept: %d %q", rec.Code, rec.Body)
	}
	until, err := time.Parse(time.RFC3339, rec.Header().Get(dash.KeptUntilHeader))
	if err != nil || until.Before(w.Logs.Now().Add(jobrun.KeptFor-time.Hour)) {
		t.Errorf("kept until %v, %v", until, err)
	}
	// A replaced box gives nothing to keep.
	if err := w.Logs.KeepFiles(context.Background(), f, j, keptArchive); err != fs.ErrNotExist {
		t.Errorf("keep from a replaced box: %v", err)
	}
}

// Kept files last as long as the job's .meta says, and 7 days when it says nothing (#855).
func TestKeptFilesLastAsLongAsTheJobAsked(t *testing.T) {
	for meta, want := range map[string]time.Duration{
		`{"v":1,"keepSec":172800}`:   48 * time.Hour,
		`{"v":1,"keepSec":604800}`:   jobrun.KeptFor,
		`{"v":1}`:                    jobrun.KeptFor,
		`{"v":1,"keepSec":60480000}`: jobrun.KeptFor,
		`{"v":1,"keepSec":-1}`:       jobrun.KeptFor,
		`not JSON`:                   jobrun.KeptFor,
	} {
		f, w, j := keptLogSetup(t, "output")
		now := time.Now()
		w.Logs.Now = func() time.Time { return now }
		f.set(func() {
			f.files = map[string]string{
				"w" + jobDir + "/w." + j.ID + ".files.tgz": "archive",
				"w" + jobDir + "/w." + j.ID + ".meta":      meta,
			}
		})
		if err := w.Logs.KeepFiles(context.Background(), f, j, keptArchive); err != nil {
			t.Fatal(err)
		}
		file, until, err := w.Logs.Files(j, keptArchive)
		if err != nil {
			t.Fatal(err)
		}
		file.Close()
		if d := until.Sub(now.Add(want)).Abs(); d > time.Minute {
			t.Errorf("%s: kept until %v, off by %v", meta, until, d)
		}
		now = now.Add(want + time.Minute)
		if _, _, err := w.Logs.Files(j, keptArchive); err == nil {
			t.Errorf("%s: served after %v", meta, want)
		}
	}
}

// A run that kept nothing has no archive, and the endpoint says so.
func TestKeptFilesNoneKept(t *testing.T) {
	f, w, j := keptLogSetup(t, "output")
	if err := w.Logs.KeepFiles(context.Background(), f, j, keptArchive); err != fs.ErrNotExist {
		t.Fatalf("keep with no archive: %v", err)
	}
	rec := httptest.NewRecorder()
	(&Server{W: w}).Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/jobs/"+url.PathEscape(j.Key)+"/kept", nil))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "kept no files") {
		t.Fatalf("kept: %d %s", rec.Code, rec.Body)
	}
}

func TestKeptFilesPrune(t *testing.T) {
	dir := t.TempDir()
	now := t0.Add(30 * 24 * time.Hour)
	k := &LogKeeper{Dir: dir, Now: func() time.Time { return now }}
	put := func(name string, size int64, age time.Duration) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0o600); err != nil || os.Truncate(p, size) != nil { // sparse
			t.Fatal(err)
		}
		os.Chtimes(p, now.Add(-age), now.Add(-age))
	}
	put("old.20261101-000000-aaaa.files.tgz", 10, jobrun.KeptFor+time.Hour)
	put("a.20261120-000000-bbbb.files.tgz", keptFilesMax/2+1, 3*time.Hour)
	put("b.20261121-000000-cccc.files.tgz", keptFilesMax/2, 2*time.Hour)
	put("c.20261122-000000-dddd.files.tgz", 10, time.Hour)
	k.mu.Lock()
	k.pruneFiles(keptArchive)
	k.mu.Unlock()
	left, _ := filepath.Glob(filepath.Join(dir, "*.files.tgz"))
	var names []string
	for _, p := range left {
		names = append(names, filepath.Base(p))
	}
	if got := strings.Join(names, " "); got != "b.20261121-000000-cccc.files.tgz c.20261122-000000-dddd.files.tgz" {
		t.Fatalf("left %s", got)
	}
	// An expired archive isn't served even before a prune removes it.
	put("d.20261123-000000-eeee.files.tgz", 10, jobrun.KeptFor+time.Minute)
	if _, _, err := k.Files(dash.Job{Box: "d", ID: "20261123-000000-eeee"}, keptArchive); err == nil {
		t.Error("served an expired archive")
	}
}
