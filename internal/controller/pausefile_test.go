package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// A manager on a host keeps the cloud pause across restarts (#357): a pause set before a restart
// is still set after it.
func TestMemServerPauseFileSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cloud-pause.json")
	first := httptest.NewServer(&MemServer{HostToken: "h", ClientToken: "c", PauseFile: path})
	host := &Client{URL: first.URL, Token: "h"}
	if _, err := host.SetCloudPause(context.Background(), true, "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	first.Close()

	second := httptest.NewServer(&MemServer{HostToken: "h", ClientToken: "c", PauseFile: path})
	defer second.Close()
	p, err := (&Client{URL: second.URL, Token: "c"}).CloudPause(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !p.Paused || p.By != "owner@example.com" || p.At == nil {
		t.Fatalf("pause after restart = %+v, want paused by owner@example.com", p)
	}
}

func TestMemServerPauseFileMissingIsUnpaused(t *testing.T) {
	srv := httptest.NewServer(&MemServer{HostToken: "h", ClientToken: "c", PauseFile: filepath.Join(t.TempDir(), "none.json")})
	defer srv.Close()
	p, err := (&Client{URL: srv.URL, Token: "c"}).CloudPause(context.Background())
	if err != nil || p.Paused {
		t.Fatalf("CloudPause = %+v, %v; want unpaused", p, err)
	}
}

// A saved pause that can't be read is an error, never "not paused": box takes the error as
// paused (#308).
func TestMemServerPauseFileGarbledFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cloud-pause.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(&MemServer{HostToken: "h", ClientToken: "c", PauseFile: path})
	defer srv.Close()
	_, err := (&Client{URL: srv.URL, Token: "c"}).CloudPause(context.Background())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusInternalServerError {
		t.Fatalf("CloudPause error = %v, want HTTP 500", err)
	}
}

// A pause that can't be saved doesn't change: the caller sees the error and the old pause holds.
func TestMemServerPauseFileUnwritableKeepsOldPause(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing-dir", "cloud-pause.json")
	srv := httptest.NewServer(&MemServer{HostToken: "h", ClientToken: "c", PauseFile: path})
	defer srv.Close()
	host := &Client{URL: srv.URL, Token: "h"}
	if _, err := host.SetCloudPause(context.Background(), true, ""); err == nil {
		t.Fatal("SetCloudPause into a missing directory succeeded")
	}
	p, err := host.CloudPause(context.Background())
	if err != nil || p.Paused {
		t.Fatalf("CloudPause = %+v, %v; want the old, unpaused state", p, err)
	}
}
