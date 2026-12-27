package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/a-Fig/agent-box/internal/dash"
)

// keptArchive is a gzipped tar as jobrun.KeepScript makes one.
func keptArchive(t *testing.T, files map[string]string, dirs ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, d := range dirs {
		tw.WriteHeader(&tar.Header{Name: d + "/", Typeflag: tar.TypeDir, Mode: 0o755})
	}
	for name, body := range files {
		tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))})
		tw.Write([]byte(body))
	}
	tw.WriteHeader(&tar.Header{Name: "dist/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	if err := tw.Close(); err != nil || gz.Close() != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A job whose box is gone still gives its keep paths, from boxd's copy, and says until when (#258).
func TestPullFallsBackToKeptFiles(t *testing.T) {
	const job = "my-repo.20261123-120000-0001"
	f := &fakePC{t: t, remotes: testRemotes, gone: map[string]bool{"my-repo": true}}
	a, out := testApp(f)
	archive := keptArchive(t, map[string]string{"out/report.txt": "report\n", "dist/sub/a": "bin\n"}, "dist", "dist/sub")
	var calls []string
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		calls = append(calls, req.URL.Path)
		rec := httptest.NewRecorder()
		switch req.URL.Path {
		case "/api/queue/" + job:
			json.NewEncoder(rec).Encode(dash.Job{Box: "my-repo", ID: "20261123-120000-0001", Key: "my-repo:key", State: dash.JobDone})
		case "/api/jobs/my-repo:key/kept":
			rec.Header().Set(dash.KeptUntilHeader, "2026-11-30T12:00:00Z")
			rec.Write(archive)
		default:
			rec.WriteHeader(404)
		}
		return rec.Result(), nil
	}
	local := t.TempDir()
	dest, err := a.Pull(context.Background(), job, "out/report.txt", local)
	if err != nil {
		t.Fatalf("Pull: %v\n%s\ncalls %v", err, out, calls)
	}
	if b, _ := os.ReadFile(dest); dest != filepath.Join(local, "report.txt") || string(b) != "report\n" {
		t.Fatalf("dest %s holds %q", dest, b)
	}
	if !strings.Contains(out.String(), "kept until 2026-11-30 12:00 UTC") {
		t.Errorf("no expiry said: %s", out)
	}
	dest, err = a.Pull(context.Background(), job, "dist", local)
	if err != nil {
		t.Fatalf("Pull dist: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "sub", "a")); string(b) != "bin\n" {
		t.Errorf("dist/sub/a = %q", b)
	}
	if _, err := os.Lstat(filepath.Join(dest, "link")); err == nil {
		t.Error("a link was kept")
	}
	// Pulled again, it says what is in the way, not that the box is gone.
	if _, err := a.Pull(context.Background(), job, "dist", local); err == nil || !strings.Contains(err.Error(), dest+" already exists") || strings.Contains(err.Error(), "Instance not found") {
		t.Errorf("pull onto an existing copy: %v", err)
	}
	// A path boxd didn't keep fails with the box's error and what was kept.
	_, err = a.Pull(context.Background(), job, "coverage.out", local)
	if err == nil || !strings.Contains(err.Error(), "Instance not found") || !strings.Contains(err.Error(), "the copy boxd kept of this job's files holds only dist, out") {
		t.Errorf("unkept path: %v", err)
	}
	if entries, _ := os.ReadDir(local); len(entries) != 2 {
		t.Errorf("local holds %d entries, want report.txt and dist", len(entries))
	}
}

// With no keep paths, a pull from a box that is gone gets what the job wrote: a path in the
// checkout, or an absolute one.
func TestPullFallsBackToSavedFiles(t *testing.T) {
	const job = "my-repo.20261123-120000-0001"
	f := &fakePC{t: t, remotes: testRemotes, gone: map[string]bool{"my-repo": true}}
	a, out := testApp(f)
	archive := keptArchive(t, map[string]string{"/work/my-repo/out/report.txt": "report\n", "/tmp/shots/a.png": "png\n"}, "/work/my-repo")
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		switch req.URL.Path {
		case "/api/queue/" + job:
			json.NewEncoder(rec).Encode(dash.Job{Box: "my-repo", ID: "20261123-120000-0001", Key: "my-repo:key", State: dash.JobDone})
		case "/api/jobs/my-repo:key/saved":
			rec.Write(archive)
		default:
			rec.WriteHeader(404)
		}
		return rec.Result(), nil
	}
	for remote, want := range map[string]string{"out/report.txt": "report\n", "/work/my-repo/out/report.txt": "report\n", "/tmp/shots/a.png": "png\n"} {
		dest, err := a.Pull(context.Background(), job, remote, t.TempDir())
		if err != nil {
			t.Fatalf("Pull %s: %v\n%s", remote, err, out)
		}
		if b, _ := os.ReadFile(dest); string(b) != want {
			t.Errorf("%s = %q", remote, b)
		}
	}
	dest, err := a.Pull(context.Background(), job, "/tmp", t.TempDir())
	if err != nil {
		t.Fatalf("Pull /tmp: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "shots", "a.png")); string(b) != "png\n" {
		t.Errorf("/tmp/shots/a.png = %q", b)
	}
	if !strings.Contains(out.String(), "what the job wrote and what git doesn't track") {
		t.Errorf("the pull didn't say what the copy holds: %s", out)
	}
	if _, err := a.Pull(context.Background(), job, "f.txt", t.TempDir()); err == nil || !strings.Contains(err.Error(), "copy has nothing at") {
		t.Errorf("a path the job didn't write: %v", err)
	}
}

// With no copy, a pull fails as it did before.
func TestPullWithoutKeptFilesKeepsTheBoxError(t *testing.T) {
	f := &fakePC{t: t, remotes: testRemotes, gone: map[string]bool{"my-repo": true}}
	a, _ := testApp(f)
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.WriteHeader(404)
		return rec.Result(), nil
	}
	_, err := a.Pull(context.Background(), "my-repo.20261123-120000-0001", "out", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "Instance not found") || strings.Contains(err.Error(), "kept") {
		t.Errorf("err = %v", err)
	}
}

func TestCheckKeep(t *testing.T) {
	if err := checkKeep([]string{"out/report.xml", "dist", ".coverage"}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", ".", "..", "../x", "/tmp/x", "a/../b", "./a", "a/", `C:\x`, "a\\b"} {
		if checkKeep([]string{bad}) == nil {
			t.Errorf("keep %q accepted", bad)
		}
	}
	if checkKeep(make([]string, maxKeep+1)) == nil {
		t.Error("too many paths accepted")
	}
}

// Overlapping keep paths store a file twice; the pull takes it, with its mode.
func TestExtractKeptOverlap(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, body := range []string{"first\n", "second\n"} {
		tw.WriteHeader(&tar.Header{Name: "out/run.sh", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(body))})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	staging := t.TempDir()
	top, matched, err := (&App{}).extractKept(&buf, "out", staging)
	if err != nil || !matched || strings.Join(top, ",") != "out" {
		t.Fatalf("extract: %v %v %v", top, matched, err)
	}
	p := filepath.Join(staging, "out", "run.sh")
	if b, _ := os.ReadFile(p); string(b) != "second\n" {
		t.Errorf("run.sh = %q", b)
	}
	if st, err := os.Stat(p); err != nil || (runtime.GOOS != "windows" && st.Mode().Perm()&0o100 == 0) {
		t.Errorf("mode %v, %v", st, err)
	}
}

// A job boxd knows with no kept copy says so beside the box's error.
func TestPullSaysNoKeptCopy(t *testing.T) {
	const job = "my-repo.20261123-120000-0001"
	f := &fakePC{t: t, remotes: testRemotes, gone: map[string]bool{"my-repo": true}}
	a, _ := testApp(f)
	a.HTTP = func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		if req.URL.Path == "/api/queue/"+job {
			json.NewEncoder(rec).Encode(dash.Job{Box: "my-repo", ID: "20261123-120000-0001", Key: "my-repo:key", State: dash.JobDone})
		} else {
			rec.WriteHeader(404)
		}
		return rec.Result(), nil
	}
	_, err := a.Pull(context.Background(), job, "out", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "Instance not found") || !strings.Contains(err.Error(), "no kept copy") {
		t.Errorf("err = %v", err)
	}

	f.gone = nil // the box is there, but reads from it keep dropping
	f.readDrops = map[string]int{"pc:my-repo/work/.box/" + job + ".repo": pullTries}
	_, err = a.Pull(context.Background(), job, "out", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "run box pull again") || strings.Contains(err.Error(), "rerun the job") {
		t.Errorf("after dropped reads, err = %v, want only the advice to pull again", err)
	}
}
