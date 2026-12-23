package jobrun

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/digest"
)

// The agent's own cancel marks the job so its watcher stays quiet; the page's
// doesn't, and says in the log who cancelled it, so the agent hears it ended
// and why.
func TestCancelScriptMarks(t *testing.T) {
	agent := CancelScript("/work", "b.20261124-010203-abcd", 130, "")
	page := CancelScript("/work", "b.20261124-010203-abcd", 130, "tyler's laptop")
	if !strings.Contains(agent, "\n: > \"$j.cancelled\"\n") || strings.Contains(agent, "dashboard") {
		t.Fatalf("agent's cancel:\n%s", agent)
	}
	if strings.Contains(page, `: > "$j.cancelled"`) ||
		!strings.Contains(page, `echo 'box: cancelled from the dashboard by tyler'\''s laptop' >> "$j.log"`) {
		t.Fatalf("page's cancel:\n%s", page)
	}
	if !strings.Contains(agent, "\nj='b.20261124-010203-abcd'\n") || !strings.Contains(agent, "echo 130 >") {
		t.Fatalf("job or code missing:\n%s", agent)
	}
}

func TestIsDisallowedMetadata(t *testing.T) {
	if IsDisallowedMetadata(nil) {
		t.Error("nil error matched")
	}
	if IsDisallowedMetadata(errors.New("incus launch: Error: something else")) {
		t.Error("unrelated error matched")
	}
	err := errors.New("incus launch: Error: Failed creating instance from image: Instance metadata contained disallowed entries: [/var/lib/incus/...]")
	if !IsDisallowedMetadata(err) {
		t.Error("disallowed metadata error did not match")
	}
}

func TestPayloadIncludesDigestWrappers(t *testing.T) {
	for _, args := range [][]string{
		{"npm run test:unit"},
		{"npm -w packages/a test"},
		{"npm", "--prefix", "packages/a", "test"},
		{"echo", "hello"},
	} {
		got := Payload(nil, args, 0)
		if !strings.HasPrefix(got, digest.Wrappers) {
			t.Errorf("Payload(%q) missing digest.Wrappers", args)
		}
	}
}

// The payload is one argument of the wrapper, quoted once. A second level of
// quoting would turn each of its single quotes into 13 characters and push a
// quote-heavy command past Windows' 32,767-character command line (#378).
func TestStartScriptPassesThePayloadAsOneArgument(t *testing.T) {
	start := func(payload string) string {
		return StartScript("/work", "my-repo.20261125-120000-abcd", "20261125-120000-abcd", "my-repo", payload, "", false, nil)
	}
	payload := `python3 -c 'print("it'\''s")'`
	got := start(payload)
	if n := strings.Count(got, " bash "+Shq(payload)+" >> "); n != 1 {
		t.Fatalf("the payload should follow the wrapper as its one argument (found %d times):\n%s", n, got)
	}
	if want := len(start("")) + len(Shq(payload)) - len(Shq("")); len(got) != want {
		t.Errorf("start script is %d bytes, want %d: the payload is quoted more than once", len(got), want)
	}
}

func TestStartScriptRecordsCheckoutOwnerUnderLock(t *testing.T) {
	got := StartScript("/work", "my-repo.20261125-120000-abcd", "20261125-120000-abcd", "my-repo", "true", "", false, nil)
	lockAt := strings.Index(got, "until flock -n 9; do")
	ownerAt := strings.Index(got, "/work/.box/my-repo.checkout.tmp && mv /work/.box/my-repo.checkout.tmp /work/.box/my-repo.checkout")
	gitAt := strings.Index(got, "git init -q /work/my-repo")
	if lockAt < 0 || ownerAt < 0 || gitAt < 0 || !(lockAt < ownerAt && ownerAt < gitAt) {
		t.Fatalf("checkout owner write must run after flock and before git checkout:\n%s", got)
	}
}

func TestJustEnded(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) map[string]string {
		return map[string]string{ExpiresKey: now.Add(d).Format(time.RFC3339)}
	}
	saved := func(cfg map[string]string, job, saved string) map[string]string {
		cfg[SetupKey], cfg[SavedKey] = SetupValue(job, now), saved
		return cfg
	}
	for _, tc := range []struct {
		name string
		cfg  map[string]string
		want bool
	}{
		{"ended a minute ago", at(EndedKeep - time.Minute), true},
		{"ended past the grace", at(EndedKeep - PullGrace - time.Minute), false},
		{"its files are saved", saved(at(EndedKeep-time.Minute), "w.2", "w.2"), false},
		{"only an earlier job's files are saved", saved(at(EndedKeep-time.Minute), "w.2", "w.1"), true},
		{"a running job's expiry", at(24 * time.Hour), false},
		{"no expiry", map[string]string{}, false},
	} {
		if got := JustEnded(tc.cfg, now); got != tc.want {
			t.Errorf("%s: JustEnded = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A job that finds the checkout taken says so in its log, naming the job that
// holds it, instead of an empty log that reads as a hung command (#408).
func TestStartScriptSaysWhatItWaitsFor(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs bash, flock and setsid")
	}
	for _, tool := range []string{"bash", "flock", "setsid", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not found")
		}
	}
	root := t.TempDir()
	box := filepath.Join(root, ".box")
	if err := os.MkdirAll(box, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(box, "my-repo.checkout"), []byte("my-repo.20261125-110000-0001\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Hold the checkout's lock, as a running job does. -o keeps it in flock
	// itself, so killing flock frees it.
	lock := filepath.Join(box, "my-repo.lock")
	holder := exec.Command("flock", "-o", lock, "sleep", "30")
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { holder.Process.Kill(); holder.Wait() })
	for deadline := time.Now().Add(5 * time.Second); exec.Command("flock", "-n", lock, "true").Run() == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the holder never took the lock")
		}
	}

	job := "my-repo.20261125-120000-abcd"
	if out, err := exec.Command("bash", "-c", StartScript(root, job, "20261125-120000-abcd", "my-repo", "true", "", false, nil)).CombinedOutput(); err != nil {
		t.Fatalf("start: %v\n%s", err, out)
	}
	t.Cleanup(func() { exec.Command("bash", "-c", CancelScript(root, job, 130, "")).Run() })
	want := "box: waiting for my-repo.20261125-110000-0001 to finish: runs on this repo's box take turns."
	waitFor := func(want string) {
		t.Helper()
		var log []byte
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			log, _ = os.ReadFile(filepath.Join(box, job+".log"))
			if strings.Contains(string(log), want) {
				return
			}
		}
		t.Fatalf("the log should say %q; it has:\n%s", want, log)
	}
	waitFor(want)
	// The owner changes while it waits, as when another waiting job won the
	// lock: the log names the new one.
	if err := os.WriteFile(filepath.Join(box, "my-repo.checkout"), []byte("my-repo.20261125-113000-0002\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor("box: waiting for my-repo.20261125-113000-0002 to finish")
	// Once the checkout is free the log says the job starts, so a short run's
	// tail doesn't end on the wait.
	holder.Process.Kill()
	waitFor("box: the checkout is free; starting.")
}

// In the box, HEAD is the worktree's HEAD with its uncommitted edits staged
// on it, so git checkout HEAD -- <file> gives HEAD's version rather than
// quietly keeping the edit (#313). A later job on the same checkout still
// gets exactly its own snapshot.
func TestStartScriptLeavesHEADAtTheWorktreesHEAD(t *testing.T) {
	needWrapperTools(t)
	b := newBench(t, t.TempDir())
	root, write, run, read := b.root, b.write, b.run, b.read
	src, head := b.src, b.head

	write("f.txt", "edited\n")
	write("new.txt", "untracked\n")
	run("my-repo.20261125-120000-0001", `git rev-parse HEAD > ../head; git status --porcelain > ../status; cat f.txt > ../edited; git checkout HEAD -- f.txt; cat f.txt > ../restored`)
	if got := read("head"); got != head {
		t.Errorf("HEAD in the box = %s, want the worktree's HEAD %s", got, head)
	}
	if got := read("status"); got != "M  f.txt\nA  new.txt" {
		t.Errorf("git status = %q, want the edit and the new file staged", got)
	}
	if got := read("edited"); got != "edited" {
		t.Errorf("f.txt = %q, want the uncommitted edit", got)
	}
	if got := read("restored"); got != "committed" {
		t.Errorf("after git checkout HEAD -- f.txt, f.txt = %q, want HEAD's version", got)
	}
	// The wrapper timed the job: waiting, checkout and command, in ms (#255).
	if f := strings.Fields(read(".box/my-repo.20261125-120000-0001.times")); len(f) != 3 {
		t.Errorf(".times = %q, want three numbers", f)
	} else {
		for _, n := range f {
			if v, err := strconv.Atoi(n); err != nil || v < 0 {
				t.Errorf(".times = %q, want milliseconds", f)
			}
		}
	}

	// The next job sees only its own snapshot: the edit undone, and new.txt
	// gone though it is ignored by now, which clean alone would leave.
	write("f.txt", "committed\n")
	write(".gitignore", "new.txt\n")
	os.Remove(filepath.Join(src, "new.txt"))
	run("my-repo.20261125-120000-0002", `git status --porcelain > ../status2; git rev-parse HEAD > ../head2`)
	if got := read("status2"); got != "A  .gitignore" {
		t.Errorf("git status = %q, want only the new .gitignore", got)
	}
	if _, err := os.Stat(filepath.Join(root, "my-repo", "new.txt")); err == nil {
		t.Error("the earlier job's new.txt outlived it, now that it is ignored")
	}
	if got := read("head2"); got != head {
		t.Errorf("HEAD = %s, want %s", got, head)
	}
}

// bench is a worktree and a box's /work, in which tests start jobs with
// StartScript as box does.
type bench struct {
	t         *testing.T
	root, src string
	keep      []string // the run's keep paths
	head      string
}

func needWrapperTools(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("needs bash, flock and setsid")
	}
	for _, tool := range []string{"bash", "flock", "setsid", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not found")
		}
	}
}

// newBench makes a worktree with one commit, holding f.txt, and root/.box.
func newBench(t *testing.T, root string) *bench {
	saveDirs = "" // not this machine's own /tmp and /root
	b := &bench{t: t, root: root, src: t.TempDir()}
	b.git("init", "-q")
	b.write("f.txt", "committed\n")
	b.git("add", "f.txt")
	b.git("commit", "-qm", "source")
	b.head = b.git("rev-parse", "HEAD")
	if err := os.MkdirAll(filepath.Join(root, ".box"), 0o755); err != nil {
		t.Fatal(err)
	}
	return b
}

func (b *bench) git(args ...string) string {
	b.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = b.src
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		b.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (b *bench) write(name, text string) {
	b.t.Helper()
	if err := os.WriteFile(filepath.Join(b.src, name), []byte(text), 0o644); err != nil {
		b.t.Fatal(err)
	}
}

// run snapshots the worktree as box does (a commit of it whose parent is
// HEAD), bundles it, runs payload in the checkout as root, and waits for the
// job to end.
func (b *bench) run(job, payload string) { b.start(job, payload, false) }

func (b *bench) start(job, payload string, user bool) {
	b.t.Helper()
	box := filepath.Join(b.root, ".box")
	b.git("add", "-A")
	snap := b.git("commit-tree", b.git("write-tree"), "-p", b.head, "-m", "snapshot")
	ref := strings.TrimPrefix(job, "my-repo.")
	b.git("update-ref", "refs/agent-box/"+ref, snap)
	b.git("bundle", "create", "-q", filepath.Join(box, job+".bundle"), "refs/agent-box/"+ref)
	b.git("reset", "-q")
	if out, err := exec.Command("bash", "-c", StartScript(b.root, job, ref, "my-repo", payload, "", user, b.keep)).CombinedOutput(); err != nil {
		b.t.Fatalf("start: %v\n%s", err, out)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(box, job+".exit")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			log, _ := os.ReadFile(filepath.Join(box, job+".log"))
			b.t.Fatalf("%s never ended; log:\n%s", job, log)
		}
	}
}

// read returns a file under root, trimmed.
func (b *bench) read(name string) string {
	b.t.Helper()
	data, err := os.ReadFile(filepath.Join(b.root, name))
	if err != nil {
		b.t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

// With user, the command runs as ubuntu, so a test that expects a permission
// error gets one rather than skipping itself as root (#317). The next root
// run on the same checkout gets it back, and its git works there. It needs
// a box: root, with the cloud image's ubuntu user.
func TestStartScriptRunsTheCommandAsUbuntu(t *testing.T) {
	needWrapperTools(t)
	if os.Geteuid() != 0 {
		t.Skip("needs root, as in a box")
	}
	if exec.Command("id", "-u", "ubuntu").Run() != nil {
		t.Skip("needs the ubuntu user, as in a box")
	}
	// ubuntu has to reach the checkout, and t.TempDir's parent is root's alone.
	root, err := os.MkdirTemp("", "jobrun-user-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	b := newBench(t, root)

	user := "my-repo.20261210-120000-0001"
	b.start(user, `echo "who=$(id -un) home=$HOME gocache=$GOCACHE owner=$(stat -c %U f.txt)"
mkdir locked && chmod 0500 locked
touch locked/f 2>&1 && echo wrote-anyway
touch "$`+digest.JobVar+`.probe" && echo report-ok
git status --porcelain >/dev/null && echo git-ok
if command -v go >/dev/null; then
  mkdir gobuild && cd gobuild && printf 'package main\nfunc main() {}\n' > m.go && go build -o m m.go && echo go-build-ok
fi`, true)
	log := b.read(".box/" + user + ".log")
	wants := []string{
		"who=ubuntu home=/home/ubuntu gocache=" + UserCache + "/go-build owner=ubuntu",
		"Permission denied",
		"report-ok",
		"git-ok",
	}
	// A Go build works as ubuntu: root made the shared caches, so it builds
	// into ubuntu's own.
	if _, err := exec.LookPath("go"); err == nil {
		wants = append(wants, "go-build-ok")
	}
	for _, want := range wants {
		if !strings.Contains(log, want) {
			t.Errorf("the run as ubuntu should log %q; it logged:\n%s", want, log)
		}
	}
	if strings.Contains(log, "wrote-anyway") {
		t.Errorf("ubuntu wrote into a 0500 folder, as only root can:\n%s", log)
	}
	if got := b.read(".box/" + user + ".exit"); got != "0" {
		t.Errorf("exit = %s, want 0; log:\n%s", got, log)
	}

	// A second user run finds the checkout ubuntu's already: root's git
	// still checks it out, and the command's exit code is the job's.
	second := "my-repo.20261210-120000-0002"
	b.write("f.txt", "second\n")
	b.start(second, `echo "who=$(id -un) f=$(cat f.txt)"; exit 3`, true)
	log = b.read(".box/" + second + ".log")
	if !strings.Contains(log, "who=ubuntu f=second") {
		t.Errorf("a second run as ubuntu should check its own snapshot out; it logged:\n%s", log)
	}
	if got := b.read(".box/" + second + ".exit"); got != "3" {
		t.Errorf("exit = %s, want the command's 3; log:\n%s", got, log)
	}

	// A root run afterwards, with the script every box and boxd version
	// sends, still checks its snapshot out into ubuntu's checkout, and its
	// command's git works there.
	again := "my-repo.20261210-120000-0003"
	b.run(again, `echo "who=$(id -un)"; git status --porcelain >/dev/null && echo git-ok`)
	log = b.read(".box/" + again + ".log")
	if !strings.Contains(log, "who=root") || !strings.Contains(log, "git-ok") || b.read(".box/"+again+".exit") != "0" {
		t.Errorf("a root run after a user run should check out and use git there; it logged:\n%s", log)
	}
}

// A root run is the run it was before user mode (#317): nothing acts as
// ubuntu, and the command runs in the wrapper's own shell.
func TestStartScriptRunsAsRootUnlessAsked(t *testing.T) {
	root := StartScript("/work", "my-repo.20261210-120000-0001", "20261210-120000-0001", "my-repo", "true", "", false, nil)
	for _, s := range []string{"setpriv", "id -u ubuntu", "ubuntu:ubuntu", UserCache, "safe.directory", "__box_nouser"} {
		if strings.Contains(root, s) {
			t.Errorf("a root run's script has %q:\n%s", s, root)
		}
	}
	if !strings.Contains(root, `eval -- "$__box_payload"`) || !strings.Contains(root, `echo "box: checkout failed" >&2`) {
		t.Errorf("a root run should run the command in its own shell:\n%s", root)
	}
	user := StartScript("/work", "my-repo.20261210-120000-0001", "20261210-120000-0001", "my-repo", "true", "", true, nil)
	if !strings.Contains(user, "setpriv --reuid=ubuntu") || strings.Contains(user, `eval -- "$__box_payload"`) {
		t.Errorf("a user run should start the command with setpriv:\n%s", user)
	}
}

// A job on a box that is still getting its network waits for it, and not for ever (#152).
func TestWaitNetwork(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("runs in boxes, which are Linux")
	}
	dir := t.TempDir()
	link, uplink := filepath.Join(dir, "resolv.conf"), filepath.Join(dir, "uplink.conf")
	run := func() (string, time.Duration) {
		t.Helper()
		start := time.Now()
		out, err := exec.Command("bash", "-c", waitNetwork(link, uplink)).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return string(out), time.Since(start)
	}
	write := func(path, text string) {
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Error(err)
		}
	}

	// Not systemd-resolved's: nothing to wait for.
	write(link, "nameserver 192.0.2.1\n")
	if out, took := run(); out != "" || took > time.Second {
		t.Errorf("a plain resolv.conf: %q after %v", out, took)
	}

	os.Remove(link)
	if err := os.Symlink("stub-resolv.conf", link); err != nil {
		t.Fatal(err)
	}
	write(uplink, "# No DNS servers known.\n")
	time.AfterFunc(400*time.Millisecond, func() { write(uplink, "nameserver 192.0.2.1\n") })
	if out, took := run(); out != "" || took < 400*time.Millisecond || took > 3*time.Second {
		t.Errorf("a network 400ms away: %q after %v", out, took)
	}
	if out, took := run(); out != "" || took > time.Second {
		t.Errorf("a network that is up: %q after %v", out, took)
	}

	os.Remove(uplink)
	if out, took := run(); !strings.Contains(out, "no network after 5s; starting anyway") || took < 4*time.Second {
		t.Errorf("no network: %q after %v", out, took)
	}

	// The command's own time starts after the wait.
	script := StartScript("/work", "j", "r", "repo", "true", "", false, nil)
	if wait, cmd := strings.Index(script, "/run/systemd/resolve/resolv.conf"), strings.Index(script, "__box_t2="); wait < 0 || wait > cmd {
		t.Errorf("the wait is at %d, the command's start at %d", wait, cmd)
	}
}

// A run's keep paths are tarred beside its log once the command ends, whatever it exited, and the
// log says what was kept and until when; a path with nothing at it is named (#258).
func TestStartScriptKeepsFiles(t *testing.T) {
	needWrapperTools(t)
	b := newBench(t, t.TempDir())
	b.keep = []string{"out/report.txt", "missing", "dist"}
	const job = "my-repo.20261211-120000-0001"
	b.run(job, "mkdir -p out dist/sub && echo report > out/report.txt && echo bin > dist/sub/a && exit 3")
	if got := b.read(".box/" + job + ".exit"); got != "3" {
		t.Fatalf("exit = %s", got)
	}
	log := b.read(".box/" + job + ".log")
	if !strings.Contains(log, "box: nothing at missing to keep") || !strings.Contains(log, "box: kept out/report.txt dist (") ||
		!strings.Contains(log, "boxd copies them for box_pull by job ID until ") {
		t.Fatalf("log:\n%s", log)
	}
	out, err := exec.Command("tar", "-tzf", filepath.Join(b.root, ".box", job+".files.tgz")).CombinedOutput()
	if err != nil {
		t.Fatalf("tar: %v\n%s", err, out)
	}
	if got := strings.Fields(string(out)); strings.Join(got, " ") != "out/report.txt dist/ dist/sub/ dist/sub/a" {
		t.Fatalf("archive holds %q", got)
	}
}

// What a job wrote is tarred when it ends, whatever it exited, with the checkout first: new,
// changed and old-dated files in /work and the other folders, but not the checkout's own
// files, node_modules, .git or box's files (its JSON reports aside).
func TestStartScriptSavesWhatTheJobWrote(t *testing.T) {
	needWrapperTools(t)
	b := newBench(t, t.TempDir())
	saveDirs = t.TempDir()
	defer func() { saveDirs = "" }()
	const job = "my-repo.20261222-120000-0001"
	b.run(job, "mkdir -p out node_modules/x && echo r > 'out/a b.txt' && echo n > node_modules/x/i.js && touch -d 2020-01-01 out/old"+
		" && echo t > "+saveDirs+"/shot.png && echo j > ../.box/v.json && echo z > ../.box/z.lock && exit 3")
	if got := b.read(".box/" + job + ".exit"); got != "3" {
		t.Fatalf("exit = %s", got)
	}
	out, err := exec.Command("tar", "-tPzf", filepath.Join(b.root, ".box", job+".saved.tgz")).CombinedOutput()
	if err != nil {
		t.Fatalf("tar: %v\n%s", err, out)
	}
	got := strings.Split(strings.TrimSpace(string(out)), "\n")
	checkout := filepath.Join(b.root, "my-repo")
	if got[0] != checkout+"/" {
		t.Errorf("first entry %q, want the checkout", got[0])
	}
	want := []string{checkout + "/", checkout + "/out/a b.txt", checkout + "/out/old", saveDirs + "/shot.png", b.root + "/.box/v.json"}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("archive holds %q\nwant %q", got, want)
	}
	if log := b.read(".box/" + job + ".log"); strings.TrimSpace(log) != "" {
		t.Errorf("the save wrote to the log: %q", log)
	}
}

// saved lists the job's archive, or nil when it left none.
func (b *bench) saved(job string) []string {
	b.t.Helper()
	out, err := exec.Command("tar", "-tPzf", filepath.Join(b.root, ".box", job+".saved.tgz")).Output()
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n")
}

// A file the job writes in its first instant is saved: its time can equal the start marker's.
func TestStartScriptSavesTheFirstWrite(t *testing.T) {
	needWrapperTools(t)
	b := newBench(t, t.TempDir())
	saveDirs = t.TempDir()
	defer func() { saveDirs = "" }()
	for i := range 15 {
		job, file := fmt.Sprintf("my-repo.20261222-120100-%04x", i), fmt.Sprintf("%s/first%d", saveDirs, i)
		b.run(job, "echo x > "+file)
		if got := b.saved(job); !slices.Contains(got, file) {
			t.Fatalf("run %d: %s isn't in %q", i, file, got)
		}
	}
}

// An output an earlier job built and this one left alone is saved too, and the earlier job's
// archive stays for boxd to copy.
func TestStartScriptSavesAnUpToDateOutput(t *testing.T) {
	needWrapperTools(t)
	b := newBench(t, t.TempDir())
	b.write(".gitignore", "bin/\n")
	const first, second = "my-repo.20261222-120200-0001", "my-repo.20261222-120200-0002"
	b.run(first, "mkdir bin && echo built > bin/app")
	b.run(second, "test -f bin/app")
	want := filepath.Join(b.root, "my-repo", "bin", "app")
	if got := b.saved(second); !slices.Contains(got, want) {
		t.Errorf("%s isn't in %q", want, got)
	}
	if b.saved(first) == nil {
		t.Error("the earlier job's archive was deleted before boxd could copy it")
	}
}

// A disk that fills while the archive is written leaves none, not a broken one.
func TestStartScriptSavesNothingOnAFullDisk(t *testing.T) {
	needWrapperTools(t)
	b := newBench(t, t.TempDir())
	const job = "my-repo.20261222-120300-0001"
	b.run(job, "echo hi > out.txt && ln -s /dev/full ../.box/"+job+".saved.tmp")
	left, _ := filepath.Glob(filepath.Join(b.root, ".box", job+".saved*"))
	if log := b.read(".box/" + job + ".log"); len(left) != 0 || log != "" {
		t.Errorf("left %v, log %q", left, log)
	}
}

// A job that wrote more than the limit leaves no archive, so its box keeps its grace.
func TestStartScriptSavesNothingOverTheLimit(t *testing.T) {
	needWrapperTools(t)
	b := newBench(t, t.TempDir())
	const job = "my-repo.20261222-120000-0002"
	b.run(job, fmt.Sprintf("head -c %d /dev/urandom > big", SavedFilesMax+1<<20))
	left, _ := filepath.Glob(filepath.Join(b.root, ".box", job+".saved*"))
	if got := b.read(".box/" + job + ".exit"); got != "0" || len(left) != 0 {
		t.Errorf("exit %s, left %v", got, left)
	}
}

// Without keep paths nothing is tarred.
func TestStartScriptKeepsNothingUnasked(t *testing.T) {
	needWrapperTools(t)
	b := newBench(t, t.TempDir())
	const job = "my-repo.20261211-120000-0002"
	b.run(job, "echo hi > out.txt")
	if _, err := os.Stat(filepath.Join(b.root, ".box", job+".files.tgz")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an archive without keep: %v", err)
	}
}
