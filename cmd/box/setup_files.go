package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/a-Fig/agent-box/provision"
)

// writeHostFiles writes the host setup scripts and what they need into dir, over any copies from
// an older box. They change nothing until the owner runs one.
func writeHostFiles(dir string) error {
	return fs.WalkDir(provision.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		to := filepath.Join(dir, filepath.FromSlash(p))
		if d.IsDir() {
			return os.MkdirAll(to, 0o755)
		}
		b, err := provision.FS.ReadFile(p)
		if err != nil {
			return err
		}
		perm := os.FileMode(0o644)
		if strings.HasSuffix(p, ".sh") {
			perm = 0o755
		}
		return writeFileAtomic(to, b, perm)
	})
}
