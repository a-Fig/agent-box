// Package jobrun is how a job starts in a box: the shell that checks a
// snapshot out in /work/<repo> and runs the command detached, logging to
// /work/.box/<job>.log and leaving its exit code in <job>.exit. box run uses
// it, and boxd uses it to start queued jobs (docs/queue.md), so a job looks
// the same whoever started it.
package jobrun

import (
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/a-Fig/agent-box/internal/digest"
)

// AliveFn defines alive PID JOB: whether PID is still JOB's wrapper and not
// a later process that got the same PID after a restart.
const AliveFn = `alive() { [ -n "$1" ] && kill -0 "$1" 2>/dev/null && { [ ! -r /proc/"$1"/cmdline ] || grep -aqF "$2" /proc/"$1"/cmdline; }; }
`

// JobPIDFn defines jobpid JOB, which waits for the detached wrapper to publish its actual PID.
const JobPIDFn = `jobpid() {
  local pid deadline=$((SECONDS + 15))
  pid=$(cat "$1.pid" 2>/dev/null)
  while [ -z "$pid" ] && [ ! -f "$1.exit" ] && [ "$SECONDS" -lt "$deadline" ]; do
    sleep 0.1
    pid=$(cat "$1.pid" 2>/dev/null)
  done
  printf '%s' "$pid"
}
`

// Payload is the shell code a job runs in its checkout: the exports, then the
// command, under coreutils timeout when there is one.
func Payload(env map[string]string, args []string, timeout time.Duration) string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "export %s=%s || exit 2\n", k, Shq(env[k]))
	}
	cmd := ShellCommand(args)
	if len(args) == 1 {
		// "go test ./... | tail" exits with go test's code, not tail's (#6).
		cmd = "set -o pipefail\n" + cmd
	}
	// Define wrappers for go test and vitest so a test run leaves its JSON
	// report beside the log for the failure digest (internal/digest). The
	// wrappers pass through any command shape they don't handle and live
	// only in this shell, so child scripts run the real tools. Always load
	// them rather than gating on dash.Classify, so commands like
	// `npm run test:unit` or `npm -w packages/a test` get a digest too.
	cmd = digest.Wrappers + cmd
	if timeout > 0 {
		secs := strconv.FormatFloat(timeout.Seconds(), 'f', -1, 64)
		// A hard timeout can kill the timeout process itself. Read its private
		// diagnostic to distinguish that from a payload that simply exits 137.
		cmd = fmt.Sprintf(`exec 3>&1 4>&2
diagnostic=$(/usr/bin/timeout --verbose -k 10s %ss /bin/bash -c %s 2>&1 1>&3) 2>/dev/null
status=$?
if [[ $status = 137 && $diagnostic == *" KILL "* ]]; then exit 124; fi
if [[ $status != 0 && $status != 124 && -n $diagnostic ]]; then echo "$diagnostic" >&2; fi
exit "$status"`, secs, Shq("exec 2>&4 3>&- 4>&-\n"+cmd))
	}
	b.WriteString(cmd)
	return b.String()
}

// StartScript checks the bundle out in /work/<repo> and starts the payload
// detached, logging to /work/.box/<job>.log and writing its exit code to
// <job>.exit. <job>.repo names the checkout, and <repo>.checkout records which
// job currently owns /work/<repo>, both for box pull.
// ref names the snapshot in the bundle (refs/agent-box/<ref>). Its parent is
// the worktree's HEAD, so the checkout moves HEAD to it and keeps the index and
// files: HEAD in the box is the worktree's HEAD with the uncommitted edits
// staged on it, so git checkout HEAD -- <file> gives HEAD's version (#313).
// The index stays the snapshot so the next job's checkout removes every file
// this one had, ignored ones included, and git ls-files and submodules see the
// snapshot. A snapshot with no parent (unborn or shallow) stays HEAD. Jobs on the
// same repo in the same box take turns (flock), since they share the
// checkout. A job that has to wait says so in its log, naming the job that
// holds the checkout and again whenever that changes, then says when it
// starts, so a wait doesn't read as a hung command with an empty log (#408).
// It polls the lock each second rather than blocking on it: flock isn't
// first come, first served either way, and a poll can see the owner change.
// The payload runs without the lock's FD, so a background child it
// leaves behind can't keep holding the lock.
//
// The payload reaches the wrapper as its first argument and is run with eval,
// never pasted in as script text. Pasted in, a command bash couldn't parse (an
// unbalanced quote or parenthesis, a here-document with no end) took the rest
// of the wrapper with it: the wrapper died before writing <job>.exit, and the
// job was reported as lost (#378). Now bash's error is in the log and the job
// ends with bash's status, 2 for a syntax error; lines before the one that
// doesn't parse have run, as in any script. No command text can change the
// wrapper. An argument is quoted once, as the pasted text was, so the payload
// takes the room in the start command that it did before: Windows caps a
// command line at 32,767 characters, and a second level of quoting would have
// turned each single quote in the command into 13 characters.
//
// Before the exit code it writes <job>.times: the milliseconds the job waited
// for the checkout, took to check it out, and ran the command, each measured
// in the box around that step (#255). The checkout's time includes waiting for
// a fresh box's network (waitNetwork).
//
// With user, the command runs as the box's ubuntu user rather than root, so a
// test that expects a permission error gets one instead of skipping itself
// (#317). See asUbuntu for how.
//
// keep is the run's paths in the checkout to keep after the box goes (#258): once the command
// ends, KeepScript tars them into <job>.files.tgz, which boxd copies off the box and keeps for
// keepFor.
//
// history is the repo's shared history (HistoryDir), or "" for none. A bundle may leave out
// commits the box said it has (#721): those the checkout lacks come from there. After a bundle
// of HistoryMin or more, the history gets the commits it brought.
func StartScript(root, job, ref, repo, payload, history string, user bool, keep []string, keepFor time.Duration) string {
	w := root
	f := w + "/.box/" + job
	before, guard, after, run, failed := "", "", "", `eval -- "$__box_payload"`, `echo "box: checkout failed" >&2`
	if user {
		before, guard, after, run, failed = asUbuntu(w, repo)
	}
	// set -- clears the arguments, so the payload sees none, as it always has.
	inner := fmt.Sprintf(`__box_payload=$1; set --
export `+digest.JobVar+`=%[2]s
echo "$$" > %[2]s.pid.tmp && mv %[2]s.pid.tmp %[2]s.pid || exit 1
exec 9>%[1]s/.box/%[3]s.lock
__box_t0=${EPOCHREALTIME//[!0-9]/}
__box_ahead=
until flock -n 9; do
  __box_owner=$(cat %[1]s/.box/%[3]s.checkout 2>/dev/null)
  if [ "$__box_owner" != "$__box_ahead" ]; then
    echo "box: waiting for ${__box_owner:-another job} to finish: runs on this repo's box take turns. Its timeout starts when the command does. new: true (box run --new) runs alongside on a throwaway box."
    __box_ahead=$__box_owner
  fi
  sleep 1
done
[ -n "$__box_ahead" ] && echo "box: the checkout is free; starting."
__box_t1=${EPOCHREALTIME//[!0-9]/}
echo %[5]s > %[1]s/.box/%[3]s.checkout.tmp && mv %[1]s/.box/%[3]s.checkout.tmp %[1]s/.box/%[3]s.checkout || exit 1
%[6]sif %[7]sgit init -q %[1]s/%[3]s && cd %[1]s/%[3]s &&
   %[13]sgit fetch -q %[2]s.bundle refs/agent-box/%[4]s &&
   git checkout -q --force --detach FETCH_HEAD && git clean -fdq &&
   { ! git rev-parse -q --verify FETCH_HEAD^ >/dev/null || git reset -q --soft FETCH_HEAD^; }; then
%[14]s%[8]s%[11]s  : > %[2]s.start; sleep 0.02
  __box_t2=${EPOCHREALTIME//[!0-9]/}
  (
    %[9]s
  ) 9>&-
  code=$?
  [ -n "$__box_t0" ] && echo "$(( (__box_t1 - __box_t0) / 1000 )) $(( (__box_t2 - __box_t1) / 1000 )) $(( (${EPOCHREALTIME//[!0-9]/} - __box_t2) / 1000 ))" > %[2]s.times
%[12]selse
  %[10]s
  code=1
fi
rm -f %[2]s.bundle
echo $code > %[2]s.exit.tmp && ln %[2]s.exit.tmp %[2]s.exit 2>/dev/null
rm -f %[2]s.exit.tmp
`, w, f, repo, ref, Shq(job), before, guard, after, run, failed,
		waitNetwork("/etc/resolv.conf", "/run/systemd/resolve/resolv.conf"), KeepScript(f, keep, keepFor)+SaveScript(w, f, saveDirs),
		historyFetch(f, history), historySave(f, history))
	// The log is created before the job starts, so a follow that begins at
	// once never sees "no job". The word after the script is its $0.
	return JobPIDFn + fmt.Sprintf("mkdir -p %[1]s/.box && : > %[3]s.log && echo %[4]s > %[3]s.repo && { setsid nohup bash -lc %[2]s bash %[5]s >> %[3]s.log 2>&1 < /dev/null & } && [ -n \"$(jobpid %[3]s)\" ]",
		w, Shq(inner), f, Shq(repo), Shq(payload))
}

// Shared history (#721). Boxes keep each repo's commits in a bare repo on the /cache volume, so
// box can send a new box only what is missing there. Like the rest of /cache it can be wiped at
// any time, and the next full bundle fills it again.

// HistoryMin is the bundle size from which box asks what the box has, and from which a job adds
// what the bundle brought to the shared history: under it, both cost about what they save.
var HistoryMin int64 = 1 << 20

// HistoryRoot holds the shared histories.
var HistoryRoot = "/cache/git"

// HistoryDir is the shared history of the repo whose origin has this key, "" without an origin.
func HistoryDir(originKey string) string {
	if originKey == "" {
		return ""
	}
	return HistoryRoot + "/" + originKey + ".git"
}

// historyFetch is the part of StartScript that gets, from the shared history h, the commits f's
// bundle builds on that the checkout lacks. A bundle's header lists them as "-<hash> <subject>"; in
// the C locale sed also gets past a subject that isn't UTF-8.
func historyFetch(f, h string) string {
	if h == "" {
		return ""
	}
	return fmt.Sprintf(`__box_need=$(LC_ALL=C sed -n '/^$/q;s/^-\([0-9a-f]*\).*/\1/p' %[1]s.bundle | while read -r c; do git cat-file -e "$c^{commit}" 2>/dev/null || echo "$c"; done) &&
   { [ -z "$__box_need" ] || git fetch -q --no-write-fetch-head %[2]s $__box_need; } &&
   `, f, h)
}

// historySave is the part of StartScript that adds the worktree's HEAD to the shared history h
// after a large bundle. Boxes may do this at once: git takes a lock, and the one that fails has
// only not saved. Nothing there is ever collected (gc.auto 0), so what box was told is there
// stays, though only the last branch pushed has a ref. The snapshot itself isn't saved, nor is a
// snapshot without history. A hook in the checkout doesn't run.
func historySave(f, h string) string {
	if h == "" {
		return ""
	}
	return fmt.Sprintf(`  if [ -d %[3]s ] && [ "$(stat -c %%s %[1]s.bundle)" -ge %[4]d ] && git rev-parse -q --verify FETCH_HEAD^ >/dev/null; then
    git --git-dir=%[2]s cat-file -e "$(git rev-parse HEAD)" 2>/dev/null ||
      { git init -q --bare %[2]s && git --git-dir=%[2]s config gc.auto 0 && git push -q -f --no-verify %[2]s HEAD:refs/heads/latest; } >/dev/null 2>&1
  fi
`, f, h, path.Dir(HistoryRoot), HistoryMin)
}

// Kept files (#258). KeptFor is how long boxd keeps a job's log and test reports after the job
// ends, and the longest a run may ask for its kept files. KeepDefault is how long those are kept
// when nobody says (Tyler, 2026-12-26, #855). KeptFilesMax caps one job's kept files, compressed.
const (
	KeptFor      = 7 * 24 * time.Hour
	KeepDefault  = 48 * time.Hour
	KeptFilesMax = 64 << 20
)

// KeepScript is the part of StartScript that tars a run's keep paths, relative to the checkout it
// runs in, into f.files.tgz once the command ends, and says in the log what it kept and until when.
// It runs as root, before the .exit, so the archive is whole when boxd sees the job end. boxd
// copies the archive within seconds of the end, so archives older than 10 minutes, earlier
// jobs', are deleted first: a repo box would otherwise collect them on its quota'd disk.
func KeepScript(f string, keep []string, keepFor time.Duration) string {
	if len(keep) == 0 {
		return ""
	}
	return fmt.Sprintf("  find %s -maxdepth 1 -name '*.files.tgz' -mmin +10 -delete 2>/dev/null\n", path.Dir(f)) +
		KeepTar(f, keep, `echo "box: kept $__box_kept: boxd copies them for box_pull by job ID until `+KeepUntil(keepFor)+`, after the box goes too"`)
}

// KeepUntil is shell that prints when files kept now for keepFor expire. A job queued by a box
// from before #855 has no keepFor, and boxd keeps its files for KeptFor.
func KeepUntil(keepFor time.Duration) string {
	if keepFor <= 0 {
		keepFor = KeptFor
	}
	return fmt.Sprintf(`$(date -u -d '+%d seconds' '+%%Y-%%m-%%d %%H:%%M UTC')`, int(keepFor/time.Second))
}

// KeepTar is the shell that tars keep into f.files.tgz and then runs the command kept, for which
// $__box_kept is what is in the archive and its size. A path with nothing at it is named and
// skipped. Over KeptFilesMax compressed, it keeps nothing.
func KeepTar(f string, keep []string, kept string) string {
	quoted := make([]string, len(keep))
	for i, p := range keep {
		quoted[i] = Shq(p)
	}
	return fmt.Sprintf(`  __box_have=()
  for __box_p in %[2]s; do
    if [ -e "$__box_p" ] || [ -L "$__box_p" ]; then __box_have+=("$__box_p"); else echo "box: nothing at $__box_p to keep"; fi
  done
  if [ ${#__box_have[@]} -gt 0 ]; then
    tar --hard-dereference -czf - -- "${__box_have[@]}" 2>/dev/null | head -c %[3]d > %[1]s.files.tgz.tmp
    __box_n=$(stat -c %%s %[1]s.files.tgz.tmp 2>/dev/null || echo 0)
    if [ "$__box_n" -gt %[4]d ]; then
      rm -f %[1]s.files.tgz.tmp
      echo "box: the files to keep come to over %[5]dMiB compressed, so none were kept"
    elif mv %[1]s.files.tgz.tmp %[1]s.files.tgz; then
      __box_kept="${__box_have[*]} ($(( (__box_n + 1023) / 1024 ))KiB)"
      %[6]s
    fi
  fi
`, f, strings.Join(quoted, " "), KeptFilesMax+1, KeptFilesMax, KeptFilesMax>>20, kept)
}

// Saved files: what every job wrote, copied off its box as it ends so the box can go at once.
// SavedFor is how long boxd keeps them; SavedFilesMax caps one job's, compressed.
const (
	SavedFor      = 24 * time.Hour
	SavedFilesMax = 64 << 20
)

// saveDirs are where jobs write outside /work. Of 725 pulls to 2026-12-22, 16% were from these.
var saveDirs = "/tmp /root /home/ubuntu"

// SaveScript is the part of StartScript that tars what the job wrote, in w or dirs, into
// f.saved.tgz once the command ends. The checkout's own path is the first entry, so box pull can
// resolve a relative path, and every name is absolute. A file counts by its ctime, since unpacking
// and cp -a set old mtimes; file times tick every few milliseconds, so StartScript waits one out
// after making f.start. Every file in the checkout that git doesn't track counts too, whatever its
// time: a build on a reused box leaves an up-to-date output alone. node_modules, .git, home
// directories' dotfiles and box's own files (but for the JSON reports beside the log) are left out.
//
// It is all or nothing and says nothing in the log: over SavedFilesMax, after 10 seconds, or when
// tar couldn't read a file or the disk is full, there is no archive, and the box is kept for box pull as before.
// tar's exit 1, a file that changed as it was read, still counts. Like KeepScript it
// deletes only archives boxd has had 10 minutes to copy.
func SaveScript(w, f, dirs string) string {
	return fmt.Sprintf(`  {
  find %[4]s -maxdepth 1 -name '*.saved.tgz' -mmin +10 -delete
  { printf '%%s\0' "$PWD"
    { git ls-files -oz -x node_modules | sed -z "s|^|$PWD/|"
    find %[1]s %[3]s \( -name node_modules -o -name .git -o -path '/root/.*' -o -path '/home/ubuntu/.*' \) -prune -o \
      -type f -cnewer %[2]s.start \( ! -path '%[4]s/*' -o -name '*.json' \) -print0
    } | sort -zu
  } | timeout 10 tar -P --no-recursion --hard-dereference --null -T - -I 'gzip -1' -cf - | head -c %[5]d > %[2]s.saved.tmp
  __box_s=("${PIPESTATUS[@]}")
  if [ "${__box_s[1]}" -le 1 ] && [ "${__box_s[2]}" = 0 ] && [ "$(stat -c %%s %[2]s.saved.tmp)" -le %[6]d ]; then mv %[2]s.saved.tmp %[2]s.saved.tgz; else rm -f %[2]s.saved.tmp; fi
  rm -f %[2]s.start
  } 2>/dev/null
`, w, f, dirs, path.Dir(f), SavedFilesMax+1, SavedFilesMax)
}

// waitNetwork is the part of StartScript that holds the command until the box knows its DNS server
// (#152). Incus calls a box running before systemd in it has an address, and a command that began
// with a download failed about half a second too early. systemd-resolved writes the server to
// uplink when the address arrives, so a box that is up already passes at once and nothing outside
// is asked. A box whose resolv is a plain file, not systemd-resolved's link, doesn't wait. Without a network the
// command starts anyway after 5 seconds: it may not need one.
func waitNetwork(resolv, uplink string) string {
	return fmt.Sprintf(`  __box_n=0
  while [ -L %[1]s ] && ! grep -qs '^nameserver' %[2]s; do
    if [ "$__box_n" -ge 50 ]; then echo "box: this box still has no network after 5s; starting anyway"; break; fi
    __box_n=$((__box_n + 1)); sleep 0.1
  done
`, resolv, uplink)
}

// UserCache is where runs as ubuntu keep their caches. Root made the shared
// ones in /cache (go-build/00 is root's, mode 755), so ubuntu can read them
// but not add to them, and a Go build would fail at once.
const UserCache = "/cache/ubuntu"

// UserCaches is a root script that makes ubuntu's caches and leaves their variables in the bash
// array __box_env.
var UserCaches = fmt.Sprintf(`  __box_env=()
  if [ -d /cache ]; then
    mkdir -p %[1]s/go-build %[1]s/go-mod %[1]s/npm %[1]s/gradle/init.d %[1]s/uv %[1]s/puppeteer %[1]s/ms-playwright /home/ubuntu/.cache
    cp -n /cache/gradle/init.d/agent-box-android.gradle %[1]s/gradle/init.d/ 2>/dev/null
    chown -h ubuntu:ubuntu %[1]s %[1]s/* /home/ubuntu/.cache
    for d in puppeteer ms-playwright; do
      [ -e /home/ubuntu/.cache/$d ] || ln -s %[1]s/$d /home/ubuntu/.cache/$d 2>/dev/null
    done
    [ -d /cache/robolectric-m2 ] && find /cache/robolectric-m2 -type d ! -perm -0777 -exec chmod a+rwx {} +
    __box_env=(GOCACHE=%[1]s/go-build GOMODCACHE=%[1]s/go-mod npm_config_cache=%[1]s/npm GRADLE_USER_HOME=%[1]s/gradle UV_CACHE_DIR=%[1]s/uv PUPPETEER_CACHE_DIR=%[1]s/puppeteer PLAYWRIGHT_BROWSERS_PATH=%[1]s/ms-playwright)
  fi
`, UserCache)

// asUbuntu is the part of StartScript that runs the command as the box's
// ubuntu user (#317), which the cloud image makes: uid 1000, in the docker
// group, with sudo that needs no password. Root still holds the lock, writes
// the pid, exit and times files, and checks the snapshot out, so cancel,
// follow and the reaper work as they do for a root run. Only the command
// drops to ubuntu.
//
// before lets every git in the box use a checkout another user owns:
// safe.directory in /etc/gitconfig, so root's git can check a snapshot out
// into ubuntu's checkout, and so can a root run after this one, from any
// version of box or boxd, and the root command's own git. Without it git
// refuses the repo as "dubious ownership". The setting stays in the box, so
// a root run's script is the one it always was, though the box isn't: from
// then on no git there checks who owns a repo, and root's git runs hooks
// ubuntu wrote. Neither matters while ubuntu has sudo with no password. guard ends the run when the
// box has no ubuntu user, and failed says so instead of "checkout failed".
// after, once the checkout is made, gives ubuntu every file in it that it
// doesn't own: the checkout's own files, and anything a root run or a
// container left behind. It also opens
// /work/.box to ubuntu, sticky, so the digest wrappers can write their reports
// beside the log, and makes ubuntu's caches. Robolectric's jars are the
// exception: the Gradle init script fixes their folder at
// /cache/robolectric-m2, so after opens its folders to everyone instead. run
// starts the command with ubuntu's groups and home, and with those caches.
//
// boxd's Go cache trimmer (#356) covers /cache/go-build only, not
// /cache/ubuntu/go-build. While running as ubuntu is opt-in that is left to
// Go's own trim (entries unused for 5 days); making it the default means
// handing /cache to ubuntu instead, and one shared cache again.
func asUbuntu(w, repo string) (before, guard, after, run, failed string) {
	before = `if id -u ubuntu >/dev/null 2>&1; then
  git config --system --get-all safe.directory 2>/dev/null | grep -qxF '*' || git config --system --add safe.directory '*'
else
  echo "box: this box has no ubuntu user to run the command as" >&2
  __box_nouser=1
fi
`
	guard = `[ -z "$__box_nouser" ] && `
	failed = `[ -n "$__box_nouser" ] || echo "box: checkout failed" >&2`
	after = fmt.Sprintf(`  find %[1]s/%[2]s ! -user ubuntu -exec chown -h ubuntu:ubuntu {} +
  chmod 1777 %[1]s/.box
`, w, repo) + UserCaches
	run = `exec setpriv --reuid=ubuntu --regid=ubuntu --init-groups env HOME=/home/ubuntu USER=ubuntu LOGNAME=ubuntu "${__box_env[@]}" bash -c "$__box_payload" bash`
	return before, guard, after, run, failed
}

// ShellCommand runs a single argument as a shell string ("go test ./... && x")
// and quotes several arguments word by word.
func ShellCommand(args []string) string {
	if len(args) == 1 {
		return args[0]
	}
	q := make([]string, len(args))
	for i, s := range args {
		q[i] = Shq(s)
	}
	return strings.Join(q, " ")
}

// Shq quotes s for the shell.
func Shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// CancelScript stops a job's whole session (the wrapper leads one, from
// setsid): TERM, then KILL after 5 seconds. It writes code (box uses 130) to the job's
// .exit if the wrapper didn't, so followers stop. It prints "cancelled" or
// "finished", then the exit code, and exits 3 for an unknown job.
//
// by is empty for box cancel, the agent's own: the script then leaves a
// .cancelled file before the kill, and box's watchers stay quiet about the
// job. From the page, by names the device that asked: the script leaves no
// mark, so the agent hears that its job ended, and it adds a line saying who
// cancelled it to the log, so the agent can see it was on purpose.
func CancelScript(root, job string, code int, by string) string {
	before := `: > "$j.cancelled"`
	if by != "" {
		before = "echo " + Shq("box: cancelled from the dashboard by "+by) + ` >> "$j.log"`
	}
	return "# cancel\n" + AliveFn + JobPIDFn + fmt.Sprintf(`cd %s/.box 2>/dev/null || exit 3
j=%s
test -f "$j.log" || exit 3
pid=$(jobpid "$j")
if [ -f "$j.exit" ]; then echo "finished $(cat "$j.exit")"; exit 0; fi
case "$pid" in ''|*[!0-9]*) echo "job $j has no wrapper PID" >&2; exit 4 ;; esac
if ! alive "$pid" "$j" || [ "$(ps -o sid= -p "$pid" | tr -d ' ')" != "$pid" ]; then
  if [ -f "$j.exit" ]; then echo "finished $(cat "$j.exit")"; exit 0; fi
  echo "cannot identify the session for job $j" >&2
  exit 4
fi
# Before the exit file can be there: the agent's .cancelled mark, which its
# watcher reads to stay quiet, or the page's line in the log.
%s
if ! pkill -TERM -s "$pid" && pgrep -s "$pid" >/dev/null; then rm -f "$j.cancelled"; exit 4; fi
for i in $(seq 50); do pgrep -s "$pid" >/dev/null || break; sleep 0.1; done
if ! pkill -KILL -s "$pid" && pgrep -s "$pid" >/dev/null; then rm -f "$j.cancelled"; exit 4; fi
if [ -f "$j.exit" ]; then echo "finished $(cat "$j.exit")"; exit 0; fi
verdict=finished
if echo %d > "$j.cancel.$$" && ln "$j.cancel.$$" "$j.exit" 2>/dev/null; then verdict=cancelled; fi
rm -f "$j.cancel.$$"
test -f "$j.exit" || exit 4
echo "$verdict $(cat "$j.exit")"
`, root, Shq(job), before, code)
}

// RunningScript prints the jobs still running in a box, one name a line.
// box and boxd both use it.
func RunningScript(root string) string {
	return "# running jobs\n" + AliveFn + fmt.Sprintf(`cd %s/.box 2>/dev/null || exit 0
for p in *.pid; do
  [ -e "$p" ] || continue
  j=${p%%.pid}
  [ -e "$j.exit" ] && continue
  alive "$(cat "$p" 2>/dev/null)" "$j" && echo "$j"
done
exit 0
`, root)
}

// KeptScript prints "kept" when at least one job ended and none are running.
func KeptScript(root string) string {
	return "# kept jobs\n" + AliveFn + fmt.Sprintf(`cd %s/.box 2>/dev/null || exit 0
ended=
for p in *.pid; do
  [ -e "$p" ] || continue
  j=${p%%.pid}
  if [ -e "$j.exit" ]; then ended=1; continue; fi
  alive "$(cat "$p" 2>/dev/null)" "$j" && exit 0
done
[ -n "$ended" ] && echo kept
exit 0
`, root)
}
