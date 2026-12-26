package static

import (
	"net/http"
	"net/http/httptest"
	"os"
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
