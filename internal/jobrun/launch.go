package jobrun

import (
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/mode"
)

// LimitRefusal matches Incus refusing a launch over a project cap
// (limits.memory and the like, or limits.instances).
var LimitRefusal = regexp.MustCompile(`(?i)(?:^|: )reached maximum (?:aggregate value "[^"]+" for "limits\.([^"]+)"|number of instances(?: of type "([^"]+)")?) in project "`)

// IsDisallowedMetadata reports whether err is the Incus 7.6 (2026-11-24) btrfs
// launch failure where a concurrent config write while EnsureImage unpacks an
// image creates containers/<project>_<inst> as a plain directory before `btrfs
// subvolume snapshot`, nesting the snapshot inside it so GHSA-5pgx-q9xx-j3qv's
// stripInstanceMetadata rejects the launch and leaves that empty directory
// behind. Because that name stays poisoned on disk, only a retry under a fresh
// instance name can recover (used by cmd/box's launchThrowaway; boxd binds the
// box name in the queue and drops a failed start).
func IsDisallowedMetadata(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Instance metadata contained disallowed entries")
}

// EndedKeep is how long a throwaway box and its log outlive a job that
// ended, so box pull and the full log still work after the result was pushed.
// The host sets the expiry from the recorded job end.
const EndedKeep = 30 * time.Minute

// OverflowKeep is how long an overflow host keeps a box after its last job
// ended, a throwaway and a repo box alike. An always-on host keeps a throwaway
// EndedKeep and a repo box two hours, so the next run finds its checkout and
// caches. An overflow host's runtime shuts down once its boxes are gone, so
// every minute a finished box stays is a minute the owner's machine holds the
// whole runtime's memory for nothing. Five minutes leaves time to pull a run's
// files and to start the next run of a batch on the same box.
const OverflowKeep = 5 * time.Minute

// PullGrace is how long after its job ends a kept throwaway is safe from a launch or a queued
// job that needs its room. An agent pulls its artifacts as soon as the result arrives, and the
// queue took boxes within the minute, before the pull or its retry (#309). An idle repo box can
// be taken first; a job that needs this box's room waits this much longer at most. A box whose
// job's files boxd has saved, or whose job was cancelled, has no grace (FilesSaved).
const PullGrace = 3 * time.Minute

// JustEnded says whether a kept throwaway's job ended less than PullGrace ago: its expiry, set
// EndedKeep after the end, is further off than EndedKeep-PullGrace. A later expiry (a job's
// 24 hours, a launch's 2) isn't a kept box's, so it doesn't count.
func JustEnded(config map[string]string, now time.Time) bool {
	exp, err := time.Parse(time.RFC3339, config[ExpiresKey])
	return err == nil && !FilesSaved(config) && exp.After(now.Add(EndedKeep-PullGrace)) && !exp.After(now.Add(EndedKeep+time.Minute))
}

// FilesSaved says whether the box can go: boxd holds a copy of what its last job wrote
// (SaveScript), or that job was cancelled, which saves nothing. The next job's setup makes an
// earlier job's mark stale.
func FilesSaved(config map[string]string) bool {
	job, _ := SetupOwner(config)
	return job != "" && config[SavedKey] == job
}

// Instance keys a box is launched with (cmd/box reads them too).
const (
	ExpiresKey      = "user.expires"
	ProtectedExpiry = mode.ProtectedExpiry
	SetupKey        = "user.box.setup"
	SetupTTL        = 10 * time.Minute
	// SavedKey names the job whose files boxd has copied off the box, or that was cancelled and
	// left none to copy (FilesSaved).
	SavedKey          = "user.box.saved"
	ThrowawayKey      = "user.box.throwaway"
	ThrowawayRepoKey  = "user.box.repo-key"
	ThrowawayOwnerKey = "user.box.pool-job"
	ThrowawayClaimKey = "user.box.claim-until"
	ThrowawayClaimTTL = SetupTTL
	// RepoOriginKey hashes a repo box's credential-free origin URL so two repos
	// that share a short name (e.g. alice/utils and bob/utils) never share a
	// repo box or checkout (#380). Kept separate from ThrowawayRepoKey, which
	// marks pooled throwaways.
	RepoOriginKey = "user.box.origin"
	// ThrowawayStopKey holds an instance-bound stop reservation until the
	// stop is confirmed, then ThrowawayStopped identifies the kept disk.
	ThrowawayStopKey = "user.box.idle-stop"
	ThrowawayStopped = "stopped"
	// The reaper's reservation while it deletes a box. A v0.2.0 box CLI
	// also writes it, to evict a kept box itself while boxd is down.
	DirectEvictKey = "user.box.direct-evict-until"
	EvictTTL       = 30 * time.Second
	// PortKey is the one port in the box that boxd publishes to the tailnet
	// (docs/ports.md); an agent or `box expose` sets it.
	PortKey = "user.box.port"
	// ServiceKey marks a service box ("true"): boxd starts it when it is
	// stopped while boxes may run and is exempt from expiry (docs/services.md).
	ServiceKey = "user.box.service"
)

// IsService reports whether the box is marked to run a long-lived service.
func IsService(config map[string]string) bool { return config[ServiceKey] == "true" }

// RepoLease is how long a run on a repo box reserves its setup at a time
// (#371). The run renews it about every LeaseRenew while it sets up and never
// starts its job once it has run out, so an idle repo box can stop soon after
// its last job instead of waiting out SetupTTL.
//
// LeaseMargin is how much of the lease box run wants left before it starts
// the job: it judges the lease by the laptop's clock, the PC's reaper by its
// own, so this allows for some skew between them.
const (
	RepoLease   = 3 * time.Minute
	LeaseRenew  = time.Minute
	LeaseMargin = 30 * time.Second
)

func SetupValue(job string, now time.Time) string {
	return SetupUntil(job, now.Add(SetupTTL))
}

func SetupUntil(job string, until time.Time) string {
	return job + " " + until.UTC().Format(time.RFC3339Nano)
}

// Lease is the setup value for job renewing its lease at now, and when it
// ends: the later of the reservation already in cfg and now plus RepoLease.
// Keeping the later one means a run never cuts short another run's
// reservation, which may still be uploading: the key holds only the newest.
func Lease(cfg map[string]string, job string, now time.Time) (string, time.Time) {
	until := now.Round(0).Add(RepoLease)
	if _, have := SetupOwner(cfg); have.After(until) {
		until = have
	}
	return SetupUntil(job, until), until
}

func SetupOwner(cfg map[string]string) (string, time.Time) {
	job, stamp, _ := strings.Cut(cfg[SetupKey], " ")
	until, _ := time.Parse(time.RFC3339Nano, stamp)
	return job, until
}

func DeleteReserved(cfg map[string]string, now time.Time) bool {
	until, _ := time.Parse(time.RFC3339Nano, cfg[DirectEvictKey])
	return until.After(now)
}

// ThrowawayClaimed reports whether a client or an idle stop reserved the box.
func ThrowawayClaimed(cfg map[string]string, now time.Time) bool {
	until, _ := time.Parse(time.RFC3339, cfg[ThrowawayClaimKey])
	return until.After(now) || DeleteReserved(cfg, now) || IdleStopReserved(cfg)
}

func IdleStopReserved(cfg map[string]string) bool {
	return cfg[ThrowawayStopKey] != "" && cfg[ThrowawayStopKey] != ThrowawayStopped
}

// LaunchFlags are the -c and -d flags of `incus launch` for a box of size sz
// that expires at expires, with extra flags after the size's. The size's memory and root disk are set here,
// once, with the size's CPUs, which the tray only puts back if they change; the
// priority is Shared's, which the tray raises in Full (each write it makes can
// race another writer's ETag). A GPU box also gets devices, as JSON (which is
// YAML) for launch's stdin: -d only overrides devices a profile already has.
func LaunchFlags(sz mode.Size, expires time.Time, throwaway bool, extra ...string) (flags []string, devices string) {
	expiry := expires.UTC().Format(time.RFC3339)
	for i := 1; i < len(extra); i++ {
		if extra[i-1] == "-c" && strings.HasPrefix(extra[i], SetupKey+"=") {
			expiry = ProtectedExpiry
			break
		}
	}
	flags = []string{"-c", ExpiresKey + "=" + expiry,
		"-c", mode.SizeKey + "=" + sz.Name,
		"-c", "limits.cpu=" + strconv.Itoa(sz.CPUs),
		"-c", "limits.cpu.priority=0", // Shared's, so the tray has nothing to write then
		"-c", "limits.memory=" + sz.Memory,
		"-d", "root,size=" + sz.Disk}
	if throwaway {
		flags = append(flags, "-c", ThrowawayKey+"=true")
	}
	flags = append(flags, extra...)
	if sz.GPU {
		flags = append(flags, "-c", mode.GPUKey+"=true")
		keys := make([]string, 0, len(mode.GPUEnv))
		for k := range mode.GPUEnv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			flags = append(flags, "-c", k+"="+mode.GPUEnv[k])
		}
		b, _ := json.Marshal(map[string]any{"devices": mode.GPUDevices})
		devices = string(b)
	}
	return flags, devices
}
