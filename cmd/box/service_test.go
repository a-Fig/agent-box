package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/a-Fig/agent-box/internal/jobrun"
)

// serviceApp is an App whose fake PC records the service install instead of
// running it, and fails it with installErr.
func serviceApp(t *testing.T, installErr error) (*App, *fakePC, *[]string, func() string) {
	f := &fakePC{t: t}
	a, out := testApp(f)
	var install []string
	a.R = lookupRunner(func(ctx context.Context, cmd Cmd) (Result, error) {
		if n := len(cmd.Args); n > 3 && cmd.Args[n-3] == "box-service" {
			install = cmd.Args
			if installErr != nil {
				return Result{}, installErr
			}
			return Result{}, nil
		}
		return f.Run(ctx, cmd)
	})
	return a, f, &install, out.String
}

func TestServiceAddLaunchesABoxWithNoExpiryThatRunsTheCommand(t *testing.T) {
	a, f, install, out := serviceApp(t, nil)
	a.dashboardURL = "https://pc.example.ts.net"
	a.HTTP = func(r *http.Request) (*http.Response, error) {
		body := `{"boxes":[{"name":"search","port":8080,"publicPort":7800,"service":true}]}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	cmd := []string{"docker", "run", "--rm", "-p", "8080:8080", "some/image", "--flag=a b"}
	if err := a.ServiceAdd(context.Background(), "search", "", "", 8080, cmd); err != nil {
		t.Fatal(err)
	}
	cfg := f.inst("pc:search").Config
	if cfg[jobrun.ServiceKey] != "true" || cfg[expiresKey] != "" || cfg["user.box.size"] != "small" || cfg[jobrun.PortKey] != "8080" {
		t.Fatalf("config %v", cfg)
	}
	n := len(*install)
	if n == 0 || (*install)[n-2] != `'docker' 'run' '--rm' '-p' '8080:8080' 'some/image' '--flag=a b'` ||
		!strings.Contains((*install)[n-1], "Restart=always") || !strings.Contains((*install)[n-4], "systemctl enable --now box-service.service") {
		t.Fatalf("install %q", *install)
	}
	want := "service box search runs: docker run --rm -p 8080:8080 some/image '--flag=a b'\nhttps://pc.example.ts.net:7800/ -> port 8080 of search"
	if !strings.HasPrefix(out(), want) {
		t.Fatalf("said %q", out())
	}

	// box ls says it never expires.
	if err := a.Ls(context.Background()); err != nil || !strings.Contains(out(), "never (service)") {
		t.Fatalf("ls: %v, %q", err, out())
	}
}

func TestServiceAddLeavesAnExpiryWhenTheServiceDoesNotStart(t *testing.T) {
	a, f, _, _ := serviceApp(t, errors.New("connection reset"))
	err := a.ServiceAdd(context.Background(), "search", "medium", "", 0, []string{"sleep infinity"})
	if err == nil || !strings.Contains(err.Error(), "deleted in 10 minutes") {
		t.Fatalf("err %v", err)
	}
	if cfg := f.inst("pc:search").Config; cfg[expiresKey] == "" || cfg[jobrun.ServiceKey] != "" || cfg["user.box.size"] != "medium" {
		t.Fatalf("a box whose service never started must expire and not be a service: %v", cfg)
	}

	a, _, _, _ = serviceApp(t, nil)
	if err := a.ServiceAdd(context.Background(), "g", "gpu", "", 0, []string{"true"}); err == nil || len(f.insts) != 1 {
		t.Fatalf("a GPU service: %v", err)
	}
}

func TestServiceAddTakesTheCommandAfterTheDashes(t *testing.T) {
	a, f, install, _ := serviceApp(t, nil)
	// -m and 8080 are the command's, though box has flags too.
	args := []string{"service", "add", "search", "--size", "medium", "--", "python3", "-m", "http.server", "8080"}
	if code := run(context.Background(), a, args, nil); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if n := len(*install); n == 0 || (*install)[n-2] != `'python3' '-m' 'http.server' '8080'` || f.inst("pc:search").Config["user.box.size"] != "medium" {
		t.Fatalf("install %q", *install)
	}
	for _, bad := range [][]string{
		{"service", "add", "search", "python3"},      // no --
		{"service", "add", "search", "--"},           // no command
		{"service", "add", "--", "python3"},          // no name
		{"service", "rm", "search", "--", "python3"}, // only add exists
	} {
		if code := run(context.Background(), a, bad, nil); code != 2 || len(f.insts) != 1 {
			t.Fatalf("%q: exit %d, %d boxes", bad, code, len(f.insts))
		}
	}
}
