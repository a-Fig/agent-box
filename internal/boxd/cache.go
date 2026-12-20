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
	"sync"
	"time"
)

const (
	// cacheTrimHighPct triggers trimming of /cache/go-build when the shared
	// /cache volume reaches this share of its quota (#356).
	cacheTrimHighPct = 75
	// cacheTrimTargetPct is the target /cache share trimming aims to reach.
	cacheTrimTargetPct = 55
	// cacheTrimMinAge is a best-effort guard for running Go builds: Go's
	// DiskCache.markUsed refreshes an entry's mtime on access only when it is
	// at least an hour old (cmd/go/internal/cache/cache.go), so skipping
	// entries untouched for less than 4 hours makes a race rare. A concurrent
	// build can still mark an old entry used between our final stat and unlink,
	// causing a cache miss or, very rarely, a failed build that needs a rerun.
	cacheTrimMinAge = 4 * time.Hour
)

// CacheEntry is one regular file under go-build/<00..ff>/*-{a,d}.
type CacheEntry struct {
	Rel     string // "<hh>/<name>-a" or "<hh>/<name>-d"
	Size    int64
	ModTime time.Time
}

// CacheStore reads the shared /cache volume's quota usage and trims entries
// from its go-build directory. Production uses HostCacheStore; tests use a fake.
type CacheStore interface {
	Usage(ctx context.Context) (used, total int64, ok bool, err error)
	Entries() ([]CacheEntry, error)
	ModTime(rel string) (time.Time, error)
	Remove(rel string) error
}

// TrimGoCache trims stale /cache/go-build entries (oldest mtime first, never
// newer than cacheTrimMinAge) when the shared /cache volume is at or above
// cacheTrimHighPct of its quota, stopping once enough bytes have been freed to
// bring usage down to about cacheTrimTargetPct. It returns the number of
// entries removed and the first non-ErrNotExist error encountered, if any.
func TrimGoCache(ctx context.Context, store CacheStore, now func() time.Time, dryRun bool, logf func(string, ...any)) (int, error) {
	if now == nil {
		now = time.Now
	}
	used, total, ok, err := store.Usage(ctx)
	if err != nil {
		return 0, err
	}
	if !ok || total <= 0 || used*100 < total*cacheTrimHighPct {
		return 0, nil
	}
	target := total * cacheTrimTargetPct / 100
	toFree := used - target
	if toFree <= 0 {
		return 0, nil
	}
	entries, err := store.Entries()
	if err != nil {
		return 0, err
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
			return removed, err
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
		if err := store.Remove(e.Rel); err != nil {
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
	return removed, firstErr
}

// HostCacheVolumeDir returns the host path of a project's shared cache volume
// on the default btrfs storage pool.
func HostCacheVolumeDir(project string) string {
	vol := "cache"
	if project != "" && project != "default" {
		vol = project + "_cache"
	}
	return filepath.Join("/var/lib/incus/storage-pools/default/custom", vol)
}

// HostCacheStore reads /cache usage from Incus and trims go-build entries
// confined within the cache volume via os.Root.
type HostCacheStore struct {
	usage     func(ctx context.Context) (used, total int64, ok bool, err error)
	volumeDir string

	mu     sync.Mutex
	goRoot *os.Root
	shards map[string]*os.Root
}

// NewHostCacheStore makes a CacheStore backed by sock and the trusted cache
// volume root directory volumeDir. Call Close when done.
func NewHostCacheStore(sock *Socket, volumeDir string) *HostCacheStore {
	return &HostCacheStore{usage: sock.CacheUsage, volumeDir: volumeDir}
}

// Close releases any open os.Root handles held by the store.
func (s *HostCacheStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var firstErr error
	for k, sr := range s.shards {
		if err := sr.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(s.shards, k)
	}
	if s.goRoot != nil {
		if err := s.goRoot.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		s.goRoot = nil
	}
	return firstErr
}

func (s *HostCacheStore) Usage(ctx context.Context) (int64, int64, bool, error) {
	return s.usage(ctx)
}

// goBuildRoot opens and caches an os.Root confined to <volumeDir>/go-build,
// verifying via the volume Root that go-build is a real directory (not a
// symlink) and matches the opened handle. Returns (nil, nil) when volumeDir or
// go-build does not exist or is not a real directory.
func (s *HostCacheStore) goBuildRoot() (*os.Root, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.goRoot != nil {
		return s.goRoot, nil
	}
	vol, err := os.OpenRoot(s.volumeDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer vol.Close()
	gb, err := openRealSubroot(vol, "go-build")
	if err != nil || gb == nil {
		return nil, err
	}
	s.goRoot = gb
	return gb, nil
}

// openRealSubroot opens name inside parent as a confined os.Root only when
// name is a real directory (not a symlink) and the opened handle matches the
// Lstat'd directory. Returns (nil, nil) if name does not exist, is not a real
// directory, or changed before open.
func openRealSubroot(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, nil
	}
	sub, err := parent.OpenRoot(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	opened, err := sub.Stat(".")
	if err != nil {
		sub.Close()
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !sameOpenedDir(info, opened) {
		sub.Close()
		return nil, nil
	}
	return sub, nil
}

func sameOpenedDir(lstatInfo, openedInfo os.FileInfo) bool {
	return lstatInfo != nil && openedInfo != nil && openedInfo.IsDir() && os.SameFile(lstatInfo, openedInfo)
}

func openShard(gb *os.Root, sub string) (*os.Root, error) {
	return openRealSubroot(gb, sub)
}

func (s *HostCacheStore) Entries() ([]CacheEntry, error) {
	gb, err := s.goBuildRoot()
	if err != nil || gb == nil {
		return nil, err
	}
	topFile, err := gb.Open(".")
	if err != nil {
		return nil, err
	}
	top, err := topFile.ReadDir(-1)
	topFile.Close()
	if err != nil {
		return nil, err
	}
	var out []CacheEntry
	for _, sub := range top {
		name := sub.Name()
		if !isHexByte(name) || !sub.IsDir() || sub.Type()&os.ModeSymlink != 0 {
			continue
		}
		sr, err := openShard(gb, name)
		if err != nil {
			return nil, err
		}
		if sr == nil {
			continue
		}
		items, err := readRootDir(sr)
		if err != nil {
			sr.Close()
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
			info, err := sr.Lstat(in)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				sr.Close()
				return nil, err
			}
			if !info.Mode().IsRegular() {
				continue
			}
			out = append(out, CacheEntry{Rel: name + "/" + in, Size: info.Size(), ModTime: info.ModTime()})
		}
		sr.Close()
	}
	return out, nil
}

func (s *HostCacheStore) shardRoot(sub string) (*os.Root, error) {
	gb, err := s.goBuildRoot()
	if err != nil || gb == nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if sr, ok := s.shards[sub]; ok {
		return sr, nil
	}
	sr, err := openShard(gb, sub)
	if err != nil || sr == nil {
		return nil, err
	}
	if s.shards == nil {
		s.shards = make(map[string]*os.Root, 64)
	}
	s.shards[sub] = sr
	return sr, nil
}

func (s *HostCacheStore) ModTime(rel string) (time.Time, error) {
	sub, name, err := splitCacheRel(rel)
	if err != nil {
		return time.Time{}, err
	}
	sr, err := s.shardRoot(sub)
	if err != nil {
		return time.Time{}, err
	}
	if sr == nil {
		return time.Time{}, os.ErrNotExist
	}
	info, err := sr.Lstat(name)
	if err != nil {
		return time.Time{}, err
	}
	if !info.Mode().IsRegular() {
		return time.Time{}, os.ErrNotExist
	}
	return info.ModTime(), nil
}

func (s *HostCacheStore) Remove(rel string) error {
	sub, name, err := splitCacheRel(rel)
	if err != nil {
		return err
	}
	sr, err := s.shardRoot(sub)
	if err != nil {
		return err
	}
	if sr == nil {
		return os.ErrNotExist
	}
	info, err := sr.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return os.ErrNotExist
	}
	return sr.Remove(name)
}

func readRootDir(r *os.Root) ([]os.DirEntry, error) {
	f, err := r.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

func splitCacheRel(rel string) (sub, name string, err error) {
	sub, name, ok := strings.Cut(rel, "/")
	if !ok || !isHexByte(sub) || !isGoCacheEntryName(name) || strings.Contains(name, "/") || strings.Contains(name, "\\") {
		return "", "", fmt.Errorf("invalid cache entry path %q", rel)
	}
	return sub, name, nil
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

func formatGiB(n int64) string {
	return strings.TrimSuffix(strconv.FormatFloat(float64(n)/(1<<30), 'f', 1, 64), ".0") + "GiB"
}
