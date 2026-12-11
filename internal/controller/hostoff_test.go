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

func TestHostOffFixtures(t *testing.T) {
	var want Fleet
	if err := json.Unmarshal(readFixture(t, "fleet-off.json"), &want); err != nil {
		t.Fatal(err)
	}
	var change HostOffChange
	if err := json.Unmarshal(readFixture(t, "host-off.json"), &change); err != nil {
		t.Fatal(err)
	}
	ms := &MemServer{HostToken: "h", ClientToken: "c", Now: func() time.Time { return *change.At }}
	srv := httptest.NewServer(ms)
	defer srv.Close()
	host, client := &Client{URL: srv.URL, Token: "h"}, &Client{URL: srv.URL, Token: "c"}
	ctx := context.Background()

	// Agents hold the client token, and it can't turn a host off or on.
	var ae *APIError
	if _, err := client.SetHostOff(ctx, "pc", true, "agent"); !errors.As(err, &ae) || ae.Status != 403 {
		t.Fatalf("client SetHostOff = %v, want 403", err)
	}
	if _, err := (&Client{URL: srv.URL}).SetHostOff(ctx, "pc", true, ""); !errors.As(err, &ae) || ae.Status != 401 {
		t.Fatalf("SetHostOff without a token = %v, want 401", err)
	}
	got, err := host.SetHostOff(ctx, "pc", true, "  "+change.By+" ")
	if err != nil || !reflect.DeepEqual(got, change) {
		t.Fatalf("SetHostOff = %+v, %v; want %+v", got, err, change)
	}
	f, err := client.Fleet(ctx)
	if err != nil || !reflect.DeepEqual(f, want) {
		t.Fatalf("Fleet() = %+v, %v; want %+v", f, err, want)
	}

	// One host's change leaves the others, and the tier list, alone.
	if _, err := host.PutPriorities(ctx, map[string]int{"pc": 3}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := host.SetHostOff(ctx, "modal", true, ""); err != nil {
		t.Fatal(err)
	}
	if on, err := host.SetHostOff(ctx, "pc", false, "owner"); err != nil || *on.Off {
		t.Fatalf("turning pc on = %+v, %v", on, err)
	}
	if f, err = client.Fleet(ctx); err != nil || len(f.Off) != 1 || f.Off["modal"].At == nil || f.Priorities.Hosts["pc"] != 3 {
		t.Fatalf("Fleet() = %+v, %v; want modal off alone", f, err)
	}
}

func TestHostOffValidation(t *testing.T) {
	srv := httptest.NewServer(&MemServer{HostToken: "h", ClientToken: "c"})
	defer srv.Close()
	put := func(id, body string) (int, string) {
		req, _ := http.NewRequest(http.MethodPut, srv.URL+"/v1/hosts/"+id+"/off", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer h")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var er ErrorResponse
		json.NewDecoder(resp.Body).Decode(&er)
		return resp.StatusCode, er.Message
	}
	for _, tc := range []struct {
		id, body string
		status   int
		msg      string
	}{
		{"pc", `{"off": true}`, 200, ""},
		{"pc", `{}`, 400, "boolean off"},
		{"pc", `{"off": null}`, 400, "boolean off"},
		{"pc", `{"off": "true"}`, 400, "boolean off"},
		{"pc", `{"off": true, "by": 7}`, 400, "boolean off"},
		{"pc", `{off`, 400, "boolean off"},
		{"PC", `{"off": true}`, 400, "host ID"},
		{"pc", `{"off": true, "by": "` + strings.Repeat("é", 101) + `"}`, 400, "by is at most 100"},
		{"pc", `{"off": true, "by": "` + strings.Repeat(" ", 5000) + `"}`, 413, "limit"},
	} {
		if status, msg := put(tc.id, tc.body); status != tc.status || !strings.Contains(msg, tc.msg) {
			t.Errorf("PUT %s %.40s = %d %q, want %d %q", tc.id, tc.body, status, msg, tc.status, tc.msg)
		}
	}
	for i := range MaxOffHosts - 1 { // pc is off already
		if status, msg := put(fmt.Sprintf("h%d", i), `{"off": true}`); status != 200 {
			t.Fatalf("host %d: %d %s", i, status, msg)
		}
	}
	if status, msg := put("one-more", `{"off": true}`); status != 400 || !strings.Contains(msg, "64 hosts are off") {
		t.Errorf("a 65th host off = %d %q", status, msg)
	}
	if status, _ := put("pc", `{"off": false}`); status != 200 {
		t.Errorf("turning one on at the limit = %d", status)
	}
}

func TestOffFile(t *testing.T) {
	ctx := context.Background()
	serve := func(path string) *Client {
		srv := httptest.NewServer(&MemServer{HostToken: "h", ClientToken: "c", OffFile: path})
		t.Cleanup(srv.Close)
		return &Client{URL: srv.URL, Token: "h"}
	}
	path := filepath.Join(t.TempDir(), "hosts-off.json")
	if f, err := serve(path).Fleet(ctx); err != nil || len(f.Off) != 0 {
		t.Fatalf("without a file: %+v, %v", f, err)
	}
	if _, err := serve(path).SetHostOff(ctx, "pc", true, "owner"); err != nil {
		t.Fatal(err)
	}
	// A restart keeps it, and the next change starts from what the file holds.
	if _, err := serve(path).SetHostOff(ctx, "modal", true, ""); err != nil {
		t.Fatal(err)
	}
	if f, err := serve(path).Fleet(ctx); err != nil || len(f.Off) != 2 || f.Off["pc"].By != "owner" {
		t.Fatalf("after restarts: %+v, %v", f, err)
	}

	// One that can't be read is an error, and isn't written over.
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	var ae *APIError
	if _, err := serve(path).Fleet(ctx); !errors.As(err, &ae) || ae.Status != 500 {
		t.Errorf("Fleet with a bad file = %v, want 500", err)
	}
	if _, err := serve(path).SetHostOff(ctx, "modal", false, ""); !errors.As(err, &ae) || ae.Status != 500 {
		t.Errorf("SetHostOff with a bad file = %v, want 500", err)
	}
	if b, _ := os.ReadFile(path); string(b) != "{not json" {
		t.Errorf("the bad file was replaced with %s", b)
	}
}
