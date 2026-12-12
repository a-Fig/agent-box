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
const keptFilesMax = 2 << 30

func keptFilesName(job string) string { return job + ".files.tgz" }

// KeepFiles copies j's kept files from its box, if the box is still the one j ran on and the run
// kept any, and prunes. fs.ErrNotExist when there is nothing to keep.
func (k *LogKeeper) KeepFiles(ctx context.Context, inc Incus, j dash.Job) error {
	job := j.Box + "." + j.ID
	if !validJob.MatchString(job) || (j.State != dash.JobDone && j.State != dash.JobLost) {
		return fs.ErrNotExist
	}
	// Most runs keep nothing: ask for the archive first, a cheap 404, and check the box after.
	r, err := inc.FileStream(ctx, j.Box, jobDir+"/"+keptFilesName(job))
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
	n, err := io.Copy(tmp, io.LimitReader(r, jobrun.KeptFilesMax+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > jobrun.KeptFilesMax {
		return fmt.Errorf("the kept files are over %dMiB", jobrun.KeptFilesMax>>20)
	}
	// The file endpoint names the box by name: keep nothing if another box took it meanwhile.
	if err := sameBox(ctx, inc, j); err != nil {
		return err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := os.Rename(tmp.Name(), filepath.Join(k.Dir, keptFilesName(job))); err != nil {
		return err
	}
	k.pruneFiles()
	return nil
}

// pruneFiles deletes archives past jobrun.KeptFor, then the oldest until they fit keptFilesMax.
// With k.mu held.
func (k *LogKeeper) pruneFiles() {
	now := k.Now()
	paths, _ := filepath.Glob(filepath.Join(k.Dir, "*.files.tgz"))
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
		if now.Sub(st.ModTime()) > jobrun.KeptFor {
			os.Remove(p)
			continue
		}
		all = append(all, kept{p, st.Size(), st.ModTime()})
		total += st.Size()
	}
	slices.SortFunc(all, func(a, b kept) int { return a.mod.Compare(b.mod) })
	for _, f := range all {
		if total <= keptFilesMax {
			break
		}
		os.Remove(f.path)
		total -= f.size
	}
}

// Files opens j's kept archive and says when it expires. fs.ErrNotExist when boxd kept none, or
// it has expired.
func (k *LogKeeper) Files(j dash.Job) (*os.File, time.Time, error) {
	job := j.Box + "." + j.ID
	if k == nil || !validJob.MatchString(job) {
		return nil, time.Time{}, fs.ErrNotExist
	}
	f, err := os.Open(filepath.Join(k.Dir, keptFilesName(job)))
	if err != nil {
		return nil, time.Time{}, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, time.Time{}, err
	}
	until := st.ModTime().Add(jobrun.KeptFor)
	if !k.Now().Before(until) {
		f.Close()
		return nil, time.Time{}, fs.ErrNotExist
	}
	return f, until, nil
}

// kept serves a job's kept files, a gzipped tar of its keep paths, to box pull.
func (s *Server) kept(w http.ResponseWriter, r *http.Request) {
	j, ok := s.W.Job(r.PathValue("key"))
	if !ok {
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "no such job")
		return
	}
	f, until, err := s.W.Logs.Files(j)
	if err != nil {
		writeError(w, http.StatusNotFound, dash.CodeNotFound, "boxd kept no files for this job")
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set(dash.KeptUntilHeader, until.UTC().Format(time.RFC3339))
	http.ServeContent(w, r, "", time.Time{}, f)
}
