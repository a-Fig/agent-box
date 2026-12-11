package main

import (
	"os"
	"path/filepath"
	"testing"
)

// With only a host of another name, commands that use the default host use that one, not pc.
func TestDefaultHostWithoutPC(t *testing.T) {
	dir := setupConfigDir(t)
	t.Setenv("BOX_REMOTE", "")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for hosts, want := range map[string]string{
		`{"name":"server-1","remote":"server-1"}`:                                                                "server-1",
		`{"name":"server-1","remote":"server-1"},{"name":"gaming","remote":"pc"}`:                                "pc",
		`{"name":"modal","kind":"modal","endpoint":"https://x.example.test","token_file":"t","mode":"function"}`: "pc",
	} {
		write(t, filepath.Join(dir, "hosts.json"), `{"hosts":[`+hosts+`]}`)
		if got := newApp().Remote; got != want {
			t.Errorf("%s: default %q, want %q", hosts, got, want)
		}
	}
	t.Setenv("BOX_REMOTE", "mine")
	write(t, filepath.Join(dir, "hosts.json"), `{"hosts":[{"name":"server-1","remote":"server-1"}]}`)
	if got := newApp().Remote; got != "mine" {
		t.Errorf("BOX_REMOTE was replaced by %q", got)
	}
}
