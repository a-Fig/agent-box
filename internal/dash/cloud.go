package dash

import (
	"errors"
	"math"
	"strings"
	"time"
	"unicode/utf8"
)

// Cloud hosts (Modal, Cloudflare Workers) have no boxd of their own, so the page learns about them
// from box: after it probes a cloud host or follows a cloud job to its end, box posts what the
// runner said to the default host's boxd (POST /api/cloud/usage), as a best effort. boxd keeps the
// last report of each host in memory and shows it on the host's page, with how long ago it came.
//
// box posts each cloud job the same way, when it starts and when box reads its end, so the page can
// list it with the PC's own jobs (#753). boxd keeps them in its history, as it does the PC's (#846).
//
// The page's pause switch (POST /api/cloud/pause) is boxd's, not the runner's: without a fleet
// controller, box reads State.CloudPaused when it probes the fleet and launches nothing on a cloud
// host while it is set. With a controller, boxd sets the controller's pause and mirrors it
// (boxd/cloud.go), and box reads the controller's.
// Jobs already running go on; `box cloud stop` stops them.

// CloudBudget is a cloud runner's month of spend, in the runner protocol's names
// (docs/runner-protocol.md). WarnAt is the share of CapUSD (0 to 1) past which spend warns; a
// CapUSD of 0 means no cap.
type CloudBudget struct {
	Month      string  `json:"month"`
	SpentUSD   float64 `json:"spentUSD"`
	RunningUSD float64 `json:"runningUSD"`
	CapUSD     float64 `json:"capUSD"`
	CreditUSD  float64 `json:"creditUSD"`
	WarnAt     float64 `json:"warnAt"`
}

// CloudHost is one cloud host as box last reported it. Kind is the runner ("modal",
// "daytona"), Mode how it runs a job ("function" or "sandbox"), Paused the runner's own pause
// (`box cloud pause`). ReportedAt and ReportedBy are boxd's: when the report came and from which
// device.
type CloudHost struct {
	// ID is the host's ID on the fleet controller. A box from before limits (#564) doesn't send it.
	ID            string `json:"id,omitempty"`
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	Mode          string `json:"mode"`
	Paused        bool   `json:"paused"`
	Running       int    `json:"running"`
	MaxConcurrent int    `json:"maxConcurrent"`
	// MaxTimeoutSec and KeepSec are the longest run and how long a sandbox is kept after its job. A
	// box or runner from before limits (#564) doesn't report them. LimitsError is why the runner
	// didn't take the limits set on its page.
	MaxTimeoutSec int          `json:"maxTimeoutSec,omitempty"`
	KeepSec       *int         `json:"keepSec,omitempty"`
	SpentAdjust   *SpentAdjust `json:"spentAdjust,omitempty"` // what the runner has; one from before it (#838) reports none
	LimitsError   string       `json:"limitsError,omitempty"`
	Budget        *CloudBudget `json:"budget"`
	ReportedAt    time.Time    `json:"reportedAt"`
	ReportedBy    string       `json:"reportedBy"`
}

// OverflowHost is an overflow host as its waker last answered box (docs/overflow.md): its own boxd
// is off nearly always, so this is all a page knows of it (#910). ID is the host's on the fleet
// controller. ReportedAt and ReportedBy are boxd's, as a CloudHost's.
type OverflowHost struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Asleep bool   `json:"asleep"`
	// Failed is why its last start failed, "" when it didn't.
	Failed string `json:"failed,omitempty"`
	// Size is the largest box that fits in what the machine has free, and NoRoom why not even the
	// smallest does. Both are "" when the waker couldn't read the machine, or the host is awake.
	Size       string    `json:"size,omitempty"`
	NoRoom     string    `json:"noRoom,omitempty"`
	CPUPct     float64   `json:"cpuPct,omitempty"`
	MemFree    int64     `json:"memFree,omitempty"`
	MemTotal   int64     `json:"memTotal,omitempty"`
	DiskFree   int64     `json:"diskFree,omitempty"`
	ReportedAt time.Time `json:"reportedAt"`
	ReportedBy string    `json:"reportedBy"`
}

// ControllerUsage is the fleet controller's requests today against its daily limit, as its
// GET /v1/usage answers (docs/controller-protocol.md).
type ControllerUsage struct {
	Day      string `json:"day"`
	Requests int    `json:"requests"`
	Limit    int    `json:"limit"`
}

// CloudUsageBody is POST /api/cloud/usage: one cloud or overflow host's report, the controller's
// usage, one cloud job, or several of them. boxd sets a host's ReportedAt and ReportedBy itself.
type CloudUsageBody struct {
	Host       *CloudHost       `json:"host,omitempty"`
	Overflow   *OverflowHost    `json:"overflow,omitempty"`
	Controller *ControllerUsage `json:"controller,omitempty"`
	// Job is a job that started (running) or ended (done or lost) on a cloud host. Its Machine is
	// CloudMachine and the host's name.
	Job *Job `json:"job,omitempty"`
}

// CloudMachine starts the Machine of a job that ran on a cloud host, before the host's name. No
// Machine in State.Machines has it.
const CloudMachine = "cloud/"

// OnCloud says whether the job is a cloud host's.
func (j Job) OnCloud() bool { return strings.HasPrefix(j.Machine, CloudMachine) }

// Priorities is the fleet's tier list as the controller answers it (controller.Priorities).
type Priorities struct {
	Hosts map[string]int `json:"hosts"`
	By    string         `json:"by,omitempty"`
	At    *time.Time     `json:"at,omitempty"`
}

// HostOff is who turned a host off and when (controller.HostOff).
type HostOff struct {
	By string     `json:"by,omitempty"`
	At *time.Time `json:"at,omitempty"`
}

// HostLimits is what the owner set on a host's page (#564), each limit nil until it is set. All but
// QueueWaitSec are a cloud host's.
type HostLimits struct {
	CapUSD        *float64 `json:"capUSD,omitempty"`
	MaxConcurrent *int     `json:"maxConcurrent,omitempty"`
	MaxTimeoutSec *int     `json:"maxTimeoutSec,omitempty"`
	KeepSec       *int     `json:"keepSec,omitempty"`
	// QueueWaitSec is how long a run waits in the fleet's queue before this host may take it.
	QueueWaitSec *int         `json:"queueWaitSec,omitempty"`
	SpentAdjust  *SpentAdjust `json:"spentAdjust,omitempty"`
	By           string       `json:"by,omitempty"`
	At           *time.Time   `json:"at,omitempty"`
}

// SpentAdjust corrects a cloud host's spend for one month (#838). The runner's figure is an estimate,
// and the owner can read the real one in the provider's own dashboard: USD is that less the estimate,
// so spend after the correction still adds to it. Another month's does nothing.
type SpentAdjust struct {
	Month string  `json:"month"` // YYYY-MM
	USD   float64 `json:"usd"`
}

// CloudSpend is what the fleet controller counts of a cloud host, for every laptop (#874): the page
// shows it in place of the last report's own figures.
type CloudSpend struct {
	Month string `json:"month"`
	// SpentUSD is what ended jobs cost, with the owner's correction, AdjustUSD. RunningUSD is what
	// the Running jobs have cost so far.
	SpentUSD      float64 `json:"spentUSD"`
	RunningUSD    float64 `json:"runningUSD"`
	AdjustUSD     float64 `json:"adjustUSD"`
	Running       int     `json:"running"`
	CapUSD        float64 `json:"capUSD"` // 0 is no cap
	MaxConcurrent int     `json:"maxConcurrent"`
}

// FleetState is EventFleet's data: State's copy of what the fleet controller keeps for every
// laptop, the tier list, which hosts are off, the cloud hosts' limits and the queue.
type FleetState struct {
	Priorities *Priorities           `json:"priorities,omitempty"`
	HostsOff   map[string]HostOff    `json:"hostsOff,omitempty"`
	HostLimits map[string]HostLimits `json:"hostLimits,omitempty"`
	FleetQueue []Ticket              `json:"fleetQueue,omitempty"`
	CloudSpend map[string]CloudSpend `json:"cloudSpend,omitempty"`
}

// CloudPauseBody is POST /api/cloud/pause. The reply is the CloudState.
type CloudPauseBody struct {
	Paused bool `json:"paused"`
}

// CloudState is EventCloud's data and POST /api/cloud/pause's reply: what State has of box's
// reports, and the pause.
type CloudState struct {
	Cloud       []CloudHost      `json:"cloud"`
	Overflow    []OverflowHost   `json:"overflow,omitempty"`
	CloudPaused bool             `json:"cloudPaused"`
	Controller  *ControllerUsage `json:"controller,omitempty"`
}

// MaxCloudHosts is how many cloud hosts, and how many overflow hosts, boxd keeps reports of; a report
// of one more is refused.
const MaxCloudHosts = 32

func validHostID(id string) bool {
	return len(id) <= 40 && strings.Trim(id, "abcdefghijklmnopqrstuvwxyz0123456789-") == ""
}

// Validate checks a usage report before boxd keeps it.
func (b CloudUsageBody) Validate() error {
	if b.Host == nil && b.Overflow == nil && b.Controller == nil && b.Job == nil {
		return errors.New("the body has a host, an overflow host, a controller or a job")
	}
	if h := b.Overflow; h != nil {
		switch {
		case h.Name == "" || utf8.RuneCountInString(h.Name) > 64:
			return errors.New("overflow.name is 1 to 64 characters")
		case !validHostID(h.ID) || h.ID == "":
			return errors.New("overflow.id is 1 to 40 of a-z, 0-9 and -")
		case utf8.RuneCountInString(h.Failed) > 500 || utf8.RuneCountInString(h.NoRoom) > 500 || len(h.Size) > 16:
			return errors.New("overflow.failed and overflow.noRoom are at most 500 characters, and overflow.size 16")
		case h.MemFree < 0 || h.MemTotal < 0 || h.DiskFree < 0 || !(h.CPUPct >= 0 && h.CPUPct <= 100):
			return errors.New("overflow's cpuPct is a percentage, and its memFree, memTotal and diskFree are bytes")
		}
	}
	if j := b.Job; j != nil {
		name, cloud := strings.CutPrefix(j.Machine, CloudMachine)
		switch {
		case !cloud || name == "" || utf8.RuneCountInString(name) > 64:
			return errors.New("job.machine is " + CloudMachine + " and the host's name")
		case j.Box == "" || j.ID == "" || j.StartedAt.IsZero() || j.Key != JobKey(j.Box, j.ID, j.StartedAt):
			return errors.New("job.key is its box, id and startedAt")
		case j.State != JobRunning && j.State != JobDone && j.State != JobLost:
			return errors.New("job.state is running, done or lost")
		case (j.State == JobRunning) != (j.EndedAt == nil):
			return errors.New("job.endedAt is set once it ended")
		}
	}
	if h := b.Host; h != nil {
		switch {
		case h.Name == "" || utf8.RuneCountInString(h.Name) > 64:
			return errors.New("host.name is 1 to 64 characters")
		case !validHostID(h.ID):
			return errors.New("host.id is at most 40 of a-z, 0-9 and -")
		case h.Kind == "" || utf8.RuneCountInString(h.Kind) > 32:
			return errors.New("host.kind is 1 to 32 characters")
		case h.Mode != "" && h.Mode != "function" && h.Mode != "sandbox":
			return errors.New("host.mode is function or sandbox")
		case h.Running < 0 || h.MaxConcurrent < 0 || h.Running > 1e6 || h.MaxConcurrent > 1e6:
			return errors.New("host.running and host.maxConcurrent are counts")
		case h.MaxTimeoutSec < 0 || h.KeepSec != nil && *h.KeepSec < 0:
			return errors.New("host.maxTimeoutSec and host.keepSec are seconds")
		case h.SpentAdjust != nil && (len(h.SpentAdjust.Month) > 16 || math.Abs(h.SpentAdjust.USD) > 1e9):
			return errors.New("host.spentAdjust is {month, usd}")
		case utf8.RuneCountInString(h.LimitsError) > 500:
			return errors.New("host.limitsError is at most 500 characters")
		}
		if g := h.Budget; g != nil {
			if utf8.RuneCountInString(g.Month) > 16 {
				return errors.New("host.budget.month is YYYY-MM")
			}
			for _, v := range []float64{g.SpentUSD, g.RunningUSD, g.CapUSD, g.CreditUSD} {
				if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1e9 {
					return errors.New("host.budget amounts are dollars, 0 or more")
				}
			}
			if math.IsNaN(g.WarnAt) || g.WarnAt < 0 || g.WarnAt > 1 {
				return errors.New("host.budget.warnAt is a share from 0 to 1")
			}
		}
	}
	if c := b.Controller; c != nil {
		if c.Requests < 0 || c.Limit < 0 || utf8.RuneCountInString(c.Day) > 16 {
			return errors.New("controller is {day, requests, limit}")
		}
	}
	return nil
}
