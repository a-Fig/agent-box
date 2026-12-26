package boxd

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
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
	// cacheTrimMinAge is a best-effort guard for running Go builds: Go's
	// DiskCache.markUsed refreshes an entry's mtime on access only when it is
	// at least an hour old (cmd/go/internal/cache/cache.go), so skipping
	// entries untouched for less than 4 hours makes a race rare. A concurrent
	// build can still mark an old entry used between our final stat and unlink,
	// causing a cache miss or, very rarely, a failed build that needs a rerun.
	cacheTrimMinAge = 4 * time.Hour
)

// TrimGoCache trims stale /cache/go-build entries (oldest mtime first, never
// newer than cacheTrimMinAge) when the shared /cache volume is at or above
// cacheTrimHighPct of its quota, stopping once enough bytes have been freed to
// bring usage down to about cacheTrimTargetPct. It returns the first
// non-ErrNotExist error encountered, if any. volumeDir is the volume on the host.
func TrimGoCache(ctx context.Context, sock *Socket, volumeDir string, dryRun bool, logf func(string, ...any)) error {
	used, total, ok, err := sock.CacheUsage(ctx)
	if err != nil || !ok || used*100 < total*cacheTrimHighPct {
		return err
	}
	toFree := used - total*cacheTrimTargetPct/100

	// This deletes as root on the host, in a volume where every box is root and can
	// plant a symlink. All of it goes through an os.Root on go-build, which refuses a
	// path that leads out of go-build.
	root, err := openGoBuild(volumeDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()

	type entry struct {
		rel  string
		size int64
		mod  time.Time
	}
	var old []entry
	err = fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if err == nil {
			// Go keeps entries one level down. A box can make any other directory: thousands
			// deep, or with a name that isn't UTF-8, which root.FS() fails on.
			if shard, _ := path.Match("[0-9a-f][0-9a-f]", rel); d.IsDir() && rel != "." && !shard {
				return fs.SkipDir
			}
			if ok, _ := path.Match("[0-9a-f][0-9a-f]/*-[ad]", rel); !ok || !d.Type().IsRegular() {
				return nil
			}
			var info fs.FileInfo
			if info, err = root.Lstat(rel); err == nil && staleEntry(info) {
				old = append(old, entry{rel, info.Size(), info.ModTime()})
			}
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil // a box deleted it meanwhile
		}
		return err
	})
	if err != nil {
		return err
	}
	slices.SortFunc(old, func(a, b entry) int { return a.mod.Compare(b.mod) })

	var removed int
	var freed int64
	var firstErr error
	for _, e := range old {
		if freed >= toFree {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !dryRun {
			// Recheck mtime immediately before unlinking in case a concurrent build
			// just read this entry and Go's markUsed bumped its mtime.
			info, err := root.Lstat(e.rel)
			if err == nil && !staleEntry(info) {
				continue
			}
			if err == nil {
				err = root.Remove(e.rel)
			}
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) && firstErr == nil {
					firstErr = err
				}
				continue
			}
		}
		removed++
		freed += e.size
	}
	if removed > 0 {
		did, was := "trimmed", "was"
		if dryRun {
			did, was = "would trim", "at"
		}
		logf("reaper: %s %d /cache/go-build entries (~%s; /cache %s %s of %s)", did, removed, formatGiB(freed), was, formatGiB(used), formatGiB(total))
	}
	return firstErr
}

// openGoBuild opens go-build in the cache volume. fs.ErrNotExist when there is none, or it is a
// symlink, which the volume's own os.Root would follow to another cache in the volume.
func openGoBuild(volumeDir string) (*os.Root, error) {
	vol, err := os.OpenRoot(volumeDir)
	if err != nil {
		return nil, err
	}
	defer vol.Close()
	info, err := vol.Lstat("go-build")
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fs.ErrNotExist
	}
	return vol.OpenRoot("go-build")
}

func staleEntry(info fs.FileInfo) bool {
	return info.Mode().IsRegular() && time.Since(info.ModTime()) > cacheTrimMinAge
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

func formatGiB(n int64) string {
	return strings.TrimSuffix(strconv.FormatFloat(float64(n)/(1<<30), 'f', 1, 64), ".0") + "GiB"
}
