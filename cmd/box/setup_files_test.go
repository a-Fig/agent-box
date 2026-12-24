package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/a-Fig/agent-box/provision"
)

func TestSetupFiles(t *testing.T) {
	a, out := testApp(nil)
	dir := filepath.Join(t.TempDir(), "new", "agent-box-host")
	script := filepath.Join(dir, "setup-host.sh")
	for range 2 { // again, over a copy from an older box
		if code := run(context.Background(), a, []string{"setup", "files", dir}, nil); code != 0 {
			t.Fatalf("exit %d: %s", code, out)
		}
		got, err := os.ReadFile(script)
		want, _ := provision.FS.ReadFile("setup-host.sh")
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("setup-host.sh isn't the embedded one (%v)", err)
		}
		if st, _ := os.Stat(script); runtime.GOOS != "windows" && st.Mode().Perm() != 0o755 {
			t.Errorf("setup-host.sh has mode %v", st.Mode())
		}
		write(t, script, "old")
	}
	if !isFile(filepath.Join(dir, "systemd", "agent-box-reaper.timer")) {
		t.Error("the units are missing")
	}
	mustContain(t, out.String(), dir, "Nothing has run yet")
	for _, args := range [][]string{{"setup", "files"}, {"setup", "files", dir, "more"}} {
		if code := run(context.Background(), a, args, nil); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}
