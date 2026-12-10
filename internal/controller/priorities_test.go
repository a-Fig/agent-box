package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func putPrioritiesRaw(t *testing.T, url, token, body string) (int, ErrorResponse) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, url+"/v1/fleet/priorities", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var er ErrorResponse
	json.NewDecoder(resp.Body).Decode(&er)
	return resp.StatusCode, er
}

func TestPrioritiesValidation(t *testing.T) {
	srv := httptest.NewServer(&MemServer{HostToken: "h", ClientToken: "c"})
	defer srv.Close()

	many := make([]string, MaxPriorityHosts+1)
	for i := range many {
		many[i] = fmt.Sprintf(`"h%d": 1`, i)
	}
	tests := []struct {
		name, body string
		status     int
		msg        string // part of the 400's message
	}{
		{"ok", `{"hosts": {"pc": 10, "modal": -2}, "by": "owner@example.com"}`, 200, ""},
		{"empty clears", `{"hosts": {}}`, 200, ""},
		{"bounds", `{"hosts": {"pc": 1000, "laptop": -1000}}`, 200, ""},
		{"integral float", `{"hosts": {"pc": 3.0}}`, 200, ""},
		{"missing hosts", `{"by": "x"}`, 400, "needs hosts"},
		{"null hosts", `{"hosts": null}`, 400, "needs hosts"},
		{"hosts array", `{"hosts": ["pc"]}`, 400, "needs hosts"},
		{"not json", `{hosts`, 400, "needs hosts"},
		{"by not string", `{"hosts": {}, "by": 7}`, 400, "needs hosts"},
		{"bad id", `{"hosts": {"PC": 1}}`, 400, "isn't a host ID"},
		{"long id", `{"hosts": {"` + strings.Repeat("a", 41) + `": 1}}`, 400, "isn't a host ID"},
		{"fraction", `{"hosts": {"pc": 1.5}}`, 400, "integer from -1000 to 1000"},
		{"too high", `{"hosts": {"pc": 1001}}`, 400, "integer from -1000 to 1000"},
		{"too low", `{"hosts": {"pc": -1001}}`, 400, "integer from -1000 to 1000"},
		{"null priority", `{"hosts": {"pc": null}}`, 400, "integer from -1000 to 1000"},
		{"string priority", `{"hosts": {"pc": "1"}}`, 400, "needs hosts"},
		{"too many", `{"hosts": {` + strings.Join(many, ",") + `}}`, 400, "at most 64"},
		{"long by", `{"hosts": {}, "by": "` + strings.Repeat("é", MaxPrioritiesBy+1) + `"}`, 400, "by is at most 100"},
		{"too large", `{"hosts": {}, "by": "` + strings.Repeat(" ", MaxPrioritiesBytes) + `"}`, 413, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, er := putPrioritiesRaw(t, srv.URL, "h", tt.body)
			if status != tt.status {
				t.Fatalf("status = %d (%+v), want %d", status, er, tt.status)
			}
			if status == 400 && (er.Error != "bad_request" || !strings.Contains(er.Message, tt.msg)) {
				t.Fatalf("error = %+v, want bad_request with %q", er, tt.msg)
			}
			if status == 413 && er.Error != "too_large" {
				t.Fatalf("error = %+v, want too_large", er)
			}
		})
	}
}

// by is trimmed, and a by of exactly 100 characters is taken.
func TestPrioritiesByTrimmed(t *testing.T) {
	srv := httptest.NewServer(&MemServer{HostToken: "h", ClientToken: "c"})
	defer srv.Close()
	c := &Client{URL: srv.URL, Token: "h"}
	p, err := c.PutPriorities(context.Background(), map[string]int{"pc": 1}, "  "+strings.Repeat("é", MaxPrioritiesBy)+"\n")
	if err != nil || p.By != strings.Repeat("é", MaxPrioritiesBy) {
		t.Fatalf("PutPriorities = %+v, %v", p, err)
	}
}

func TestFleetAndPrioritiesFixtures(t *testing.T) {
	var want Fleet
	if err := json.Unmarshal(readFixture(t, "fleet.json"), &want); err != nil {
		t.Fatal(err)
	}
	var wantPut Priorities
	if err := json.Unmarshal(readFixture(t, "priorities.json"), &wantPut); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(want.Priorities, wantPut) || len(wantPut.Hosts) != 2 || !want.CloudPause.Paused {
		t.Fatalf("fixtures disagree: fleet.json %+v, priorities.json %+v", want, wantPut)
	}

	now := *want.CloudPause.At
	ms := &MemServer{HostToken: "host-secret", ClientToken: "client-secret", Now: func() time.Time { return now }}
	srv := httptest.NewServer(ms)
	defer srv.Close()
	host := &Client{URL: srv.URL, Token: "host-secret"}
	client := &Client{URL: srv.URL, Token: "client-secret"}

	// Never set: not paused, and {"hosts": {}} rather than null.
	f, err := client.Fleet(context.Background())
	if err != nil || f.CloudPause.Paused || f.Priorities.Hosts == nil || len(f.Priorities.Hosts) != 0 || f.Priorities.At != nil {
		t.Fatalf("initial Fleet() = %+v, %v", f, err)
	}

	if _, err := host.SetCloudPause(context.Background(), true, want.CloudPause.By); err != nil {
		t.Fatal(err)
	}
	now = *wantPut.At
	// Only the host token sets it, as the pause: agents hold the client token.
	var ae *APIError
	if _, err := client.PutPriorities(context.Background(), map[string]int{"laptop": 5}, "agent"); !errors.As(err, &ae) || ae.Status != 403 {
		t.Fatalf("client PutPriorities = %v, want 403", err)
	}
	got, err := host.PutPriorities(context.Background(), wantPut.Hosts, wantPut.By)
	if err != nil || !reflect.DeepEqual(got, wantPut) {
		t.Fatalf("PutPriorities = %+v, %v; want %+v", got, err, wantPut)
	}
	for _, c := range []*Client{host, client} {
		f, err := c.Fleet(context.Background())
		if err != nil || !reflect.DeepEqual(f, want) {
			t.Fatalf("Fleet() = %+v, %v; want %+v", f, err, want)
		}
	}

	// Neither route answers without a token, or with a wrong one.
	for _, tok := range []string{"", "nope"} {
		anon := &Client{URL: srv.URL, Token: tok}
		if _, err := anon.Fleet(context.Background()); !errors.As(err, &ae) || ae.Status != 401 {
			t.Fatalf("Fleet() with %q = %v, want 401", tok, err)
		}
		if _, err := anon.PutPriorities(context.Background(), nil, ""); !errors.As(err, &ae) || ae.Status != 401 {
			t.Fatalf("PutPriorities() with %q = %v, want 401", tok, err)
		}
	}

	// A nil list clears it.
	cleared, err := host.PutPriorities(context.Background(), nil, "")
	if err != nil || cleared.Hosts == nil || len(cleared.Hosts) != 0 || cleared.By != "" {
		t.Fatalf("clearing PutPriorities = %+v, %v", cleared, err)
	}
}

// A manager on a host keeps the list across restarts.
func TestPrioritiesFileSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "priorities.json")
	first := httptest.NewServer(&MemServer{HostToken: "h", ClientToken: "c", PrioritiesFile: path})
	if _, err := (&Client{URL: first.URL, Token: "h"}).PutPriorities(context.Background(), map[string]int{"pc": 10, "modal": -2}, "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	first.Close()

	second := httptest.NewServer(&MemServer{HostToken: "h", ClientToken: "c", PrioritiesFile: path})
	defer second.Close()
	f, err := (&Client{URL: second.URL, Token: "h"}).Fleet(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	p := f.Priorities
	if !reflect.DeepEqual(p.Hosts, map[string]int{"pc": 10, "modal": -2}) || p.By != "owner@example.com" || p.At == nil {
		t.Fatalf("priorities after restart = %+v", p)
	}
}

func TestPrioritiesFileMissingIsEmpty(t *testing.T) {
	srv := httptest.NewServer(&MemServer{HostToken: "h", ClientToken: "c", PrioritiesFile: filepath.Join(t.TempDir(), "none.json")})
	defer srv.Close()
	f, err := (&Client{URL: srv.URL, Token: "c"}).Fleet(context.Background())
	if err != nil || f.Priorities.Hosts == nil || len(f.Priorities.Hosts) != 0 {
		t.Fatalf("Fleet = %+v, %v; want an empty list", f, err)
	}
}

// A saved list or pause that can't be read is an error, never "no priorities" or "not paused".
func TestFleetUnreadableFilesAre500(t *testing.T) {
	dir := t.TempDir()
	garbled := filepath.Join(dir, "garbled.json")
	if err := os.WriteFile(garbled, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, ms := range map[string]*MemServer{
		"priorities": {HostToken: "h", ClientToken: "c", PrioritiesFile: garbled},
		"pause":      {HostToken: "h", ClientToken: "c", PauseFile: garbled},
		// A directory can't be read as a file.
		"unreadable": {HostToken: "h", ClientToken: "c", PrioritiesFile: dir},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(ms)
			defer srv.Close()
			_, err := (&Client{URL: srv.URL, Token: "c"}).Fleet(context.Background())
			var ae *APIError
			if !errors.As(err, &ae) || ae.Status != http.StatusInternalServerError || ae.Code != "internal" {
				t.Fatalf("Fleet error = %v, want HTTP 500", err)
			}
		})
	}
}

// A list that can't be saved doesn't change: the caller sees the error and the old list holds.
func TestPrioritiesFileUnwritableKeepsOldList(t *testing.T) {
	path := filepath.Join(t.TempDir(), "priorities.json")
	srv := httptest.NewServer(&MemServer{HostToken: "h", ClientToken: "c", PrioritiesFile: path})
	defer srv.Close()
	c := &Client{URL: srv.URL, Token: "h"}
	if _, err := c.PutPriorities(context.Background(), map[string]int{"pc": 1}, ""); err != nil {
		t.Fatal(err)
	}
	// A directory that isn't empty where the file goes: the rename onto it fails.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "keep"), 0o700); err != nil {
		t.Fatal(err)
	}
	var ae *APIError
	if _, err := c.PutPriorities(context.Background(), map[string]int{"pc": 2}, ""); !errors.As(err, &ae) || ae.Status != 500 {
		t.Fatalf("PutPriorities onto a directory = %v, want 500", err)
	}
	f, err := c.Fleet(context.Background())
	if err != nil || !reflect.DeepEqual(f.Priorities.Hosts, map[string]int{"pc": 1}) {
		t.Fatalf("Fleet = %+v, %v; want the old list", f, err)
	}
}
