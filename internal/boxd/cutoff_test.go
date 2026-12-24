package boxd

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/jobrun"
	"github.com/a-Fig/agent-box/internal/mode"
)

// A throwaway whose upload was cut off goes as soon as its launch's reservation runs out (#641).
// One where a job started, or may have, and a repo box keep their usual time. The real scan reads
// a real directory, and the config is a launch's own.
func TestCutOffUploadFreesItsThrowaway(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("guest script runs on Linux")
	}
	bundle, old := ".box/"+expiryJob+".bundle", t0.Add(-time.Hour)
	const earlier = ".box/work.20261124-170000-beef"
	for _, tc := range []struct {
		name  string
		files []string // relative to /work
		fresh bool     // the bundle is still being written
		repo  bool
		gone  bool // no /work to read
		keep  time.Duration
	}{
		{name: "partial bundle", files: []string{bundle}},
		{name: "nothing sent"},
		{name: "upload still going", files: []string{bundle}, fresh: true, keep: jobrun.EndedKeep},
		{name: "queue start sent", files: []string{bundle, ".box/" + expiryJob + ".meta"}, keep: jobrun.EndedKeep},
		{name: "log only", files: []string{bundle, ".box/" + expiryJob + ".log"}, keep: jobrun.EndedKeep},
		{name: "wrapper died", files: []string{bundle, ".box/" + expiryJob + ".log", ".box/" + expiryJob + ".pid"}, keep: jobrun.EndedKeep},
		{name: "checkout only", files: []string{"widget/go.mod"}, keep: jobrun.EndedKeep},
		{name: "reused after a job", files: []string{bundle, earlier + ".log", earlier + ".pid", earlier + ".exit"}, keep: jobrun.EndedKeep},
		{name: "unreadable", gone: true, keep: jobrun.EndedKeep},
		{name: "repo box", files: []string{bundle}, repo: true, keep: idleTTL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "work")
			if !tc.gone {
				if err := os.Mkdir(root, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range tc.files {
				p := filepath.Join(root, name)
				body := "x"
				switch filepath.Ext(name) {
				case ".exit":
					body = "0\n"
				case ".pid":
					body = "999999999\n"
				}
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				if !tc.fresh {
					if err := os.Chtimes(p, old, old); err != nil {
						t.Fatal(err)
					}
				}
			}
			sz, _ := mode.LookupSize("small")
			flags, _ := jobrun.LaunchFlags(sz, t0.Add(idleTTL), !tc.repo, "-c", jobrun.SetupKey+"="+jobrun.SetupValue(expiryJob, t0))
			in := expiryBox("Running", "")
			for i := 1; i < len(flags); i++ {
				if key, value, ok := strings.Cut(flags[i], "="); ok && flags[i-1] == "-c" {
					in.Config[key] = value
				}
			}
			f := &fakeIncus{ins: []Instance{in}}
			inc := expiryScriptIncus{f, func(ctx context.Context, script string) ([]byte, error) {
				cmd := exec.CommandContext(ctx, "bash", "-s")
				cmd.Stdin = strings.NewReader(strings.ReplaceAll(script, "/work", root))
				return cmd.Output()
			}}
			reapAt(t, inc, t0.Add(jobrun.SetupTTL-time.Second))
			if got, _ := f.instance(in.Name); got.Config[jobrun.ExpiresKey] != jobrun.ProtectedExpiry {
				t.Fatalf("lost its protection inside the reservation: %v", got.Config)
			}
			now := t0.Add(jobrun.SetupTTL + time.Second)
			reapAt(t, inc, now)
			if got, _ := f.instance(in.Name); got.Config[jobrun.ExpiresKey] != now.Add(tc.keep).Format(time.RFC3339) {
				t.Fatalf("expires %s, want %s after now, %s", got.Config[jobrun.ExpiresKey], tc.keep, now.Format(time.RFC3339))
			}
			reapAt(t, inc, now.Add(time.Minute)) // the timer's next pass
			if _, ok := f.instance(in.Name); ok != (tc.keep > 0) {
				t.Fatalf("still there: %t", ok)
			}
		})
	}
}
