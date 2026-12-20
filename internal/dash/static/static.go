// Package static is the dashboard's page: plain HTML, CSS and JS with no build step, embedded so
// boxd (and the devserver) serve the files as they are.
package static

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
)

//go:embed index.html assets
var FS embed.FS

// Headers is _headers, the page's headers on Cloudflare (Workers Static Assets), for box setup
// cloudflare, which deploys the page with the fleet controller. boxd sets them in Handler.
//
//go:embed _headers
var Headers []byte

// CSP is the page's Content-Security-Policy. Everything comes from the page's own origin; data:
// images are Murmur's surface grain, an SVG in the stylesheet. Nothing is inline.
const CSP = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; " +
	"connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'; object-src 'none'"

type cachedAsset struct {
	raw         []byte
	gz          []byte
	etag        string
	contentType string
}

var (
	embedCacheOnce sync.Once
	embedCache     map[string]*cachedAsset
)

func loadEmbedCache() map[string]*cachedAsset {
	embedCacheOnce.Do(func() {
		cache := map[string]*cachedAsset{}
		_ = fs.WalkDir(FS, ".", func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			raw, err := FS.ReadFile(p)
			if err != nil {
				return nil
			}
			sum := sha256.Sum256(raw)
			ext := strings.ToLower(path.Ext(p))
			ct := mime.TypeByExtension(ext)
			if ct == "" {
				ct = http.DetectContentType(raw)
			}
			a := &cachedAsset{
				raw:         raw,
				etag:        `"` + hex.EncodeToString(sum[:8]) + `"`,
				contentType: ct,
			}
			// Pre-compress text assets; skip already-compressed binary formats.
			switch ext {
			case ".html", ".css", ".js", ".mjs", ".svg", ".json", ".txt":
				if len(raw) >= 256 {
					var buf bytes.Buffer
					gw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
					if err == nil {
						_, _ = gw.Write(raw)
						if gw.Close() == nil && buf.Len() < len(raw) {
							a.gz = buf.Bytes()
						}
					}
				}
			}
			cache[p] = a
			return nil
		})
		embedCache = cache
	})
	return embedCache
}

func acceptsGzip(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept-Encoding"), "gzip")
}

func etagMatches(header, etag string) bool {
	if header == "" {
		return false
	}
	if header == "*" || header == etag {
		return true
	}
	for part := range strings.SplitSeq(header, ",") {
		part = strings.TrimSpace(part)
		if part == etag || strings.TrimPrefix(part, "W/") == etag {
			return true
		}
	}
	return false
}

// Handler serves the page's files from fsys (FS, or a folder while working on the page) with
// its security headers. Embedded files get precomputed ETags (304 Not Modified) and pre-gzipped
// responses.
func Handler(fsys fs.FS) http.Handler {
	var cache map[string]*cachedAsset
	if fsys == FS {
		cache = loadEmbedCache()
	}
	files := http.FileServerFS(fsys)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", CSP)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-cache")
		if cache != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
			if name == "" {
				name = "index.html"
			}
			if a, ok := cache[name]; ok {
				h.Set("ETag", a.etag)
				if a.gz != nil {
					h.Set("Vary", "Accept-Encoding")
				}
				if etagMatches(r.Header.Get("If-None-Match"), a.etag) {
					w.WriteHeader(http.StatusNotModified)
					return
				}
				h.Set("Content-Type", a.contentType)
				body := a.raw
				if a.gz != nil && acceptsGzip(r) {
					h.Set("Content-Encoding", "gzip")
					body = a.gz
				}
				h.Set("Content-Length", strconv.Itoa(len(body)))
				w.WriteHeader(http.StatusOK)
				if r.Method == http.MethodGet {
					_, _ = w.Write(body)
				}
				return
			}
		}
		files.ServeHTTP(w, r)
	})
}
