package provision

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

// Every file a setup script takes from its own folder is embedded, so the copy box writes isn't
// missing one a checkout has.
func TestEmbedsWhatTheScriptsNeed(t *testing.T) {
	needs := map[string][]string{"provision/README.md": {"bootstrap-ssh.ps1"}} // its first step on a PC
	for script, re := range map[string]string{
		"setup-host.sh":  `\$HERE/([\w./-]+)`,
		"install-pc.ps1": `'(\w[\w/-]*\.(?:sh|yaml|conf|service|timer))'`,
	} {
		b, err := FS.ReadFile(script)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(re).FindAllStringSubmatch(string(b), -1) {
			needs[script] = append(needs[script], m[1])
		}
		if len(needs[script]) < 8 {
			t.Errorf("found only %q in %s: has it changed how it names its files?", needs[script], script)
		}
	}
	for script, files := range needs {
		for _, f := range files {
			if f == "boxd" { // staged by hand, not part of provision/
				continue
			}
			if _, err := fs.Stat(FS, f); err != nil {
				t.Errorf("%s needs %s, which isn't embedded", script, f)
			}
		}
	}
}

// Linux runs these, where a carriage return breaks them.
func TestEmbedsLinuxLineEndings(t *testing.T) {
	err := fs.WalkDir(FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(p, ".ps1") {
			return err
		}
		b, err := FS.ReadFile(p)
		if strings.Contains(string(b), "\r") {
			t.Errorf("%s has CRLF line endings", p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
