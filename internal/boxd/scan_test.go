package boxd

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// scanScript itself, in bash: a job boxd recorded as ended that has its .exit is answered
// without being read; one without (died or lost) is still read; the rest as before.
func TestScanScriptSkipsEndedJobs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs bash and /proc")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	dir := t.TempDir()
	write := func(name, s string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const (
		ended = "repo.20261201-100000-aa" // recorded as ended, exited
		died  = "repo.20261201-100001-bb" // recorded as ended, no .exit
		fresh = "repo.20261201-100002-cc" // not recorded, exited
	)
	write(ended+".log", "old output\n")
	write(ended+".exit", "0\n")
	write(died+".log", "lost\n")
	write(died+".pid", "999999999\n") // no such process
	write(fresh+".log", "new output\n")
	write(fresh+".exit", "3\n")
	write(fresh+".times", "0 1200 45000\n")

	script := strings.Replace(scanScript, "cd "+jobDir+" ", "cd "+dir+" ", 1)
	if script == scanScript {
		t.Fatal("scanScript no longer cds into jobDir")
	}
	skip := map[string]bool{ended: true, died: true}
	out, err := exec.Command("bash", "-c", script, "boxd", ended, died).Output()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if !strings.Contains(string(out), "J "+ended+" done - 0 - - -\n") {
		t.Errorf("ended job was read:\n%s", out)
	}
	jobs := parseScan(out, skip)
	if len(jobs) != 3 {
		t.Fatalf("%d jobs:\n%s", len(jobs), out)
	}
	byJob := map[string]scanned{}
	for _, s := range jobs {
		byJob[s.Job] = s
	}
	if s := byJob[ended]; !s.Skipped || s.State != "done" || s.Exit != nil || s.EndedAt != nil {
		t.Errorf("ended: %+v", s)
	}
	if s := byJob[died]; !s.Skipped || s.State != "died" {
		t.Errorf("died: %+v", s)
	}
	if s := byJob[fresh]; s.Skipped || s.State != "done" || s.Exit == nil || *s.Exit != 3 || s.EndedAt == nil ||
		s.Tail != "new output\n" || !slices.Equal(s.Times, []int64{0, 1200, 45000}) {
		t.Errorf("fresh: %+v", s)
	}

	// A delete's probe leaves the ended job to the history, which has its real end: the scan's
	// placeholder has none, which would read as ending now.
	w := &Watcher{Now: time.Now}
	in := Instance{Name: "repo", Status: "Running", CreatedAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)}
	var warn []string
	for _, j := range w.probedJobs(in, jobs) {
		if active, recent := j.DeleteClass(w.Now()); active || recent {
			warn = append(warn, j.ID)
		}
	}
	if len(warn) != 1 || warn[0] != "20261201-100002-cc" {
		t.Errorf("jobs a delete warns of: %v", warn)
	}
}
