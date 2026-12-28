package main

import (
	"archive/tar"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

// Job states as box jobs reports them.
const (
	jobRunning  = "running"
	jobDone     = "done"
	jobDied     = "died"     // the wrapper is gone and left no exit code
	jobStarting = "starting" // the log exists but the wrapper hasn't published its PID yet
)

// JobInfo is one job in a box, from its files in /work/.box.
type JobInfo struct {
	Job      string    `json:"job"`
	Box      string    `json:"box"`
	Host     string    `json:"host,omitempty"`
	State    string    `json:"state"`
	Code     *int      `json:"exitCode,omitempty"` // when done
	Started  time.Time `json:"started"`
	LogBytes int64     `json:"logBytes"`
	ticket   string    // its place in the fleet's queue while it waits in a host's (dash.Job.Ticket)
}

// jobStateFn defines jobstate JOB, run in /work/.box: it prints the job's
// state and exit code ("-" unless done), with no newline. A log with no PID
// file for over a minute means the start failed.
const jobStateFn = `jobstate() {
  if [ -f "$1.exit" ]; then printf 'done %s' "$(<"$1.exit")"
  elif [ -f "$1.pid" ] && alive "$(<"$1.pid")" "$1"; then printf 'running -'
  elif [ -f "$1.pid" ] || [ -n "$(find "$1.log" -mmin +1 2>/dev/null)" ]; then printf 'died -'
  else printf 'starting -'
  fi
}
`

// jobsScript prints "JOB STATE CODE LOGBYTES" for every job in a box. A repo
// box can hold hundreds, so an ended one starts no process.
func jobsScript() string {
	return "# jobs\n" + aliveFn + jobStateFn + fmt.Sprintf(`cd %s/.box 2>/dev/null || exit 0
stat -c '%%s %%n' -- *.log 2>/dev/null | while read -r size l; do
  j=${l%%.log}
  printf '%%s ' "$j"
  jobstate "$j"
  echo " $size"
done
exit 0
`, workRoot)
}

// pageScript prints "STATE CODE LOGBYTES" and optional base64 metadata on
// the first line, then limit bytes of the log from offset.
func pageScript(job string, offset, limit int64) string {
	return "# page\n" + aliveFn + jobStateFn + fmt.Sprintf(`cd %s/.box 2>/dev/null || exit 3
test -f %[2]s.log || exit 3
printf '%%s %%s' "$(jobstate %[2]s)" "$(( $(wc -c < %[2]s.log) ))"
if [ -f %[2]s.meta ]; then
  printf '\t'
  timeout -k 1 1 head -c %[5]d %[2]s.meta 2>/dev/null | base64 -w0
fi
printf '\n'
tail -c +%[3]d %[2]s.log | head -c %[4]d
`, workRoot, job, offset+1, limit, dash.MaxJobMetaBytes)
}

// cancelScript stops a job's session and writes 130 to its .exit if the
// wrapper didn't (jobrun.CancelScript). It marks the job .cancelled: the agent
// asked, so its watcher stays quiet.
func cancelScript(job string) string { return jobrun.CancelScript(workRoot, job, exitDetached, "") }

// jobStart reads the start time from a job ID (box.YYYYMMDD-HHMMSS-xxxx, UTC).
func jobStart(job string) time.Time {
	_, id, _ := strings.Cut(job, ".")
	if len(id) < 15 {
		return time.Time{}
	}
	t, _ := time.Parse("20060102-150405", id[:15])
	return t
}

func parseJobs(box, out string) []JobInfo {
	var jobs []JobInfo
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) != 4 || !validJob.MatchString(f[0]) {
			continue
		}
		j := JobInfo{Job: f[0], Box: box, State: f[1], Started: jobStart(f[0])}
		if c, err := strconv.Atoi(f[2]); err == nil {
			j.Code = &c
		}
		j.LogBytes, _ = strconv.ParseInt(f[3], 10, 64)
		jobs = append(jobs, j)
	}
	return jobs
}

func (a *App) boxJobs(ctx context.Context, box string) ([]JobInfo, error) {
	out, err := a.incusOK(ctx, "exec", a.target(box), "--", "bash", "-c", jobsScript())
	if err != nil {
		return nil, err
	}
	return parseJobs(box, out), nil
}

// Jobs lists the jobs in one box, or in every running box when box is "",
// newest first. Boxes that aren't running are skipped with a warning.
func (a *App) Jobs(ctx context.Context, box string) ([]JobInfo, error) {
	if box != "" && !validBox.MatchString(box) {
		return nil, fmt.Errorf("bad box name %q", box)
	}
	insts, err := a.list(ctx)
	if err != nil {
		return nil, err
	}
	if box != "" {
		inst := find(insts, box)
		if inst == nil {
			return nil, fmt.Errorf("no box %s", box)
		}
		insts = []instance{*inst}
	}
	// Each box is a round trip to the host, so they are read together (#549).
	type read struct {
		jobs []JobInfo
		err  error
	}
	reads := make([]read, len(insts))
	var wg sync.WaitGroup
	for i, in := range insts {
		if in.Status == "Running" {
			wg.Go(func() { reads[i].jobs, reads[i].err = a.boxJobs(ctx, in.Name) })
		}
	}
	wg.Wait()
	var jobs []JobInfo
	for i, in := range insts {
		if in.Status != "Running" {
			a.warn(fmt.Sprintf("box: %s is %s; its jobs aren't listed", in.Name, in.Status))
			continue
		}
		if err := reads[i].err; err != nil {
			if box != "" {
				return nil, err
			}
			a.warn(fmt.Sprintf("box: listing jobs in %s: %v", in.Name, err))
			continue
		}
		jobs = append(jobs, reads[i].jobs...)
	}
	sort.SliceStable(jobs, func(i, j int) bool {
		_, x, _ := strings.Cut(jobs[i].Job, ".")
		_, y, _ := strings.Cut(jobs[j].Job, ".")
		return x > y
	})
	return jobs, nil
}

func (j JobInfo) stateText() string {
	if j.Code != nil {
		return fmt.Sprintf("%s (exit %d)", j.State, *j.Code)
	}
	return j.State
}

func printJobs(a *App, jobs []JobInfo) error {
	if len(jobs) == 0 {
		fmt.Fprintln(a.Out, "no jobs")
		return nil
	}
	w := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
	fleet := slices.ContainsFunc(jobs, func(j JobInfo) bool { return j.Host != "" })
	if fleet {
		fmt.Fprint(w, "HOST\t")
	}
	fmt.Fprintln(w, "JOB\tSTATE\tSTARTED\tLOG")
	for _, j := range jobs {
		if fleet {
			fmt.Fprintf(w, "%s\t", cmp.Or(j.Host, "-")) // the fleet's queue has given it none yet
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%dB\n", j.Job, j.stateText(), j.Started.Format(time.RFC3339), j.LogBytes)
	}
	return w.Flush()
}

// Page is a piece of a job's log.
type Page struct {
	JobInfo
	Source     *dash.SourceRevision `json:"source"`
	Offset     int64                `json:"offset"`
	NextOffset int64                `json:"nextOffset"`
	More       bool                 `json:"more"` // the log goes on past this page, or the job is still writing it
	Text       string               `json:"-"`
}

const (
	defaultPage = 32 << 10
	maxPage     = 1 << 20
)

// LogPage reads limit bytes of a job's log from offset, without waiting.
func (a *App) LogPage(ctx context.Context, job string, offset, limit int64) (Page, error) {
	if !validJob.MatchString(job) {
		return Page{}, fmt.Errorf("bad job id %q", job)
	}
	if offset < 0 || limit < 0 {
		return Page{}, errors.New("offset and limit can't be negative")
	}
	if offset > math.MaxInt64-maxPage {
		return Page{}, errors.New("offset is too large")
	}
	if limit == 0 {
		limit = defaultPage
	}
	limit = min(limit, maxPage)
	box, _, _ := strings.Cut(job, ".")
	res, err := a.incus(ctx, Cmd{Args: []string{"exec", a.target(box), "--", "bash", "-c", pageScript(job, offset, limit)}})
	if err != nil {
		return Page{}, err
	}
	if res.Code == 3 {
		return Page{}, fmt.Errorf("no job %s", job)
	}
	if res.Code != 0 {
		return Page{}, fmt.Errorf("reading job %s: %s", job, strings.TrimSpace(res.Stderr))
	}
	head, text, _ := strings.Cut(res.Stdout, "\n")
	head, meta, _ := strings.Cut(head, "\t")
	jobs := parseJobs(box, job+" "+head)
	if len(jobs) != 1 {
		return Page{}, fmt.Errorf("reading job %s: bad state %q", job, head)
	}
	p := Page{JobInfo: jobs[0], Source: decodeSource(meta), Offset: offset, Text: text}
	p.NextOffset = offset + int64(len(text))
	if len(text) != 0 {
		p.LogBytes = max(p.LogBytes, p.NextOffset) // the log grew while it was read
	}
	p.More = p.NextOffset < p.LogBytes || p.State == jobRunning || p.State == jobStarting
	return p, nil
}

// pageHead is the one-line summary of a log page.
func (p Page) pageHead() string {
	location := p.Box
	if p.Host != "" {
		location += " on " + p.Host
	}
	s := fmt.Sprintf("job %s on box %s: %s, log bytes %d-%d of %d", p.Job, location, p.stateText(), p.Offset, p.NextOffset, p.LogBytes)
	if p.More {
		s += fmt.Sprintf("; next offset %d", p.NextOffset)
	}
	return s
}

// cancelJob stops a running job. It reports the job's exit code: 130 when box
// stopped it, or the code it had already finished with.
func (a *App) cancelJob(ctx context.Context, id jobID) (cancelled bool, code int, err error) {
	job, box := id.ID, id.Box
	res, err := a.incus(ctx, Cmd{Args: []string{"exec", a.target(box), "--", "bash", "-c", cancelScript(id.Bare)}})
	if err != nil {
		return false, 0, err
	}
	switch res.Code {
	case 0:
	case 3:
		return false, 0, fmt.Errorf("no job %s", job)
	default:
		return false, 0, fmt.Errorf("cancel %s: %s", job, strings.TrimSpace(res.Stderr))
	}
	f := strings.Fields(res.Stdout)
	if len(f) != 2 || (f[0] != "cancelled" && f[0] != "finished") {
		return false, 0, fmt.Errorf("cancel %s: unexpected output %q", job, res.Stdout)
	}
	code, err = strconv.Atoi(f[1])
	if err != nil {
		return false, 0, fmt.Errorf("cancel %s: bad exit code %q", job, f[1])
	}
	if f[0] == "cancelled" {
		a.markIdle(ctx, box)
		a.markNotified(job, "cancel") // the agent cancelled it: no push of its end
	}
	return f[0] == "cancelled", code, nil
}

// wasCancelled says whether box cancel stopped the job (its .cancelled mark
// in the box). Any failure to look says no: a duplicate notice beats a lost one.
func (a *App) wasCancelled(ctx context.Context, job string) bool {
	box, _, _ := strings.Cut(job, ".")
	script := fmt.Sprintf("# cancelled\ntest -f %s/.box/%s.cancelled && echo yes\nexit 0\n", workRoot, job)
	res, err := a.incus(ctx, Cmd{Args: []string{"exec", a.target(box), "--", "bash", "-c", script}})
	return err == nil && strings.TrimSpace(res.Stdout) == "yes"
}

// checkoutScript prints the only checkout in a box, which a relative path in a
// box pull by box name starts from.
func checkoutScript() string {
	return fmt.Sprintf(`# checkout
set --
for d in %[1]s/*/; do [ -d "$d" ] && set -- "$@" "$(basename "$d")"; done
[ $# = 1 ] || { echo "box: $# checkouts in %[1]s; give an absolute path" >&2; exit 3; }
echo %[1]s/"$1"
`, workRoot)
}

// isWindowsPath says whether p looks like a Windows path (C:/..., C:\..., or
// \...), as when a Windows path is passed as a remote path or Git Bash rewrites
// a /... argument before box sees it (#197).
func isWindowsPath(p string) bool {
	if strings.HasPrefix(p, `\`) {
		return true
	}
	return len(p) >= 3 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) &&
		p[1] == ':' && (p[2] == '/' || p[2] == '\\')
}

// noFile says whether err is incus file pull finding no such file in the box.
func noFile(err error) bool {
	return err != nil && (err.Error() == "incus file: Error: file does not exist" || err.Error() == "incus file: Error: not found")
}

// readMark is the text of a file in box's /work/.box. incus file pull reads it
// from a running, frozen or stopped box alike.
func (a *App) readMark(ctx context.Context, box, name string) (text string, err error) {
	file := workRoot + "/.box/" + name
	err = a.retryLost(ctx, box, file, func() error {
		text, err = a.incusOK(ctx, "file", "pull", a.target(box)+file, "-")
		return err
	})
	if lostSession(err) {
		err = fmt.Errorf("%w; run box pull again", err)
	}
	return text, err
}

// jobRepo is the directory in /work that job ran in.
func (a *App) jobRepo(ctx context.Context, box, job string) (string, error) {
	repo, err := a.readMark(ctx, box, job+".repo")
	if noFile(err) {
		return "", fmt.Errorf("no job %s", job)
	}
	return strings.TrimSpace(repo), err
}

// checkFileOwner is an error when another job has /work/<repo> now (#197).
func (a *App) checkFileOwner(ctx context.Context, box, job, repo string) error {
	cur, err := a.readMark(ctx, box, repo+".checkout")
	if noFile(err) {
		return nil // older boxes have no .checkout file
	}
	if err != nil {
		return fmt.Errorf("read checkout owner for %s: %w", job, err)
	}
	if cur = strings.TrimSpace(cur); cur != "" && cur != job {
		return fmt.Errorf("checkout %s/%s is now job %s's, not job %s's; pull right after a job, or run with --fresh (fresh: true)", workRoot, repo, cur, job)
	}
	return nil
}

func inCheckout(cleaned, base string) bool {
	base = path.Clean(base)
	return cleaned == base || strings.HasPrefix(cleaned, base+"/")
}

// execCheckoutScript runs checkoutScript in box. down says the box isn't running.
func (a *App) execCheckoutScript(ctx context.Context, box string) (stdout string, down bool, err error) {
	res, err := a.incus(ctx, Cmd{Args: []string{"exec", a.target(box), "--", "bash", "-c", checkoutScript()}})
	if err != nil {
		return "", false, err
	}
	switch res.Code {
	case 0:
		return strings.TrimSpace(res.Stdout), false, nil
	case 3:
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = fmt.Sprintf("checkout lookup failed for %s", box)
		}
		return "", false, errors.New(msg)
	default:
		msg := strings.TrimSpace(res.Stderr)
		down := strings.Contains(msg, "Instance is not running") || strings.Contains(msg, "Instance is frozen")
		return "", down, fmt.Errorf("incus exec: %s", msg)
	}
}

func localPullName(name string) bool {
	if !filepath.IsLocal(name) || filepath.Base(name) != name {
		return false
	}
	return runtime.GOOS != "windows" || strings.TrimRight(name, " .") == name
}

// cooled says whether boxd stopped box for idling.
func (a *App) cooled(ctx context.Context, box string) bool {
	insts, err := a.list(ctx)
	in := find(insts, box)
	return err == nil && in != nil && in.Status == "Stopped" && in.Config[jobrun.ThrowawayStopKey] == jobrun.ThrowawayStopped
}

// pullTries is how many times a pull runs the incus command's file pull, for a remote box can't
// reach over HTTPS itself (incusRunner.host). That copies over an SFTP session, which ends with
// "connection lost" when it drops partway, and starts over (#309). pullTree goes on by itself.
const pullTries = 3

// lostSession says whether err is a pull whose connection dropped for good.
func lostSession(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "connection lost") || strings.Contains(err.Error(), keptDropping))
}

// retryLost runs pull, which copies remote from box, again when its session drops.
func (a *App) retryLost(ctx context.Context, box, remote string, pull func() error) error {
	for try := 1; ; try++ {
		err := pull()
		if err == nil || !strings.Contains(err.Error(), "connection lost") {
			return err
		}
		if try == pullTries || ctx.Err() != nil {
			tries := fmt.Sprintf("%d tries", try)
			if try == 1 {
				tries = "1 try"
			}
			return fmt.Errorf("%w (after %s)", err, tries)
		}
		a.warn(fmt.Sprintf("box: the copy of %s from %s dropped (%v); trying again (%d of %d)", remote, box, err, try+1, pullTries))
	}
}

// transfer copies remote on box into a new staging directory in local and returns it. When the
// session drops it tries again into another, new directory: removing the first may fail on
// Windows while something still holds a file in it, so that removal is only best effort.
func (a *App) transfer(ctx context.Context, box, remote, local string) (staging string, err error) {
	err = a.retryLost(ctx, box, remote, func() error {
		if staging, err = os.MkdirTemp(local, ".box-pull-"); err != nil {
			return err
		}
		res, err := a.incus(ctx, Cmd{Args: []string{"file", "pull", "-r", a.target(box) + remote, staging}, Progress: a.pullProgress(path.Base(remote))})
		if err == nil && res.Code == 0 {
			if s := strings.TrimSpace(res.Stderr); s != "" {
				a.warn(s)
			}
			return nil
		}
		if err == nil {
			err = fmt.Errorf("incus file: %s", strings.TrimSpace(res.Stderr))
		}
		if rerr := os.RemoveAll(staging); rerr != nil {
			a.warn(fmt.Sprintf("box: warning: couldn't remove %s: %v", staging, rerr))
		}
		return err
	})
	return staging, err
}

// pullBeat is how often a pull says how far it is.
const pullBeat = 10 * time.Second

// pullProgress says how far the pull of name is every pullBeat, and when its connection drops: on
// stderr, or as the progress of an MCP call.
func (a *App) pullProgress(name string) func(got, total int64, dropped error) {
	began := time.Now()
	told, toldDrop := began, time.Time{}
	return func(got, total int64, dropped error) {
		now := time.Now()
		switch {
		case dropped != nil && now.Sub(toldDrop) >= time.Second: // a folder's connections drop together
			toldDrop = now
		case dropped != nil || now.Sub(told) < pullBeat:
			return
		}
		told = now
		msg := pullText(name, got, total, now.Sub(began))
		if dropped != nil {
			msg += fmt.Sprintf("; the connection dropped (%v), going on from there", dropped)
		}
		fmt.Fprintln(a.Err, "box: "+msg)
		a.notify(jobNotice{Event: noticePulling, Message: msg})
	}
}

// pullText is how far a pull of name is after took: "pulling app.zip: 4.2 of 12.0 MB, 480 KB/s, 16s left".
func pullText(name string, got, total int64, took time.Duration) string {
	speed := float64(got) / max(took.Seconds(), 1)
	of := ""
	if total > 0 {
		of = fmt.Sprintf(" of %.1f", float64(total)/1e6)
	}
	text := fmt.Sprintf("pulling %s: %.1f%s MB, %.0f KB/s", name, float64(got)/1e6, of, speed/1e3)
	if total > got && speed > 0 {
		text += fmt.Sprintf(", %v left", time.Duration(float64(total-got)/speed*float64(time.Second)).Round(time.Second))
	}
	return text
}

// Pull copies a file or directory from a box into the local directory
// local, as local/<base name>. target is a qualified or bare job ID, or a box name. A relative
// remote path starts at the job's checkout (or the box's only checkout).
// Nothing is written outside local: the copy lands in a staging directory
// inside it, symlinks and special files are dropped, and an existing
// local/<base name> is never replaced.
func (a *App) Pull(ctx context.Context, target, remote, local string) (string, error) {
	if validBox.MatchString(target) {
		return a.pull(ctx, target, "", remote, local)
	}
	if !validJob.MatchString(target) && !strings.ContainsRune(target, '~') {
		return "", fmt.Errorf("bad job id or box name %q", target)
	}
	lookup, err := a.lookupJob(target)
	if err != nil {
		return "", err
	}
	if lookup.ticket {
		return "", a.ticketEnd(ctx, lookup.id.ID)
	}
	if lookup.cloud != nil {
		return lookup.cloud.pullToDir(ctx, lookup.id.Bare, remote, local)
	}
	return lookup.app.pull(ctx, lookup.id.Box, lookup.id.Bare, remote, local)
}

// pull copies remote from box, or for a job whose box can't give it (deleted, reused, or its
// checkout replaced by a later job), from the copy boxd kept of the job's keep paths (#258).
func (a *App) pull(ctx context.Context, box, job, remote, local string) (string, error) {
	dest, err := a.pullBox(ctx, box, job, remote, local)
	if err == nil || job == "" || remote == "" || local == "" {
		return dest, err
	}
	return a.pullKept(ctx, job, remote, local, err)
}

func (a *App) pullBox(ctx context.Context, box, job, remote, local string) (string, error) {
	if remote == "" || strings.ContainsAny(remote, "\x00\n") {
		return "", errors.New("give a remote path")
	}
	if isWindowsPath(remote) {
		return "", fmt.Errorf("remote path %q is a Windows path, not a path in the Linux box (in Git Bash, pass a relative path or set MSYS_NO_PATHCONV=1 for /... paths)", remote)
	}
	if local == "" {
		return "", errors.New("give a local directory")
	}
	// A job's box the queue took for room says so, not Incus's "Instance not found" (#143).
	gone := func(err error) error {
		if job != "" && isGone(err) {
			if by := a.evictedFor(ctx, job); by != "" {
				return errors.New(evictedText(box, by))
			}
		}
		return err
	}
	var checkedRepo string
	if !path.IsAbs(remote) && job != "" {
		repo, err := a.jobRepo(ctx, box, job)
		if err == nil && (repo == "" || strings.ContainsAny(repo, "/\x00\n") || repo == "." || repo == "..") {
			err = fmt.Errorf("job %s names no checkout; give an absolute path", job)
		}
		if err == nil {
			err = a.checkFileOwner(ctx, box, job, repo)
		}
		if err != nil {
			return "", gone(err)
		}
		base := workRoot + "/" + repo
		remote = path.Join(base, remote)
		if inCheckout(remote, base) && validBox.MatchString(repo) {
			checkedRepo = repo
		}
	} else if !path.IsAbs(remote) {
		base, down, err := a.execCheckoutScript(ctx, box)
		if err != nil && down && a.cooled(ctx, box) {
			// Without a job there is no .repo to read: start the box boxd
			// stopped for idling (it stops it again once idle) and look again.
			// The pull holds no setup reservation, so boxd can stop the box
			// again between the start and the lookup: try up to three times.
			for try := 0; try < 3; try++ {
				if err = a.startIfStopped(ctx, box); err != nil {
					break
				}
				if base, down, err = a.execCheckoutScript(ctx, box); err == nil || !down {
					break
				}
			}
		}
		if err != nil {
			return "", err
		}
		remote = path.Join(base, remote)
	} else if job != "" {
		cleaned := path.Clean(remote)
		if rest, ok := strings.CutPrefix(cleaned, workRoot+"/"); ok {
			repo, _, _ := strings.Cut(rest, "/")
			if validBox.MatchString(repo) {
				own, err := a.jobRepo(ctx, box, job)
				if err == nil && own == repo {
					checkedRepo = repo
					err = a.checkFileOwner(ctx, box, job, repo)
				}
				if err != nil {
					return "", gone(err)
				}
			}
		}
	}
	remote = path.Clean(remote)
	name := path.Base(remote)
	if name == "/" || name == "." || name == ".." {
		return "", fmt.Errorf("can't pull %s", remote)
	}
	if !localPullName(name) {
		return "", fmt.Errorf("can't use %q as a local file name", name)
	}

	local, err := filepath.Abs(local)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(local, 0o755); err != nil {
		return "", err
	}
	dest := filepath.Join(local, name)
	if _, err := os.Lstat(dest); err == nil {
		return "", fmt.Errorf("%s already exists; remove it or pull into another directory", dest)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	staging, err := a.transfer(ctx, box, remote, local)
	if err != nil {
		if job != "" && isGone(err) {
			if by := a.evictedFor(ctx, job); by != "" {
				return "", errors.New(evictedText(box, by))
			}
		}
		if lostSession(err) {
			return "", fmt.Errorf("pull %s from %s: %w; run box pull again, or rerun the job with gzip -9 on the file in its command and pull the .gz", remote, box, err)
		}
		return "", fmt.Errorf("pull %s from %s: %w", remote, box, err)
	}
	defer os.RemoveAll(staging)
	// Recheck checkout ownership after transferring into staging and before
	// publishing to dest: another job could have replaced /work/<repo> while
	// incus file pull was reading it (#197).
	if checkedRepo != "" {
		if err := a.checkFileOwner(ctx, box, job, checkedRepo); err != nil {
			return "", gone(err)
		}
	}
	return a.publishPull(staging, remote, name, local, dest)
}

// publishPull moves the one entry in staging, remote's copy named name, to dest in local, dropping
// links and special files.
func (a *App) publishPull(staging, remote, name, local, dest string) (string, error) {
	entries, err := os.ReadDir(staging)
	if err != nil {
		return "", err
	}
	if len(entries) != 1 {
		return "", fmt.Errorf("pull of %s left %d entries, want 1", remote, len(entries))
	}
	if entries[0].Name() != name || (!entries[0].Type().IsRegular() && !entries[0].IsDir()) {
		return "", fmt.Errorf("pull of %s did not produce a regular file or directory named %q", remote, name)
	}
	got := filepath.Join(staging, entries[0].Name())
	var dropped []string
	err = filepath.WalkDir(got, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() || d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(staging, p)
		dropped = append(dropped, filepath.ToSlash(rel))
		return os.Remove(p)
	})
	if err != nil {
		return "", err
	}
	if len(dropped) > 0 {
		a.warn("box: warning: dropped links and special files: " + strings.Join(dropped, " "))
	}
	// Reserve a directory name before copying it. CopyFS alone would merge
	// into an existing directory. For files it already uses exclusive creation.
	if !entries[0].IsDir() {
		err = os.CopyFS(local, os.DirFS(staging))
	} else if err = os.Mkdir(dest, 0o755); err == nil {
		err = os.CopyFS(dest, os.DirFS(got))
		if err != nil {
			err = errors.Join(err, os.RemoveAll(dest))
		}
	}
	if err != nil {
		return "", err
	}
	return dest, nil
}

// pullKept gets remote from the copies boxd holds of the job's files: its keep paths (#258), then
// what the job wrote. It answers boxErr, the box's own failure, when neither holds it.
func (a *App) pullKept(ctx context.Context, job, remote, local string, boxErr error) (string, error) {
	rel := path.Clean(remote)
	name := path.Base(rel)
	if a.Project != mode.Project || a.boxdDisabled || isWindowsPath(remote) || strings.ContainsAny(remote, "\x00\n") || rel == "/" || rel == "." || strings.HasPrefix(rel, "../") || rel == ".." || !localPullName(name) {
		return "", boxErr
	}
	j, found, err := a.queuedJob(ctx, job)
	if err != nil || !found || j.Key == "" || (j.State != dash.JobDone && j.State != dash.JobLost) {
		return "", boxErr
	}
	local, err = filepath.Abs(local)
	if err != nil {
		return "", boxErr
	}
	dest := filepath.Join(local, name)
	if _, err := os.Lstat(dest); err == nil {
		// boxErr would read as the files being gone, when boxd may still hold them.
		return "", fmt.Errorf("%s already exists; remove it or pull into another directory", dest)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", boxErr
	}
	got, keptErr := a.pullArchive(ctx, j.Key, "kept", rel, name, local, dest, boxErr)
	if keptErr == nil {
		return got, nil
	}
	got, err = a.pullArchive(ctx, j.Key, "saved", rel, name, local, dest, boxErr)
	if errors.Is(err, errNoArchive) {
		err = keptErr // a run too big to save, or a boxd from before it saved them
	}
	if errors.Is(err, errNoArchive) && lostSession(boxErr) {
		return "", boxErr // the box may still have it, and boxErr says to pull again
	}
	if errors.Is(err, errNoArchive) {
		return "", fmt.Errorf("%w; boxd has no kept copy of this job's files (they were too big, the job was cancelled, or the copy expired or failed); rerun the job to get them", boxErr)
	}
	return got, err
}

// errNoArchive is a job boxd holds no archive of that kind for.
var errNoArchive = errors.New("boxd holds no such copy")

// pullArchive gets rel from one of the job's archives in boxd, "kept" or "saved".
func (a *App) pullArchive(ctx context.Context, key, kind, rel, name, local, dest string, boxErr error) (string, error) {
	resp, err := a.boxdStream(ctx, "/api/jobs/"+url.PathEscape(key)+"/"+kind)
	if err != nil {
		return "", boxErr
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", errNoArchive
	}
	if resp.StatusCode != http.StatusOK {
		return "", boxErr
	}
	return a.unpackKept(resp, "boxd", kind, rel, name, local, dest, boxErr)
}

// unpackKept writes rel to dest from the archive in resp, who's copy of the job's files.
func (a *App) unpackKept(resp *http.Response, who, kind, rel, name, local, dest string, boxErr error) (string, error) {
	if err := os.MkdirAll(local, 0o755); err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(local, ".box-pull-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	kept, matched, err := a.extractKept(io.LimitReader(resp.Body, max(jobrun.KeptFilesMax, jobrun.SavedFilesMax)+1), rel, staging)
	if err != nil {
		return "", fmt.Errorf("%w; reading the copy %s kept of the job's files: %v", boxErr, who, err)
	}
	if !matched && kind == "saved" {
		return "", fmt.Errorf("%w; boxd's copy has nothing at %s (it leaves out node_modules, .git and tracked files the job didn't change)", boxErr, rel)
	}
	if !matched {
		return "", fmt.Errorf("%w; the copy %s kept of this job's files holds only %s", boxErr, who, strings.Join(kept, ", "))
	}
	got, err := a.publishPull(staging, rel, name, local, dest)
	if err != nil {
		return "", err
	}
	until := ""
	if t, err := time.Parse(time.RFC3339, resp.Header.Get(dash.KeptUntilHeader)); err == nil {
		until = ", kept until " + t.UTC().Format("2006-01-02 15:04 UTC")
	}
	if kind == "saved" {
		until += " (what the job wrote and what git doesn't track, without node_modules and .git)"
	}
	a.warn(fmt.Sprintf("box: %s came from the copy %s kept of the job's files%s, since the box can't give it (%s)", rel, who, until, firstLine(boxErr.Error())))
	return got, nil
}

// extractKept is extractTar for a gzipped archive boxd holds.
func (a *App) extractKept(r io.Reader, rel, staging string) (top []string, matched bool, err error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, false, err
	}
	return a.extractTar(gz, rel, staging, false)
}

// extractTar writes the entries of the tar r that are rel, or inside it, into staging, under rel's
// base name. An archive of what a job wrote has absolute names, the checkout's first, which a
// relative rel starts from. An archive of rel alone, a cloud runner's answer to a pull, starts with
// rel, by its base name or, from a Modal runner deployed before #801, by its whole path. It returns
// the archive's top-level names and whether any entry matched. Entries other than files and folders
// are dropped with a warning, so staging holds no link to write through.
func (a *App) extractTar(r io.Reader, rel, staging string, alone bool) (top []string, matched bool, err error) {
	tr := tar.NewReader(r)
	parent := path.Dir(rel)
	var dropped []string
	for first := true; ; first = false {
		h, err := tr.Next()
		if err == io.EOF {
			if len(dropped) > 0 {
				a.warn("box: warning: dropped links and special files: " + strings.Join(dropped, " "))
			}
			return top, matched, nil
		}
		if err != nil {
			return top, matched, err
		}
		name := path.Clean(h.Name)
		if first && path.IsAbs(name) && !path.IsAbs(rel) {
			rel = path.Join(name, rel)
			parent = path.Dir(rel)
		}
		if first && alone && name == path.Base(rel) {
			rel, parent = name, "."
		}
		if first, _, _ := strings.Cut(name, "/"); !slices.Contains(top, first) {
			top = append(top, first)
		}
		if name != rel && !strings.HasPrefix(name, rel+"/") {
			continue
		}
		out := name
		if parent != "." {
			out = strings.TrimPrefix(name, strings.TrimSuffix(parent, "/")+"/")
		}
		for part := range strings.SplitSeq(out, "/") {
			if !localPullName(part) {
				return top, matched, fmt.Errorf("can't use %q as a local file name", h.Name)
			}
		}
		target := filepath.Join(staging, filepath.FromSlash(out))
		switch h.Typeflag {
		case tar.TypeDir:
			err = os.MkdirAll(target, 0o755)
		case tar.TypeReg:
			if err = os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				break
			}
			var f *os.File
			// Overlapping keep paths store a file twice: the later copy wins. Staging is new and
			// holds no links, so truncating follows nothing.
			if f, err = os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, h.FileInfo().Mode().Perm()|0o600); err != nil {
				break
			}
			_, err = io.Copy(f, tr)
			err = errors.Join(err, f.Close())
		default:
			dropped = append(dropped, out)
			continue
		}
		if err != nil {
			return top, matched, err
		}
		matched = true
	}
}
