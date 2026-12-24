package provision

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The block goes on once, beside an ACL the owner has, and as the updater packs it too.
func TestBlockTailnet(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("block-tailnet.sh runs in the Linux distro")
	}
	pack, err := exec.Command("sh", "package-boxd-install.sh").Output()
	if err != nil {
		t.Fatal(err)
	}
	_, packed, _ := strings.Cut(string(pack), "write_packaged_tailnet_block() {\n")
	packed, _, _ = strings.Cut(packed, "\n}\n")
	const rest = " security.acls.default.egress.action=allow security.acls.default.ingress.action=allow"
	for _, tc := range []struct{ name, acls, set string }{
		{"a new host", "", "security.acls=agent-box-no-tailnet" + rest},
		{"set already", "agent-box-no-tailnet", ""},
		{"set already, beside another", "mine,agent-box-no-tailnet", ""},
		{"the owner's own", "mine", "security.acls=mine,agent-box-no-tailnet"},
	} {
		for how, script := range map[string]string{"script": "cat block-tailnet.sh", "packed": packed} {
			t.Run(tc.name+", "+how, func(t *testing.T) {
				dir := t.TempDir()
				fake := `#!/bin/sh
case "$*" in
"network get incusbr0 security.acls") echo "$ACLS" ;;
"network acl show "*) exit 1 ;;
"network acl create agent-box-no-tailnet") ;;
"network acl edit agent-box-no-tailnet") cat > "$DIR/acl" ;;
"network set incusbr0 "*) shift 3; echo "$*" > "$DIR/set" ;;
*) echo "unexpected: $*" >&2; exit 2 ;;
esac
`
				if err := os.WriteFile(filepath.Join(dir, "incus"), []byte(fake), 0o755); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command("bash", "-c", "set -o pipefail; { "+script+"\n} | sh")
				cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "DIR="+dir, "ACLS="+tc.acls)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%v: %s", err, out)
				}
				if acl, _ := os.ReadFile(filepath.Join(dir, "acl")); !strings.Contains(string(acl), "destination: 100.64.0.0/10,fd7a:115c:a1e0::/48") {
					t.Errorf("the ACL is %q", acl)
				}
				if set, _ := os.ReadFile(filepath.Join(dir, "set")); strings.TrimSpace(string(set)) != tc.set {
					t.Errorf("set %q, want %q", set, tc.set)
				}
			})
		}
	}
}
