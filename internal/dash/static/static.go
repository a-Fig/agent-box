// Package static is the dashboard's page: plain HTML, CSS and JS with no build step, embedded so
// boxd (and the devserver) serve the files as they are.
package static

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"fmt"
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
	gz          []byte // nil for already-compressed files (such as .woff2) or when gzip doesn't shrink it
	contentType string
	etag        string
	gzETag      string
}

// buildAssetCache precomputes content-hash ETags and gzipped bodies once for an embedded FS.
// embed.FS files have a zero ModTime, so http.FileServerFS emits neither Last-Modified nor ETag;
// without these, every open re-downloads the entire uncompressed bundle under Cache-Control: no-cache.
func buildAssetCache(fsys embed.FS) map[string]*cachedAsset {
	out := make(map[string]*cachedAsset)
	_ = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		raw, err := fs.ReadFile(fsys, p)
		if err != nil {
			return nil
		}
		sum := sha256.Sum256(raw)
		hex := fmt.Sprintf("%x", sum[:8])
		a := &cachedAsset{
			raw:         raw,
			contentType: assetContentType(p, raw),
			etag:        `"` + hex + `"`,
		}
		if compressibleExt(path.Ext(p)) {
			var buf bytes.Buffer
			if zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression); err == nil {
				_, werr := zw.Write(raw)
				cerr := zw.Close()
				if werr == nil && cerr == nil && buf.Len() < len(raw) {
					a.gz = buf.Bytes()
					a.gzETag = `"` + hex + `-gz"`
				}
			}
		}
		if p == "index.html" {
			out["/"] = a
		} else {
			out["/"+p] = a
		}
		return nil
	})
	return out
}

func compressibleExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".html", ".css", ".js", ".svg", ".json", ".txt":
		return true
	default:
		return false
	}
}

func assetContentType(p string, raw []byte) string {
	switch strings.ToLower(path.Ext(p)) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".woff2":
		return "font/woff2"
	}
	if ct := mime.TypeByExtension(path.Ext(p)); ct != "" {
		return ct
	}
	return http.DetectContentType(raw)
}

// acceptsGzip reports whether an Accept-Encoding header accepts gzip (not q=0).
func acceptsGzip(header string) bool {
	for part := range strings.SplitSeq(header, ",") {
		enc, params, _ := strings.Cut(part, ";")
		if strings.ToLower(strings.TrimSpace(enc)) != "gzip" {
			continue
		}
		for param := range strings.SplitSeq(params, ";") {
			k, v, ok := strings.Cut(param, "=")
			if ok && strings.ToLower(strings.TrimSpace(k)) == "q" {
				if q, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && q == 0 {
					return false
				}
			}
		}
		return true
	}
	return false
}

// etagMatches reports whether an If-None-Match header matches etag under RFC 9110 weak comparison.
func etagMatches(header, etag string) bool {
	if header == "" {
		return false
	}
	want := strings.TrimPrefix(etag, "W/")
	for part := range strings.SplitSeq(header, ",") {
		p := strings.TrimSpace(part)
		if p == "*" || strings.TrimPrefix(p, "W/") == want {
			return true
		}
	}
	return false
}

var embeddedCache = sync.OnceValue(func() map[string]*cachedAsset {
	return buildAssetCache(FS)
})

// Handler serves the page's files from fsys (FS, or a folder while working on the page) with
// its security headers. Embedded files carry content-hash ETags and pre-compressed gzip bodies,
// built lazily on first request (once per process for FS) so callers that never serve static
// files — such as box app's fast path — pay no startup compression cost.
func Handler(fsys fs.FS) http.Handler {
	files := http.FileServerFS(fsys)
	var getCache func() map[string]*cachedAsset
	if efs, ok := fsys.(embed.FS); ok {
		if efs == FS {
			getCache = embeddedCache
		} else {
			getCache = sync.OnceValue(func() map[string]*cachedAsset {
				return buildAssetCache(efs)
			})
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", CSP)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-cache")
		if getCache != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.Header.Get("Range") == "" {
			if a := getCache()[r.URL.Path]; a != nil {
				useGzip := a.gz != nil && acceptsGzip(r.Header.Get("Accept-Encoding"))
				if a.gz != nil {
					h.Add("Vary", "Accept-Encoding")
				}
				etag, body := a.etag, a.raw
				if useGzip {
					etag, body = a.gzETag, a.gz
				}
				h.Set("ETag", etag)
				if etagMatches(r.Header.Get("If-None-Match"), etag) {
					w.WriteHeader(http.StatusNotModified)
					return
				}
				h.Set("Content-Type", a.contentType)
				if useGzip {
					h.Set("Content-Encoding", "gzip")
				}
				h.Set("Content-Length", strconv.Itoa(len(body)))
				w.WriteHeader(http.StatusOK)
				if r.Method != http.MethodHead {
					_, _ = w.Write(body)
				}
				return
			}
		}
		files.ServeHTTP(w, r)
	})
}
