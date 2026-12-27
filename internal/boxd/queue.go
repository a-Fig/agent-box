package boxd

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

// The queue (docs/queue.md): a run that can't start now waits in boxd, on a
// snapshot of the worktree as it was when it was queued, and boxd starts it
// the way box run does once it can. Each job is <job>.json plus its
// <job>.bundle in Dir, so a restart reloads it.

// queued is one waiting job, as its JSON file holds it.
type queued struct {
	Job         string            `json:"job"` // <box>.<id>
	Box         string            `json:"box"`
	ID          string            `json:"id"`
	New         bool              `json:"new"`
	Size        string            `json:"size"`
	GPU         bool              `json:"gpu"`
	Checkout    string            `json:"checkout"`
	Ref         string            `json:"ref"`
	Command     []string          `json:"command"`
	Env         map[string]string `json:"env"`
	Timeout     int               `json:"timeout"`
	Meta        json.RawMessage   `json:"meta"`
	CheckOrigin bool              `json:"checkOrigin,omitempty"`
	OriginKey   string            `json:"originKey,omitempty"`
	HistoryKey  string            `json:"historyKey,omitempty"`
	User        bool              `json:"user,omitempty"`   // run the command as ubuntu (#317)
	Keep        []string          `json:"keep,omitempty"`   // paths to keep after the box goes (#258)
	Ticket      string            `json:"ticket,omitempty"` // its place in the fleet's queue (tickets.go)
	QueuedAt    time.Time         `json:"queuedAt"`
	Order       int64             `json:"order"` // lower starts first; front moves a job below the rest
	JoinOrder   int64             `json:"joinOrder,omitempty"`
	FrontAt     *time.Time        `json:"front,omitempty"`
	PassedCPUs  int               `json:"passedCPUs,omitempty"`  // CPUs of smaller runs that passed it (#847)
	Passing     []string          `json:"passing,omitempty"`     // waiting jobs credited once this start runs
	PassingCPUs int               `json:"passingCPUs,omitempty"` // CPUs to credit to Passing
	Bytes       int64             `json:"bytes"`                 // the bundle's size
	// Starting is when a start began, written before it launches a box or
	// runs anything, and kept until the job leaves the queue.
	Starting *time.Time `json:"starting,omitempty"`
	// Phase is how far that start got: phaseSetup, then phaseScript, written
	// before the start script runs. Only phaseSetup says the script never ran:
	// v0.2.0 writes Starting alone, then runs the script.
	Phase string `json:"phase,omitempty"`
	// BoxUID is the box (boxUID) phaseScript's script was sent to.
	BoxUID string `json:"boxUID,omitempty"`

	view     dash.Job // the job as the page sees it, from Meta
	starting bool
	evict    []Instance // kept throwaways and idle repo boxes to delete for its room (spareBoxes)
}

const (
	phaseSetup  = "setup"
	phaseScript = "script"
)

// Queue is the store. Its methods are safe to call at once.
type Queue struct {
	dir string
	max int64 // dash.QueueBytes; tests set less

	mu      sync.Mutex
	items   map[string]*queued
	machine string // the views' Machine (setMachine)
}

// OpenQueue loads the queue in dir, dropping a job whose bundle is missing
// and a bundle whose job is.
func OpenQueue(dir string) (*Queue, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	q := &Queue{dir: dir, max: dash.QueueBytes, items: map[string]*queued{}}
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		var it queued
		if err != nil || json.Unmarshal(b, &it) != nil || !validJob.MatchString(it.Job) {
			os.Remove(f)
			continue
		}
		if _, err := os.Stat(q.bundle(it.Job)); err != nil {
			os.Remove(f)
			continue
		}
		it.view = viewOf(&it)
		q.items[it.Job] = &it
	}
	bundles, _ := filepath.Glob(filepath.Join(dir, "*.bundle"))
	for _, b := range bundles {
		if _, ok := q.items[strings.TrimSuffix(filepath.Base(b), ".bundle")]; !ok {
			os.Remove(b)
		}
	}
	tmps, _ := filepath.Glob(filepath.Join(dir, "*.tmp"))
	for _, t := range tmps {
		os.Remove(t)
	}
	return q, nil
}

// bundle is where a waiting job's snapshot is.
func (q *Queue) bundle(job string) string { return filepath.Join(q.dir, job+".bundle") }

var (
	validBoxName  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	validCheckout = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,99}$`)
	validRef      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	validEnvName  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	validTicket   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}\.[0-9a-zA-Z-]{1,64}$`)
	secretEnvName = regexp.MustCompile(`TOKEN|SECRET|KEY|PASSWORD|PASSWD|CREDENTIAL`) // box's own rule
)

// errQueueFull is a snapshot that would take the queue past its bytes.
var errQueueFull = errors.New("the queue's snapshots would pass 2GiB")

// check validates a request: what reaches a shell in the box is names and
// quoted values only.
func check(r *dash.QueueRequest) error {
	if r.Size != "" {
		sz, ok := mode.LookupSize(r.Size)
		if !ok {
			return fmt.Errorf("unknown size %q", r.Size)
		}
		r.Size, r.GPU = sz.Name, r.GPU || sz.GPU
	}
	if r.GPU {
		r.Size, r.New = cmp.Or(r.Size, mode.GPUSize), true // a GPU run always gets a throwaway, as box run does
	}
	if r.New {
		r.Box = trimBoxBase(r.Box)
	}
	if m := strings.TrimSpace(string(r.Meta)); m == "" || m == "null" {
		r.Meta = json.RawMessage("{}")
	}
	var obj map[string]any
	switch {
	case !validBoxName.MatchString(r.Box):
		return fmt.Errorf("bad box name %q", r.Box)
	case !validCheckout.MatchString(r.Checkout):
		return fmt.Errorf("bad checkout %q", r.Checkout)
	case !validRef.MatchString(r.Ref):
		return fmt.Errorf("bad ref %q", r.Ref)
	case len(r.Command) == 0 || r.Command[0] == "":
		return errors.New("no command")
	case r.Timeout < 0 || r.Timeout > 7*24*3600:
		return errors.New("timeout is 0 to 7 days")
	case len(r.Meta) > dash.MaxQueueMetaBytes:
		return errors.New("meta is over 15KiB")
	case json.Unmarshal(r.Meta, &obj) != nil || obj == nil:
		return errors.New("meta must be a JSON object")
	case r.OriginKey != "" && !validOriginKey(r.OriginKey):
		return errors.New("bad originKey")
	case r.HistoryKey != "" && !validOriginKey(r.HistoryKey):
		return errors.New("bad historyKey")
	case r.Ticket != "" && !validTicket.MatchString(r.Ticket):
		return errors.New("bad ticket")
	}
	for k, v := range r.Env {
		if !validEnvName.MatchString(k) || secretEnvName.MatchString(strings.ToUpper(k)) || strings.ContainsRune(v, 0) {
			return fmt.Errorf("env %s isn't allowed", k)
		}
	}
	return nil
}

func validOriginKey(s string) bool {
	if len(s) != 64 || s != strings.ToLower(s) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// trimBoxBase leaves room in a throwaway's name for its random suffix.
func trimBoxBase(box string) string {
	if len(box) > 50 {
		return strings.TrimRight(box[:50], "-")
	}
	return box
}

// checksOrigin reports whether this queued job targets a repo box with origin
// enforcement enabled (not a throwaway, explicit --box, or pre-#380 client).
func (it *queued) checksOrigin() bool {
	return !it.New && (it.CheckOrigin || it.OriginKey != "")
}

// originConflictsWith reports whether an existing instance owns it.Box for a
// different repo origin.
func (it *queued) originConflictsWith(in Instance) bool {
	if !it.checksOrigin() || in.Config[jobrun.ThrowawayKey] == "true" {
		return false
	}
	have := in.Config[jobrun.RepoOriginKey]
	return have != "" && have != it.OriginKey
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// stageBundle streams body to a temporary file without holding locks.
func (q *Queue) stageBundle(r dash.QueueRequest, body io.Reader, now time.Time) (string, *queued, error) {
	now = now.UTC()
	it := &queued{Box: r.Box, New: r.New, Size: r.Size, GPU: r.GPU, Checkout: r.Checkout, Ref: r.Ref,
		Command: r.Command, Env: r.Env, Timeout: r.Timeout, Meta: r.Meta,
		CheckOrigin: r.CheckOrigin, OriginKey: r.OriginKey, User: r.User, Keep: r.Keep, HistoryKey: r.HistoryKey, Ticket: r.Ticket, QueuedAt: now}
	it.ID = now.Format("20060102-150405") + "-" + randHex(2)

	q.mu.Lock()
	var used int64
	for _, o := range q.items {
		used += o.Bytes
	}
	q.mu.Unlock()
	tmp := filepath.Join(q.dir, "upload-"+it.ID+"-"+randHex(2)+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", nil, err
	}
	n, err := io.Copy(f, io.LimitReader(body, q.max-used+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && used+n > q.max {
		err = errQueueFull
	}
	if err == nil && n == 0 {
		err = errors.New("no bundle")
	}
	if err != nil {
		os.Remove(tmp)
		return "", nil, err
	}
	it.Bytes = n
	return tmp, it, nil
}

// commitStaged atomically checks queue capacity and repo-box origin conflicts
// against both existing instances (ins) and queued jobs, finalizes it.Box and
// it.Job, and persists the bundle and metadata. Callers holding Watcher.mu
// preserve the Watcher.mu -> Queue.mu lock order.
func (q *Queue) commitStaged(it *queued, tmp string, ins []Instance, recentOrigin map[string]string) (*queued, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var used int64
	var maxJoin int64
	for _, o := range q.items {
		used += o.Bytes
		it.Order = max(it.Order, o.Order+1)
		maxJoin = max(maxJoin, o.JoinOrder)
	}
	it.JoinOrder = maxJoin + 1
	if used+it.Bytes > q.max {
		os.Remove(tmp)
		return nil, errQueueFull
	}
	if it.checksOrigin() {
		conflict := false
		for _, in := range ins {
			if in.Name == it.Box && it.originConflictsWith(in) {
				conflict = true
				break
			}
		}
		if have := recentOrigin[it.Box]; have != "" && have != it.OriginKey {
			conflict = true
		}
		if !conflict {
			for _, o := range q.items {
				if o.checksOrigin() && o.Box == it.Box && o.OriginKey != it.OriginKey {
					conflict = true
					break
				}
			}
		}
		if conflict {
			it.New = true
		}
	}
	if it.New {
		it.Box = trimBoxBase(it.Box) + "-" + randHex(2)
	}
	it.Job = it.Box + "." + it.ID
	it.view = viewOf(it)
	it.view.Machine = q.machine
	if err := os.Rename(tmp, q.bundle(it.Job)); err != nil {
		os.Remove(tmp)
		return nil, err
	}
	if err := q.save(it); err != nil {
		os.Remove(q.bundle(it.Job))
		return nil, err
	}
	q.items[it.Job] = it
	return it, nil
}

// setMachine names the host whose queue this is, on the jobs loaded from disk and those to come.
func (q *Queue) setMachine(id string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.machine = id
	for _, it := range q.items {
		it.view.Machine = id
	}
}

// save writes a job's JSON file, whole or not at all. Called with mu held.
func (q *Queue) save(it *queued) error {
	b, err := json.Marshal(it)
	if err != nil {
		return err
	}
	p := filepath.Join(q.dir, it.Job+".json")
	if err := os.WriteFile(p+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(p+".tmp", p)
}

// Remove drops a job and its snapshot, and says whether it was there.
func (q *Queue) Remove(job string) (*queued, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	it, ok := q.items[job]
	if !ok {
		return nil, false
	}
	delete(q.items, job)
	os.Remove(filepath.Join(q.dir, job+".json"))
	os.Remove(q.bundle(job))
	return it, true
}

// Front moves a job ahead of the rest.
func (q *Queue) Front(job string, now time.Time) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	it, ok := q.items[job]
	if !ok {
		return false
	}
	for _, o := range q.items {
		if o != it {
			it.Order = min(it.Order, o.Order-1)
		}
	}
	t := now.UTC()
	it.FrontAt = &t
	q.save(it)
	return true
}

// AddPassed records that a smaller run taking cpus CPUs started ahead of each named waiting job.
func (q *Queue) AddPassed(jobs []string, cpus int) {
	if cpus <= 0 || len(jobs) == 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, job := range jobs {
		it, ok := q.items[job]
		if !ok {
			continue
		}
		it.PassedCPUs += cpus
		q.save(it)
	}
}

func (q *Queue) passedCPUs(it *queued) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return it.PassedCPUs
}

func (q *Queue) frontAt(it *queued) *time.Time {
	q.mu.Lock()
	defer q.mu.Unlock()
	if it.FrontAt == nil {
		return nil
	}
	t := *it.FrontAt
	return &t
}

// SetPassing persists the waiting jobs this start passed, so cut-short starts and restarts still
// credit them if the job ran, and clears them when a start didn't run.
func (q *Queue) SetPassing(it *queued, jobs []string, cpus int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.items[it.Job]; !ok {
		return
	}
	if cpus <= 0 || len(jobs) == 0 {
		if len(it.Passing) == 0 && it.PassingCPUs == 0 {
			return
		}
		it.Passing, it.PassingCPUs = nil, 0
	} else {
		it.Passing, it.PassingCPUs = slices.Clone(jobs), cpus
	}
	q.save(it)
}

func (q *Queue) passing(it *queued) ([]string, int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(it.Passing), it.PassingCPUs
}

// list is the waiting jobs in their order. The pointers are the store's;
// callers hold no lock, so they read only fields that don't change, and
// Starting through startMark.
func (q *Queue) list() []*queued {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]*queued, 0, len(q.items))
	for _, it := range q.items {
		out = append(out, it)
	}
	slices.SortFunc(out, func(a, b *queued) int {
		if a.Order != b.Order {
			return int(a.Order - b.Order)
		}
		return strings.Compare(a.Job, b.Job)
	})
	return out
}

func (q *Queue) get(job string) (*queued, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	it, ok := q.items[job]
	return it, ok
}

// markStarting records on disk that a start of it began at t and its script
// hasn't run. A later attempt moves the mark to its own time: the script of
// the one before never ran, and t is the start time the job's .meta will hold.
func (q *Queue) markStarting(it *queued, t time.Time) error {
	return q.mark(it, t, phaseSetup, "")
}

// markScript records on disk that the script of the start that began at t is
// about to run in the box uid. From here the job may have run.
func (q *Queue) markScript(it *queued, t time.Time, uid string) error {
	return q.mark(it, t, phaseScript, uid)
}

// mark keeps the old mark when it can't write the new one, as the disk does.
func (q *Queue) mark(it *queued, t time.Time, phase, uid string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	oldT, oldPhase, oldUID := it.Starting, it.Phase, it.BoxUID
	it.Starting, it.Phase, it.BoxUID = &t, phase, uid
	err := q.save(it)
	if err != nil {
		it.Starting, it.Phase, it.BoxUID = oldT, oldPhase, oldUID
	}
	return err
}

// scriptRun is a start whose script may have run.
type scriptRun struct {
	job string
	at  time.Time // when the start began
	uid string    // the box's boxUID; "" from v0.2.0, which didn't keep it
}

// scriptRun is the start of it whose script may have run, or nil when none
// did: only then can it be started, cancelled, or dropped for its age.
func (q *Queue) scriptRun(it *queued) *scriptRun {
	q.mu.Lock()
	defer q.mu.Unlock()
	if it.Starting == nil || it.Phase == phaseSetup {
		return nil
	}
	return &scriptRun{job: it.Job, at: *it.Starting, uid: it.BoxUID}
}

// on says whether in is the box the script was for, and not one made since
// under its name. Without a UID, it is when that start was the last to reserve
// its setup, or when it was there before the start began. v0.2.0 writes queue
// files without one, so that part can go once no v0.2.0 host is left to upgrade.
func (r *scriptRun) on(in Instance) bool {
	if r.uid != "" {
		return boxUID(in) == r.uid
	}
	owner, _ := jobrun.SetupOwner(in.Config)
	return owner == r.job || !unsetTime(in.CreatedAt) && !in.CreatedAt.After(r.at)
}

// startMark is when a start of it last began, or nil. The starter writes it
// while the scheduler reads, so it is read under the store's lock.
func (q *Queue) startMark(it *queued) *time.Time {
	q.mu.Lock()
	defer q.mu.Unlock()
	return it.Starting
}

func (q *Queue) setStarting(it *queued, v bool) {
	q.mu.Lock()
	it.starting = v
	q.mu.Unlock()
}

func (q *Queue) isStarting(it *queued) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return it.starting
}

// StartingFor returns the queued jobs for box that a start has begun for:
// the ones deleting the box would interrupt (#247).
func (q *Queue) StartingFor(box string) []dash.Job {
	var out []dash.Job
	for _, it := range q.list() {
		if it.Box == box && (q.startMark(it) != nil || q.isStarting(it)) {
			out = append(out, viewOf(it))
		}
	}
	return out
}

// viewOf is the job as the page sees it while it waits.
func viewOf(it *queued) dash.Job {
	at := it.QueuedAt
	j := dash.Job{Key: dash.JobKey(it.Box, it.ID, at), ID: it.ID, Box: it.Box, State: dash.JobQueued,
		StartedAt: at, QueuedAt: &at, Command: strings.Join(it.Command, " ")}
	var m meta
	if json.Unmarshal(it.Meta, &m) == nil {
		fillMeta(&j, &m)
	}
	j.Size, j.GPU, j.Ticket = cmp.Or(it.Size, mode.DefaultSize), it.GPU, it.Ticket
	j.Kind = dash.Classify(j.Command, j.GPU)
	return j
}
