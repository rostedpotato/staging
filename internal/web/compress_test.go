package web

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func serve(h http.HandlerFunc, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	compress(h).ServeHTTP(w, r)
	return w
}

func TestCompress(t *testing.T) {
	text := strings.Repeat("hello staging ", 200)
	page := func(ct string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", ct)
			_, _ = io.WriteString(w, text)
		}
	}
	gz := map[string]string{"Accept-Encoding": "gzip"}

	w := serve(page("text/html; charset=utf-8"), gz)
	if w.Header().Get("Content-Encoding") != "gzip" || w.Body.Len() >= len(text) {
		t.Fatalf("html must be gzipped, got %q, %d bytes", w.Header().Get("Content-Encoding"), w.Body.Len())
	}
	zr, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(zr); string(b) != text {
		t.Fatal("gzipped body does not round-trip")
	}

	for name, rec := range map[string]*httptest.ResponseRecorder{
		"event stream":       serve(page("text/event-stream"), gz),
		"no Accept-Encoding": serve(page("text/html"), nil),
		"range request":      serve(page("text/plain"), map[string]string{"Accept-Encoding": "gzip", "Range": "bytes=0-9"}),
	} {
		if rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != text {
			t.Errorf("%s must pass through unchanged", name)
		}
	}
}

func TestStatic_RevalidatesWithETag(t *testing.T) {
	ts, _ := newTestServer(t)
	get := func(etag string) *http.Response {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/static/style.css", nil)
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	first := get("")
	tag := first.Header.Get("ETag")
	if first.StatusCode != http.StatusOK || tag == "" {
		t.Fatalf("want 200 with an ETag, got %d %q", first.StatusCode, tag)
	}
	if again := get(tag); again.StatusCode != http.StatusNotModified {
		t.Fatalf("unchanged file: want 304, got %d", again.StatusCode)
	}
}
