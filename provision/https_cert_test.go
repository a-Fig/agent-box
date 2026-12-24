package provision

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// https-cert.sh, with /var/lib in a temp folder and stand-ins for the commands it runs. It runs
// weekly on every host, so a wrong "keep" lets a certificate expire, and a wrong new one cuts off
// the clients that pinned the old one (#581).
func TestHTTPSCert(t *testing.T) {
	for _, c := range []string{"sh", "python3", "install"} {
		if _, err := exec.LookPath(c); err != nil || filepath.Separator != '/' {
			t.Skip("needs a Linux host's tools")
		}
	}
	script, err := os.ReadFile("https-cert.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, clients string
		files         map[string]string // under /var/lib, there before
		want          string
	}{
		{"first certificate, no clients", `[]`, nil, "new"},
		{"clients pinned the self-signed one", `[{"type":"client"}]`, nil, "selfsigned"},
		{"renewal with clients", `[{"type":"client"}]`, map[string]string{"agent-box/cert/new.example.crt": "old", "incus/server.crt.selfsigned": "selfsigned"}, "new"},
		{"the node was renamed", `[{"type":"client"}]`, map[string]string{"agent-box/cert/old.example.crt": "old", "incus/server.crt.selfsigned": "selfsigned"}, "new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lib, bin := t.TempDir(), t.TempDir()
			put := func(path, text string, mode os.FileMode) {
				os.MkdirAll(filepath.Dir(path), 0o755)
				if err := os.WriteFile(path, []byte(text), mode); err != nil {
					t.Fatal(err)
				}
			}
			put(lib+"/incus/server.crt", "selfsigned", 0o644)
			put(lib+"/incus/server.key", "key", 0o600)
			for f, text := range tc.files {
				put(lib+"/"+f, text, 0o644)
			}
			put(bin+"/tailscale", "#!/bin/sh\ncase $1 in status) echo '{\"Self\":{\"DNSName\":\"new.example.\"}}' ;; cert) printf new > \"$3\"; printf key > \"$5\" ;; esac\n", 0o755)
			put(bin+"/incus", "#!/bin/sh\necho '"+tc.clients+"'\n", 0o755)
			put(bin+"/systemctl", "#!/bin/sh\n", 0o755)
			cmd := exec.Command("sh", "-c", strings.ReplaceAll(string(script), "/var/lib/", lib+"/"))
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if got, _ := os.ReadFile(lib + "/incus/server.crt"); string(got) != tc.want {
				t.Errorf("Incus serves %q, want %q", got, tc.want)
			}
		})
	}
}
