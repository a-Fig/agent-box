package boxd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// cacheTrimHighPct triggers trimming of /cache/go-build when the shared
	// /cache volume reaches this share of its quota (#356).
	cacheTrimHighPct = 75
	// cacheTrimTargetPct is the target /cache share trimming aims to reach.
	cacheTrimTargetPct = 55
	// cacheTrimMinAge protects entries recently read or written by running Go
	// builds: Go's DiskCache.markUsed updates mtime on use at least once per
	// hour (cmd/go/internal/cache/cache.go), so entries untouched for 4 hours
	// are safe to remove concurrently with builds.
	cacheTrimMinAge = 4 * time.Hour
)

// CacheEntry is one entry under go-build/<00..ff>/*-{a,d}.
type CacheEntry struct {
	Rel     string // "<hh>/<name>-a" or "<hh>/<name>-d"
	Size    int64
	ModTime time.Time
	IsDir   bool
}

// CacheStore reads the shared /cache volume's quota usage and trims entries
// from its go-build directory. Production uses HostCacheStore; tests use a fake.
type CacheStore interface {
	Usage(ctx context.Context) (used, total int64, ok bool, err error)
	Entries() ([]CacheEntry, error)
	ModTime(rel string) (time.Time, error)
	Remove(rel string, isDir bool) error
}

// TrimGoCache trims stale /cache/go-build entries (oldest mtime first, never
// newer than cacheTrimMinAge) when the shared /cache volume is at or above
// cacheTrimHighPct of its quota, stopping once enough bytes have been freed to
// bring usage down to about cacheTrimTargetPct.
func TrimGoCache(ctx context.Context, store CacheStore, now func() time.Time, dryRun bool, logf func(string, ...any)) error {
	if now == nil {
		now = time.Now
	}
	used, total, ok, err := store.Usage(ctx)
	if err != nil {
		return err
	}
	if !ok || total <= 0 || used*100 < total*cacheTrimHighPct {
		return nil
	}
	target := total * cacheTrimTargetPct / 100
	toFree := used - target
	if toFree <= 0 {
		return nil
	}
	entries, err := store.Entries()
	if err != nil {
		return err
	}
	cutoff := now().Add(-cacheTrimMinAge)
	candidates := make([]CacheEntry, 0, len(entries))
	for _, e := range entries {
		if e.ModTime.Before(cutoff) {
			candidates = append(candidates, e)
		}
	}
	slices.SortFunc(candidates, func(a, b CacheEntry) int {
		if n := a.ModTime.Compare(b.ModTime); n != 0 {
			return n
		}
		return strings.Compare(a.Rel, b.Rel)
	})

	var removed int
	var freed int64
	var firstErr error
	for _, e := range candidates {
		if freed >= toFree {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if dryRun {
			removed++
			freed += e.Size
			continue
		}
		// Recheck mtime immediately before unlinking in case a concurrent build
		// just read this entry and Go's markUsed bumped its mtime.
		mt, err := store.ModTime(e.Rel)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) && firstErr == nil {
				firstErr = err
			}
			continue
		}
		if !mt.Before(now().Add(-cacheTrimMinAge)) {
			continue
		}
		if err := store.Remove(e.Rel, e.IsDir); err != nil {
			if !errors.Is(err, os.ErrNotExist) && firstErr == nil {
				firstErr = err
			}
			continue
		}
		removed++
		freed += e.Size
	}
	if removed > 0 && logf != nil {
		if dryRun {
			logf("reaper: would trim %d /cache/go-build entries (~%s; /cache at %s of %s)", removed, formatGiB(freed), formatGiB(used), formatGiB(total))
		} else {
			logf("reaper: trimmed %d /cache/go-build entries (~%s; /cache was %s of %s)", removed, formatGiB(freed), formatGiB(used), formatGiB(total))
		}
	}
	if removed == 0 && firstErr != nil {
		return firstErr
	}
	return nil
}

// HostCacheDir returns the host path of a project's shared cache volume
// go-build directory on the default btrfs storage pool.
func HostCacheDir(project string) string {
	vol := "cache"
	if project != "" && project != "default" {
		vol = project + "_cache"
	}
	return filepath.Join("/var/lib/incus/storage-pools/default/custom", vol, "go-build")
}

// HostCacheStore reads /cache usage from Incus and trims go-build entries on
// the host's btrfs storage pool.
type HostCacheStore struct {
	usage func(ctx context.Context) (used, total int64, ok bool, err error)
	dir   string
}

// NewHostCacheStore makes a CacheStore backed by sock and dir.
func NewHostCacheStore(sock *Socket, dir string) *HostCacheStore {
	return &HostCacheStore{usage: sock.CacheUsage, dir: dir}
}

func (s *HostCacheStore) Usage(ctx context.Context) (int64, int64, bool, error) {
	return s.usage(ctx)
}

func (s *HostCacheStore) Entries() ([]CacheEntry, error) {
	top, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []CacheEntry
	for _, sub := range top {
		name := sub.Name()
		if !isHexByte(name) || !sub.IsDir() || sub.Type()&os.ModeSymlink != 0 {
			continue
		}
		subPath := filepath.Join(s.dir, name)
		items, err := os.ReadDir(subPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		for _, item := range items {
			in := item.Name()
			if !isGoCacheEntryName(in) || item.Type()&os.ModeSymlink != 0 {
				continue
			}
			full := filepath.Join(subPath, in)
			info, err := os.Lstat(full)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return nil, err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			rel := name + "/" + in
			switch {
			case info.Mode().IsRegular():
				out = append(out, CacheEntry{Rel: rel, Size: info.Size(), ModTime: info.ModTime()})
			case info.IsDir():
				// Go 1.24+ stores cached tool binaries inside a directory ending in -d.
				out = append(out, CacheEntry{Rel: rel, Size: dirFileBytes(full), ModTime: info.ModTime(), IsDir: true})
			}
		}
	}
	return out, nil
}

func (s *HostCacheStore) ModTime(rel string) (time.Time, error) {
	full, err := s.entryPath(rel)
	if err != nil {
		return time.Time{}, err
	}
	info, err := os.Lstat(full)
	if err != nil {
		return time.Time{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return time.Time{}, os.ErrNotExist
	}
	return info.ModTime(), nil
}

func (s *HostCacheStore) Remove(rel string, isDir bool) error {
	full, err := s.entryPath(rel)
	if err != nil {
		return err
	}
	if isDir {
		return os.RemoveAll(full)
	}
	return os.Remove(full)
}

func (s *HostCacheStore) entryPath(rel string) (string, error) {
	sub, name, ok := strings.Cut(rel, "/")
	if !ok || !isHexByte(sub) || !isGoCacheEntryName(name) || strings.Contains(name, "/") || strings.Contains(name, "\\") {
		return "", fmt.Errorf("invalid cache entry path %q", rel)
	}
	return filepath.Join(s.dir, sub, name), nil
}

func isHexByte(s string) bool {
	if len(s) != 2 {
		return false
	}
	for i := 0; i < 2; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isGoCacheEntryName(name string) bool {
	return len(name) > 2 && (strings.HasSuffix(name, "-a") || strings.HasSuffix(name, "-d"))
}

func dirFileBytes(dir string) int64 {
	items, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	var sum int64
	for _, it := range items {
		if it.Type()&os.ModeSymlink != 0 || it.IsDir() {
			continue
		}
		if info, err := it.Info(); err == nil && info.Mode().IsRegular() {
			sum += info.Size()
		}
	}
	return sum
}

func formatGiB(n int64) string {
	return strings.TrimSuffix(strconv.FormatFloat(float64(n)/(1<<30), 'f', 1, 64), ".0") + "GiB"
}
