// Package dash is the contract between the dashboard's server (boxd), its page
// and its devserver: the JSON shapes they share, and the table that sorts a
// command into a kind. Nothing here reads Incus or the clock.
//
// Conventions: times are RFC3339 UTC, sizes are bytes, cpuPct is the share of
// the box's own CPU limit from 0 to 100. A time that may be missing is a
// pointer, so it is null in JSON; so is a missing exit code.
package dash

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Modes a machine can be in, as the tray writes user.agent-box.mode.
const (
	ModeFull   = "full"
	ModeShared = "shared"
	ModeMyPC   = "mypc"
)

// Modes lists the modes a person can ask for, in the switch's order.
var Modes = []string{ModeFull, ModeShared, ModeMyPC}

// TrayStaleAfter is how old Machine.TrayLastSeen may be before the enforcer
// counts as down. The active enforcer writes user.agent-box.tray-seen every 30s.
const TrayStaleAfter = 90 * time.Second

// Enforcers: which process applies the mode, Machine.Enforcer, from
// user.agent-box.enforcer as boxtray writes it. The tray runs while someone is
// logged on to the PC; the headless enforcer (boxtray --headless) runs while
// nobody is.
const (
	EnforcerTray     = "tray"
	EnforcerHeadless = "headless"
)

// ModeRequest is a mode someone asked for from the page, waiting for the tray
// to apply it (user.agent-box.mode-request). By is the asking device.
type ModeRequest struct {
	Mode string    `json:"mode"`
	At   time.Time `json:"at"`
	By   string    `json:"by"`
}

// Resources is a set of allocations: the project's caps, or what existing
// boxes hold of them. CPU counts each box at least its size's CPUs, as box status does.
type Resources struct {
	CPU       int   `json:"cpu"`
	Memory    int64 `json:"memory"`
	Instances int   `json:"instances"`
	Disk      int64 `json:"disk"`
}

// Space is room for new boxes; a negative figure is a resource with no cap.
type Space struct {
	CPU       int   `json:"cpu"`
	Memory    int64 `json:"memory"`
	Instances int   `json:"instances"`
	Disk      int64 `json:"disk"`
	GPU       int   `json:"gpu"` // how many more boxes can have the GPU
}

// Room is how many boxes of each size fit now; GPU is at most mode.GPUBoxes.
type Room struct {
	Mini   int `json:"mini"`
	Small  int `json:"small"`
	Medium int `json:"medium"`
	Large  int `json:"large"`
	GPU    int `json:"gpu"` // of the gpu size
	// GPUAny is how many more boxes could have the GPU, of the smallest size.
	GPUAny int `json:"gpuAny"`
}

// Fits is how many more boxes of a size fit, with the GPU or without.
func (r Room) Fits(size string, gpu bool) int {
	n := map[string]int{"mini": r.Mini, "small": r.Small, "medium": r.Medium, "large": r.Large, "gpu": r.GPU}[size]
	if gpu {
		n = min(n, r.GPUAny)
	}
	return n
}

// Machine is a PC that runs boxes. Today there is one; ID lets a second
// machine be a second entry.
type Machine struct {
	ID            string       `json:"id"`
	Name          string       `json:"name"`
	Reachable     bool         `json:"reachable"`
	Mode          string       `json:"mode"`
	ModeRequested *ModeRequest `json:"modeRequested"`
	TrayLastSeen  *time.Time   `json:"trayLastSeen"` // the active enforcer's heartbeat; null: never seen
	Enforcer      string       `json:"enforcer"`     // who wrote it: EnforcerTray, EnforcerHeadless, or "" if unknown
	Caps          Resources    `json:"caps"`
	Allocated     Resources    `json:"allocated"`
	Room          Room         `json:"room"`
	// Free is the room a new run has here, counting the kept and idle boxes it may delete, and
	// MostFree the room once every box that ends by itself has. The fleet's queue reads them (#844).
	// Null from a boxd from before it.
	Free      *Space   `json:"free,omitempty"`
	MostFree  *Space   `json:"mostFree,omitempty"`
	WSLMemory int64    `json:"wslMemory"` // bytes the distro's VM holds now
	Boxd      *Version `json:"boxd"`      // the boxd serving this; null if its build has no commit
	Tray      *Version `json:"tray"`      // the enforcer's build, user.agent-box.tray-version; null: unknown
	Config    Config   `json:"config"`    // how this host is set up, for its host page
	// Host is the whole machine as Windows sees it, which boxd can't from inside WSL: the active
	// enforcer reports it with its heartbeat (#294). Null when it doesn't (a tray from before #294).
	Host *HostUsage `json:"host"`
	// NoTray is true on a host where no tray can run because boxd isn't in WSL, as on a Linux server
	// from provision/setup-host.sh. Its mode stays as set, so the page offers no mode switch and
	// doesn't warn that nothing enforces it (#379). False from a boxd from before it.
	NoTray bool `json:"noTray,omitempty"`
	// SeenAt and Stale are set only by the fleet controller, which serves the page on Cloudflare
	// (docs/dashboard-cloud.md); boxd never sets them. SeenAt is when the host last reported its
	// state, and Stale is true once that is more than HostStaleAfter ago: the page then says when
	// it last heard from the host, and still shows its mode, boxes and jobs as last reported.
	SeenAt *time.Time `json:"seenAt,omitempty"`
	Stale  bool       `json:"stale,omitempty"`
	// ControllerID is the host id the controller files this machine under (boxd's controller.id,
	// by default a cleaned-up machine ID). Controls on Cloudflare name it in X-Agent-Box-Host,
	// since the two IDs can differ, and the host's notes are kept under it (#499). Empty from a
	// boxd from before #499.
	ControllerID string `json:"controllerId,omitempty"`
	// Updates is the host's update choice for its boxd and tray, set from the page (#329). Null
	// from a boxd from before it.
	Updates *UpdateSetting `json:"updates"`
	// HistoryDays is how many days of history the host keeps, one of HistoryDays, set from the page
	// (#337). 0 from a boxd from before it.
	HistoryDays int `json:"historyDays"`
}

// HistoryDays are the choices for Machine.HistoryDays, shortest first.
var HistoryDays = []int{30, 90, 180, 365}

// DefaultHistoryDays is how many days of history a host keeps until that is set.
const DefaultHistoryDays = 180

// HistoryDaysBody is POST /api/machine/history. Fewer days than before deletes what is older.
type HistoryDaysBody struct {
	Days int `json:"days"`
}

// UpdateSetting is what a host's boxd and tray install on their own: Channel is "off", "stable"
// or "nightly" (internal/update). Hold is the nightly Go back to stable went back from: a part
// running it or an older prerelease goes back to the latest stable release, and the nightly
// channel takes no nightly that isn't newer than it. "" when nothing is held.
type UpdateSetting struct {
	Channel string `json:"channel"`
	Hold    string `json:"hold,omitempty"`
}

// UpdatesBody is POST /api/machine/updates.
type UpdatesBody struct {
	Channel string `json:"channel"`
}

// HostStaleAfter is how long after a host's last report the controller marks it Stale.
const HostStaleAfter = 180 * time.Second

// HostUsage is the whole machine now: its logical CPUs and how busy they are (all of them, 0 to
// 100), its physical memory and how much is in use, and its GPU when it has an NVIDIA one. The
// memory and CPU come from Windows, the GPU from nvidia-smi.
type HostUsage struct {
	At       time.Time `json:"at"`
	CPUs     int       `json:"cpus"`
	CPUPct   float64   `json:"cpuPct"`
	MemTotal int64     `json:"memTotal"`
	MemUsed  int64     `json:"memUsed"`
	GPU      *GPUUsage `json:"gpu,omitempty"`
}

// GPUUsage is a GPU's memory and how busy it is (0 to 100), as nvidia-smi reports them.
type GPUUsage struct {
	Name     string  `json:"name"`
	MemTotal int64   `json:"memTotal"`
	MemUsed  int64   `json:"memUsed"`
	Pct      float64 `json:"pct"`
}

// Config is how a host is set up, read-only: what its host page shows of it. The sizes and
// durations are boxd's own constants, the caps are Machine.Caps. Nothing here is written from the
// page: the tray owns the mode and its CPUs, the project holds the caps.
type Config struct {
	Sizes []SizeSpec `json:"sizes"`
	// GPU is whether this host can give a box a GPU: boxd found the device a GPU box needs.
	GPU bool `json:"gpu"`
	// Capped says which of Machine.Caps the project sets. An unset cap doesn't limit, but a cap
	// set to 0 does (no boxes, no CPUs): Caps alone can't tell the two apart.
	Capped Capped `json:"capped"`
	// Seconds: a throwaway box's expiry when it is made for a job and no job runs, and how long a
	// throwaway outlives its job (for box_pull and the log).
	IdleExpiry   int `json:"idleExpiry"`
	KeptAfterJob int `json:"keptAfterJob"`
	// Overflow is true on an overflow host (boxd.json's role, #439): a machine its owner also
	// uses, whose runtime is off until a run wakes it. box setup manager warns against making
	// one the fleet manager (#528).
	Overflow bool `json:"overflow,omitempty"`
}

// Capped is which project caps are set, beside Machine.Caps' values.
type Capped struct {
	CPU       bool `json:"cpu"`
	Memory    bool `json:"memory"`
	Instances bool `json:"instances"`
	Disk      bool `json:"disk"`
}

// SizeSpec is one box size: its CPUs, memory and disk, the same in every mode (#597). A boxd
// from before that sent sharedCpus and fullCpus instead of cpus; the page reads fullCpus then.
type SizeSpec struct {
	Name   string `json:"name"`
	CPUs   int    `json:"cpus"`
	Memory int64  `json:"memory"`
	Disk   int64  `json:"disk"`
	GPU    bool   `json:"gpu"`
}

// Version is the commit a binary was built from, so the page can show when
// boxd and the tray were built from different commits.
type Version struct {
	Commit   string     `json:"commit"`        // the full hash
	Time     *time.Time `json:"time"`          // the commit's time; null if the build didn't record it
	Modified bool       `json:"modified"`      // built with uncommitted changes
	Tag      string     `json:"tag,omitempty"` // the release, like v0.3.0; "" for a build that isn't one
	// Since is when boxd first saw this build run: its own start for its own build, and for the
	// tray's, when the tray's key took this value (boxd's start, if it held it already). The page
	// reads how long boxd and the tray have differed from it. Null in a build's own --version.
	Since *time.Time `json:"since,omitempty"`
	// UpdatesOff says AGENT_BOX_NO_UPDATE turns this part's own updates off, whatever the host's
	// choice (Machine.Updates): the tray's environment, or boxd's /etc/agent-box/update.env.
	UpdatesOff bool `json:"updatesOff,omitempty"`
}

// String is the short commit, with "+" for a modified build, or "unknown".
func (v Version) String() string {
	c := v.Commit
	if len(c) > 7 {
		c = c[:7]
	}
	if c == "" {
		c = "unknown"
	}
	if v.Modified {
		c += "+"
	}
	return c
}

// TrayAlive reports whether the active enforcer, tray or headless, has written its heartbeat
// lately.
func (m Machine) TrayAlive(now time.Time) bool {
	return m.TrayLastSeen != nil && now.Sub(*m.TrayLastSeen) < TrayStaleAfter
}

// Box states, from Incus's status in lower case.
const (
	BoxRunning = "running"
	BoxFrozen  = "frozen"
	BoxStopped = "stopped"
)

// Box is one Incus container in project agents.
type Box struct {
	Name      string    `json:"name"`
	Machine   string    `json:"machine"`
	Size      string    `json:"size"`
	GPU       bool      `json:"gpu"`
	State     string    `json:"state"`
	Throwaway bool      `json:"throwaway"`
	Repo      string    `json:"repo"`
	CreatedAt time.Time `json:"createdAt"`
	// UID tells this box from others of its name: Incus's volatile.uuid, or its createdAt
	// (RFC3339, to the nanosecond) where Incus gave none. A job's BoxUID is its box's UID.
	UID       string     `json:"uid,omitempty"`
	ExpiresAt *time.Time `json:"expiresAt"`
	MemUsed   int64      `json:"memUsed"`
	MemLimit  int64      `json:"memLimit"`
	CPUs      int        `json:"cpus"` // the box's limits.cpu now
	CPUPct    float64    `json:"cpuPct"`
	// Port is the port in the box that it asks to publish to the tailnet, and PublicPort the port
	// on this host's tailnet name where it answers now (docs/ports.md); 0 when none.
	Port       int `json:"port,omitempty"`
	PublicPort int `json:"publicPort,omitempty"`
	// Service marks a service box: no expiry, and boxd keeps it running (docs/services.md).
	Service bool `json:"service,omitempty"`
}

// Job states.
const (
	JobRunning = "running"
	JobDone    = "done"
	JobPaused  = "paused" // its box is frozen
	JobLost    = "lost"   // its box went before an exit code was read
	JobQueued  = "queued" // waiting in boxd's queue (docs/queue.md)
)

// Results are what filters and the history group finished jobs by.
const (
	ResultPass      = "pass"
	ResultFail      = "fail"
	ResultCancelled = "cancelled" // exit 130, from box cancel or the page
	ResultLost      = "lost"
)

// Results lists them in display order.
var Results = []string{ResultPass, ResultFail, ResultCancelled, ResultLost}

// Agent is who ran a job. It is self-reported by the agent's own cert, so it
// is for display, never for decisions.
type Agent struct {
	Client   string `json:"client"`   // claude-code, codex, cli
	Session  string `json:"session"`  // the Murmur name, else the worktree's folder
	Host     string `json:"host"`     // the laptop's hostname
	Worktree string `json:"worktree"` // the worktree's path
}

// SourceRevision identifies the worktree snapshot a job was given.
type SourceRevision struct {
	Commit         string `json:"commit"`         // empty when source HEAD is unknown
	Dirty          *bool  `json:"dirty"`          // whether the bundled tree differs from HEAD, null if unknown
	SnapshotCommit string `json:"snapshotCommit"` // the commit advertised in the bundle
}

// Valid checks that source metadata names full Git object IDs. An unborn
// worktree can identify its snapshot even though it has no HEAD to compare.
func (s *SourceRevision) Valid() bool {
	if s == nil || !gitObjectID(s.SnapshotCommit) {
		return false
	}
	if s.Commit == "" {
		return s.Dirty == nil
	}
	return gitObjectID(s.Commit)
}

func gitObjectID(id string) bool {
	if len(id) != 40 && len(id) != 64 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

// Job is one command run on a box.
type Job struct {
	Key string `json:"key"` // box/id/startedAt: names and IDs get reused
	ID  string `json:"id"`
	Box string `json:"box"`
	// BoxUID is the UID of the box the job ran on, recorded when boxd first saw it there.
	BoxUID string `json:"boxUid,omitempty"`
	// Machine is the host it runs on: a Machine's ID, or CloudMachine and a cloud host's name.
	Machine   string     `json:"machine"`
	State     string     `json:"state"`
	Exit      *int       `json:"exit"`
	StartedAt time.Time  `json:"startedAt"`
	EndedAt   *time.Time `json:"endedAt"`
	// Reason is the agent's one or two sentences on why this runs on a box,
	// the job's headline. box run requires it; a job from before that has "".
	Reason  string          `json:"reason"`
	Command string          `json:"command"`
	Kind    string          `json:"kind"`
	Repo    string          `json:"repo"`
	Branch  string          `json:"branch"`
	Commit  string          `json:"commit"`
	Source  *SourceRevision `json:"source,omitempty"`
	Agent   Agent           `json:"agent"`
	Size    string          `json:"size"`
	GPU     bool            `json:"gpu"`
	Tail    string          `json:"tail"` // the log's last TailBytes, kept after the box goes
	// QueuedAt is when a job that went through the queue was queued; null
	// for one box started at once. While it waits, StartedAt is QueuedAt
	// too, Position is its place in line from 1, and Why is what it waits
	// for, one of the Refused* causes.
	QueuedAt *time.Time `json:"queuedAt"`
	Position int        `json:"position"`
	Why      string     `json:"why"`
	// Holding is whether the job gets the next room on this host (moved to the front, or passed by
	// smaller runs totaling at least its own CPUs, #847): until it starts, no other run gets a new
	// box there. box reads it too, for runs that don't queue.
	Holding bool `json:"holding,omitempty"`
	// Evicted is the queued job whose room took this job's kept throwaway
	// box after it ended, or "" (#143).
	Evicted string `json:"evicted,omitempty"`
	// Usage is what its box used while it ran, set when it ends. Null when it ran too briefly to
	// be read, or ended before boxd kept this (#177).
	Usage *Usage `json:"usage,omitempty"`
	// Phases is where its time went, set when it ends. Null when nothing measured it: it was
	// lost, its box is older than that, or it ended before boxd kept this (#237).
	Phases *Phases `json:"phases,omitempty"`
	// Ticket is the job's ticket in the fleet's queue (Ticket.Job), for one that waited in this
	// host's queue with a place in that one (#850): the two are the same run.
	Ticket string `json:"ticket,omitempty"`
}

// Usage is what a box used over some time, from boxd's readings about every 3 seconds: a maximum
// is the highest reading, so a spike between two can be missed. CPU is a share of the box's
// limits.cpu, from 0 to 100. Memory is RAM without the file cache or reclaimable kernel memory, so
// it stops near the limit while a box swaps. Swap leaves out pages that are in RAM too. What it
// needed is MemSwapMax, not MemMax + SwapMax: those can be from different moments, as when My PC
// moves a box to swap. "High" is at or above 90% of the limit, for memory RAM alone. Compare
// CPUSeconds and MemSeconds with a job's length: a boxd restart drops what came before it (OOM
// kills too), and time frozen isn't read.
type Usage struct {
	CPUs           int     `json:"cpus"`       // limits.cpu, the most it was: its size's, unless changed by hand
	CPUSeconds     float64 `json:"cpuSeconds"` // how long CPU was read for (not CPU time): 0 is no data
	CPUPct         float64 `json:"cpuPct"`     // the mean
	CPUMaxPct      float64 `json:"cpuMaxPct"`
	CPUHighSeconds float64 `json:"cpuHighSeconds"`
	MemLimit       int64   `json:"memLimit"`
	MemSeconds     float64 `json:"memSeconds"` // how long memory was read for: 0 is no data
	MemAvg         int64   `json:"memAvg"`
	MemMax         int64   `json:"memMax"`
	MemHighSeconds float64 `json:"memHighSeconds"`
	SwapMax        *int64  `json:"swapMax"`    // null when there's no data
	MemSwapMax     *int64  `json:"memSwapMax"` // the most RAM and swap in one reading; null when swap can't be read, even if RAM was
	// How much of the time some task stalled for a core, from 0 to 100. Null when there's no
	// data. Other boxes on the same cores raise it too.
	CPUWaitPct *float64 `json:"cpuWaitPct"`
	OOMKills   int64    `json:"oomKills"`
	// Shared is whether another job ran on the box at the same time: the figures are the box's,
	// so they include it.
	Shared bool `json:"shared,omitempty"`
}

// TailBytes is how much of a job's log its Tail keeps.
const TailBytes = 2 << 10

// RunSetup is how long a run took to get its box and send its snapshot,
// measured by whoever set it up (box for a direct run, boxd for a queued one)
// and kept in the job's .meta as "setup" (#255). Box is how the box was got:
// "new" (launched), "reused" (an idle throwaway), "started" (a stopped box
// started) or "ready" (already running).
type RunSetup struct {
	BoxMs  int64  `json:"boxMs"`
	Box    string `json:"box"`
	SyncMs int64  `json:"syncMs"`
}

// Phases is where a job's time went besides the queue (QueuedAt to StartedAt), in milliseconds,
// each measured by the process that did it. Null is not measured. Box, BoxMs and SendMs are
// RunSetup's: SendMs is making and sending the snapshot, or only sending it for a queued job. The
// wrapper in the box measures the rest: LockMs is the wait for another job to leave the checkout,
// and CheckoutMs the fetch, the checkout and a new box's wait for its network.
type Phases struct {
	Box        string `json:"box,omitempty"`
	BoxMs      *int64 `json:"boxMs"`
	SendMs     *int64 `json:"sendMs"`
	LockMs     *int64 `json:"lockMs"`
	CheckoutMs *int64 `json:"checkoutMs"`
	CommandMs  *int64 `json:"commandMs"`
}

// MaxJobMetaBytes is the metadata read budget for job logs and dashboard scans.
const MaxJobMetaBytes = 16 << 10

// MaxQueueMetaBytes leaves room for the daemon's fields when the job starts.
const MaxQueueMetaBytes = MaxJobMetaBytes - (1 << 10)

// JobBoxGrace is how much later than a job's start its box may have been made. box run --new
// makes the job's ID, and its start, before it launches the box, so a throwaway's createdAt is a
// few seconds after its job's startedAt. A job's box is the box of its name made no later than
// startedAt + JobBoxGrace; a box of that name made later is a reuse of the name.
const JobBoxGrace = 10 * time.Minute

// RanOn says whether j ran on b: by the box's UID, which a box made later under the same name
// doesn't share. A start time can't say it: box run --new names a job before it launches the box,
// and the laptop's clock may be off.
func (j Job) RanOn(b Box) bool {
	return j.BoxUID != "" && j.Box == b.Name && j.Machine == b.Machine && j.BoxUID == b.UID
}

// JobKey makes a job's key from its box, ID and start.
func JobKey(box, id string, started time.Time) string {
	return box + "/" + id + "/" + started.UTC().Format(time.RFC3339)
}

// Result is how a finished job went, or "" while it runs or is paused.
func (j Job) Result() string {
	switch {
	case j.State == JobLost:
		return ResultLost
	case j.State != JobDone || j.Exit == nil:
		return ""
	case *j.Exit == 0:
		return ResultPass
	case *j.Exit == 130:
		return ResultCancelled
	}
	return ResultFail
}

// State is GET /api/state and the first SSE event. Jobs holds the running and
// paused jobs plus the last 50 finished.
type State struct {
	Machines []Machine `json:"machines"`
	Boxes    []Box     `json:"boxes"`
	Jobs     []Job     `json:"jobs"`
	// Queue reports whether this boxd accepts queued jobs (POST /api/queue).
	// Absent or false means no fleet queue capability.
	Queue bool `json:"queue,omitempty"`
	// QueueUser reports that this boxd runs a queued job's User as ubuntu
	// (#317). Absent means it would run it as root.
	QueueUser bool `json:"queueUser,omitempty"`
	// QueueHistory reports that this boxd's queue carries a HistoryKey, so the bundle may leave
	// out commits in the shared history (#723).
	QueueHistory bool `json:"queueHistory,omitempty"`
	// QueueTicket reports that a job in this boxd's queue can take its turn in the fleet's (#850).
	QueueTicket bool `json:"queueTicket,omitempty"`
	// Priority is this host's scheduling priority reported by boxd (higher
	// wins; nil when unset, meaning default 0).
	Priority *int        `json:"priority,omitempty"`
	Updates  *UpdateInfo `json:"updates,omitempty"`
	// Cloud is the cloud hosts as box last reported them (POST /api/cloud/usage), by name;
	// CloudPaused is the page's pause switch, and Controller the fleet controller's daily
	// requests. Overflow is the overflow hosts, reported the same way (#910). All of them live in
	// boxd's memory only (cloud.go).
	Cloud       []CloudHost      `json:"cloud,omitempty"`
	Overflow    []OverflowHost   `json:"overflow,omitempty"`
	CloudPaused bool             `json:"cloudPaused,omitempty"`
	Controller  *ControllerUsage `json:"controller,omitempty"`
	// Priorities is the fleet's tier list (#539) and HostsOff the hosts turned off, by their ID on
	// the fleet controller (#568): the controller's own, or boxd's copy of them, for the page to
	// show and change. Both are absent without a controller.
	Priorities *Priorities        `json:"priorities,omitempty"`
	HostsOff   map[string]HostOff `json:"hostsOff,omitempty"`
	// HostLimits is the limits set on cloud hosts' pages (#564), kept and keyed as HostsOff is.
	HostLimits map[string]HostLimits `json:"hostLimits,omitempty"`
	// CloudSpend is what the controller counts of each cloud host (#874), keyed as HostsOff is.
	CloudSpend map[string]CloudSpend `json:"cloudSpend,omitempty"`
	// FleetQueue is the runs that wait for any host in the fleet controller's queue (#844), in the
	// order they get their turns. This host's own queue is in Jobs.
	FleetQueue []Ticket `json:"fleetQueue,omitempty"`
	// Asks is the computers waiting for the owner to let them use this host (#757).
	Asks []Ask `json:"asks,omitempty"`
	// Source is SourceController when the fleet controller built this state from the hosts' last
	// reports, for the page on Cloudflare: the page then polls GET /api/state instead of opening
	// the event stream, and leaves logs, history and controls to the PC's own dashboard. boxd
	// never sets it.
	Source string    `json:"source,omitempty"`
	Now    time.Time `json:"now"`
}

// Ticket is a run waiting in the fleet controller's queue (docs/queue.md). Its code and command stay
// on the agent's computer until it has a host.
type Ticket struct {
	Job   string    `json:"job"` // <repo's box>.<id>
	At    time.Time `json:"at"`  // when it joined the line
	Size  string    `json:"size"`
	GPU   bool      `json:"gpu,omitempty"`
	Agent Agent     `json:"agent"` // its worktree is left empty
	Hosts []string  `json:"hosts"` // where it may go
	// State is "waiting", or "reserved" once Host is kept for it and it is being sent there.
	State    string `json:"state"`
	Host     string `json:"host,omitempty"`
	Position int    `json:"position,omitempty"` // from 1, among those that take turns now
	Why      string `json:"why,omitempty"`      // what it waits for; "" when it is about to start
	Front    bool   `json:"front,omitempty"`    // the owner moved it to the front
	// Asleep is a run whose computer hasn't asked for a minute: it misses its turn and keeps its place.
	Asleep bool `json:"asleep,omitempty"`
}

// SourceController is State.Source on the page the fleet controller serves.
const SourceController = "controller"

// FinishedInState is how many finished jobs State.Jobs keeps.
const FinishedInState = 50

// Ask is a computer on the owner's tailnet that asks to use this host. box setup shows the same
// Code there, so the owner can tell which one it is.
type Ask struct {
	Code string    `json:"code"`
	Name string    `json:"name"`
	At   time.Time `json:"at"`
}

// AskHost is GET /api/connect: a host that takes requests, by the name box calls it.
type AskHost struct {
	ID string `json:"id"`
}

// AskBody is POST /api/connect, and AskReply its answer. ID is for the computer that asked alone.
type (
	AskBody struct {
		Name string `json:"name"`
	}
	AskReply struct {
		ID   string `json:"id"`
		Code string `json:"code"`
	}
)

// AskAnswerBody is POST /api/asks/{code}, the owner's answer; the reply is the []Ask still waiting.
type AskAnswerBody struct {
	Approve bool `json:"approve"`
}

// AskAnswer is POST /api/connect/{id}: how the request stands, with the connect line once approved.
type AskAnswer struct {
	State string `json:"state"`
	Line  string `json:"line,omitempty"`
}

// AskAnswer.State.
const (
	AskWaiting  = "waiting"
	AskApproved = "approved"
	AskRefused  = "refused"
	AskGone     = "gone" // not answered in time, or boxd restarted
)

// Client is a computer that may use this host: GET /api/clients lists them, and
// POST /api/clients/{fingerprint}/remove takes one out and answers with the rest.
type Client struct {
	Name        string `json:"name"` // empty for one added with a pasted line
	Fingerprint string `json:"fingerprint"`
}

// ParseBoxQuery reads the box GET /api/jobs asks about: box (its name), machine and uid. All three
// are needed.
func ParseBoxQuery(q url.Values) (Box, error) {
	b := Box{Name: q.Get("box"), Machine: q.Get("machine"), UID: q.Get("uid")}
	if b.Name == "" || b.Machine == "" || b.UID == "" {
		return Box{}, fmt.Errorf("box needs machine and uid as well")
	}
	return b, nil
}

// JobsPage is GET /api/jobs: finished jobs, newest first. More is true when
// asking again with before set to the last job's startedAt returns more.
// Repos names every repo the history has a job of, whatever the filters and
// the page, sorted: the choices of the page's Repo filter.
type JobsPage struct {
	Jobs  []Job    `json:"jobs"`
	More  bool     `json:"more"`
	Repos []string `json:"repos,omitempty"`
}

// LogChunk is GET /api/jobs/{key}/log?offset=: at most MaxLogChunk bytes
// from offset. Offset is where to ask next. EOF means the log has nothing
// more now; a running job's may grow, so the page asks again. Paused means
// the box is frozen, so the log can't be read now; that is not an error.
type LogChunk struct {
	Offset     int64  `json:"offset"`
	Data       string `json:"data"`
	EOF        bool   `json:"eof"`
	Paused     bool   `json:"paused"`
	Stopped    bool   `json:"stopped,omitempty"` // the page came from a stopped instance's filesystem
	LogBytes   int64  `json:"logBytes,omitempty"`
	DataBase64 string `json:"dataBase64,omitempty"` // exact bytes when a stopped page splits or contains invalid UTF-8
}

// MaxLogChunk is the most bytes a LogChunk's Data holds.
const MaxLogChunk = 64 << 10

// JobCounts groups a bucket's jobs, by when they started.
type JobCounts struct {
	ByResult map[string]int `json:"byResult"`
	ByKind   map[string]int `json:"byKind"`
	ByRepo   map[string]int `json:"byRepo"`
	ByAgent  map[string]int `json:"byAgent"`
}

// BoxHours is a bucket's box-hours: how long boxes existed in it, by size.
type BoxHours struct {
	BySize map[string]float64 `json:"bySize"`
}

// RefusalCounts is a bucket's refusals by their cause (RefusalBody.Why).
type RefusalCounts struct {
	ByWhy map[string]int `json:"byWhy"`
}

// Bucket is one hour (range=day) or one day (range=week). MemUsed is the
// mean of the minute samples; MemCap the project's memory cap.
type Bucket struct {
	Start      time.Time     `json:"start"`
	Jobs       JobCounts     `json:"jobs"`
	BoxHours   BoxHours      `json:"boxHours"`
	Refusals   RefusalCounts `json:"refusals"`
	MemUsed    int64         `json:"memUsed"`
	MemSamples int           `json:"memSamples"` // minute samples behind MemUsed: 0 is no data, not no use
	MemCap     int64         `json:"memCap"`
	Queued     QueueCounts   `json:"queued"`
	// Waits are the waits behind Queued, so a range's p50 and p90 come from
	// the waits themselves rather than from its buckets' figures.
	Waits []float64 `json:"-"`
}

// QueueCounts is a bucket's jobs queued (by when they were queued, cancelled
// and dropped ones too), and the queued jobs that started in it with their
// waits' median (p50) and 90th percentile (p90).
type QueueCounts struct {
	Jobs              int     `json:"jobs"`
	Started           int     `json:"started"`
	MedianWaitSeconds float64 `json:"medianWaitSeconds"`
	P90WaitSeconds    float64 `json:"p90WaitSeconds"`
}

// Segment is a stretch of one mode, for the timeline.
type Segment struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	Mode  string    `json:"mode"`
}

// Ranges of GET /api/history.
const (
	RangeDay   = "day"
	RangeWeek  = "week"
	RangeMonth = "month"
)

// Ranges lists them in display order.
var Ranges = []string{RangeDay, RangeWeek, RangeMonth}

// Window is a range's buckets ending with the one holding now: 24 hours,
// or 7 or 30 UTC days. ok is false for a range that isn't one of Ranges.
func Window(rng string, now time.Time) (start time.Time, step time.Duration, n int, ok bool) {
	now = now.UTC()
	switch rng {
	case RangeDay:
		step, n = time.Hour, 24
	case RangeWeek:
		step, n = 24*time.Hour, 7
	case RangeMonth:
		step, n = 24*time.Hour, 30
	default:
		return time.Time{}, 0, 0, false
	}
	return now.Truncate(step).Add(-time.Duration(n-1) * step), step, n, true
}

// History is GET /api/history?range=day|week|month: 24 hourly buckets, or 7
// or 30 daily ones, oldest first, the last one holding now. Previous adds up
// the same span just before it, for the page's "vs yesterday" (#292).
type History struct {
	Range    string    `json:"range"`
	Buckets  []Bucket  `json:"buckets"`
	Segments []Segment `json:"segments"`
	Previous Totals    `json:"previous"`
	// The whole range's, worked out from its jobs and minute samples (summary.go).
	RunTimes RunTimeSet         `json:"runTimes"`
	Phases   []PhaseTime        `json:"phases"`
	SizeUse  []SizeUse          `json:"sizeUse"`
	BoxTime  map[string]BoxTime `json:"boxTime"` // by size
	// BoxTimeSince is the hour of the range's first box data, when that is over a bucket after the
	// range starts: BoxTime then covers only part of it.
	BoxTimeSince *time.Time `json:"boxTimeSince,omitempty"`
	// Queued is the whole range's queue: QueueTotal of the buckets.
	Queued QueueCounts `json:"queued"`
}

// Totals adds up a span of buckets: jobs by result (a running job has none
// yet, so it isn't counted), box-hours, runs refused and runs queued.
type Totals struct {
	ByResult map[string]int `json:"byResult"`
	BoxHours float64        `json:"boxHours"`
	Refused  int            `json:"refused"`
	Queued   int            `json:"queued"`
}

// Total adds up bs.
func Total(bs []Bucket) Totals {
	t := Totals{ByResult: map[string]int{}}
	for _, b := range bs {
		for r, n := range b.Jobs.ByResult {
			t.ByResult[r] += n
		}
		for _, h := range b.BoxHours.BySize {
			t.BoxHours += h
		}
		for _, n := range b.Refusals.ByWhy {
			t.Refused += n
		}
		t.Queued += b.Queued.Jobs
	}
	t.BoxHours = math.Round(t.BoxHours*100) / 100
	return t
}

// QueueTotal is the queue over bs: the jobs queued, and the waits of every
// queued job that started, at p50 and p90.
func QueueTotal(bs []Bucket) QueueCounts {
	var q QueueCounts
	var ws []float64
	for _, b := range bs {
		q.Jobs += b.Queued.Jobs
		ws = append(ws, b.Waits...)
	}
	if len(ws) > 0 {
		q.Started, q.MedianWaitSeconds, q.P90WaitSeconds = len(ws), Median(ws), P90(ws)
	}
	return q
}

// Median is the middle of ds in whole seconds, the mean of the middle two for
// an even count. It sorts ds, which must not be empty.
func Median(ds []float64) float64 {
	slices.Sort(ds)
	n := len(ds)
	if n%2 == 1 {
		return math.Round(ds[n/2])
	}
	return math.Round((ds[n/2-1] + ds[n/2]) / 2)
}

// P90 is the 90th percentile of ds by nearest rank, in whole seconds: the
// smallest value at least 90% of ds are at or under. It sorts ds, which must
// not be empty.
func P90(ds []float64) float64 {
	slices.Sort(ds)
	return math.Round(percentile(ds, 90))
}

// Why a run was turned away with exit 75: RefusalBody.Why and the key of a
// bucket's refusals.byWhy.
const (
	RefusedMyPC    = "mypc"
	RefusedFull    = "full"     // the caps have no room for its size
	RefusedGPUBusy = "gpu-busy" // mode.GPUBoxes boxes have the GPU; a GPU run short of room is "full"
)

// Refusals lists the causes in display order.
var Refusals = []string{RefusedMyPC, RefusedFull, RefusedGPUBusy}

// RefusalBody is POST /api/refusals, sent by box as a best effort. Why is the
// refusal's cause; Reason the agent's own reason for the run.
type RefusalBody struct {
	Why    string `json:"why"`
	Reason string `json:"reason"`
	Size   string `json:"size"`
	GPU    bool   `json:"gpu"`
	Repo   string `json:"repo"`
	Agent  string `json:"agent"`
}

// ClaimThrowawayBody identifies the matching repo and size for a client-side claim.
type ClaimThrowawayBody struct {
	RepoKey string `json:"repoKey"`
	Size    string `json:"size"`
	Job     string `json:"job"`
	// StartStopped is always true, for a boxd up to v0.2.0: only then does that
	// one hand out a box it stopped for idling.
	StartStopped bool `json:"startStopped,omitempty"`
}

// JobEndedBody is POST /api/jobs/ended, sent by box as a best effort (2s timeout) once it has
// read a run's exit and before it deletes a throwaway box, so boxd records the job as ended
// rather than lost when its box vanishes between polls. boxd takes it only for a job it knows is
// running (404 otherwise), masks the tail as it masks every tail, and answers 204.
type JobEndedBody struct {
	Box     string    `json:"box"`
	ID      string    `json:"id"`
	Exit    int       `json:"exit"`
	EndedAt time.Time `json:"endedAt"`
	Tail    string    `json:"tail"`
}

// ModeBody is POST /api/mode. The reply is the Machine, with ModeRequested
// set until the tray applies it.
type ModeBody struct {
	Mode string `json:"mode"`
}

// NameBody is POST /api/machine/name: the host's new name on the page (#291). Empty goes back
// to the name boxd's config gives it. The reply is the Machine.
type NameBody struct {
	Name string `json:"name"`
}

// MaxMachineName is the most characters a host's name may have.
const MaxMachineName = 40

// ValidMachineName says whether a trimmed name may be a host's: at most MaxMachineName characters,
// with no control characters (one line) and no format characters, such as a bidi override that
// would turn the text around it backwards wherever the name is shown.
func ValidMachineName(name string) bool {
	return utf8.RuneCountInString(name) <= MaxMachineName && !strings.ContainsFunc(name, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	})
}

// RecentJobWindow is how long after a job ends deleting its box still
// warns: boxd may still be copying its log and files off the box, and what it
// hasn't copied goes with the box (#247).
const RecentJobWindow = 2 * time.Minute

// DeleteBody is POST /api/boxes/{name}/delete; the reply is 204, or 409
// CodeNeedsConfirm with a DeleteConflictBody when Confirmed is false and the
// box has active or recent jobs. Confirmed is what the page sends after the
// warning dialog: the server then deletes as it always has.
type DeleteBody struct {
	CreatedAt time.Time `json:"createdAt"`
	Confirmed bool      `json:"confirmed,omitempty"`
}

// DeleteWarning is the jobs that make deleting a box worth a warning: Active
// would be interrupted, Recent ended within RecentJobWindow and could lose
// its files and full log.
type DeleteWarning struct {
	Active []Job `json:"active"`
	Recent []Job `json:"recent"`
}

// Any says whether the warning has anything in it.
func (w DeleteWarning) Any() bool { return len(w.Active) > 0 || len(w.Recent) > 0 }

// Message is the warning as a sentence for a person, for the server's 409
// and the dialog alike.
func (w DeleteWarning) Message(name string) string {
	var parts []string
	if n := len(w.Active); n > 0 {
		parts = append(parts, pluralJobs(n, "job")+" on "+name+" would be interrupted and lost")
	}
	if n := len(w.Recent); n > 0 {
		parts = append(parts, pluralJobs(n, "job")+" on "+name+" ended in the last 2 minutes; deleting now can lose the log and files boxd is still copying off the box")
	}
	if len(parts) == 0 {
		return "Nothing on " + name + " needs a warning."
	}
	return strings.Join(parts, ". ") + "."
}

func pluralJobs(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// DeleteConflictBody is the 409 reply to an unconfirmed delete the server
// refused, for work on the box the page may not know of.
type DeleteConflictBody struct {
	Error   string        `json:"error"`
	Code    string        `json:"code"`
	Warning DeleteWarning `json:"warning"`
}

// DeleteClass says how one job counts toward a delete warning at now:
// active (starting, running or paused) or recently finished.
func (j Job) DeleteClass(now time.Time) (active, recent bool) {
	switch {
	case j.State == JobRunning || j.State == JobPaused || j.State == JobQueued:
		return true, false
	case (j.State == JobDone || j.State == JobLost) && j.EndedAt != nil &&
		!j.EndedAt.After(now) && j.EndedAt.After(now.Add(-RecentJobWindow)):
		return false, true
	}
	return false, false
}

// DeleteRisk splits jobs into the warning for deleting b at now, counting
// only jobs that ran on this instance of the box (RanOn).
func DeleteRisk(jobs []Job, b Box, now time.Time) DeleteWarning {
	var w DeleteWarning
	seen := map[string]bool{}
	for _, j := range jobs {
		if seen[j.Key] || !j.RanOn(b) {
			continue
		}
		seen[j.Key] = true
		switch active, recent := j.DeleteClass(now); {
		case active:
			w.Active = append(w.Active, j)
		case recent:
			w.Recent = append(w.Recent, j)
		}
	}
	return w
}

// ExtendBody is POST /api/boxes/{name}/extend; the reply is the Box.
type ExtendBody struct {
	Hours     int       `json:"hours"`
	CreatedAt time.Time `json:"createdAt"`
}

// PortBody is POST /api/boxes/{name}/port (#460): the port in the box to publish to the tailnet,
// as box expose does, or 0 to close it. The reply is the Box.
type PortBody struct {
	Port      int       `json:"port"`
	CreatedAt time.Time `json:"createdAt"`
}

// ExtendHours are the extensions the page offers and boxd accepts.
var ExtendHours = []int{1, 4, 24}

// FileList is GET /api/jobs/{key}/files: one folder of a job's checkout, while its box runs (#461).
// Path is the folder's path inside the checkout, "" for the checkout itself. More says the folder
// has more than MaxFileEntries entries, past those listed.
type FileList struct {
	Path    string      `json:"path"`
	Entries []FileEntry `json:"entries"`
	More    bool        `json:"more,omitempty"`
}

// FileEntry is one entry of a FileList. Type is dir, file, link or other; Size is a file's bytes.
type FileEntry struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Size int64  `json:"size,omitempty"`
}

// MaxFileEntries is the most entries a FileList holds.
const MaxFileEntries = 500

// ControlHeader must be on every POST, with the value "1": another site can't
// send it without a CORS preflight, which boxd never grants.
const ControlHeader = "X-Agent-Box"

// ErrorBody is every non-2xx reply.
type ErrorBody struct {
	Error string `json:"error"` // a sentence for a person
	Code  string `json:"code"`  // one of the Code constants
}

// Error codes, with the status each goes with.
const (
	CodeBadRequest   = "bad-request"        // 400
	CodeForbidden    = "forbidden"          // 403: the caller isn't an owner
	CodeNotFound     = "not-found"          // 404: the box or job is gone
	CodeFrozen       = "frozen"             // 409: the box is frozen for My PC
	CodeNotRunning   = "not-running"        // 409: the job has already ended
	CodeGone         = "gone"               // 409: the box of that name is another one now
	CodeStopping     = "stopping"           // 409: an idle stop has reserved the box
	CodeDraining     = "draining"           // 409: an overflow host is shutting down after idling (#439)
	CodeNeedsConfirm = "needs-confirmation" // 409: deleting needs the warning first (#247)
	CodeBoxDown      = "box-down"           // 409: the box is stopped, so its files can't be read (#461)
	CodeReplaced     = "replaced"           // 409: a later job replaced the job's checkout (#461)
	CodeInUse        = "in-use"             // 409: the checkout is still another job's, which hasn't ended (#461)
	CodeIncus        = "incus"              // 502: Incus failed
	CodeController   = "controller"         // 502: the fleet controller didn't answer
	CodeNoManager    = "no-manager"         // 404: no fleet manager holds this host's notes (#499)
	CodeReadOnly     = "read-only"          // 403: this page can't change the notes (#499)
	CodeConflict     = "conflict"           // 409: the notes changed since they were read (#499)
	CodeQueueFull    = "queue-full"         // 507: the queue's snapshots would pass QueueBytes
)

// SSE event names on GET /api/events. The first event is EventState; each
// after it carries one whole object that replaces the old one.
//
// The queue rides on these: a job's queuing, and every change to a waiting
// job's Position or Why, is an EventJob with the whole job, so the page can
// keep the line from events alone. When it starts or is cancelled, an
// EventJobGone takes its waiting key away; a started job then comes as an
// EventJob under its running key (its StartedAt is the start), with the same
// ID and QueuedAt.
const (
	EventState   = "state"    // State
	EventMachine = "machine"  // Machine
	EventBox     = "box"      // Box
	EventJob     = "job"      // Job
	EventBoxGone = "box-gone" // BoxGone
	EventJobGone = "job-gone" // JobGone
	EventCloud   = "cloud"    // CloudState
	EventFleet   = "fleet"    // FleetState
	EventAsks    = "asks"     // []Ask
)

// BoxGone and JobGone name what went.
type (
	BoxGone struct {
		Name    string `json:"name"`
		Machine string `json:"machine"`
	}
	JobGone struct {
		Key string `json:"key"`
	}
)

// Event is one server-sent event: its name and its data, which is written as
// one line of JSON.
type Event struct {
	Name string `json:"event"`
	Data any    `json:"data"`
}

// WriteTo writes e in the text/event-stream format.
func (e Event) WriteTo(w io.Writer) (int64, error) {
	b, err := json.Marshal(e.Data)
	if err != nil {
		return 0, err
	}
	n, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.Name, b)
	return int64(n), err
}

// QueueRequest is the "request" part of POST /api/queue (multipart/form-data);
// the "bundle" part is the snapshot: box's git bundle of the worktree, with
// the commit at refs/agent-box/<Ref>. boxd starts the job as box run would
// (internal/jobrun) when it can, on that snapshot (docs/queue.md).
type QueueRequest struct {
	// Box is the repo's box, or with New the base of a throwaway's name,
	// which boxd completes with a random suffix.
	Box      string            `json:"box"`
	New      bool              `json:"new"`
	Size     string            `json:"size"` // "" is medium for a new box, any size for an existing one
	GPU      bool              `json:"gpu"`
	Checkout string            `json:"checkout"` // the repo's name: /work/<checkout> in the box
	Ref      string            `json:"ref"`
	Command  []string          `json:"command"` // as box run takes it: one string runs as shell
	Env      map[string]string `json:"env"`
	Timeout  int               `json:"timeout"` // seconds; 0 is none
	// Meta is the .meta box would write (cmd/box). boxd sets its queuedAt
	// and startedAt and writes it next to the job's log.
	Meta json.RawMessage `json:"meta"`
	// CheckOrigin asks boxd to enforce repo-box origin ownership (true for
	// implicit repo-box runs, false for explicit --box overrides and older
	// clients). OriginKey is the SHA-256 hex of the repo's origin identity, or
	// "" for an originless repo. boxd stamps OriginKey into user.box.origin
	// when launching the repo box and switches to a throwaway if another origin
	// already owns that box name (#380).
	CheckOrigin bool   `json:"checkOrigin,omitempty"`
	OriginKey   string `json:"originKey,omitempty"`
	// User runs the command as the box's ubuntu user, not root (#317). A
	// boxd from before it ignores the field and runs the job as root, so box
	// sends it only to a boxd whose State says QueueUser.
	User bool `json:"user,omitempty"`
	// Keep is the run's paths in the checkout to keep after its box goes (#258). A boxd from
	// before it ignores the field and keeps nothing, and its job's log doesn't say it kept any.
	Keep []string `json:"keep,omitempty"`
	// HistoryKey is the hash of the repo's origin, whose shared history on the boxes' /cache the
	// job reads and adds to (jobrun.HistoryDir). The bundle may leave out commits that are there
	// (#723). A boxd from before it can't start such a job, so box sends the full bundle unless
	// State says QueueHistory.
	HistoryKey string `json:"historyKey,omitempty"`
	// Ticket is the run's place in the fleet's queue (Ticket.Job), which then says when it starts;
	// boxd ends it with the run (#850). A boxd from before it would start the job in its own order,
	// so box sends it only to one whose State says QueueTicket.
	Ticket string `json:"ticket,omitempty"`
}

// KeptUntilHeader is when a job's kept files expire, as RFC 3339, on GET /api/jobs/{key}/kept,
// which serves them as a gzipped tar (#258).
const KeptUntilHeader = "X-Box-Kept-Until"

// JobReport is GET /api/jobs/{key}/report: what box job shows of an ended job besides its log, for
// when its box has stopped or gone. boxd keeps it for a job whose files it saved.
type JobReport struct {
	Times  string `json:"times,omitempty"` // the job's .times, as the wrapper wrote it
	Meta   string `json:"meta,omitempty"`  // its .meta, base64
	Digest string `json:"digest,omitempty"`
}

// QueueReply answers POST /api/queue (201). Job is "<box>.<id>", as box
// names jobs; Key the job's key while it waits.
type QueueReply struct {
	Job      string `json:"job"`
	Key      string `json:"key"`
	Position int    `json:"position"`
	Why      string `json:"why"`
}

// The queue's limits (docs/queue.md).
const (
	QueueBytes  = 2 << 30          // all waiting snapshots together
	QueueMaxAge = 24 * time.Hour   // a job waiting longer is dropped
	QueueNudge  = 20 * time.Minute // when box watch nudges the agent
)
