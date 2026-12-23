package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestMachineNameIsTheReposAndTheCheckouts(t *testing.T) {
	home := filepath.ToSlash(t.TempDir())
	clone, worktree := home+"/projects/My.Repo", home+"/worktrees/My.Repo/t3-1234"
	for _, d := range []string{clone + "/.git", clone + "/cmd/box", worktree + "/docs"} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, worktree+"/.git", "gitdir: "+clone+"/.git/worktrees/t3-1234\n")
	a, b := machineName(clone), machineName(worktree)
	want := regexp.MustCompile(`^s-my-repo-[0-9a-f]{6}$`)
	if a == b || !want.MatchString(a) || !want.MatchString(b) {
		t.Fatalf("names %s and %s", a, b)
	}
	if n := machineName("/home/ubuntu/projects/" + strings.Repeat("x", 80)); len(n) > 63 || !validBox.MatchString(n) {
		t.Fatalf("name %q isn't a box name", n)
	}
}

func TestAgentSetupStaysInTheSessionsBox(t *testing.T) {
	for cmd, want := range map[string]bool{
		"SNAPSHOT_FILE=/home/ubuntu/.claude/shell-snapshots/x.sh\nsource ~/.bashrc": true,
		"source x.sh && env":        true,
		"go test ./...":             false,
		"env | grep PATH":           false,
		"eval 'ls' && pwd -P >| /x": false,
	} {
		if got := agentSetup([]string{"-c", "-l", cmd}); got != want {
			t.Errorf("%q: setup %v", cmd, got)
		}
	}
	if agentSetup(nil) {
		t.Error("a terminal counts as setup")
	}
}

func TestMachineEnvLeavesLoginsAndTheSessionsBoxsOwnBehind(t *testing.T) {
	got := machineEnv([]string{"HOME=/x", "PATH=/x", "CLAUDE_CODE_OAUTH_TOKEN=t", "GH_TOKEN=t", "ANTHROPIC_API_KEY=t", "T3CODE_PORT=3773",
		"MY_SECRET=t", "CI=1", "CLAUDECODE=1", "FOO=a b", "BASH_FUNC_f%%=() { :; }"})
	if want := []string{"CI=1", "CLAUDECODE=1", "FOO=a b"}; !slices.Equal(got, want) {
		t.Fatalf("env %q", got)
	}
}

func TestOnMachinePassesArgumentsUntouched(t *testing.T) {
	argv := onMachine(sessionsConfig{Remote: "pc", Project: "agents"}, "s-repo-123456", "/home/ubuntu/projects/repo", []string{"CI=1"}, []string{"-c", `echo "$1" 'a b'`, "x"})
	want := `incus exec pc:s-repo-123456 --project agents --cwd /home/ubuntu/projects/repo --env CI=1 `
	if !strings.HasPrefix(strings.Join(argv, " "), want) || !slices.Equal(argv[len(argv)-3:], []string{"-c", `echo "$1" 'a b'`, "x"}) {
		t.Fatalf("argv %q", argv)
	}
}

func TestSessionsLoginSendsTheTokenOnStdinOnly(t *testing.T) {
	f := &fakePC{t: t, insts: []instance{{Name: "sessions", Status: "Running"}}}
	a, out := testApp(f)
	var sent string
	a.R = lookupRunner(func(ctx context.Context, cmd Cmd) (Result, error) {
		if slices.Contains(cmd.Args, "exec") {
			b, _ := io.ReadAll(cmd.Stdin)
			sent = string(b)
			if strings.Contains(strings.Join(cmd.Args, " "), "sk-ant-oat") {
				t.Error("the token is in the command line")
			}
			return Result{}, nil
		}
		return f.Run(ctx, cmd)
	})
	if code := run(context.Background(), a, []string{"sessions", "login", "--token-in", "-"}, strings.NewReader("sk-ant-oat01-abc_\n  DEF-9\n")); code != 0 || sent != "sk-ant-oat01-abc_DEF-9\n" {
		t.Fatalf("exit %d, sent %q, said %q", code, sent, out)
	}
	sent = ""
	if code := run(context.Background(), a, []string{"sessions", "login", "--token-in", "-"}, strings.NewReader("sk-ant-api03-x")); code != 1 || sent != "" {
		t.Fatalf("an API key was taken: exit %d, sent %q", code, sent)
	}
}

func TestSessionsAddRefusesOddURLs(t *testing.T) {
	f := &fakePC{t: t, insts: []instance{{Name: "sessions", Status: "Running"}}}
	a, _ := testApp(f)
	var got []string
	a.R = lookupRunner(func(ctx context.Context, cmd Cmd) (Result, error) {
		if slices.Contains(cmd.Args, "exec") {
			got = cmd.Args[len(cmd.Args)-2:]
			return Result{}, nil
		}
		return f.Run(ctx, cmd)
	})
	for _, u := range []string{"https://me:hunter2@github.com/a/b", "--upload-pack=x", "/etc", "https://github.com/a/b c", "https://github.com/a/.git"} {
		if err := a.SessionsAdd(context.Background(), u); err == nil || got != nil {
			t.Errorf("%s: err %v, ran %q", u, err, got)
		}
	}
	if err := a.SessionsAdd(context.Background(), "git@github.com:you/repo.git"); err != nil || !slices.Equal(got, []string{"https://github.com/you/repo.git", "repo"}) {
		t.Fatalf("err %v, ran %q", err, got)
	}
}

func TestSessionsUpLeavesAnotherBoxNamedSessionsAlone(t *testing.T) {
	f := &fakePC{t: t, insts: []instance{{Name: "sessions", Status: "Running"}}}
	a, _ := testApp(f)
	err := a.SessionsUp(context.Background(), sessionsUpOpts{Size: "small", MachineSize: "small", Binary: "box"})
	if err == nil || !strings.Contains(err.Error(), "isn't for cloud sessions") {
		t.Fatalf("err %v", err)
	}
	if err := a.SessionsDown(context.Background(), false); err != nil || f.names() != "sessions" {
		t.Fatalf("down: %v, left %q", err, f.names())
	}
}
