package boxd

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

// The history is JSON lines in Dir (docs/ui.md, "History"): events-DATE.jsonl,
// and samples-DATE.jsonl, both kept as long as the host's setting says
// (retention.go). Every line has
// "v": 1; a reader skips a line it can't parse, so a crash mid-write loses
// that line only.
const TailDays = 30 // a job's kept tail is dropped from its events after this

// Event types in the events files.
const (
	recJobStart    = "job-start"
	recJobEnd      = "job-end"
	recBoxCreate   = "box-create"
	recBoxDelete   = "box-delete"
	recMode        = "mode" // the mode changed
	recControl     = "control"
	actionEvict    = "evict" // a control: the queue deleted kept box Target for job By's room
	recRefusal     = "refusal"
	recQueueAdd    = "queue-add"    // a job was queued
	recQueueStart  = "queue-start"  // boxd started it; seconds is the wait
	recQueueCancel = "queue-cancel" // cancelled while it waited
	recQueueDrop   = "queue-drop"   // it could never start, or waited too long
)

// record is one line of an events file.
type record struct {
	V       int               `json:"v"`
	At      time.Time         `json:"at"`
	Type    string            `json:"type"`
	Job     *dash.Job         `json:"job,omitempty"`
	Seconds float64           `json:"seconds,omitempty"` // job-end: how long it ran
	Box     *boxRec           `json:"box,omitempty"`
	Mode    *modeRec          `json:"mode,omitempty"`
	Refusal *dash.RefusalBody `json:"refusal,omitempty"`
	Control *controlRec       `json:"control,omitempty"`
}

type boxRec struct {
	Name      string    `json:"name"`
	Size      string    `json:"size"`
	GPU       bool      `json:"gpu"`
	CreatedAt time.Time `json:"createdAt"`
}

func (b boxRec) id() string { return b.Name + "@" + b.CreatedAt.UTC().Format(time.RFC3339Nano) }

type modeRec struct {
	Mode string `json:"mode"`
}

// controlRec is something done from the page (step 4 of docs/ui.md).
type controlRec struct {
	Action string `json:"action"`
	Target string `json:"target"`
	By     string `json:"by"`
}

// sample is one line of a samples file: each minute, one for the machine and
// one per box with what it used (kind "use", in Use). Files written before
// 2026-11-25 also hold a line per box of kind "box", which nothing reads.
type sample struct {
	V        int       `json:"v"`
	At       time.Time `json:"at"`
	Kind     string    `json:"kind"` // machine or use
	MemUsed  int64     `json:"memUsed,omitempty"`
	MemCap   int64     `json:"memCap,omitempty"`
	MemAlloc int64     `json:"memAlloc,omitempty"` // what boxes hold of the cap
	WSL      int64     `json:"wslMemory,omitempty"`
	Queued   int       `json:"queued,omitempty"` // jobs waiting in the queue
	Use      *boxUse   `json:"use,omitempty"`
}

type boxSpan struct {
	rec   boxRec
	start time.Time
	end   *time.Time
}

// unsetTime reports a zero or Unix-epoch timestamp that Incus reports while
// an instance is still being created.
func unsetTime(t time.Time) bool {
	return t.IsZero() || t.Unix() <= 0
}

type modeAt struct {
	at time.Time
	modeRec
}

type waitAt struct {
	at      time.Time
	seconds float64
}

// evictAt is when the queue deleted a kept throwaway, and for which job.
type evictAt struct {
	at  time.Time
	job string
}

type refusalAt struct {
	at  time.Time
	why string
}

// History writes the files and answers questions from them. It keeps every
// event in memory: a busy day is a few hundred lines.
type History struct {
	dir string
	now func() time.Time

	mu          sync.Mutex
	jobs        map[string]*dash.Job
	byBox       map[string]map[string]*dash.Job // box name -> key -> job
	boxes       map[string]*boxSpan
	modes       []modeAt
	refusals    []refusalAt
	queueAdd    []time.Time
	waits       []waitAt
	evicted     map[string]evictAt   // kept throwaways the queue deleted for room, by box name
	days        int                  // how many days to keep; 0 until a poll has read it
	pruneDue    bool                 // days changed since the last prune
	hourly      map[string][]hourAgg // done days' minute samples, by UTC hour
	stripped    map[string]bool      // events-*.jsonl already stripped of old tails
	todayDate   string               // cached incremental state for today's samples file
	todayOffset int64
	todayQueued time.Time
	todayHourly []hourAgg
}

// hourAgg is an hour's minute samples: the machine's memory, and each size's
// box time.
type hourAgg struct {
	mem   memAgg
	boxes map[string]dash.BoxTime
}

type memAgg struct {
	sum, n int64
	cap    int64
}

// OpenHistory reads the events files in dir, making dir if it is missing.
func OpenHistory(dir string, now func() time.Time) (*History, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	h := &History{dir: dir, now: now, jobs: map[string]*dash.Job{}, byBox: map[string]map[string]*dash.Job{}, boxes: map[string]*boxSpan{}, evicted: map[string]evictAt{}, hourly: map[string][]hourAgg{}, stripped: map[string]bool{}}
	files, _ := filepath.Glob(filepath.Join(dir, "events-*.jsonl"))
	slices.Sort(files)
	tailCut := now().Add(-TailDays * 24 * time.Hour)
	scanBuf := make([]byte, 64<<10)
	for _, f := range files {
		eachLineBuf(f, scanBuf, func(b []byte) {
			var r record
			if json.Unmarshal(b, &r) == nil && r.V == 1 {
				if r.Job != nil && r.Job.StartedAt.Before(tailCut) {
					r.Job.Tail = ""
				}
				h.apply(r)
			}
		})
	}
	return h, nil
}

func eachLine(path string, fn func([]byte)) {
	eachLineBuf(path, make([]byte, 64<<10), fn)
}

func eachLineBuf(path string, buf []byte, fn func([]byte)) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(buf, 4<<20)
	for sc.Scan() {
		if b := bytes.TrimSpace(sc.Bytes()); len(b) > 0 {
			fn(b)
		}
	}
}

// apply folds a record into memory.
func (h *History) apply(r record) {
	switch r.Type {
	case recQueueAdd:
		h.queueAdd = append(h.queueAdd, r.At)
		return
	case recQueueStart:
		h.waits = append(h.waits, waitAt{r.At, r.Seconds})
		return
	case recQueueCancel, recQueueDrop:
		return
	case recJobStart, recJobEnd:
		if r.Job == nil {
			return
		}
		j := *r.Job
		if old, ok := h.jobs[j.Key]; ok {
			if r.Type == recJobStart && old.State != dash.JobRunning {
				return // an end already read wins over a repeated start
			}
			if old.Box != j.Box && h.byBox != nil {
				delete(h.byBox[old.Box], j.Key)
			}
		}
		h.jobs[j.Key] = &j
		if h.byBox == nil {
			h.byBox = map[string]map[string]*dash.Job{}
		}
		m := h.byBox[j.Box]
		if m == nil {
			m = map[string]*dash.Job{}
			h.byBox[j.Box] = m
		}
		m[j.Key] = &j
	case recBoxCreate:
		if r.Box != nil {
			start := r.Box.CreatedAt
			if unsetTime(start) {
				start = r.At
			}
			h.boxes[r.Box.id()] = &boxSpan{rec: *r.Box, start: start}
		}
	case recBoxDelete:
		if r.Box != nil {
			if s, ok := h.boxes[r.Box.id()]; ok {
				at := r.At
				s.end = &at
			}
		}
	case recMode:
		if r.Mode != nil {
			h.modes = append(h.modes, modeAt{r.At, *r.Mode})
		}
	case recControl:
		if c := r.Control; c != nil && c.Action == actionEvict {
			h.evicted[c.Target] = evictAt{r.At, c.By}
		}
	case recRefusal:
		if r.Refusal != nil {
			h.refusals = append(h.refusals, refusalAt{r.At, r.Refusal.Why})
		}
	}
}

// Record appends an event, masking the job's and the refusal's text first.
func (h *History) Record(r record) error {
	r.V = 1
	if r.At.IsZero() {
		r.At = h.now()
	}
	r.At = r.At.UTC()
	if r.Job != nil {
		j := *r.Job
		if r.Type == recJobStart {
			j.Tail = ""
		} else {
			j.Tail = Mask(j.Tail)
		}
		j.Command, j.Reason, j.Repo = Mask(j.Command), Mask(j.Reason), Mask(j.Repo)
		r.Job = &j
	}
	if r.Refusal != nil {
		f := *r.Refusal
		f.Reason = Mask(f.Reason)
		r.Refusal = &f
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.apply(r)
	return appendLine(filepath.Join(h.dir, "events-"+r.At.Format("2006-01-02")+".jsonl"), b)
}

// Samples appends one minute's samples.
func (h *History) Samples(ss []sample) error {
	if len(ss) == 0 {
		return nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, s := range ss {
		s.V = 1
		if err := enc.Encode(s); err != nil {
			return err
		}
	}
	at := ss[0].At.UTC()
	return appendRaw(filepath.Join(h.dir, "samples-"+at.Format("2006-01-02")+".jsonl"), buf.Bytes())
}

func appendLine(path string, b []byte) error {
	return appendRaw(path, append(b, '\n'))
}

func appendRaw(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o640)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// Prune deletes files and jobs past their keep, and drops kept tails older
// than TailDays from the events files. Until SetDays it does nothing.
func (h *History) Prune() error {
	now := h.now().UTC()
	day := func(name, prefix string) (time.Time, bool) {
		t, err := time.Parse("2006-01-02", strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".jsonl"))
		return t, err == nil
	}
	h.mu.Lock() // Record appends to these files
	defer h.mu.Unlock()
	if h.days == 0 {
		return nil
	}
	cutoff := now.Add(-time.Duration(h.days+1) * 24 * time.Hour)
	var scanBuf []byte
	var errs []error
	for _, prefix := range []string{"events-", "samples-"} {
		files, _ := filepath.Glob(filepath.Join(h.dir, prefix+"*.jsonl"))
		for _, f := range files {
			t, ok := day(filepath.Base(f), prefix)
			if !ok {
				continue
			}
			age := now.Sub(t)
			switch {
			case expiredAt(cutoff, t):
				if err := os.Remove(f); err != nil {
					errs = append(errs, err)
				}
				if prefix == "samples-" {
					delete(h.hourly, t.Format("2006-01-02"))
				}
			case prefix == "events-" && age > time.Duration(TailDays+1)*24*time.Hour:
				if !h.stripped[f] {
					if scanBuf == nil {
						scanBuf = make([]byte, 64<<10)
					}
					if err := stripTails(f, scanBuf); err != nil {
						errs = append(errs, err)
					} else {
						if h.stripped == nil {
							h.stripped = map[string]bool{}
						}
						h.stripped[f] = true
					}
				}
			}
		}
	}
	for key, j := range h.jobs {
		if expiredAt(cutoff, j.StartedAt) && (j.State == dash.JobDone || j.State == dash.JobLost) {
			delete(h.jobs, key)
			if h.byBox != nil {
				if bm := h.byBox[j.Box]; bm != nil {
					delete(bm, key)
					if len(bm) == 0 {
						delete(h.byBox, j.Box)
					}
				}
			}
		}
	}
	for id, s := range h.boxes {
		if s.end != nil && expiredAt(cutoff, *s.end) {
			delete(h.boxes, id)
		}
	}
	// Keep the newest expired mode record so segments() knows the active mode at window start.
	if len(h.modes) > 1 {
		keepFrom := 0
		for i := 0; i < len(h.modes)-1; i++ {
			if expiredAt(cutoff, h.modes[i+1].at) {
				keepFrom = i + 1
			} else {
				break
			}
		}
		if keepFrom > 0 {
			h.modes = slices.Clone(h.modes[keepFrom:])
		}
	}
	h.refusals = slices.DeleteFunc(h.refusals, func(r refusalAt) bool { return expiredAt(cutoff, r.at) })
	h.queueAdd = slices.DeleteFunc(h.queueAdd, func(t time.Time) bool { return expiredAt(cutoff, t) })
	h.waits = slices.DeleteFunc(h.waits, func(wt waitAt) bool { return expiredAt(cutoff, wt.at) })
	for box, ev := range h.evicted {
		if expiredAt(cutoff, ev.at) {
			delete(h.evicted, box)
		}
	}
	h.dropOldTails(now)
	if len(errs) > 0 {
		return fmt.Errorf("prune history: %v", errs)
	}
	return nil
}

var (
	tailKeyBytes   = []byte(`"tail"`)
	emptyTailBytes = []byte(`"tail":""`)
)

// stripTails rewrites an events file without its jobs' tails, once.
func stripTails(path string, scanBuf []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o640)
	if err != nil {
		return err
	}
	bw := bufio.NewWriterSize(f, 64<<10)
	changed := false
	var werr error
	eachLineBuf(path, scanBuf, func(b []byte) {
		if werr != nil {
			return
		}
		if bytes.Contains(b, tailKeyBytes) && !bytes.Contains(b, emptyTailBytes) {
			var r record
			if json.Unmarshal(b, &r) == nil && r.Job != nil && r.Job.Tail != "" {
				r.Job.Tail = ""
				if nb, err := json.Marshal(r); err == nil {
					b, changed = nb, true
				}
			}
		}
		if _, err := bw.Write(b); err != nil {
			werr = err
			return
		}
		if err := bw.WriteByte('\n'); err != nil {
			werr = err
		}
	})
	if werr == nil {
		werr = bw.Flush()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil || !changed {
		os.Remove(tmp)
		return werr
	}
	return os.Rename(tmp, path)
}

func (h *History) dropOldTails(now time.Time) {
	cut := now.Add(-TailDays * 24 * time.Hour)
	for _, j := range h.jobs {
		if j.StartedAt.Before(cut) {
			j.Tail = ""
		}
	}
}

// boxJobs returns the indexed job set for box, falling back to h.jobs if a
// test constructed History without OpenHistory/Record. With h.mu held.
func (h *History) boxJobs(box string) map[string]*dash.Job {
	if h.byBox != nil {
		return h.byBox[box]
	}
	return h.jobs
}

// DeleteRiskOn is the delete warning from the recorded jobs on b: one pass
// over the history that keeps only the jobs that count (#247), so a delete
// never copies or sorts the whole history.
func (h *History) DeleteRiskOn(b dash.Box, now time.Time) dash.DeleteWarning {
	h.mu.Lock()
	defer h.mu.Unlock()
	var w dash.DeleteWarning
	for _, j := range h.boxJobs(b.Name) {
		if !ranOn(*j, b) {
			continue
		}
		switch active, recent := j.DeleteClass(now); {
		case active:
			w.Active = append(w.Active, *j)
		case recent:
			w.Recent = append(w.Recent, *j)
		}
	}
	byStart := func(x, y dash.Job) int { return y.StartedAt.Compare(x.StartedAt) }
	slices.SortFunc(w.Active, byStart)
	slices.SortFunc(w.Recent, byStart)
	return w
}

// Job returns a recorded job.
func (h *History) Job(key string) (dash.Job, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	j, ok := h.jobs[key]
	if !ok {
		return dash.Job{}, false
	}
	return *j, true
}

// EndedOn names the jobs ("<box>.<id>", as box names their files) recorded as
// ended on the box in, so a scan can skip their details.
func (h *History) EndedOn(in Instance) map[string]bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]bool{}
	for _, j := range h.boxJobs(in.Name) {
		if j.Box == in.Name && (j.State == dash.JobDone || j.State == dash.JobLost) && ranOnInstance(*j, in) {
			out[in.Name+"."+j.ID] = true
		}
	}
	return out
}

// EndedHere says whether a job recorded on in, by its UID (ranOnInstance),
// has ended. A job recorded without a UID never counts: ranOn's fallback by
// name and creation time could credit a predecessor's job to a same-name box
// made within the grace (holds), one whose first job is still starting.
func (h *History) EndedHere(in Instance) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, j := range h.boxJobs(in.Name) {
		if j.BoxUID != "" && (j.State == dash.JobDone || j.State == dash.JobLost) && ranOnInstance(*j, in) {
			return true
		}
	}
	return false
}

// LastEnded is the job that started last of those recorded on the box
// on the box in, if it has ended: the one whose 24h the box holds. A
// queued job's name is when it was queued, so the newest name may not be it.
func (h *History) LastEnded(in Instance) (dash.Job, bool) {
	j, _, ok := h.LastAndLatestEnd(in)
	return j, ok
}

// LatestEnd is when the last of the jobs recorded on the box in ended, or the
// zero time. With two jobs on one box that isn't LastEnded's end: the job
// that started first can end last.
func (h *History) LatestEnd(in Instance) time.Time {
	_, latest, _ := h.LastAndLatestEnd(in)
	return latest
}

// LastAndLatestEnd returns both LastEnded and LatestEnd for in under one lock
// and one box-scoped pass.
func (h *History) LastAndLatestEnd(in Instance) (dash.Job, time.Time, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out dash.Job
	var latest time.Time
	for _, j := range h.boxJobs(in.Name) {
		if j.Box != in.Name || !ranOnInstance(*j, in) {
			continue
		}
		if j.StartedAt.After(out.StartedAt) {
			out = *j
		}
		if j.EndedAt != nil && j.EndedAt.After(latest) {
			latest = *j.EndedAt
		}
	}
	return out, latest, out.Box != "" && (out.State == dash.JobDone || out.State == dash.JobLost)
}

// Open returns the jobs recorded as started but not ended, and the boxes
// recorded as created but not deleted: what a restart reconciles.
func (h *History) Open() (jobs []dash.Job, boxes []boxRec) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, j := range h.jobs {
		if j.State == dash.JobRunning || j.State == dash.JobPaused {
			jobs = append(jobs, *j)
		}
	}
	for _, b := range h.boxes {
		if b.end == nil {
			boxes = append(boxes, b.rec)
		}
	}
	return jobs, boxes
}

// LastMode is the last mode recorded, or nil.
func (h *History) LastMode() *modeRec {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.modes) == 0 {
		return nil
	}
	m := h.modes[len(h.modes)-1].modeRec
	return &m
}

// Filter is GET /api/jobs's query.
type Filter struct {
	Repo, Agent, Kind, Machine, Result, Q string
	// Since and Until, when set, keep the jobs that started in [Since, Until):
	// a span of History's, opened from its charts (#292).
	Since, Until time.Time
	// Box, when its UID is set, keeps the jobs that ran on that one box
	// (dash.Job.RanOn), not those of another box of its name, and asks for
	// the page's Last.
	Box dash.Box
	// Before is the last job of the page before: the page is the jobs after
	// it in newest-first order.
	Before *dash.Job
	Limit  int
}

// newest orders jobs newest first: by startedAt, then by key, since start
// times have one-second resolution.
func newest(a, b dash.Job) int {
	if c := b.StartedAt.Compare(a.StartedAt); c != 0 {
		return c
	}
	return strings.Compare(b.Key, a.Key)
}

func newestPtr(a, b *dash.Job) int {
	if c := b.StartedAt.Compare(a.StartedAt); c != 0 {
		return c
	}
	return strings.Compare(b.Key, a.Key)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func asciiLower(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func containsFold(s, lowerNeedle string) bool {
	if len(lowerNeedle) == 0 {
		return true
	}
	if len(s) < len(lowerNeedle) {
		return false
	}
	if isASCII(lowerNeedle) && isASCII(s) {
		c0 := lowerNeedle[0]
		limit := len(s) - len(lowerNeedle)
		for i := 0; i <= limit; i++ {
			if asciiLower(s[i]) != c0 {
				continue
			}
			j := 1
			for j < len(lowerNeedle) && asciiLower(s[i+j]) == lowerNeedle[j] {
				j++
			}
			if j == len(lowerNeedle) {
				return true
			}
		}
		return false
	}
	return strings.Contains(strings.ToLower(s), lowerNeedle)
}

func (f Filter) match(j *dash.Job, lowerQ string, checkedBox bool) bool {
	if f.Repo != "" && f.Repo != j.Repo && f.Repo != repoShort(j.Repo) {
		return false
	}
	if (f.Agent != "" && f.Agent != j.Agent.Session) || (f.Kind != "" && f.Kind != j.Kind) ||
		(f.Machine != "" && f.Machine != j.Machine) || (f.Result != "" && f.Result != j.Result()) ||
		(!checkedBox && f.Box.UID != "" && !j.RanOn(f.Box)) {
		return false
	}
	if (!f.Since.IsZero() && j.StartedAt.Before(f.Since)) || (!f.Until.IsZero() && !j.StartedAt.Before(f.Until)) {
		return false
	}
	if f.Before != nil && newestPtr(f.Before, j) >= 0 {
		return false
	}
	if lowerQ != "" && !containsFold(j.Reason, lowerQ) && !containsFold(j.Command, lowerQ) && !containsFold(j.Branch, lowerQ) {
		return false
	}
	return true
}

// Finished returns finished jobs that match f, newest first.
func (h *History) Finished(f Filter) dash.JobsPage {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	lowerQ := strings.ToLower(f.Q)
	var p dash.JobsPage
	h.mu.Lock()
	src := h.jobs
	if f.Box.UID != "" {
		src = h.boxJobs(f.Box.Name)
	}
	var matched []*dash.Job
	for _, j := range src {
		if j.State != dash.JobDone && j.State != dash.JobLost {
			continue
		}
		if f.Box.UID != "" {
			if !j.RanOn(f.Box) {
				continue
			}
			if p.Last == nil || lastEnded(*j, *p.Last) {
				last := *j
				p.Last = &last
			}
		}
		if f.match(j, lowerQ, f.Box.UID != "") {
			matched = append(matched, j)
		}
	}
	slices.SortFunc(matched, newestPtr)
	n := min(len(matched), f.Limit)
	p.More = len(matched) > f.Limit
	p.Jobs = make([]dash.Job, n)
	for i := 0; i < n; i++ {
		p.Jobs[i] = *matched[i]
	}
	h.mu.Unlock()
	return p
}

// lastEnded says whether a ended after b, ties broken by key so the answer
// doesn't depend on map order.
func lastEnded(a, b dash.Job) bool {
	ea, eb := endOf(a), endOf(b)
	if !ea.Equal(eb) {
		return ea.After(eb)
	}
	return a.Key > b.Key
}

func endOf(j dash.Job) time.Time {
	if j.EndedAt != nil {
		return *j.EndedAt
	}
	return j.StartedAt
}

func repoShort(url string) string { return dash.RepoShort(url) }

// Live is what the watcher knows now, for the history's last bucket.
type Live struct {
	Mode   modeRec
	MemCap int64
}

// Range builds GET /api/history: the range's buckets (dash.Window) ending
// with the one holding now, and the totals of the same span before them.
func (h *History) Range(rng string, live Live) dash.History {
	now := h.now().UTC()
	start, step, n, ok := dash.Window(rng, now)
	if !ok {
		rng = dash.RangeDay
		start, step, n, _ = dash.Window(rng, now)
	}
	// The span before is cut where now falls in this one, so a day that has run for 9 hours is
	// compared with the 9 hours the day before, not all 24 of them.
	back := time.Duration(n) * step
	h.mu.Lock()
	curBuckets, durs := h.bucketsLocked(start, step, n, now, false)
	prevBuckets, _ := h.bucketsLocked(start.Add(-back), step, n, now.Add(-back), true)
	segs := segments(h.modes, start, now, live.Mode)
	var jobs []dash.Job
	for _, j := range h.jobs {
		if !j.StartedAt.Before(start) {
			jobs = append(jobs, *j)
		}
	}
	h.mu.Unlock()
	for i, byRepo := range durs {
		for r, ds := range byRepo {
			curBuckets[i].MedianSeconds.ByRepo[r] = dash.Median(ds)
		}
	}
	out := dash.History{
		Range:    rng,
		Buckets:  curBuckets,
		Previous: dash.Total(prevBuckets),
		Queued:   dash.QueueTotal(curBuckets),
		Segments: segs,
	}
	out.RunTimes = dash.RunTimesOf(jobs, start, now)
	out.SizeUse = dash.SizeUseOf(jobs, HostConfig(false).Sizes, start, now)
	var first time.Time
	out.BoxTime, first = h.fillSamples(out.Buckets, step, live.MemCap)
	if first.Sub(start) > step {
		out.BoxTimeSince = &first
	}
	return out
}

// bucketsLocked counts jobs, box-hours, refusals and the queue into n buckets of
// step from start, up to upto; memory is filled in by fillSamples. With h.mu held.
// When summaryOnly is true (for the previous comparison window), per-kind/repo/agent
// breakdowns and wait percentiles that dash.Total discards are skipped.
func (h *History) bucketsLocked(start time.Time, step time.Duration, n int, upto time.Time, summaryOnly bool) ([]dash.Bucket, []map[string][]float64) {
	out := make([]dash.Bucket, n)
	var durs []map[string][]float64
	if !summaryOnly {
		durs = make([]map[string][]float64, n)
	}
	for i := range out {
		b := dash.Bucket{
			Start:    start.Add(time.Duration(i) * step),
			Jobs:     dash.JobCounts{ByResult: map[string]int{}},
			BoxHours: dash.BoxHours{BySize: map[string]float64{}},
			Refusals: dash.RefusalCounts{ByWhy: map[string]int{}},
		}
		if !summaryOnly {
			b.Jobs.ByKind = map[string]int{}
			b.Jobs.ByRepo = map[string]int{}
			b.Jobs.ByAgent = map[string]int{}
			b.MedianSeconds = dash.Medians{ByRepo: map[string]float64{}}
		}
		out[i] = b
	}
	endWindow := start.Add(time.Duration(n) * step)
	at := func(t time.Time) int {
		if t.Before(start) || t.After(upto) {
			return -1
		}
		if i := int(t.Sub(start) / step); i < n {
			return i
		}
		return -1
	}

	for _, j := range h.jobs {
		i := at(j.StartedAt)
		if i < 0 {
			continue
		}
		b := &out[i]
		if r := j.Result(); r != "" {
			b.Jobs.ByResult[r]++
		}
		if !summaryOnly {
			b.Jobs.ByKind[j.Kind]++
			repo := repoShort(j.Repo)
			b.Jobs.ByRepo[repo]++
			b.Jobs.ByAgent[j.Agent.Session]++
			if j.State == dash.JobDone && j.EndedAt != nil {
				if durs[i] == nil {
					durs[i] = map[string][]float64{}
				}
				durs[i][repo] = append(durs[i][repo], j.EndedAt.Sub(j.StartedAt).Seconds())
			}
		}
	}
	for _, s := range h.boxes {
		if unsetTime(s.start) {
			continue
		}
		to := upto
		if s.end != nil {
			to = earlier(*s.end, upto)
		}
		if !to.After(start) || !s.start.Before(endWindow) || !to.After(s.start) {
			continue
		}
		loIdx := 0
		if s.start.After(start) {
			loIdx = int(s.start.Sub(start) / step)
		}
		hiIdx := n - 1
		if to.Before(endWindow) {
			hiIdx = min(int(to.Sub(start)/step), n-1)
		}
		for i := loIdx; i <= hiIdx; i++ {
			bs := out[i].Start
			lo, hi := later(s.start, bs), earlier(to, bs.Add(step))
			if hi.After(lo) {
				out[i].BoxHours.BySize[s.rec.Size] = round2(out[i].BoxHours.BySize[s.rec.Size] + hi.Sub(lo).Hours())
			}
		}
	}
	for _, r := range h.refusals {
		if i := at(r.at); i >= 0 {
			out[i].Refusals.ByWhy[r.why]++
		}
	}
	for _, t := range h.queueAdd {
		if i := at(t); i >= 0 {
			out[i].Queued.Jobs++
		}
	}
	if !summaryOnly {
		waits := make([][]float64, n)
		for _, wt := range h.waits {
			if i := at(wt.at); i >= 0 {
				waits[i] = append(waits[i], wt.seconds)
			}
		}
		for i, ws := range waits {
			if len(ws) > 0 {
				out[i].Queued.Started = len(ws)
				out[i].Queued.MedianWaitSeconds, out[i].Queued.P90WaitSeconds = dash.Median(ws), dash.P90(ws)
				out[i].Waits = ws
			}
		}
	}
	return out, durs
}

// segments is the mode timeline from start to now: the mode in force at
// start, then each change.
func segments(modes []modeAt, start, now time.Time, cur modeRec) []dash.Segment {
	var segs []dash.Segment
	open := func(at time.Time, m modeRec) {
		if n := len(segs); n > 0 {
			if segs[n-1].Mode == m.Mode {
				return
			}
			segs[n-1].End = at
		}
		segs = append(segs, dash.Segment{Start: at, End: now, Mode: m.Mode})
	}
	for i, m := range modes {
		if m.at.After(now) {
			break
		}
		if !m.at.After(start) {
			if i+1 == len(modes) || modes[i+1].at.After(start) {
				open(start, m.modeRec)
			}
			continue
		}
		open(m.at, m.modeRec)
	}
	if len(segs) == 0 && cur.Mode != "" {
		open(start, cur)
	}
	if segs == nil {
		segs = []dash.Segment{}
	}
	return segs
}

// fillSamples sets each bucket's MemUsed (the mean of the machine's minute
// samples) and MemCap (the largest cap sampled, else the cap now), and
// returns the range's box time by size and the first hour that has any.
func (h *History) fillSamples(bs []dash.Bucket, step time.Duration, capNow int64) (boxTime map[string]dash.BoxTime, first time.Time) {
	boxes := map[string]dash.BoxTime{}
	if len(bs) == 0 {
		return boxes, first
	}
	today := h.now().UTC().Format("2006-01-02")
	from, to := bs[0].Start, bs[len(bs)-1].Start.Add(step)
	sums := make([]memAgg, len(bs))
	for d := from.Truncate(24 * time.Hour); d.Before(to); d = d.Add(24 * time.Hour) {
		date := d.Format("2006-01-02")
		for hr, ha := range h.sampleDay(date, date != today) {
			a := ha.mem
			t := d.Add(time.Duration(hr) * time.Hour)
			if t.Before(from) || !t.Before(to) {
				continue
			}
			i := int(t.Sub(from) / step)
			sums[i].sum += a.sum
			sums[i].n += a.n
			sums[i].cap = max(sums[i].cap, a.cap)
			if len(ha.boxes) > 0 && first.IsZero() {
				first = t
			}
			for size, bt := range ha.boxes {
				sum := boxes[size]
				sum.Add(bt)
				boxes[size] = sum
			}
		}
	}
	for i := range bs {
		if sums[i].n > 0 {
			bs[i].MemUsed = sums[i].sum / sums[i].n
		}
		bs[i].MemSamples = int(sums[i].n)
		bs[i].MemCap = sums[i].cap
		if bs[i].MemCap == 0 {
			bs[i].MemCap = capNow
		}
	}
	for size, bt := range boxes {
		boxes[size] = bt.Round()
	}
	return boxes, first
}

// sampleDay reads a day's samples into 24 hourly sums; a finished day is
// cached, and today's samples are read incrementally from the last file offset.
// A minute's box lines follow its machine line and share its time,
// which says whether jobs were queued.
func (h *History) sampleDay(date string, done bool) []hourAgg {
	h.mu.Lock()
	if a, ok := h.hourly[date]; ok {
		h.mu.Unlock()
		return a
	}
	if !done {
		a := h.sampleTodayLocked(date)
		h.mu.Unlock()
		return a
	}
	h.mu.Unlock()
	a := make([]hourAgg, 24)
	var queuedAt time.Time
	eachLine(filepath.Join(h.dir, "samples-"+date+".jsonl"), func(b []byte) {
		foldSampleLine(a, &queuedAt, b)
	})
	h.mu.Lock()
	h.hourly[date] = a
	h.mu.Unlock()
	return a
}

func (h *History) sampleTodayLocked(date string) []hourAgg {
	path := filepath.Join(h.dir, "samples-"+date+".jsonl")
	info, err := os.Stat(path)
	if err != nil {
		h.todayDate, h.todayOffset, h.todayQueued, h.todayHourly = date, 0, time.Time{}, make([]hourAgg, 24)
		return cloneHourAggs(h.todayHourly)
	}
	size := info.Size()
	if h.todayDate != date || size < h.todayOffset || len(h.todayHourly) != 24 {
		h.todayDate = date
		h.todayOffset = 0
		h.todayQueued = time.Time{}
		h.todayHourly = make([]hourAgg, 24)
	}
	if size > h.todayOffset {
		f, err := os.Open(path)
		if err == nil {
			if _, err := f.Seek(h.todayOffset, 0); err == nil {
				rd := bufio.NewReaderSize(f, 32<<10)
				var consumed int64
				for {
					line, err := rd.ReadBytes('\n')
					if len(line) > 0 && line[len(line)-1] == '\n' {
						consumed += int64(len(line))
						if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
							foldSampleLine(h.todayHourly, &h.todayQueued, trimmed)
						}
					} else if err != nil {
						// Partial line at EOF without newline: advance only if valid complete JSON.
						if len(line) > 0 {
							if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
								if foldSampleLine(h.todayHourly, &h.todayQueued, trimmed) {
									consumed += int64(len(line))
								}
							}
						}
						break
					}
					if err != nil {
						break
					}
				}
				h.todayOffset += consumed
			}
			f.Close()
		}
	}
	return cloneHourAggs(h.todayHourly)
}

func cloneHourAggs(src []hourAgg) []hourAgg {
	out := make([]hourAgg, len(src))
	for i, ha := range src {
		out[i].mem = ha.mem
		if len(ha.boxes) > 0 {
			out[i].boxes = make(map[string]dash.BoxTime, len(ha.boxes))
			for k, v := range ha.boxes {
				out[i].boxes[k] = v
			}
		}
	}
	return out
}

// sampleLine decodes only the fields fillSamples aggregates.
type sampleLine struct {
	V       int       `json:"v"`
	At      time.Time `json:"at"`
	Kind    string    `json:"kind"`
	MemUsed int64     `json:"memUsed"`
	MemCap  int64     `json:"memCap"`
	Queued  int       `json:"queued"`
	Use     *boxUse   `json:"use"`
}

func foldSampleLine(a []hourAgg, queuedAt *time.Time, b []byte) bool {
	var s sampleLine
	if json.Unmarshal(b, &s) != nil || s.V != 1 {
		return false
	}
	hr := &a[s.At.UTC().Hour()]
	switch {
	case s.Kind == "machine":
		hr.mem.sum += s.MemUsed
		hr.mem.n++
		hr.mem.cap = max(hr.mem.cap, s.MemCap)
		if s.Queued > 0 {
			*queuedAt = s.At
		}
	case s.Kind == "use" && s.Use != nil:
		u := s.Use
		bt := dash.BoxTime{Working: u.Working, Low: u.Low, Idle: u.Idle, Frozen: u.Frozen, Stopped: u.Stopped}
		if s.At.Equal(*queuedAt) {
			bt.WhileQueued = u.Idle + u.Stopped
		}
		if hr.boxes == nil {
			hr.boxes = map[string]dash.BoxTime{}
		}
		sum := hr.boxes[u.Size]
		sum.Add(bt)
		hr.boxes[u.Size] = sum
	}
	return true
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func round2(f float64) float64 { return math.Round(f*100) / 100 }

// JobByID finds the newest recorded job of a box name and ID.
func (h *History) JobByID(box, id string) (dash.Job, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var best *dash.Job
	for _, j := range h.boxJobs(box) {
		if j.Box == box && j.ID == id && (best == nil || j.StartedAt.After(best.StartedAt)) {
			best = j
		}
	}
	if best == nil {
		return dash.Job{}, false
	}
	j := *best
	if ev, ok := h.evicted[box]; ok && ev.at.After(j.StartedAt) {
		j.Evicted = ev.job
	}
	return j, true
}

// BoxRepo returns the repo of the newest recorded job on the box created at
// created, or "".
func (h *History) BoxRepo(box string, created time.Time) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var best *dash.Job
	for _, j := range h.boxJobs(box) {
		if j.Box == box && j.Repo != "" && holds(created, j.StartedAt) && (best == nil || j.StartedAt.After(best.StartedAt)) {
			best = j
		}
	}
	if best == nil {
		return ""
	}
	return best.Repo
}
