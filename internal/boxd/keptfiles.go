package boxd

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
)

// Kept files (#258): a run's keep paths, which the job's wrapper tars into <job>.files.tgz when
// the command ends (jobrun.KeepScript), go with its log. When the job ends boxd copies the
// archive into Logs.Dir as <box>.<id>.files.tgz, by the same checks as the log, and box pull gets
// it from GET /api/jobs/{key}/kept once the box can't give the files. An archive is kept for
// jobrun.KeptFor, like a log; all of them together take at most keptFilesMax, oldest first.
//
// Saved files go the same way: what every job wrote (jobrun.SaveScript), as <box>.<id>.saved.tgz,
// kept for jobrun.SavedFor. They have a limit of their own, so they never push out files a run
// asked to keep.
type archiveKind struct {
	ext string
	one int64         // one job's archive
	all int64         // all of them together
	age time.Duration // how long each is kept
}

const keptFilesMax = 2 << 30

var (
	keptArchive  = archiveKind{".files.tgz", jobrun.KeptFilesMax, keptFilesMax, jobrun.KeptFor}
	savedArchive = archiveKind{".saved.tgz", jobrun.SavedFilesMax, 2 << 30, jobrun.SavedFor}
)

// KeepFiles copies j's archive of one kind from its box, if the box is still the one j ran on and
// the job left one, and prunes. fs.ErrNotExist when there is nothing to keep.
func (k *LogKeeper) KeepFiles(ctx context.Context, inc Incus, j dash.Job, kind archiveKind) error {
	job := j.Box + "." + j.ID
	if !validJob.MatchString(job) || (j.State != dash.JobDone && j.State != dash.JobLost) {
		return fs.ErrNotExist
	}
	// Most runs keep nothing: ask for the archive first, a cheap 404, and check the box after.
	r, err := inc.FileStream(ctx, j.Box, jobDir+"/"+job+kind.ext)
	if err != nil {
		return err
	}
	defer r.Close()
	if err := os.MkdirAll(k.Dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(k.Dir, ".keep-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, io.LimitReader(r, kind.one+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > kind.one {
		return fmt.Errorf("the kept files are over %dMiB", kind.one>>20)
	}
	// The file endpoint names the box by name: keep nothing if another box took it meanwhile.
	if err := sameBox(ctx, inc, j); err != nil {
		return err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := os.Rename(tmp.Name(), filepath.Join(k.Dir, job+kind.ext)); err != nil {
		return err
	}
	k.pruneFiles(kind)
	return nil
}

// pruneFiles deletes the kind's archives past their age, then the oldest until they fit its
// limit. With k.mu held.
func (k *LogKeeper) pruneFiles(kind archiveKind) {
	now := k.Now()
	paths, _ := filepath.Glob(filepath.Join(k.Dir, "*"+kind.ext))
	type kept struct {
		path string
		size int64
		mod  time.Time
	}
	var all []kept
	var total int64
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		if now.Sub(st.ModTime()) > kind.age {
			os.Remove(p)
			continue
		}
		all = append(all, kept{p, st.Size(), st.ModTime()})
		total += st.Size()
	}
	slices.SortFunc(all, func(a, b kept) int { return a.mod.Compare(b.mod) })
	for _, f := range all {
		if total <= kind.all {
			break
		}
		os.Remove(f.path)
		total -= f.size
	}
}

// Files opens j's archive of one kind and says when it expires. fs.ErrNotExist when boxd kept none, or
// it has expired.
func (k *LogKeeper) Files(j dash.Job, kind archiveKind) (*os.File, time.Time, error) {
	job := j.Box + "." + j.ID
	if k == nil || !validJob.MatchString(job) {
		return nil, time.Time{}, fs.ErrNotExist
	}
	f, err := os.Open(filepath.Join(k.Dir, job+kind.ext))
	if err != nil {
		return nil, time.Time{}, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, time.Time{}, err
	}
	until := st.ModTime().Add(kind.age)
	if !k.Now().Before(until) {
		f.Close()
		return nil, time.Time{}, fs.ErrNotExist
	}
	return f, until, nil
}

// markSaved records on j's box that boxd holds what j wrote, which ends the box's grace for box
// pull (jobrun.JustEnded) and lets it stop at once, unless the box has moved on to another job.
func (w *Watcher) markSaved(ctx context.Context, j dash.Job) error {
	job := j.Box + "." + j.ID
	_, err := w.Incus.SetConfigIf(ctx, j.Box, func(in Instance) map[string]string {
		if owner, _ := jobrun.SetupOwner(in.Config); owner != job || !ranOnInstance(j, in) {
			return nil
		}
		return map[string]string{jobrun.SavedKey: job}
	})
	return err
}

// kept serves a job's kept files, a gzipped tar of its keep paths, to box pull, and saved what
// the job wrote.
func (s *Server) kept(w http.ResponseWriter, r *http.Request)  { s.archive(w, r, keptArchive) }
func (s *Server) saved(w http.ResponseWriter, r *http.Request) { s.archive(w, r, savedArchive) }

func (s *Server) archive(w http.ResponseWriter, r *http.Request, kind archiveKind) {
	j, ok := s.W.Job(r.PathValue("key"))
	if !ok {
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "no such job")
		return
	}
	f, until, err := s.W.Logs.Files(j, kind)
	if err != nil {
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "boxd kept no files for this job")
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set(dash.KeptUntilHeader, until.UTC().Format(time.RFC3339))
	http.ServeContent(w, r, "", time.Time{}, f)
}
