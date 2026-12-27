package boxd

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A client that takes gzip gets it, and one that doesn't (plain curl) gets the same JSON plain.
func TestZipped(t *testing.T) {
	want := map[string]string{"tail": strings.Repeat("ok  \tgithub.com/a-Fig/agent-box\n", 100)}
	h := zipped(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, want) })
	get := func(accept string) (string, *httptest.ResponseRecorder) {
		r := httptest.NewRequest("GET", "/api/state", nil)
		r.Header.Set("Accept-Encoding", accept)
		w := httptest.NewRecorder()
		h(w, r)
		return w.Body.String(), w
	}
	plain, w := get("")
	if w.Code != 200 || w.Header().Get("Content-Encoding") != "" || !strings.HasPrefix(plain, `{"tail":`) {
		t.Fatalf("plain: %d %v %.80q", w.Code, w.Header(), plain)
	}
	packed, w := get("gzip, deflate, br")
	if w.Code != 200 || w.Header().Get("Content-Encoding") != "gzip" || w.Header().Get("Content-Type") != "application/json" || len(packed) > len(plain)/5 {
		t.Fatalf("gzip: %d %v, %d bytes of %d", w.Code, w.Header(), len(packed), len(plain))
	}
	zr, err := gzip.NewReader(strings.NewReader(packed))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(zr); err != nil || string(got) != plain {
		t.Errorf("unpacked %.80q, %v; want the plain answer", got, err)
	}

	// HEAD skips gzip and state building so box app's reachability probe answers without locking Watcher.
	req := httptest.NewRequest(http.MethodHead, "/api/state", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	w = httptest.NewRecorder()
	(&Server{}).Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Header().Get("Content-Encoding") != "" || w.Body.Len() != 0 {
		t.Fatalf("HEAD /api/state: %d %v len=%d", w.Code, w.Header(), w.Body.Len())
	}
}
