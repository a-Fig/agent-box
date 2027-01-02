package boxd

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
)

// The job files `box run` leaves in a box, /work/.box/<job>.{log,pid,exit,meta}
// where job is "<box>.<id>" (cmd/box/jobs.go). These scripts read them the same
// way box does; alive and jobstate follow cmd/box's, reading at most a few
// bytes of each file and checking .exit again once the wrapper is gone.
const jobDir = "/work/.box"

const jobStateFn = `jobstate() {
  local pid=
  if [ -f "$1.exit" ]; then echo "done $(head -c 16 "$1.exit")"; return; fi
  if [ -e "$1.pid" ] || [ -L "$1.pid" ]; then
    if ! pid=$(head -c 16 -- "$1.pid") || [[ ! $pid =~ ^[1-9][0-9]*$ ]]; then
      echo "unknown -"
      return
    fi
  fi
  if alive "$pid" "$1"; then echo "running -"
  elif [ -f "$1.exit" ]; then echo "done $(head -c 16 "$1.exit")"
  elif [ -f "$1.pid" ] || [ -n "$(find "$1.log" -mmin +1 2>/dev/null)" ]; then echo "died -"
  else echo "starting -"
  fi
}
`

// scanScript prints the box's counters (usageScript), then one line per job in the box:
//
//	J <job> <state> <exit|-> <exit mtime|0> <meta base64|-> <tail base64|-> <times|->
//
// Times is the wrapper's .times with commas for its spaces (jobrun.go).
//
// It looks at the newest maxScanJobs jobs only (job names sort by start).
// Jobs named in its arguments (ones boxd has already recorded as ended) get
// "-" for meta, tail and times, so a long-lived box costs little to scan. One of them
// with its .exit file is "done - 0" without reading anything: a done job's
// state can't change, and reading it cost five forks and three execs per
// ended job on every poll: with 200 ended jobs a scan took 1.6s, against 16ms
// without (measured on the PC, 2026-12-20). Without .exit (died or lost) it is
// still read, so a job boxd called lost that is in fact running stays visible.
var scanScript = "# boxd scan\n" + usageScript + jobrun.AliveFn + jobStateFn + fmt.Sprintf(`cd %s 2>/dev/null || exit 0
declare -A skip; for s in "$@"; do skip[$s]=1; done
logs=(*.log); [ -e "${logs[0]}" ] || exit 0
n=%d; first=$(( ${#logs[@]} > n ? ${#logs[@]} - n : 0 ))
for l in "${logs[@]:first}"; do
  [ -f "$l" ] || continue # a FIFO or a device would hang the reads
  j=${l%%.log}
  if [ -n "${skip[$j]}" ] && [ -f "$j.exit" ]; then echo "J $j done - 0 - - -"; continue; fi
  st=$(jobstate "$j")
  mt=0; [ -f "$j.exit" ] && mt=$(stat -c %%Y "$j.exit")
  meta=-; tail=-; times=
  if [ -z "${skip[$j]}" ]; then
    [ -f "$j.meta" ] && meta=$(head -c %d "$j.meta" | base64 -w0)
    tail=$(tail -c %d "$l" | base64 -w0); [ -n "$tail" ] || tail=-
    [ -n "$meta" ] || meta=-
    [ -f "$j.times" ] && read -r -n 100 times < "$j.times"
  fi
  times=${times// /,}; [[ $times =~ ^[0-9,]+$ ]] || times=-
  echo "J $j $st $mt $meta $tail $times"
done
exit 0
`, jobDir, maxScanJobs, dash.MaxJobMetaBytes, dash.TailBytes)

// maxScanJobs bounds a scan of a long-lived box.
const maxScanJobs = 200

var validJob = regexp.MustCompile(`^[a-z][a-z0-9-]*\.[0-9]{8}-[0-9]{6}-[0-9a-f]+$`)

// scanned is one job as a scan saw it.
type scanned struct {
	Job     string     // <box>.<id>
	State   string     // running, done, died, starting
	Exit    *int       // nil when skipped and done
	EndedAt *time.Time // the .exit file's mtime; nil when skipped and done
	Meta    *meta      // nil when skipped or missing
	Tail    string     // "" when skipped
	Times   []int64    // .times in ms: lock wait, checkout, command; nil when skipped or not there
	Skipped bool
}

// meta is /work/.box/<job>.meta as box writes it (cmd/box/meta.go).
type meta struct {
	V       int                  `json:"v"`
	Reason  string               `json:"reason"`
	Command string               `json:"command"`
	Repo    string               `json:"repo"`
	Branch  string               `json:"branch"`
	Commit  string               `json:"commit"`
	Source  *dash.SourceRevision `json:"source"`
	Agent   struct {
		Client   string `json:"client"`
		Session  string `json:"session"`
		Display  string `json:"display"`
		Host     string `json:"host"`
		Worktree string `json:"worktree"`
	} `json:"agent"`
	Size string `json:"size"`
	GPU  bool   `json:"gpu"`
	// Set by boxd for a job it started from the queue.
	QueuedAt  string `json:"queuedAt"`
	StartedAt string `json:"startedAt"`
	Ticket    string `json:"ticket"`
	// Setup is what whoever started the job measured before its wrapper ran.
	Setup *dash.RunSetup `json:"setup"`
}

func parseScan(out []byte, skipped map[string]bool) []scanned {
	var jobs []scanned
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Fields(l)
		if len(f) != 8 || f[0] != "J" || !validJob.MatchString(f[1]) {
			continue
		}
		s := scanned{Job: f[1], State: f[2], Skipped: skipped[f[1]]}
		if c, err := strconv.Atoi(f[3]); err == nil {
			s.Exit = &c
		}
		if mt, err := strconv.ParseInt(f[4], 10, 64); err == nil && mt > 0 {
			t := time.Unix(mt, 0).UTC()
			s.EndedAt = &t
		}
		if b, err := base64.StdEncoding.DecodeString(f[5]); err == nil && f[5] != "-" {
			var m meta
			if json.Unmarshal(b, &m) == nil {
				s.Meta = &m
			}
		}
		if b, err := base64.StdEncoding.DecodeString(f[6]); err == nil && f[6] != "-" {
			s.Tail = tailOf(b)
		}
		s.Times = parseTimes(f[7])
		jobs = append(jobs, s)
	}
	return jobs
}

func parseTimes(s string) []int64 {
	f := strings.Split(s, ",")
	if len(f) != 3 {
		return nil
	}
	ms := make([]int64, 3)
	for i := range f {
		n, err := strconv.ParseInt(f[i], 10, 64)
		if err != nil {
			return nil
		}
		ms[i] = n
	}
	return ms
}

// phases is where the job's time went, or nil when nothing measured it.
func (s scanned) phases() *dash.Phases {
	var p dash.Phases
	if s.Meta != nil && s.Meta.Setup != nil {
		p.Box, p.BoxMs, p.SendMs = s.Meta.Setup.Box, &s.Meta.Setup.BoxMs, &s.Meta.Setup.SyncMs
	}
	if s.Times != nil {
		p.LockMs, p.CheckoutMs, p.CommandMs = &s.Times[0], &s.Times[1], &s.Times[2]
	}
	if p == (dash.Phases{}) {
		return nil
	}
	return &p
}

// tailOf trims a log's last bytes to start at a line (when one starts in
// them) and at a whole UTF-8 character.
func tailOf(b []byte) string {
	if len(b) > dash.TailBytes {
		b = b[len(b)-dash.TailBytes:]
	}
	if len(b) >= dash.TailBytes {
		if i := strings.IndexByte(string(b), '\n'); i >= 0 && i < len(b)-1 {
			b = b[i+1:]
		}
	}
	for len(b) > 0 && !utf8.RuneStart(b[0]) {
		b = b[1:]
	}
	return strings.ToValidUTF8(string(b), "�")
}

// jobStart reads the start from a job name (box.YYYYMMDD-HHMMSS-xxxx, UTC).
func jobStart(job string) (box, id string, started time.Time) {
	box, id, _ = strings.Cut(job, ".")
	if len(id) >= 15 {
		started, _ = time.Parse("20060102-150405", id[:15])
	}
	return box, id, started
}

// cutUTF8 drops an incomplete character at the end of b, so a log chunk ends
// where the next one can start.
func cutUTF8(b []byte) []byte {
	for i := 1; i <= utf8.UTFMax && i <= len(b); i++ {
		if utf8.RuneStart(b[len(b)-i]) {
			if r, _ := utf8.DecodeRune(b[len(b)-i:]); r == utf8.RuneError && !utf8.FullRune(b[len(b)-i:]) {
				return b[:len(b)-i]
			}
			return b
		}
	}
	return b
}
