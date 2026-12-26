package boxd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// cacheSocket is a Socket whose cache volume has used of total bytes.
func cacheSocket(used, total int64) *Socket {
	return handlerSocket(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"metadata":{"usage":{"used":%d,"total":%d}}}`, used, total)
	})
}

func handlerSocket(h http.HandlerFunc) *Socket {
	return &Socket{Proj: "agents", client: &http.Client{Transport: handlerTransport{h}}}
}

func writeAgedFile(t *testing.T, path string, size int, age time.Duration) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	mt := time.Now().Add(-age)
	if err := os.Chtimes(path, mt, mt); err != nil {
		t.Fatal(err)
	}
}

func wantFiles(t *testing.T, exist bool, dir string, rels ...string) {
	t.Helper()
	for _, rel := range rels {
		if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel))); exist && err != nil || !exist && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: %v, want it there: %v", rel, err, exist)
		}
	}
}

func TestTrimGoCache(t *testing.T) {
	vol := t.TempDir()
	gb := filepath.Join(vol, "go-build")
	writeAgedFile(t, filepath.Join(gb, "0a", "oldest-a"), 100, 48*time.Hour)
	writeAgedFile(t, filepath.Join(gb, "00", "older-d"), 300, 24*time.Hour)
	writeAgedFile(t, filepath.Join(gb, "ff", "mid-d"), 200, 10*time.Hour)
	writeAgedFile(t, filepath.Join(gb, "ff", "recent-d"), 500, 3*time.Hour)
	foreign := []string{"0b/dir-d/child", "0b/dir-d/child-d", "trim.txt", "zz/nothex-d", "00/notentry.tmp"}
	for _, rel := range foreign {
		writeAgedFile(t, filepath.Join(gb, rel), 500, 72*time.Hour)
	}
	// A name that isn't UTF-8 once ended the whole trim.
	for _, bad := range []string{"\xff", "ff/\xff"} {
		if err := os.Mkdir(filepath.Join(gb, bad), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var logged string
	trim := func(used int64, dryRun bool) {
		t.Helper()
		logged = ""
		err := TrimGoCache(context.Background(), cacheSocket(used, 1000), vol, dryRun, func(format string, args ...any) { logged = fmt.Sprintf(format, args...) })
		if err != nil {
			t.Fatal(err)
		}
	}

	trim(740, false) // under 75%
	if logged != "" {
		t.Errorf("under the limit: %q", logged)
	}
	trim(800, true)
	if !strings.Contains(logged, "would trim 2 /cache/go-build entries") {
		t.Errorf("dry run: %q", logged)
	}
	wantFiles(t, true, gb, "0a/oldest-a", "00/older-d")

	// 80% used, so 250 bytes to free: the oldest two are 400, and the third stays.
	trim(800, false)
	if !strings.Contains(logged, "trimmed 2 /cache/go-build entries") {
		t.Errorf("trim: %q", logged)
	}
	wantFiles(t, false, gb, "0a/oldest-a", "00/older-d")
	wantFiles(t, true, gb, "ff/mid-d", "ff/recent-d")

	trim(1000, false) // needs more than there is: what is recent or not Go's still stays
	wantFiles(t, false, gb, "ff/mid-d")
	wantFiles(t, true, gb, append(foreign, "ff/recent-d")...)
}

// A box is root on the volume, and the trim is root on the host: a symlink in the cache must not
// lead it out of go-build.
func TestTrimGoCacheFollowsNoSymlink(t *testing.T) {
	link := func(target, path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlinks unavailable on Windows: %v", err)
			}
			t.Fatal(err)
		}
	}
	trim := func(vol string) {
		t.Helper()
		if err := TrimGoCache(context.Background(), cacheSocket(1000, 1000), vol, false, t.Logf); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	keep := []string{"outside/victim-d", "cache/uv/victim-d", "cache/uv/00/victim-d"}
	for _, rel := range keep {
		writeAgedFile(t, filepath.Join(dir, rel), 500, 48*time.Hour)
	}
	gb := filepath.Join(dir, "cache", "go-build")
	link(filepath.Join(dir, "outside"), filepath.Join(gb, "00"))
	link(filepath.Join(dir, "outside", "victim-d"), filepath.Join(gb, "01", "link-d"))
	link("../uv", filepath.Join(gb, "02"))
	link("../../uv/victim-d", filepath.Join(gb, "03", "link-d"))
	writeAgedFile(t, filepath.Join(gb, "04", "real-d"), 400, 48*time.Hour)
	trim(filepath.Join(dir, "cache"))
	wantFiles(t, true, dir, keep...)
	wantFiles(t, false, gb, "04/real-d")

	if err := os.RemoveAll(gb); err != nil {
		t.Fatal(err)
	}
	link("uv", gb)
	trim(filepath.Join(dir, "cache"))
	wantFiles(t, true, dir, keep...)
}

// The walk and the unlink see the cache at different times: a box can swap a shard for a symlink in
// between, which only the os.Root stops.
func TestGoBuildRootRefusesToLeave(t *testing.T) {
	dir := t.TempDir()
	writeAgedFile(t, filepath.Join(dir, "outside", "victim-d"), 1, 0)
	if err := os.MkdirAll(filepath.Join(dir, "cache", "go-build"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../outside", filepath.Join(dir, "cache", "go-build", "00")); err != nil {
		t.Skipf("no symlinks: %v", err)
	}
	root, err := openGoBuild(filepath.Join(dir, "cache"))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.Remove("00/victim-d"); err == nil {
		t.Error("removed a file outside the cache")
	}
	wantFiles(t, true, dir, "outside/victim-d")
}

func TestTrimGoCacheWithoutOne(t *testing.T) {
	if got := filepath.ToSlash(HostCacheVolumeDir("agents")); got != "/var/lib/incus/storage-pools/default/custom/agents_cache" {
		t.Errorf("HostCacheVolumeDir(agents) = %q", got)
	}
	if got := filepath.ToSlash(HostCacheVolumeDir("default")); got != "/var/lib/incus/storage-pools/default/custom/cache" {
		t.Errorf("HostCacheVolumeDir(default) = %q", got)
	}
	for _, vol := range []string{t.TempDir(), filepath.Join(t.TempDir(), "does-not-exist")} {
		if err := TrimGoCache(context.Background(), cacheSocket(1000, 1000), vol, false, t.Logf); err != nil {
			t.Errorf("no go-build: %v", err)
		}
	}
}

func TestSocketCacheUsage(t *testing.T) {
	t.Run("parses usage and total", func(t *testing.T) {
		var gotPath string
		s := handlerSocket(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.RequestURI()
			fmt.Fprint(w, `{"metadata":{"usage":{"used":24322396160,"total":53687091200}}}`)
		})
		used, total, ok, err := s.CacheUsage(context.Background())
		if err != nil || !ok || used != 24322396160 || total != 53687091200 {
			t.Fatalf("CacheUsage = (%d, %d, %v, %v)", used, total, ok, err)
		}
		if want := "/1.0/storage-pools/default/volumes/custom/cache/state?project=agents"; gotPath != want {
			t.Fatalf("path = %q, want %q", gotPath, want)
		}
	})

	t.Run("404 returns ok=false without error", func(t *testing.T) {
		s := handlerSocket(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":"Storage volume not found"}`)
		})
		_, _, ok, err := s.CacheUsage(context.Background())
		if err != nil || ok {
			t.Fatalf("404 CacheUsage = ok:%v err:%v, want false, nil", ok, err)
		}
	})

	t.Run("another failure fails the trim", func(t *testing.T) {
		s := handlerSocket(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"error":"boom"}`)
		})
		if err := TrimGoCache(context.Background(), s, t.TempDir(), false, t.Logf); err == nil || !strings.Contains(err.Error(), "boom") {
			t.Fatalf("err = %v", err)
		}
	})
}

// Instances reads state only for boxes that aren't stopped (#243).
func TestSocketInstancesReadsStateOfLiveBoxes(t *testing.T) {
	var paths []string
	fail := false
	s := handlerSocket(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		switch {
		case fail && r.URL.Path == "/1.0/instances/a/state":
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"error":"boom"}`)
			return
		}
		switch r.URL.Path {
		case "/1.0/instances":
			fmt.Fprint(w, `{"metadata":[{"name":"a","status":"Running","config":{"volatile.uuid":"u1"}},{"name":"b","status":"Stopped"},{"name":"c","status":"Frozen"},{"name":"gone","status":"Running"}]}`)
		case "/1.0/instances/a/state":
			fmt.Fprint(w, `{"metadata":{"pid":7,"memory":{"usage":100},"cpu":{"usage":5}}}`)
		case "/1.0/instances/c/state":
			fmt.Fprint(w, `{"metadata":{"pid":8,"memory":{"usage":200}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":"Instance not found"}`)
		}
	})
	ins, err := s.Instances(context.Background())
	if err != nil || len(ins) != 4 {
		t.Fatalf("Instances = %+v, %v", ins, err)
	}
	if ins[0].State == nil || ins[0].State.Pid != 7 || ins[0].State.Memory.Usage != 100 || ins[0].Config["volatile.uuid"] != "u1" ||
		ins[1].State != nil || ins[2].State == nil || ins[2].State.Pid != 8 || ins[3].State != nil {
		t.Errorf("states = %+v", ins)
	}
	want := "/1.0/instances?recursion=1&project=agents /1.0/instances/a/state?project=agents /1.0/instances/c/state?project=agents /1.0/instances/gone/state?project=agents"
	if got := strings.Join(paths, " "); got != want {
		t.Errorf("requests %s", got)
	}
	// Another failure fails the list, as recursion=2's did, so the poll logs it.
	fail = true
	if _, err := s.Instances(context.Background()); err == nil || !strings.Contains(err.Error(), "500") {
		t.Errorf("a failed state read: %v", err)
	}
}
