package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/a-Fig/agent-box/internal/dash"
)

const labelHosts = `{"hosts":[{"name":"pc","remote":"pc","project":"agents","dashboard_url":"https://pc.example.ts.net"},` +
	`{"name":"den","remote":"den","project":"agents","dashboard_url":"https://den.example.ts.net/"},` +
	`{"name":"modal","kind":"modal","endpoint":"https://modal.example","token_file":"t.json"}]}`

func TestHostsSetLabelPostsTheHostsRenameControl(t *testing.T) {
	a, dir, out, errb := connTestApp(t, labelHosts, nil)
	var asked []string
	var sent dash.NameBody
	a.HTTP = func(r *http.Request) (*http.Response, error) {
		asked = append(asked, r.Method+" "+r.URL.String())
		if r.Header.Get(dash.ControlHeader) != "1" || r.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("headers %v", r.Header)
		}
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":"den"}`))}, nil
	}
	if c := run(context.Background(), a, []string{"hosts", "set", "den", "--label", "  Den PC "}, nil); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	if len(asked) != 1 || asked[0] != "POST https://den.example.ts.net/api/machine/name" || sent.Name != "Den PC" {
		t.Fatalf("asked %v, sent %+v", asked, sent)
	}
	if out.String() != "den is labelled \"Den PC\"\n" {
		t.Fatalf("said %q", out)
	}

	out.Reset()
	if c := run(context.Background(), a, []string{"hosts", "set", "den", "--label", ""}, nil); c != 0 || sent.Name != "" || out.String() != "den's label cleared\n" {
		t.Fatalf("clear: exit %d, sent %+v, said %q %s", c, sent, out, errb)
	}

	// With another flag, hosts.json changes first, then the label.
	asked = nil
	if c := run(context.Background(), a, []string{"hosts", "set", "den", "--priority", "2", "--label", "Den"}, nil); c != 0 || len(asked) != 1 {
		t.Fatalf("with priority: exit %d, asked %v: %s", c, asked, errb)
	}
	if _, hosts := readHostsJSON(t, dir); hosts[1]["priority"] != 2.0 {
		t.Fatalf("hosts.json: %v", hosts)
	}
}

func TestHostsSetLabelRefusals(t *testing.T) {
	a, _, _, errb := connTestApp(t, labelHosts, nil)
	a.HTTP = func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 502, Body: io.NopCloser(strings.NewReader(`{"error":"incus said no","code":"incus"}`))}, nil
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"den", "--label", strings.Repeat("x", 41)}, "at most 40 characters"},
		{[]string{"den", "--label", "two\nlines"}, "on one line"},
		{[]string{"modal", "--label", "Cloud"}, "modal has no boxd to ask"},
		{[]string{"nope", "--label", "X"}, `no host named "nope"`},
		{[]string{"pc", "--label", "X"}, "pc: incus said no"},
		{[]string{"den", "--priority", "4", "--label", "X"}, "the other changes are saved, the label isn't: den: incus said no"},
	} {
		errb.Reset()
		if c := run(context.Background(), a, append([]string{"hosts", "set"}, tc.args...), nil); c != 1 || !strings.Contains(errb.String(), tc.want) {
			t.Errorf("%v: exit %d: %s", tc.args, c, errb)
		}
	}
}

func TestHostsSetBadLabelChangesNothingElse(t *testing.T) {
	a, dir, _, errb := connTestApp(t, labelHosts, nil)
	a.HTTP = func(r *http.Request) (*http.Response, error) {
		t.Fatalf("asked %s", r.URL)
		return nil, nil
	}
	if c := run(context.Background(), a, []string{"hosts", "set", "den", "--priority", "2", "--label", strings.Repeat("x", 41)}, nil); c != 1 || !strings.Contains(errb.String(), "at most 40") {
		t.Fatalf("exit %d: %s", c, errb)
	}
	if _, hosts := readHostsJSON(t, dir); hosts[1]["priority"] != nil {
		t.Fatalf("hosts.json changed: %v", hosts)
	}
}

func TestHostsSetLabelOnTheDefaultHost(t *testing.T) {
	setupConfigDir(t) // no hosts.json
	a, out := testApp(&fakePC{t: t})
	a.dashboardURL = "https://pc.example.ts.net"
	var asked string
	a.HTTP = func(r *http.Request) (*http.Response, error) {
		asked = r.Method + " " + r.URL.String()
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	}
	if c := run(context.Background(), a, []string{"hosts", "set", "pc", "--label", "PC"}, nil); c != 0 || asked != "POST https://pc.example.ts.net/api/machine/name" {
		t.Fatalf("exit %d, asked %q: %s", c, asked, out)
	}
}

func TestLabelIsInAdvancedHelpOnly(t *testing.T) {
	if strings.Contains(usageText(), "--label") || !strings.Contains(advancedUsage, "box hosts set <name> --label") {
		t.Errorf("--label belongs in box help advanced, not box help")
	}
}
