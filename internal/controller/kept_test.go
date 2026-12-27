package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestKeptFiles(t *testing.T) {
	var f Fleet
	if err := json.Unmarshal(readFixture(t, "fleet-kept.json"), &f); err != nil || !f.KeptFiles {
		t.Fatalf("fleet-kept.json: %+v, %v", f, err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer c" {
			t.Errorf("%s without the token", r.URL)
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/kept/lantern.1":
			var b KeptRequest
			if json.NewDecoder(r.Body).Decode(&b); b.KeepSec != 172800 {
				t.Errorf("asked %+v", b)
			}
			io.WriteString(w, `{"url":"https://ctl/v1/kept/lantern.1?sig=a"}`)
		case "POST /v1/kept/lantern.2":
			io.WriteString(w, `{}`)
		case "GET /v1/kept/lantern.1":
			io.WriteString(w, "archive")
		default:
			w.WriteHeader(404)
			io.WriteString(w, `{"error":"not_found","message":"no kept files"}`)
		}
	}))
	defer srv.Close()
	c, ctx := &Client{URL: srv.URL, Token: "c"}, context.Background()
	if u, err := c.KeptUpload(ctx, "lantern.1", 48*time.Hour); err != nil || u != "https://ctl/v1/kept/lantern.1?sig=a" {
		t.Errorf("KeptUpload = %q, %v", u, err)
	}
	if u, err := c.KeptUpload(ctx, "lantern.2", time.Hour); err == nil {
		t.Errorf("KeptUpload without an address = %q", u)
	}
	resp, err := c.Kept(ctx, "lantern.1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); string(b) != "archive" {
		t.Errorf("Kept = %q", b)
	}
	var ae *APIError
	if _, err := c.Kept(ctx, "lantern.3"); !errors.As(err, &ae) || ae.Status != 404 {
		t.Errorf("Kept of none = %v", err)
	}
}
