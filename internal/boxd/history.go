package boxd

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/mask"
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

	mu       sync.Mutex
	jobs     map[string]*dash.Job            // by key; put and drop keep byBox in step
	byBox    map[string]map[string]*dash.Job // the same jobs by box name, then key
	boxes    map[string]*boxSpan
	modes    []modeAt
	refusals []refusalAt
	queueAdd []time.Time
	waits    []waitAt
	evicted  map[string]evictAt // kept throwaways the queue deleted for room, by box name
	days     int                // how many days to keep; 0 until a poll has read it
	pruneDue bool               // days changed since the last prune
	stripped map[string]bool    // the events files stripTails has been through

	sampleMu   sync.Mutex // the samples files and sampleDays; taken after mu, never before it
	sampleDays map[string]*sampleDay
}

// sampleDay is a day's minute samples by UTC hour. It is read from the day's
// file once, and Samples adds what it writes after that.
type sampleDay struct {
	hours    [24]hourAgg
	queuedAt time.Time // the last machine line with jobs queued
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
	h := &History{dir: dir, now: now, jobs: map[string]*dash.Job{}, byBox: map[string]map[string]*dash.Job{}, boxes: map[string]*boxSpan{},
		evicted: map[string]evictAt{}, stripped: map[string]bool{}, sampleDays: map[string]*sampleDay{}}
	files, _ := filepath.Glob(filepath.Join(dir, "events-*.jsonl"))
	slices.Sort(files)
	for _, f := range files {
		eachLine(f, func(b []byte) {
			var r record
			if json.Unmarshal(b, &r) == nil && r.V == 1 {
				h.apply(r)
			}
		})
	}
	h.dropOldTails()
	return h, nil
}

func eachLine(path string, fn func([]byte)) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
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
		if old, ok := h.jobs[j.Key]; ok && r.Type == recJobStart && old.State != dash.JobRunning {
			return // an end already read wins over a repeated start
		}
		h.put(&j)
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

// put records j under its key, in place of the job it had. With h.mu held.
func (h *History) put(j *dash.Job) {
	h.drop(j.Key) // its box can have changed
	h.jobs[j.Key] = j
	if h.byBox[j.Box] == nil {
		h.byBox[j.Box] = map[string]*dash.Job{}
	}
	h.byBox[j.Box][j.Key] = j
}

// drop forgets the job of a key. With h.mu held.
func (h *History) drop(key string) {
	j, ok := h.jobs[key]
	if !ok {
		return
	}
	delete(h.jobs, key)
	delete(h.byBox[j.Box], key)
	if len(h.byBox[j.Box]) == 0 {
		delete(h.byBox, j.Box)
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
		j.Command, j.Reason, j.Tail, j.Repo = mask.Mask(j.Command), mask.Mask(j.Reason), mask.Mask(j.Tail), mask.Mask(j.Repo)
		if r.Type == recJobStart {
			j.Tail = ""
		}
		r.Job = &j
	}
	if r.Refusal != nil {
		f := *r.Refusal
		f.Reason = mask.Mask(f.Reason)
		r.Refusal = &f
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.apply(r)
	path := filepath.Join(h.dir, "events-"+r.At.Format("2006-01-02")+".jsonl")
	delete(h.stripped, path) // an old job recorded late brings its tail
	return appendLine(path, b)
}

// Samples appends one minute's samples.
func (h *History) Samples(ss []sample) error {
	if len(ss) == 0 {
		return nil
	}
	var buf bytes.Buffer
	for _, s := range ss {
		s.V = 1
		b, err := json.Marshal(s)
		if err != nil {
			return err
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	date := ss[0].At.UTC().Format("2006-01-02")
	h.sampleMu.Lock()
	defer h.sampleMu.Unlock()
	if err := appendLine(filepath.Join(h.dir, "samples-"+date+".jsonl"), bytes.TrimSuffix(buf.Bytes(), []byte("\n"))); err != nil {
		return err
	}
	if d := h.sampleDays[date]; d != nil {
		for _, s := range ss {
			d.add(s)
		}
	}
	return nil
}

func appendLine(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o640)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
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
			case h.expired(t):
				if err := os.Remove(f); err != nil {
					errs = append(errs, err)
				}
				if prefix == "samples-" {
					h.sampleMu.Lock()
					delete(h.sampleDays, t.Format("2006-01-02"))
					h.sampleMu.Unlock()
				}
			case prefix == "events-" && age > time.Duration(TailDays+1)*24*time.Hour && !h.stripped[f]:
				if err := stripTails(f); err != nil {
					errs = append(errs, err)
				} else {
					h.stripped[f] = true
				}
			}
		}
	}
	for key, j := range h.jobs {
		if h.expired(j.StartedAt) && (j.State == dash.JobDone || j.State == dash.JobLost) {
			h.drop(key)
		}
	}
	for id, s := range h.boxes {
		if s.end != nil && h.expired(*s.end) {
			delete(h.boxes, id)
		}
	}
	// The newest expired mode stays: it is the one in force where the days kept begin.
	for len(h.modes) > 1 && h.expired(h.modes[1].at) {
		h.modes = h.modes[1:]
	}
	h.refusals = slices.DeleteFunc(h.refusals, func(r refusalAt) bool { return h.expired(r.at) })
	h.queueAdd = slices.DeleteFunc(h.queueAdd, h.expired)
	h.waits = slices.DeleteFunc(h.waits, func(w waitAt) bool { return h.expired(w.at) })
	maps.DeleteFunc(h.evicted, func(_ string, e evictAt) bool { return h.expired(e.at) })
	h.dropOldTails()
	if len(errs) > 0 {
		return fmt.Errorf("prune history: %v", errs)
	}
	return nil
}

// stripTails rewrites an events file without its jobs' tails, once.
func stripTails(path string) error {
	var out bytes.Buffer
	changed := false
	eachLine(path, func(b []byte) {
		var r record
		if json.Unmarshal(b, &r) == nil && r.Job != nil && r.Job.Tail != "" {
			r.Job.Tail = ""
			if nb, err := json.Marshal(r); err == nil {
				b, changed = nb, true
			}
		}
		out.Write(b)
		out.WriteByte('\n')
	})
	if !changed {
		return nil
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out.Bytes(), 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (h *History) dropOldTails() {
	cut := h.now().Add(-TailDays * 24 * time.Hour)
	for _, j := range h.jobs {
		if j.StartedAt.Before(cut) {
			j.Tail = ""
		}
	}
}

// DeleteRiskOn is the delete warning from the recorded jobs on b: one pass
// over the history that keeps only the jobs that count (#247), so a delete
// never copies or sorts the whole history.
func (h *History) DeleteRiskOn(b dash.Box, now time.Time) dash.DeleteWarning {
	h.mu.Lock()
	defer h.mu.Unlock()
	var w dash.DeleteWarning
	for _, j := range h.byBox[b.Name] {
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
	for _, j := range h.byBox[in.Name] {
		if (j.State == dash.JobDone || j.State == dash.JobLost) && ranOnInstance(*j, in) {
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
	for _, j := range h.byBox[in.Name] {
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
	h.mu.Lock()
	defer h.mu.Unlock()
	var out dash.Job
	for _, j := range h.byBox[in.Name] {
		if ranOnInstance(*j, in) && j.StartedAt.After(out.StartedAt) {
			out = *j
		}
	}
	return out, out.Box != "" && (out.State == dash.JobDone || out.State == dash.JobLost)
}

// LatestEnd is when the last of the jobs recorded on the box in ended, or the
// zero time. With two jobs on one box that isn't LastEnded's end: the job
// that started first can end last.
func (h *History) LatestEnd(in Instance) time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out time.Time
	for _, j := range h.byBox[in.Name] {
		if ranOnInstance(*j, in) && j.EndedAt != nil && j.EndedAt.After(out) {
			out = *j.EndedAt
		}
	}
	return out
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
func newest(a, b *dash.Job) int {
	if c := b.StartedAt.Compare(a.StartedAt); c != 0 {
		return c
	}
	return strings.Compare(b.Key, a.Key)
}

// match says whether j passes f, whose Q is lower case.
func (f *Filter) match(j *dash.Job) bool {
	if f.Repo != "" && f.Repo != j.Repo && f.Repo != repoShort(j.Repo) {
		return false
	}
	if (f.Agent != "" && f.Agent != j.Agent.Session) || (f.Kind != "" && f.Kind != j.Kind) ||
		(f.Machine != "" && f.Machine != j.Machine) || (f.Result != "" && f.Result != j.Result()) ||
		(f.Box.UID != "" && !j.RanOn(f.Box)) {
		return false
	}
	if (!f.Since.IsZero() && j.StartedAt.Before(f.Since)) || (!f.Until.IsZero() && !j.StartedAt.Before(f.Until)) {
		return false
	}
	if f.Before != nil && newest(f.Before, j) >= 0 {
		return false
	}
	has := func(s string) bool { return strings.Contains(strings.ToLower(s), f.Q) }
	return f.Q == "" || has(j.Reason) || has(j.Command) || has(j.Branch)
}

// Finished returns finished jobs that match f, newest first.
func (h *History) Finished(f Filter) dash.JobsPage {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	f.Q = strings.ToLower(f.Q)
	var p dash.JobsPage
	h.mu.Lock()
	defer h.mu.Unlock()
	from := h.jobs
	if f.Box.UID != "" {
		from = h.byBox[f.Box.Name]
	}
	var all []*dash.Job
	for _, j := range from {
		if j.State != dash.JobDone && j.State != dash.JobLost {
			continue
		}
		if f.match(j) {
			all = append(all, j)
		}
		if f.Box.UID != "" && j.RanOn(f.Box) && (p.Last == nil || lastEnded(*j, *p.Last)) {
			last := *j
			p.Last = &last
		}
	}
	slices.SortFunc(all, newest)
	p.More = len(all) > f.Limit
	all = all[:min(len(all), f.Limit)]
	p.Jobs = make([]dash.Job, len(all))
	for i, j := range all {
		p.Jobs[i] = *j
	}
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
	out := dash.History{Range: rng, Buckets: h.buckets(start, step, n, now),
		Previous: dash.Total(h.buckets(start.Add(-back), step, n, now.Add(-back)))}
	out.Queued = dash.QueueTotal(out.Buckets)
	h.mu.Lock()
	out.Segments = segments(h.modes, start, now, live.Mode)
	var jobs []dash.Job
	for _, j := range h.jobs {
		if !j.StartedAt.Before(start) {
			jobs = append(jobs, *j)
		}
	}
	h.mu.Unlock()
	out.RunTimes = dash.RunTimesOf(jobs, start, now)
	out.SizeUse = dash.SizeUseOf(jobs, HostConfig(false).Sizes, start, now)
	var first time.Time
	out.BoxTime, first = h.fillSamples(out.Buckets, step, live.MemCap)
	if first.Sub(start) > step {
		out.BoxTimeSince = &first
	}
	return out
}

// buckets counts jobs, box-hours, refusals and the queue into n buckets of
// step from start, up to upto; memory is filled in by fillSamples.
func (h *History) buckets(start time.Time, step time.Duration, n int, upto time.Time) []dash.Bucket {
	out := make([]dash.Bucket, n)
	durs := make([]map[string][]float64, n)
	for i := range out {
		out[i] = dash.Bucket{
			Start: start.Add(time.Duration(i) * step),
			Jobs: dash.JobCounts{ByResult: map[string]int{}, ByKind: map[string]int{}, ByRepo: map[string]int{},
				ByAgent: map[string]int{}},
			BoxHours:      dash.BoxHours{BySize: map[string]float64{}},
			Refusals:      dash.RefusalCounts{ByWhy: map[string]int{}},
			MedianSeconds: dash.Medians{ByRepo: map[string]float64{}},
		}
		durs[i] = map[string][]float64{}
	}
	at := func(t time.Time) int {
		if t.Before(start) || t.After(upto) {
			return -1
		}
		if i := int(t.Sub(start) / step); i < n {
			return i
		}
		return -1
	}

	h.mu.Lock()
	for _, j := range h.jobs {
		i := at(j.StartedAt)
		if i < 0 {
			continue
		}
		b := &out[i]
		if r := j.Result(); r != "" {
			b.Jobs.ByResult[r]++
		}
		b.Jobs.ByKind[j.Kind]++
		b.Jobs.ByRepo[repoShort(j.Repo)]++
		b.Jobs.ByAgent[j.Agent.Session]++
		if j.State == dash.JobDone && j.EndedAt != nil {
			r := repoShort(j.Repo)
			durs[i][r] = append(durs[i][r], j.EndedAt.Sub(j.StartedAt).Seconds())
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
		for i := max(0, int(s.start.Sub(start)/step)); i < n && out[i].Start.Before(to); i++ {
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
	waits := make([][]float64, n)
	for _, wt := range h.waits {
		if i := at(wt.at); i >= 0 {
			waits[i] = append(waits[i], wt.seconds)
		}
	}
	for i, ws := range waits {
		if len(ws) > 0 {
			out[i].Queued.Started, out[i].Queued.MedianWaitSeconds, out[i].Queued.P90WaitSeconds = len(ws), dash.Median(ws), dash.P90(ws)
			out[i].Waits = ws
		}
	}
	h.mu.Unlock()

	for i, byRepo := range durs {
		for r, ds := range byRepo {
			out[i].MedianSeconds.ByRepo[r] = dash.Median(ds)
		}
	}
	return out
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
	from, to := bs[0].Start, bs[len(bs)-1].Start.Add(step)
	sums := make([]memAgg, len(bs))
	for d := from.Truncate(24 * time.Hour); d.Before(to); d = d.Add(24 * time.Hour) {
		h.sampleMu.Lock() // a day at a time: Samples waits for it with a poll held up
		for hr, ha := range h.sampleDay(d.Format("2006-01-02")).hours {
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
		h.sampleMu.Unlock()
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

// add sums one sample into its hour. A minute's box lines follow its machine
// line and share its time, which says whether jobs were queued.
func (d *sampleDay) add(s sample) {
	hr := &d.hours[s.At.UTC().Hour()]
	switch {
	case s.Kind == "machine":
		hr.mem.sum += s.MemUsed
		hr.mem.n++
		hr.mem.cap = max(hr.mem.cap, s.MemCap)
		if s.Queued > 0 {
			d.queuedAt = s.At
		}
	case s.Kind == "use" && s.Use != nil:
		u := s.Use
		bt := dash.BoxTime{Working: u.Working, Low: u.Low, Idle: u.Idle, Frozen: u.Frozen, Stopped: u.Stopped}
		if s.At.Equal(d.queuedAt) {
			bt.WhileQueued = u.Idle + u.Stopped
		}
		if hr.boxes == nil {
			hr.boxes = map[string]dash.BoxTime{}
		}
		sum := hr.boxes[u.Size]
		sum.Add(bt)
		hr.boxes[u.Size] = sum
	}
}

// sampleDay is a day's samples, read from its file the first time. With
// h.sampleMu held.
func (h *History) sampleDay(date string) *sampleDay {
	d := h.sampleDays[date]
	if d == nil {
		d = &sampleDay{}
		h.sampleDays[date] = d
		eachLine(filepath.Join(h.dir, "samples-"+date+".jsonl"), func(b []byte) {
			var s sample
			if json.Unmarshal(b, &s) == nil && s.V == 1 {
				d.add(s)
			}
		})
	}
	return d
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
	for _, j := range h.byBox[box] {
		if j.ID == id && (best == nil || j.StartedAt.After(best.StartedAt)) {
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
	for _, j := range h.byBox[box] {
		if j.Repo != "" && holds(created, j.StartedAt) && (best == nil || j.StartedAt.After(best.StartedAt)) {
			best = j
		}
	}
	if best == nil {
		return ""
	}
	return best.Repo
}
