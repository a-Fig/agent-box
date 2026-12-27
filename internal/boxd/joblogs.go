package boxd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
)

// Kept logs (#258): when a job ends, boxd copies its log off the box into Logs.Dir, so the log
// endpoint still pages it by job once the box is reclaimed, stopped or reused. A log is kept
// for keptLogsFor; all of them together take at most keptLogsMax, and over that the oldest go
// first, a failed job's after every passing one's.
const (
	keptLogMax  = 16 << 20 // a longer log keeps its last 16MiB
	keptLogsMax = 1 << 30
	keptLogsFor = jobrun.KeptFor
	keepLogTime = 2 * time.Minute
)

// LogKeeper keeps ended jobs' logs on the host. A file is <box>.<id>@<start>.log, or
// .fail.log for a job that didn't exit 0, where start is the byte of the log it begins at.
type LogKeeper struct {
	Dir     string
	Now     func() time.Time
	mu      sync.Mutex
	copying map[chan struct{}]string // the box each running copy reads, for Wait
}

// begin marks box's log as being copied until done is called.
func (k *LogKeeper) begin(box string) (done func()) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.copying == nil {
		k.copying = map[chan struct{}]string{}
	}
	ch := make(chan struct{})
	k.copying[ch] = box
	return func() {
		k.mu.Lock()
		delete(k.copying, ch)
		k.mu.Unlock()
		close(ch)
	}
}

// Wait returns once no copy of box's log runs, or ctx ends: a delete waits, so the copy finishes.
func (k *LogKeeper) Wait(ctx context.Context, box string) {
	if k == nil {
		return
	}
	k.mu.Lock()
	var running []chan struct{} // jobs on a repo box end back to back, so their copies overlap
	for ch, b := range k.copying {
		if b == box {
			running = append(running, ch)
		}
	}
	k.mu.Unlock()
	for _, ch := range running {
		select {
		case <-ch:
		case <-ctx.Done():
		}
	}
}

// Keep copies j's log from its box, if the box is still the one j ran on, and prunes.
func (k *LogKeeper) Keep(ctx context.Context, inc Incus, j dash.Job) error {
	job := j.Box + "." + j.ID
	if !validJob.MatchString(job) || (j.State != dash.JobDone && j.State != dash.JobLost) {
		return fs.ErrNotExist
	}
	path := jobDir + "/" + job + ".log"
	if err := sameBox(ctx, inc, j); err != nil {
		return err
	}
	_, size, err := inc.FileRange(ctx, j.Box, path, 0, 1)
	if err != nil {
		return err
	}
	start := max(0, size-keptLogMax)
	if err := os.MkdirAll(k.Dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(k.Dir, ".keep-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	for off := start; off < size; {
		b, _, err := inc.FileRange(ctx, j.Box, path, off, min(dash.MaxLogChunk, size-off))
		if err == nil && len(b) == 0 {
			err = io.ErrUnexpectedEOF
		}
		if err != nil {
			tmp.Close()
			return err
		}
		if _, err := tmp.Write(b); err != nil {
			tmp.Close()
			return err
		}
		off += int64(len(b))
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// The file endpoint names the box by name: keep nothing if another box took it meanwhile.
	if err := sameBox(ctx, inc, j); err != nil {
		return err
	}
	ext := ".log"
	if j.Exit == nil || *j.Exit != 0 {
		ext = ".fail.log"
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, old := range k.logs(job) {
		os.Remove(old.path)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(k.Dir, job+"@"+strconv.FormatInt(start, 10)+ext)); err != nil {
		return err
	}
	k.prune()
	return nil
}

// sameBox says the box named j.Box is still the one j ran on. It reads no box's state: Incus
// answers "Invalid PID -1" for a box that is starting or stopping, and one failed read fails
// Instances, so another box's start used to lose this job's files (#693).
func sameBox(ctx context.Context, inc Incus, j dash.Job) error {
	if j.BoxUID != "" {
		uids, err := inc.InstanceUIDs(ctx)
		if err == nil && uids[j.Box] != j.BoxUID {
			err = fs.ErrNotExist
		}
		return err
	}
	instances, err := inc.Instances(ctx)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(instances, func(in Instance) bool { return ranOnInstance(j, in) }) {
		return nil
	}
	return fs.ErrNotExist
}

type keptLog struct {
	path  string
	start int64
	size  int64
	fail  bool
	mod   time.Time
	job   string // an archive's job ID, which starts with when the job began
}

// logs lists the kept logs, or those of job when it isn't "". With k.mu held.
func (k *LogKeeper) logs(job string) []keptLog {
	pattern := "*@*.log"
	if job != "" {
		pattern = job + "@*.log"
	}
	paths, _ := filepath.Glob(filepath.Join(k.Dir, pattern))
	var out []keptLog
	for _, p := range paths {
		name := strings.TrimSuffix(filepath.Base(p), ".log")
		name, fail := strings.CutSuffix(name, ".fail")
		_, s, _ := strings.Cut(name, "@")
		start, err := strconv.ParseInt(s, 10, 64)
		st, serr := os.Stat(p)
		if err != nil || serr != nil {
			continue
		}
		out = append(out, keptLog{path: p, start: start, size: st.Size(), fail: fail, mod: st.ModTime()})
	}
	return out
}

// prune deletes logs past keptLogsFor, then the oldest until they fit keptLogsMax, passing jobs'
// before failed ones'. With k.mu held.
func (k *LogKeeper) prune() {
	now := k.Now()
	tmps, _ := filepath.Glob(filepath.Join(k.Dir, ".keep-*")) // a copy boxd stopped during
	for _, p := range tmps {
		if st, err := os.Stat(p); err == nil && now.Sub(st.ModTime()) > keepLogTime {
			os.Remove(p)
		}
	}
	k.sweep(k.logs(""), keptLogsFor, keptLogsMax)
}

// sweep deletes the files past age, then the oldest until the rest fit limit, failed jobs' last.
// An archive is as old as its job: its file's time says when it expires, and one kept for 48 hours
// is dated 5 days back, so by that time each new one was the first to go (#693). With k.mu held.
func (k *LogKeeper) sweep(files []keptLog, age time.Duration, limit int64) {
	now := k.Now()
	var kept []keptLog
	var total int64
	for _, l := range files {
		if now.Sub(l.mod) > age {
			os.Remove(l.path)
			continue
		}
		kept = append(kept, l)
		total += l.size
	}
	slices.SortFunc(kept, func(a, b keptLog) int {
		if a.fail != b.fail {
			if a.fail {
				return 1
			}
			return -1
		}
		return cmp.Or(strings.Compare(a.job, b.job), a.mod.Compare(b.mod))
	})
	for _, l := range kept {
		if total <= limit {
			break
		}
		os.Remove(l.path)
		total -= l.size
	}
}

// Read is a page of j's kept log from offset, as readStoppedLog gives a stopped box's: at most
// limit bytes, cut at a character's start unless raw. A page asked for before the kept part
// starts where it does. fs.ErrNotExist when boxd kept none.
func (k *LogKeeper) Read(j dash.Job, offset, limit int64, raw bool) (dash.LogChunk, error) {
	job := j.Box + "." + j.ID
	if k == nil || !validJob.MatchString(job) {
		return dash.LogChunk{}, fs.ErrNotExist
	}
	k.mu.Lock()
	logs := k.logs(job)
	k.mu.Unlock()
	if len(logs) != 1 {
		return dash.LogChunk{}, fs.ErrNotExist
	}
	l := logs[0]
	size := l.start + l.size
	if offset >= size {
		return dash.LogChunk{Offset: offset, EOF: true, Stopped: true, LogBytes: size}, nil
	}
	offset = max(offset, l.start)
	f, err := os.Open(l.path)
	if err != nil {
		return dash.LogChunk{}, err
	}
	defer f.Close()
	data := make([]byte, min(limit, size-offset))
	if _, err := f.ReadAt(data, offset-l.start); err != nil && !errors.Is(err, io.EOF) {
		return dash.LogChunk{}, fmt.Errorf("reading the kept log: %w", err)
	}
	return logPage(data, offset, size, raw), nil
}
