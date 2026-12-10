package boxd

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/dash"
)

// filesRig is a running box w with one running job, whose files the fake's filesExec answers.
func filesRig(t *testing.T) (*queueRig, string) {
	t.Helper()
	r := newQueueRig(t, map[string]string{"user.agent-box.mode": "full"})
	created := t0.Add(-time.Hour)
	r.f.set(func() {
		r.f.ins = []Instance{inst("w", "Running", "small", created)}
		r.f.jobs["w"] = []fakeJob{{name: "w.20261124-175900-ab12", state: "running", log: "x", meta: metaJSON}}
	})
	r.poll()
	return r, url.PathEscape(dash.JobKey("w", "20261124-175900-ab12", t0.Add(-time.Minute)))
}

func (r *queueRig) get(path string) (*http.Response, []byte) {
	resp, err := http.Get(r.srv.URL + path)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func TestFilesListsAFolderOfTheJobsCheckout(t *testing.T) {
	r, key := filesRig(t)
	var got []string
	r.f.set(func() {
		r.f.filesExec = func(args []string) ([]byte, error) {
			got = args
			return []byte("d\nd\t4096\tsrc\x00f\t1234\tgo.mod\x00l\t7\tlatest\x00p\t0\tfifo\x00"), nil
		}
	})
	resp, b := r.get("/api/jobs/" + key + "/files?path=" + url.QueryEscape("../../etc/./x/.."))
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	// The path can't climb out of the checkout: it is cleaned under it.
	if strings.Join(got, "|") != "w.20261124-175900-ab12|etc|/work" {
		t.Fatalf("script args: %q", got)
	}
	var list dash.FileList
	json.Unmarshal(b, &list)
	want := []dash.FileEntry{{Name: "src", Type: "dir"}, {Name: "go.mod", Type: "file", Size: 1234}, {Name: "latest", Type: "link"}, {Name: "fifo", Type: "other"}}
	if list.Path != "etc" || len(list.Entries) != len(want) || list.More {
		t.Fatalf("list: %+v", list)
	}
	for i := range want {
		if list.Entries[i] != want[i] {
			t.Errorf("entry %d: %+v, want %+v", i, list.Entries[i], want[i])
		}
	}
}

func TestFilesSaysWhyItCant(t *testing.T) {
	r, key := filesRig(t)
	for _, c := range []struct {
		code   int
		answer error
		status int
		want   string
	}{
		{4, &ExitError{Code: 4, Stderr: "w.20261124-180500-cd34\n"}, 409, `"replaced"`},
		{3, &ExitError{Code: 3}, 404, "checkout is gone"},
		{6, &ExitError{Code: 6}, 404, "nothing at"},
		{7, &ExitError{Code: 7, Stderr: "w.20261124-170000-ef56\n"}, 409, `"in-use"`},
	} {
		r.f.set(func() { r.f.filesExec = func([]string) ([]byte, error) { return nil, c.answer } })
		resp, b := r.get("/api/jobs/" + key + "/files")
		if resp.StatusCode != c.status || !strings.Contains(string(b), c.want) {
			t.Errorf("exit %d: %d %s", c.code, resp.StatusCode, b)
		}
		if c.code == 4 && !strings.Contains(string(b), "w.20261124-180500-cd34") {
			t.Errorf("replaced: %s doesn't name the later job", b)
		}
	}
	r.f.set(func() { r.f.filesExec = func([]string) ([]byte, error) { return []byte("f\t3\t/work/w/x\n"), nil } })
	if resp, b := r.get("/api/jobs/" + key + "/files?path=x"); resp.StatusCode != 400 || !strings.Contains(string(b), "is a file") {
		t.Errorf("a file as a folder: %d %s", resp.StatusCode, b)
	}
	if resp, _ := r.get("/api/jobs/nope/files"); resp.StatusCode != 404 {
		t.Errorf("no such job: %d", resp.StatusCode)
	}
	r.f.set(func() { r.f.ins[0].Status = "Frozen" })
	r.poll()
	if resp, b := r.get("/api/jobs/" + key + "/files"); resp.StatusCode != 409 || !strings.Contains(string(b), `"frozen"`) {
		t.Errorf("frozen box: %d %s", resp.StatusCode, b)
	}
}

func TestFileDownloadsAFileOfTheCheckout(t *testing.T) {
	r, key := filesRig(t)
	r.f.set(func() {
		if r.f.files == nil {
			r.f.files = map[string]string{}
		}
		r.f.files["w/work/w/out/report.html"] = "<script>alert(1)</script>"
		r.f.filesExec = func(args []string) ([]byte, error) {
			return []byte("f\t25\t/work/w/out/report.html\n"), nil
		}
	})
	resp, b := r.get("/api/jobs/" + key + "/file?path=out/report.html")
	if resp.StatusCode != 200 || string(b) != "<script>alert(1)</script>" {
		t.Fatalf("%d %q", resp.StatusCode, b)
	}
	// Always a download, never a page of the dashboard's origin.
	h := resp.Header
	if h.Get("Content-Type") != "application/octet-stream" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Disposition") != "attachment; filename=report.html" || h.Get("Content-Length") != "25" {
		t.Fatalf("headers: %v", h)
	}
	r.f.set(func() { r.f.filesExec = func([]string) ([]byte, error) { return []byte("d\n"), nil } })
	if resp, b := r.get("/api/jobs/" + key + "/file?path=out"); resp.StatusCode != 400 || !strings.Contains(string(b), "is a folder") {
		t.Errorf("a folder as a file: %d %s", resp.StatusCode, b)
	}
}

func TestFilesListCapsAtMaxFileEntries(t *testing.T) {
	var out strings.Builder
	out.WriteString("d\n")
	for i := 0; i <= dash.MaxFileEntries; i++ {
		out.WriteString("f\t1\tf" + itoa(i) + "\x00")
	}
	list, err := parseFiles("", []byte(out.String()))
	if err != nil || len(list.Entries) != dash.MaxFileEntries || !list.More {
		t.Fatalf("%d entries, more %v, %v", len(list.Entries), list.More, err)
	}
}

// filesScript itself, in bash, on a work root made of folders.
func TestFilesScript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs GNU find and bash")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	root := t.TempDir()
	write := func(p, s string) {
		p = filepath.Join(root, p)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	job := "repo.20261124-175900-ab12"
	write(".box/"+job+".log", "x")
	write(".box/"+job+".repo", "repo\n")
	write(".box/repo.checkout", job+"\n")
	write("repo/go.mod", "module x\n")
	write("repo/out/a b.txt", "hello")
	run := func(rel string) (string, int) {
		cmd := exec.Command("bash", "-c", filesScriptText, "boxd", job, rel, root)
		out, err := cmd.Output()
		if ee, ok := err.(*exec.ExitError); ok {
			return string(ee.Stderr), ee.ExitCode()
		}
		if err != nil {
			t.Fatal(err)
		}
		return string(out), 0
	}
	out, code := run("")
	list, err := parseFiles("", []byte(out))
	if code != 0 || err != nil || len(list.Entries) != 2 {
		t.Fatalf("root: %d %q %+v %v", code, out, list, err)
	}
	if out, code := run("out/a b.txt"); code != 0 || out != "f\t5\t"+filepath.Join(root, "repo/out/a b.txt")+"\n" {
		t.Fatalf("file: %d %q", code, out)
	}
	if _, code := run("missing"); code != 6 {
		t.Errorf("missing: exit %d", code)
	}
	// A link is followed only inside the checkout: one a job planted to / or past the checkout
	// reaches nothing.
	write("secret", "box-wide")
	link := func(name, to string) {
		if err := os.Symlink(to, filepath.Join(root, "repo", name)); err != nil {
			t.Fatal(err)
		}
	}
	link("root", "/")
	link("up", "../secret")
	link("inside", "out/a b.txt")
	for _, rel := range []string{"root", "root/etc", "up"} {
		if out, code := run(rel); code != 6 {
			t.Errorf("%s: exit %d %q, want 6", rel, code, out)
		}
	}
	if out, code := run("inside"); code != 0 || !strings.HasPrefix(out, "f\t5\t") {
		t.Errorf("a link inside: %d %q", code, out)
	}
	// Another job holds the checkout: queued in front of this one, it isn't a replacement.
	write(".box/repo.checkout", "repo.20261124-180500-cd34\n")
	if out, code := run(""); code != 7 || strings.TrimSpace(out) != "repo.20261124-180500-cd34" {
		t.Errorf("in use: %d %q", code, out)
	}
	write(".box/"+job+".exit", "0")
	if out, code := run(""); code != 4 || strings.TrimSpace(out) != "repo.20261124-180500-cd34" {
		t.Errorf("replaced: %d %q", code, out)
	}
	for _, bad := range []string{"../etc", ".box", "."} {
		write(".box/"+job+".repo", bad+"\n")
		if _, code := run(""); code != 5 {
			t.Errorf(".repo %q: exit %d", bad, code)
		}
	}
}
