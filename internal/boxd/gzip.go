package boxd

import (
	"compress/gzip"
	"net/http"
	"strings"
)

// zipped compresses a JSON answer for a client that takes gzip, as Go's and every browser does by
// themselves. The state is ~130 KB on a busy host, a fifth of that compressed, and box reads it from
// each host before each run.
func zipped(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Accept-Encoding")
		if r.Method == http.MethodHead || !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next(w, r)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		zw := gzip.NewWriter(w)
		defer zw.Close()
		next(zipWriter{w, zw}, r)
	}
}

type zipWriter struct {
	http.ResponseWriter
	zw *gzip.Writer
}

func (z zipWriter) Write(b []byte) (int, error) { return z.zw.Write(b) }
