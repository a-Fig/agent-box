package boxd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/digest"
	"github.com/a-Fig/agent-box/internal/jobrun"
)

// Kept files (#258): a run's keep paths, which the job's wrapper tars into <job>.files.tgz when
// the command ends (jobrun.KeepScript), go with its log. When the job ends boxd copies the
// archive into Logs.Dir as <box>.<id>.files.tgz, by the same checks as the log, and box pull gets
// it from GET /api/jobs/{key}/kept once the box can't give the files. An archive is kept for as
// long as the job's .meta says (keepSec, #855), or jobrun.KeptFor when it says nothing; all of them
// together take at most keptFilesMax, and the one saved longest ago goes first. One kept for less
// than jobrun.KeptFor has its seconds in its name: <box>.<id>.172800.files.tgz.
//
// Saved files go the same way: what every job wrote (jobrun.SaveScript), as <box>.<id>.saved.tgz,
// kept for jobrun.SavedFor. They have a limit of their own, so they never push out files a run
// asked to keep.
type archiveKind struct {
	ext string
	one int64         // one job's archive
	all int64         // all of them together
	age time.Duration // how long each is kept, from its file's time
}

// The limits hold what box promises, 48 hours of kept files and 24 of saved ones. At 2 GiB each they
// didn't: on 2026-12-27 the last day had brought 1.5 GiB of kept files, and the oldest saved ones
// were from 12 hours before (#693).
const (
	keptFilesMax  = 8 << 30
	savedFilesMax = 6 << 30
)

var (
	keptArchive  = archiveKind{".files.tgz", jobrun.KeptFilesMax, keptFilesMax, jobrun.KeptFor}
	savedArchive = archiveKind{".saved.tgz", jobrun.SavedFilesMax, savedFilesMax, jobrun.SavedFor}
	jobReport    = archiveKind{".report.json", 0, 64 << 20, jobrun.KeptFor} // KeepReport's
)

// KeepReport records what box job reads from a live box besides the log: the test digest and the
// job's own timing. A saved box stops at once, before a watcher that comes late has read them.
func (k *LogKeeper) KeepReport(ctx context.Context, inc Incus, j dash.Job) error {
	job := j.Box + "." + j.ID
	if !validJob.MatchString(job) {
		return fs.ErrNotExist
	}
	f := jobDir + "/" + job
	out, err := inc.Exec(ctx, j.Box, fmt.Sprintf("# report\nhead -c 100 %[1]s.times 2>/dev/null | tr -d '\\n'; echo\nhead -c %[2]d %[1]s.meta 2>/dev/null | base64 -w0; echo\ntimeout -k 2 10 bash -c %[3]s 2>/dev/null; exit 0",
		f, dash.MaxJobMetaBytes, jobrun.Shq(digest.Script(f))))
	if err != nil {
		return err
	}
	times, rest, _ := strings.Cut(string(out), "\n")
	meta, tests, _ := strings.Cut(rest, "\n")
	b, err := json.Marshal(dash.JobReport{Times: times, Meta: meta, Digest: digest.Parse(tests)})
	if err != nil {
		return err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := os.WriteFile(filepath.Join(k.Dir, job+jobReport.ext), b, 0o600); err != nil {
		return err
	}
	k.pruneFiles(jobReport)
	return nil
}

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
	var meta []byte
	if kind == keptArchive {
		if m, err := inc.FileStream(ctx, j.Box, jobDir+"/"+job+".meta"); err == nil {
			meta, _ = io.ReadAll(io.LimitReader(m, dash.MaxJobMetaBytes))
			m.Close()
		}
	}
	// The file endpoint names the box by name: keep nothing if another box took it meanwhile.
	if err := sameBox(ctx, inc, j); err != nil {
		return err
	}
	name := job + kind.ext
	if d := keepFor(meta); kind == keptArchive && d < kind.age {
		name = fmt.Sprintf("%s.%d%s", job, int64(d/time.Second), kind.ext)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := os.Rename(tmp.Name(), filepath.Join(k.Dir, name)); err != nil {
		return err
	}
	k.pruneFiles(kind)
	return nil
}

// keepFor is how long a job's .meta says its kept files last. A box from before #855 says nothing
// and its job's log says 7 days.
func keepFor(meta []byte) time.Duration {
	var m struct {
		KeepSec int64 `json:"keepSec"`
	}
	if json.Unmarshal(meta, &m) != nil || m.KeepSec <= 0 || m.KeepSec > int64(jobrun.KeptFor/time.Second) {
		return jobrun.KeptFor
	}
	return time.Duration(m.KeepSec) * time.Second
}

// ageOf is how long the archive at path is kept from its file's time: what its name says, or the
// kind's age.
func (kind archiveKind) ageOf(path string) time.Duration {
	if p := strings.Split(strings.TrimSuffix(filepath.Base(path), kind.ext), "."); len(p) == 3 {
		if sec, err := strconv.ParseInt(p[2], 10, 64); err == nil {
			return time.Duration(sec) * time.Second
		}
	}
	return kind.age
}

// pruneFiles deletes the kind's archives past their age, then the oldest until they fit its
// limit. With k.mu held.
func (k *LogKeeper) pruneFiles(kind archiveKind) {
	paths, _ := filepath.Glob(filepath.Join(k.Dir, "*"+kind.ext))
	var files []keptLog
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil {
			files = append(files, keptLog{path: p, size: st.Size(), mod: st.ModTime(), age: kind.ageOf(p)})
		}
	}
	k.sweep(files, kind.all)
}

// Files opens j's archive of one kind and says when it expires. fs.ErrNotExist when boxd kept none, or
// it has expired.
func (k *LogKeeper) Files(j dash.Job, kind archiveKind) (*os.File, time.Time, error) {
	job := j.Box + "." + j.ID
	if k == nil || !validJob.MatchString(job) {
		return nil, time.Time{}, fs.ErrNotExist
	}
	path := filepath.Join(k.Dir, job+kind.ext)
	if timed, _ := filepath.Glob(filepath.Join(k.Dir, job+".*"+kind.ext)); len(timed) > 0 {
		path = timed[0]
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, time.Time{}, err
	}
	until := st.ModTime().Add(kind.ageOf(path))
	if !k.Now().Before(until) {
		f.Close()
		return nil, time.Time{}, fs.ErrNotExist
	}
	return f, until, nil
}

// markSaved records on j's box that boxd holds what j wrote, or that j was cancelled. That ends the
// box's grace for box pull (jobrun.JustEnded) and lets it stop at once, unless the box has moved on
// to another job.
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

// report serves a job's dash.JobReport.
func (s *Server) report(w http.ResponseWriter, r *http.Request) {
	s.archive(w, r, jobReport, "application/json")
}

// kept serves a job's kept files, a gzipped tar of its keep paths, to box pull, and saved what
// the job wrote.
func (s *Server) kept(w http.ResponseWriter, r *http.Request) {
	s.archive(w, r, keptArchive, "application/gzip")
}
func (s *Server) saved(w http.ResponseWriter, r *http.Request) {
	s.archive(w, r, savedArchive, "application/gzip")
}

func (s *Server) archive(w http.ResponseWriter, r *http.Request, kind archiveKind, contentType string) {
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
	w.Header().Set("Content-Type", contentType)
	w.Header().Set(dash.KeptUntilHeader, until.UTC().Format(time.RFC3339))
	http.ServeContent(w, r, "", time.Time{}, f)
}
