package static

import (
	"compress/gzip"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The Cloudflare controller serves this folder too (controller/wrangler.jsonc), with _headers
// for its headers. They must be the ones Handler sets, so both dashboards serve the page alike.
func TestCloudflareHeadersMatchHandler(t *testing.T) {
	raw, err := os.ReadFile("_headers")
	if err != nil {
		t.Fatal(err)
	}
	cf := map[string]string{}
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		if !strings.HasPrefix(line, "  ") {
			continue // comments, blank lines and the /* path
		}
		name, value, ok := strings.Cut(strings.TrimSpace(line), ": ")
		if !ok {
			t.Fatalf("_headers line %q isn't Name: value", line)
		}
		cf[http.CanonicalHeaderKey(name)] = value
	}

	rec := httptest.NewRecorder()
	Handler(FS).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	for _, name := range []string{"Content-Security-Policy", "X-Content-Type-Options", "Referrer-Policy", "Cache-Control"} {
		if got, want := cf[name], rec.Header().Get(name); got != want {
			t.Errorf("_headers %s = %q, Handler sets %q", name, got, want)
		}
	}
	if len(cf) != 4 {
		t.Errorf("_headers sets %d headers, want the 4 Handler sets: %v", len(cf), cf)
	}
}

func TestHandlerETagAndGzip(t *testing.T) {
	h := Handler(FS)
	wantJS, err := fs.ReadFile(FS, "assets/app.js")
	if err != nil {
		t.Fatal(err)
	}

	// Plain request: uncompressed, strong ETag, Vary: Accept-Encoding.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/assets/app.js", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("plain: %d %v", rec.Code, rec.Header())
	}
	plainETag := rec.Header().Get("ETag")
	if plainETag == "" || rec.Header().Get("Vary") != "Accept-Encoding" || rec.Body.String() != string(wantJS) {
		t.Fatalf("plain headers=%v len=%d", rec.Header(), rec.Body.Len())
	}

	// Gzipped request: smaller body, distinct ETag, decompresses identically.
	req := httptest.NewRequest("GET", "/assets/app.js", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "gzip" || rec.Body.Len() >= len(wantJS)/2 {
		t.Fatalf("gzip: %d %v len=%d (raw=%d)", rec.Code, rec.Header(), rec.Body.Len(), len(wantJS))
	}
	gzETag := rec.Header().Get("ETag")
	if gzETag == "" || gzETag == plainETag {
		t.Fatalf("gzETag = %q, plainETag = %q", gzETag, plainETag)
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	unpacked, err := io.ReadAll(zr)
	if err != nil || string(unpacked) != string(wantJS) {
		t.Fatalf("unpacked err=%v len=%d want %d", err, len(unpacked), len(wantJS))
	}

	// Matching If-None-Match returns 304 Not Modified with empty body.
	for _, inm := range []string{gzETag, "W/" + gzETag, `"other", ` + gzETag, "*"} {
		req = httptest.NewRequest("GET", "/assets/app.js", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		req.Header.Set("If-None-Match", inm)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
			t.Errorf("If-None-Match %q: code=%d body=%d", inm, rec.Code, rec.Body.Len())
		}
	}

	// gzip;q=0 is treated as not accepting gzip.
	req = httptest.NewRequest("GET", "/assets/app.js", nil)
	req.Header.Set("Accept-Encoding", "gzip;q=0")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("gzip;q=0: %d %v", rec.Code, rec.Header())
	}

	// Already-compressed font is served uncompressed, with an ETag that revalidates.
	req = httptest.NewRequest("GET", "/assets/fonts/inter-latin-wght-normal.woff2", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "" || rec.Header().Get("ETag") == "" {
		t.Fatalf("woff2: %d %v", rec.Code, rec.Header())
	}
	fontETag := rec.Header().Get("ETag")
	req = httptest.NewRequest("GET", "/assets/fonts/inter-latin-wght-normal.woff2", nil)
	req.Header.Set("If-None-Match", fontETag)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("woff2 304: %d", rec.Code)
	}

	// HEAD returns headers and no body.
	req = httptest.NewRequest("HEAD", "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Header().Get("ETag") == "" {
		t.Fatalf("HEAD /: %d len=%d %v", rec.Code, rec.Body.Len(), rec.Header())
	}

	// Live folder (os.DirFS, as devserver uses) falls through to FileServerFS.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hi.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	Handler(os.DirFS(dir)).ServeHTTP(rec, httptest.NewRequest("GET", "/hi.txt", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "hello" {
		t.Fatalf("DirFS: %d %q", rec.Code, rec.Body.String())
	}
}

// Every ES module in assets/ is preloaded from index.html so the browser fetches them in one
// parallel burst instead of walking a multi-round-trip import waterfall.
func TestIndexModulePreloadsAllModules(t *testing.T) {
	htmlBytes, err := fs.ReadFile(FS, "index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(htmlBytes)
	entries, err := fs.ReadDir(FS, "assets")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".js") || name == "app.js" || name == "theme.js" {
			continue
		}
		want := `<link rel="modulepreload" href="/assets/` + name + `" />`
		if !strings.Contains(html, want) {
			t.Errorf("index.html missing %s", want)
		}
	}
}
