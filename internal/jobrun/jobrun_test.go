package jobrun

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
		return StartScript("/work", "my-repo.20261125-120000-abcd", "20261125-120000-abcd", "my-repo", payload)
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
	got := StartScript("/work", "my-repo.20261125-120000-abcd", "20261125-120000-abcd", "my-repo", "true")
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
	for _, tc := range []struct {
		name string
		cfg  map[string]string
		want bool
	}{
		{"ended a minute ago", at(EndedKeep - time.Minute), true},
		{"ended past the grace", at(EndedKeep - PullGrace - time.Minute), false},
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
	if out, err := exec.Command("bash", "-c", StartScript(root, job, "20261125-120000-abcd", "my-repo", "true")).CombinedOutput(); err != nil {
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
	if runtime.GOOS != "linux" {
		t.Skip("needs bash, flock and setsid")
	}
	for _, tool := range []string{"bash", "flock", "setsid", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not found")
		}
	}
	root, src := t.TempDir(), t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = src
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(src, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	write("f.txt", "committed\n")
	git("add", "f.txt")
	git("commit", "-qm", "source")
	head := git("rev-parse", "HEAD")
	box := filepath.Join(root, ".box")
	if err := os.MkdirAll(box, 0o755); err != nil {
		t.Fatal(err)
	}
	// run snapshots src as box does (a commit of the worktree whose parent is
	// HEAD), bundles it, and runs payload in the checkout.
	run := func(job, payload string) {
		t.Helper()
		git("add", "-A")
		snap := git("commit-tree", git("write-tree"), "-p", head, "-m", "snapshot")
		ref := strings.TrimPrefix(job, "my-repo.")
		git("update-ref", "refs/agent-box/"+ref, snap)
		git("bundle", "create", "-q", filepath.Join(box, job+".bundle"), "refs/agent-box/"+ref)
		git("reset", "-q")
		if out, err := exec.Command("bash", "-c", StartScript(root, job, ref, "my-repo", payload)).CombinedOutput(); err != nil {
			t.Fatalf("start: %v\n%s", err, out)
		}
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if _, err := os.Stat(filepath.Join(box, job+".exit")); err == nil {
				break
			}
			if time.Now().After(deadline) {
				log, _ := os.ReadFile(filepath.Join(box, job+".log"))
				t.Fatalf("%s never ended; log:\n%s", job, log)
			}
		}
	}
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}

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
