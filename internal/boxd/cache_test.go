package boxd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

func (f *fakeCacheStore) Remove(rel string, _ bool) error {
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
		if err := TrimGoCache(context.Background(), f, now, false, nil); err != nil {
			t.Fatalf("TrimGoCache: %v", err)
		}
		if f.entriesRead != 0 || len(f.removed) != 0 {
			t.Fatalf("entriesRead=%d removed=%v, want none", f.entriesRead, f.removed)
		}
	})

	t.Run("missing volume is a no-op", func(t *testing.T) {
		f := &fakeCacheStore{ok: false}
		if err := TrimGoCache(context.Background(), f, now, false, nil); err != nil {
			t.Fatalf("TrimGoCache: %v", err)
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
		if err := TrimGoCache(context.Background(), f, now, false, logf); err != nil {
			t.Fatalf("TrimGoCache: %v", err)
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
		if err := TrimGoCache(context.Background(), f, now, false, nil); err != nil {
			t.Fatalf("TrimGoCache: %v", err)
		}
		want := []string{"03/stale-a", "04/stale-d"}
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
		if err := TrimGoCache(context.Background(), f, now, true, func(format string, args ...any) {
			logged = fmt.Sprintf(format, args...)
		}); err != nil {
			t.Fatalf("TrimGoCache dryRun: %v", err)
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
		if err := TrimGoCache(context.Background(), f, now, false, func(format string, args ...any) {
			logged = fmt.Sprintf(format, args...)
		}); err != nil {
			t.Fatalf("TrimGoCache: %v", err)
		}
		if len(f.removed) != 0 || logged != "" {
			t.Fatalf("removed=%v logged=%q, want none", f.removed, logged)
		}
	})

	t.Run("returns usage error", func(t *testing.T) {
		wantErr := errors.New("socket down")
		f := &fakeCacheStore{usageErr: wantErr}
		if err := TrimGoCache(context.Background(), f, now, false, nil); !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
	})
}

func TestHostCacheStoreRealFS(t *testing.T) {
	dir := t.TempDir()
	now := t0
	writeFile := func(rel string, size int, mt time.Time) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(full, mt, mt); err != nil {
			t.Fatal(err)
		}
	}

	// Old -a and -d entries, an executable -d dir, a recent entry, and non-cache files.
	writeFile("00/oldest-a", 100, now.Add(-48*time.Hour))
	writeFile("0a/tool-d/tool.bin", 300, now.Add(-24*time.Hour))
	if err := os.Chtimes(filepath.Join(dir, "0a", "tool-d"), now.Add(-24*time.Hour), now.Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	writeFile("ff/mid-d", 200, now.Add(-10*time.Hour))
	writeFile("ff/recent-d", 500, now.Add(-1*time.Hour))
	writeFile("trim.txt", 10, now.Add(-72*time.Hour))
	writeFile("zz/nothex-d", 500, now.Add(-72*time.Hour))
	writeFile("00/notentry.tmp", 500, now.Add(-72*time.Hour))

	// used=800, total=1000 (80%); target=550 -> need to free 250 bytes.
	// oldest-a (100) + tool-d (300) = 400 >= 250; ff/mid-d should stay.
	store := &HostCacheStore{
		dir: dir,
		usage: func(context.Context) (int64, int64, bool, error) {
			return 800, 1000, true, nil
		},
	}
	if err := TrimGoCache(context.Background(), store, func() time.Time { return now }, false, nil); err != nil {
		t.Fatalf("TrimGoCache: %v", err)
	}

	mustGone := []string{"00/oldest-a", "0a/tool-d"}
	for _, rel := range mustGone {
		if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel))); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still exists (err=%v), want removed", rel, err)
		}
	}
	mustKeep := []string{"ff/mid-d", "ff/recent-d", "trim.txt", "zz/nothex-d", "00/notentry.tmp"}
	for _, rel := range mustKeep {
		if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
			t.Errorf("%s missing: %v", rel, err)
		}
	}
}

func TestHostCacheStoreMissingDir(t *testing.T) {
	if got := filepath.ToSlash(HostCacheDir("agents")); got != "/var/lib/incus/storage-pools/default/custom/agents_cache/go-build" {
		t.Errorf("HostCacheDir(agents) = %q", got)
	}
	if got := filepath.ToSlash(HostCacheDir("default")); got != "/var/lib/incus/storage-pools/default/custom/cache/go-build" {
		t.Errorf("HostCacheDir(default) = %q", got)
	}
	store := &HostCacheStore{
		dir: filepath.Join(t.TempDir(), "does-not-exist"),
		usage: func(context.Context) (int64, int64, bool, error) {
			return 800, 1000, true, nil
		},
	}
	if err := TrimGoCache(context.Background(), store, func() time.Time { return t0 }, false, nil); err != nil {
		t.Fatalf("missing dir returned err: %v", err)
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
