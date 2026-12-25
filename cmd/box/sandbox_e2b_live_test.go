package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/a-Fig/agent-box/internal/mode"
)

// TestE2BLive runs the provider against a real account, whose key is in the file AGENT_BOX_E2B_KEY_FILE
// names. It costs a few cents and ends every sandbox it makes.
func TestE2BLive(t *testing.T) {
	file := os.Getenv("AGENT_BOX_E2B_KEY_FILE")
	if file == "" {
		t.Skip("AGENT_BOX_E2B_KEY_FILE names no key")
	}
	key, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
	defer cancel()
	p := newE2B(fleetHost{Endpoint: e2bEndpoint}, map[string]string{"X-API-Key": strings.TrimSpace(string(key))}, cloudHTTPClient.Do)
	began := time.Now()
	step := func(f string, a ...any) { t.Logf("%6.1fs "+f, append([]any{time.Since(began).Seconds()}, a...)...) }
	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		step("%s", what)
	}

	must("the key works", p.check(ctx))
	small, _ := mode.LookupSize("small")
	img, err := p.image(ctx, small)
	must("template "+img, err)
	_, err = p.image(ctx, small)
	must("found the template again", err)

	spec := sandboxSpec{Job: fmt.Sprintf("live.%d", time.Now().UnixNano()), Size: small, Image: img, TTL: 5 * time.Minute}
	s, err := p.create(ctx, spec)
	must("created "+s.ID, err)
	defer func() {
		if err := p.kill(context.Background(), s); err != nil {
			t.Errorf("STILL RUNNING, end it in the console: %s: %v", s.ID, err)
		}
	}()
	again, err := p.create(ctx, spec)
	must("created again", err)
	if again.ID != s.ID {
		t.Errorf("a second create made %s", again.ID)
		defer p.kill(context.Background(), again)
	}

	run := func(script string, want int) string {
		t.Helper()
		out, code, err := p.exec(ctx, s, script)
		if err != nil || code != want {
			t.Fatalf("%s: exit %d, %v: %s", script, code, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	step("in it: %s", run("id -un; nproc; free -m | awk '/Mem/{print $2}'; df -h / | tail -1; go version; node --version; uv --version; git --version; uname -r", 0))
	run("exit 3", 3)

	// A job is a detached child that has to outlive the exec that starts it.
	run("mkdir -p /box; setsid nohup bash -c 'sleep 8; echo done > /box/late' >/dev/null 2>&1 </dev/null &", 0)
	step("detached start answered")
	run("sleep 10; grep -q done /box/late", 0)
	step("the detached child finished after its exec ended")

	big := bytes.Repeat([]byte("agent-box\x00\r\n\xff"), 1<<20) // 13 MiB
	must("wrote 13 MiB", p.write(ctx, s, "/box/new dir/big.bin", bytes.NewReader(big)))
	get := func() {
		t.Helper()
		r, err := p.read(ctx, s, "/box/new dir/big.bin")
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if got, err := io.ReadAll(r); err != nil || !bytes.Equal(got, big) {
			t.Errorf("read back %d bytes of %d, %v", len(got), len(big), err)
		}
	}
	get()
	step("read it back")

	must("extended", p.extend(ctx, s, 10*time.Minute))
	listed := func() (job string) {
		t.Helper()
		all, err := p.list(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range all {
			if i.Ref.ID == s.ID {
				job = i.Job
			}
		}
		return job
	}
	if got := listed(); got != spec.Job {
		t.Errorf("listed as %q", got)
	}
	must("paused", p.keep(ctx, s, 5*time.Minute))
	must("paused again", p.keep(ctx, s, 5*time.Minute))
	if got := listed(); got != spec.Job {
		t.Errorf("listed after the pause as %q", got)
	}
	get()
	step("read it from the paused sandbox")
	must("killed", p.kill(ctx, s))
	must("killed again", p.kill(ctx, s))
	if got := listed(); got != "" {
		t.Errorf("still listed after the kill")
	}
	if _, err = p.read(ctx, s, "/box/late"); !errors.Is(err, errSandboxGone) {
		t.Errorf("reading a killed sandbox: %v", err)
	}
}
