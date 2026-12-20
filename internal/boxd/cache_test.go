package boxd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

type fakeCacheStore struct {
	used, total int64
	ok          bool
	usageErr    error

	entries     []CacheEntry
	entriesRead int
	entriesErr  error

	modTimes  map[string]time.Time // overrides entry ModTime on recheck
	modErr    map[string]error
	removeErr map[string]error
	removed   []string
}

func (f *fakeCacheStore) Usage(context.Context) (int64, int64, bool, error) {
	return f.used, f.total, f.ok, f.usageErr
}

func (f *fakeCacheStore) Entries() ([]CacheEntry, error) {
	f.entriesRead++
	if f.entriesErr != nil {
		return nil, f.entriesErr
	}
	return append([]CacheEntry(nil), f.entries...), nil
}

func (f *fakeCacheStore) ModTime(rel string) (time.Time, error) {
	if err := f.modErr[rel]; err != nil {
		return time.Time{}, err
	}
	if mt, ok := f.modTimes[rel]; ok {
		return mt, nil
	}
	for _, e := range f.entries {
		if e.Rel == rel {
			return e.ModTime, nil
		}
	}
	return time.Time{}, os.ErrNotExist
}

func (f *fakeCacheStore) Remove(rel string) error {
	if err := f.removeErr[rel]; err != nil {
		return err
	}
	f.removed = append(f.removed, rel)
	return nil
}

func TestTrimGoCache(t *testing.T) {
	const gib = int64(1 << 30)
	now := func() time.Time { return t0 }
	age := func(d time.Duration) time.Time { return t0.Add(-d) }

	t.Run("below 75% does nothing", func(t *testing.T) {
		f := &fakeCacheStore{used: 37 * gib, total: 50 * gib, ok: true} // 74%
		n, err := TrimGoCache(context.Background(), f, now, false, nil)
		if err != nil || n != 0 {
			t.Fatalf("TrimGoCache = (%d, %v), want (0, nil)", n, err)
		}
		if f.entriesRead != 0 || len(f.removed) != 0 {
			t.Fatalf("entriesRead=%d removed=%v, want none", f.entriesRead, f.removed)
		}
	})

	t.Run("missing volume is a no-op", func(t *testing.T) {
		f := &fakeCacheStore{ok: false}
		n, err := TrimGoCache(context.Background(), f, now, false, nil)
		if err != nil || n != 0 {
			t.Fatalf("TrimGoCache = (%d, %v), want (0, nil)", n, err)
		}
		if f.entriesRead != 0 {
			t.Fatalf("entriesRead=%d, want 0", f.entriesRead)
		}
	})

	t.Run("trims oldest entries older than 4h down to 55%", func(t *testing.T) {
		// 40 GiB / 50 GiB = 80%; target 55% = 27.5 GiB -> need to free 12.5 GiB.
		f := &fakeCacheStore{
			used:  40 * gib,
			total: 50 * gib,
			ok:    true,
			entries: []CacheEntry{
				{Rel: "aa/recent-d", Size: 10 * gib, ModTime: age(3*time.Hour + 59*time.Minute)},
				{Rel: "bb/mid-d", Size: 6 * gib, ModTime: age(10 * time.Hour)},
				{Rel: "cc/oldest-d", Size: 5 * gib, ModTime: age(48 * time.Hour)},
				{Rel: "dd/older-d", Size: 4 * gib, ModTime: age(24 * time.Hour)},
				{Rel: "ee/newer-old-d", Size: 4 * gib, ModTime: age(5 * time.Hour)},
			},
		}
		var logged string
		logf := func(format string, args ...any) { logged = fmt.Sprintf(format, args...) }
		n, err := TrimGoCache(context.Background(), f, now, false, logf)
		if err != nil || n != 3 {
			t.Fatalf("TrimGoCache = (%d, %v), want (3, nil)", n, err)
		}
		// Oldest first: cc (5) + dd (4) + bb (6) = 15 GiB >= 12.5 GiB.
		// ee (5h old) is spared because target is reached; aa (<4h) is protected.
		want := []string{"cc/oldest-d", "dd/older-d", "bb/mid-d"}
		if !slices.Equal(f.removed, want) {
			t.Fatalf("removed = %v, want %v", f.removed, want)
		}
		if !strings.Contains(logged, "trimmed 3 /cache/go-build entries") {
			t.Fatalf("log = %q, want trim summary", logged)
		}
	})

	t.Run("skips entry touched by concurrent build before unlink", func(t *testing.T) {
		// 38 GiB / 50 GiB = 76%; target 27.5 GiB -> need 10.5 GiB.
		f := &fakeCacheStore{
			used:  38 * gib,
			total: 50 * gib,
			ok:    true,
			entries: []CacheEntry{
				{Rel: "01/touched-d", Size: 8 * gib, ModTime: age(24 * time.Hour)},
				{Rel: "02/gone-d", Size: 5 * gib, ModTime: age(20 * time.Hour)},
				{Rel: "03/stale-a", Size: 6 * gib, ModTime: age(12 * time.Hour)},
				{Rel: "04/stale-d", Size: 6 * gib, ModTime: age(8 * time.Hour)},
			},
			modTimes: map[string]time.Time{
				"01/touched-d": age(5 * time.Minute), // markUsed ran after scan
			},
			modErr: map[string]error{
				"02/gone-d": os.ErrNotExist,
			},
		}
		n, err := TrimGoCache(context.Background(), f, now, false, nil)
		if err != nil || n != 2 {
			t.Fatalf("TrimGoCache = (%d, %v), want (2, nil)", n, err)
		}
		want := []string{"03/stale-a", "04/stale-d"}
		if !slices.Equal(f.removed, want) {
			t.Fatalf("removed = %v, want %v", f.removed, want)
		}
	})

	t.Run("returns first non-ErrNotExist error alongside removed count", func(t *testing.T) {
		permErr := errors.New("permission denied")
		secondErr := errors.New("i/o error")
		f := &fakeCacheStore{
			used:  40 * gib,
			total: 50 * gib,
			ok:    true,
			entries: []CacheEntry{
				{Rel: "01/ok-d", Size: 5 * gib, ModTime: age(30 * time.Hour)},
				{Rel: "02/fail-d", Size: 5 * gib, ModTime: age(20 * time.Hour)},
				{Rel: "03/fail2-d", Size: 5 * gib, ModTime: age(15 * time.Hour)},
				{Rel: "04/ok2-d", Size: 8 * gib, ModTime: age(10 * time.Hour)},
			},
			removeErr: map[string]error{
				"02/fail-d":  permErr,
				"03/fail2-d": secondErr,
			},
		}
		n, err := TrimGoCache(context.Background(), f, now, false, nil)
		if n != 2 || !errors.Is(err, permErr) {
			t.Fatalf("TrimGoCache = (%d, %v), want (2, %v)", n, err, permErr)
		}
		want := []string{"01/ok-d", "04/ok2-d"}
		if !slices.Equal(f.removed, want) {
			t.Fatalf("removed = %v, want %v", f.removed, want)
		}
	})

	t.Run("dry run logs without removing", func(t *testing.T) {
		f := &fakeCacheStore{
			used:  40 * gib,
			total: 50 * gib,
			ok:    true,
			entries: []CacheEntry{
				{Rel: "01/old-d", Size: 15 * gib, ModTime: age(12 * time.Hour)},
			},
		}
		var logged string
		n, err := TrimGoCache(context.Background(), f, now, true, func(format string, args ...any) {
			logged = fmt.Sprintf(format, args...)
		})
		if err != nil || n != 1 {
			t.Fatalf("TrimGoCache dryRun = (%d, %v), want (1, nil)", n, err)
		}
		if len(f.removed) != 0 {
			t.Fatalf("dryRun removed %v", f.removed)
		}
		if !strings.Contains(logged, "would trim 1 /cache/go-build entries") {
			t.Fatalf("dryRun log = %q", logged)
		}
	})

	t.Run("no eligible entries leaves everything alone", func(t *testing.T) {
		f := &fakeCacheStore{
			used:  45 * gib,
			total: 50 * gib,
			ok:    true,
			entries: []CacheEntry{
				{Rel: "01/hot-d", Size: 10 * gib, ModTime: age(30 * time.Minute)},
			},
		}
		var logged string
		n, err := TrimGoCache(context.Background(), f, now, false, func(format string, args ...any) {
			logged = fmt.Sprintf(format, args...)
		})
		if err != nil || n != 0 {
			t.Fatalf("TrimGoCache = (%d, %v), want (0, nil)", n, err)
		}
		if len(f.removed) != 0 || logged != "" {
			t.Fatalf("removed=%v logged=%q, want none", f.removed, logged)
		}
	})

	t.Run("returns usage error", func(t *testing.T) {
		wantErr := errors.New("socket down")
		f := &fakeCacheStore{usageErr: wantErr}
		if _, err := TrimGoCache(context.Background(), f, now, false, nil); !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
	})
}

func writeTimedFile(t *testing.T, path string, size int, mt time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mt, mt); err != nil {
		t.Fatal(err)
	}
}

func TestHostCacheStoreRealFS(t *testing.T) {
	volDir := t.TempDir()
	gbDir := filepath.Join(volDir, "go-build")
	now := t0

	// Old -a and -d regular files, a directory entry (ignored), a recent entry, and non-cache files.
	writeTimedFile(t, filepath.Join(gbDir, "00", "oldest-a"), 100, now.Add(-48*time.Hour))
	writeTimedFile(t, filepath.Join(gbDir, "0a", "older-d"), 300, now.Add(-24*time.Hour))
	writeTimedFile(t, filepath.Join(gbDir, "0b", "dir-d", "child"), 500, now.Add(-72*time.Hour))
	writeTimedFile(t, filepath.Join(gbDir, "ff", "mid-d"), 200, now.Add(-10*time.Hour))
	writeTimedFile(t, filepath.Join(gbDir, "ff", "recent-d"), 500, now.Add(-1*time.Hour))
	writeTimedFile(t, filepath.Join(gbDir, "trim.txt"), 10, now.Add(-72*time.Hour))
	writeTimedFile(t, filepath.Join(gbDir, "zz", "nothex-d"), 500, now.Add(-72*time.Hour))
	writeTimedFile(t, filepath.Join(gbDir, "00", "notentry.tmp"), 500, now.Add(-72*time.Hour))

	// used=800, total=1000 (80%); target=550 -> need to free 250 bytes.
	// oldest-a (100) + older-d (300) = 400 >= 250; ff/mid-d should stay.
	store := &HostCacheStore{
		volumeDir: volDir,
		usage: func(context.Context) (int64, int64, bool, error) {
			return 800, 1000, true, nil
		},
	}
	defer store.Close()
	n, err := TrimGoCache(context.Background(), store, func() time.Time { return now }, false, nil)
	if err != nil || n != 2 {
		t.Fatalf("TrimGoCache = (%d, %v), want (2, nil)", n, err)
	}

	mustGone := []string{"00/oldest-a", "0a/older-d"}
	for _, rel := range mustGone {
		if _, err := os.Lstat(filepath.Join(gbDir, filepath.FromSlash(rel))); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still exists (err=%v), want removed", rel, err)
		}
	}
	mustKeep := []string{"0b/dir-d/child", "ff/mid-d", "ff/recent-d", "trim.txt", "zz/nothex-d", "00/notentry.tmp"}
	for _, rel := range mustKeep {
		if _, err := os.Lstat(filepath.Join(gbDir, filepath.FromSlash(rel))); err != nil {
			t.Errorf("%s missing: %v", rel, err)
		}
	}
}

func TestHostCacheStoreSymlinkConfinement(t *testing.T) {
	makeSymlink := func(t *testing.T, target, link string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlinks unavailable on Windows: %v", err)
			}
			t.Fatal(err)
		}
	}
	now := t0
	old := now.Add(-48 * time.Hour)

	t.Run("symlinks pointing outside cache volume are never touched", func(t *testing.T) {
		parent := t.TempDir()
		outsideDir := filepath.Join(parent, "outside")
		outsideDirFile := filepath.Join(outsideDir, "victim-d")
		outsideTarget := filepath.Join(parent, "outside-file")
		writeTimedFile(t, outsideDirFile, 500, old)
		writeTimedFile(t, outsideTarget, 500, old)

		volDir := filepath.Join(parent, "cache")
		gbDir := filepath.Join(volDir, "go-build")
		makeSymlink(t, outsideDir, filepath.Join(gbDir, "00"))
		makeSymlink(t, outsideTarget, filepath.Join(gbDir, "01", "link-d"))
		realEntry := filepath.Join(gbDir, "02", "real-d")
		writeTimedFile(t, realEntry, 400, old)

		store := &HostCacheStore{
			volumeDir: volDir,
			usage:     func(context.Context) (int64, int64, bool, error) { return 900, 1000, true, nil },
		}
		defer store.Close()
		n, err := TrimGoCache(context.Background(), store, func() time.Time { return now }, false, nil)
		if err != nil || n != 1 {
			t.Fatalf("TrimGoCache = (%d, %v), want (1, nil)", n, err)
		}
		for _, p := range []string{outsideDirFile, outsideTarget} {
			if _, err := os.Lstat(p); err != nil {
				t.Errorf("outside file %s was affected: %v", p, err)
			}
		}
		if _, err := os.Lstat(realEntry); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("real entry still exists: err=%v", err)
		}
	})

	t.Run("go-build symlink to sibling directory in volume is skipped", func(t *testing.T) {
		volDir := t.TempDir()
		siblingFile := filepath.Join(volDir, "uv", "00", "keep-d")
		writeTimedFile(t, siblingFile, 500, old)
		makeSymlink(t, "uv", filepath.Join(volDir, "go-build"))

		store := &HostCacheStore{
			volumeDir: volDir,
			usage:     func(context.Context) (int64, int64, bool, error) { return 900, 1000, true, nil },
		}
		defer store.Close()
		n, err := TrimGoCache(context.Background(), store, func() time.Time { return now }, false, nil)
		if err != nil || n != 0 {
			t.Fatalf("TrimGoCache = (%d, %v), want (0, nil)", n, err)
		}
		if _, err := os.Lstat(siblingFile); err != nil {
			t.Errorf("sibling file was affected: %v", err)
		}
	})

	t.Run("shard and entry symlinks to sibling directory in volume are skipped", func(t *testing.T) {
		volDir := t.TempDir()
		siblingFile := filepath.Join(volDir, "uv", "keep-d")
		writeTimedFile(t, siblingFile, 500, old)

		gbDir := filepath.Join(volDir, "go-build")
		makeSymlink(t, "../uv", filepath.Join(gbDir, "00"))
		makeSymlink(t, "../../uv/keep-d", filepath.Join(gbDir, "01", "link-d"))

		store := &HostCacheStore{
			volumeDir: volDir,
			usage:     func(context.Context) (int64, int64, bool, error) { return 900, 1000, true, nil },
		}
		defer store.Close()
		n, err := TrimGoCache(context.Background(), store, func() time.Time { return now }, false, nil)
		if err != nil || n != 0 {
			t.Fatalf("TrimGoCache = (%d, %v), want (0, nil)", n, err)
		}
		if _, err := os.Lstat(siblingFile); err != nil {
			t.Errorf("sibling file was affected: %v", err)
		}
	})
}

func TestSameOpenedDir(t *testing.T) {
	base := t.TempDir()
	dirA := filepath.Join(base, "a")
	dirB := filepath.Join(base, "b")
	fileA := filepath.Join(base, "f")
	if err := os.Mkdir(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dirB, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileA, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	infoA, err := root.Lstat("a")
	if err != nil {
		t.Fatal(err)
	}
	infoB, err := root.Lstat("b")
	if err != nil {
		t.Fatal(err)
	}
	infoF, err := root.Lstat("f")
	if err != nil {
		t.Fatal(err)
	}
	subA, err := root.OpenRoot("a")
	if err != nil {
		t.Fatal(err)
	}
	defer subA.Close()
	openedA, err := subA.Stat(".")
	if err != nil {
		t.Fatal(err)
	}
	if !sameOpenedDir(infoA, openedA) {
		t.Error("sameOpenedDir(a, opened a) = false, want true")
	}
	if sameOpenedDir(infoB, openedA) {
		t.Error("sameOpenedDir(b, opened a) = true, want false")
	}
	if sameOpenedDir(infoF, infoF) {
		t.Error("sameOpenedDir(file, file) = true, want false")
	}
	if sameOpenedDir(nil, openedA) || sameOpenedDir(infoA, nil) {
		t.Error("sameOpenedDir with nil = true, want false")
	}
}

func TestHostCacheStoreMissingDir(t *testing.T) {
	if got := filepath.ToSlash(HostCacheVolumeDir("agents")); got != "/var/lib/incus/storage-pools/default/custom/agents_cache" {
		t.Errorf("HostCacheVolumeDir(agents) = %q", got)
	}
	if got := filepath.ToSlash(HostCacheVolumeDir("default")); got != "/var/lib/incus/storage-pools/default/custom/cache" {
		t.Errorf("HostCacheVolumeDir(default) = %q", got)
	}
	store := &HostCacheStore{
		volumeDir: filepath.Join(t.TempDir(), "does-not-exist"),
		usage: func(context.Context) (int64, int64, bool, error) {
			return 800, 1000, true, nil
		},
	}
	defer store.Close()
	if n, err := TrimGoCache(context.Background(), store, func() time.Time { return t0 }, false, nil); err != nil || n != 0 {
		t.Fatalf("missing dir = (%d, %v), want (0, nil)", n, err)
	}
}

func TestSocketCacheUsage(t *testing.T) {
	t.Run("parses usage and total", func(t *testing.T) {
		var gotPath string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.RequestURI()
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"metadata":{"usage":{"used":24322396160,"total":53687091200}}}`)
		}))
		defer srv.Close()
		s := &Socket{Proj: "agents", client: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				req = req.Clone(req.Context())
				req.URL.Scheme = "http"
				req.URL.Host = strings.TrimPrefix(srv.URL, "http://")
				return srv.Client().Transport.RoundTrip(req)
			}),
		}}
		used, total, ok, err := s.CacheUsage(context.Background())
		if err != nil || !ok || used != 24322396160 || total != 53687091200 {
			t.Fatalf("CacheUsage = (%d, %d, %v, %v)", used, total, ok, err)
		}
		if want := "/1.0/storage-pools/default/volumes/custom/cache/state?project=agents"; gotPath != want {
			t.Fatalf("path = %q, want %q", gotPath, want)
		}
	})

	t.Run("404 returns ok=false without error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":"Storage volume not found"}`)
		}))
		defer srv.Close()
		s := &Socket{Proj: "agents", client: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				req = req.Clone(req.Context())
				req.URL.Scheme = "http"
				req.URL.Host = strings.TrimPrefix(srv.URL, "http://")
				return srv.Client().Transport.RoundTrip(req)
			}),
		}}
		_, _, ok, err := s.CacheUsage(context.Background())
		if err != nil || ok {
			t.Fatalf("404 CacheUsage = ok:%v err:%v, want false, nil", ok, err)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Instances reads state only for boxes that aren't stopped (#243).
func TestSocketInstancesReadsStateOfLiveBoxes(t *testing.T) {
	var paths []string
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	}))
	defer srv.Close()
	s := &Socket{Proj: "agents", client: &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			req = req.Clone(req.Context())
			req.URL.Scheme = "http"
			req.URL.Host = strings.TrimPrefix(srv.URL, "http://")
			return srv.Client().Transport.RoundTrip(req)
		}),
	}}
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
