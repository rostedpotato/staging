package discovery

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// fakeLogServer serves content from a byte slice, honoring Range requests
// and an optional required X-Log-Token header, mimicking the nginx
// `location` an admin sets up on a custom env's own host (see
// /admin/production's "Log URL" field).
func fakeLogServer(t *testing.T, content, requireToken string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requireToken != "" && r.Header.Get("X-Log-Token") != requireToken {
			http.Error(w, `{"statusCode":403}`, http.StatusForbidden)
			return
		}
		total := int64(len(content))
		rangeHdr := r.Header.Get("Range")
		if rangeHdr == "" {
			w.Write([]byte(content))
			return
		}
		var start, end int64
		var suffix int64
		if n, _ := parseRangeSuffix(rangeHdr); n > 0 {
			suffix = n
			start = total - suffix
			if start < 0 {
				start = 0
			}
			end = total - 1
		} else {
			start = parseRangeStart(rangeHdr)
			end = total - 1
		}
		if start > end || start >= total {
			w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(total, 10))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(end, 10)+"/"+strconv.FormatInt(total, 10))
		w.WriteHeader(http.StatusPartialContent)
		w.Write([]byte(content[start : end+1]))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func parseRangeSuffix(h string) (int64, error) {
	// "bytes=-N"
	const p = "bytes=-"
	if len(h) > len(p) && h[:len(p)] == p {
		return strconv.ParseInt(h[len(p):], 10, 64)
	}
	return 0, nil
}

func parseRangeStart(h string) int64 {
	// "bytes=N-"
	const p = "bytes="
	if len(h) > len(p) && h[:len(p)] == p {
		rest := h[len(p):]
		for i, c := range rest {
			if c == '-' {
				n, _ := strconv.ParseInt(rest[:i], 10, 64)
				return n
			}
		}
	}
	return 0
}

func TestFetchHTTPLogTail_TailFromEnd(t *testing.T) {
	content := "line1\nline2\nline3\nline4\nline5\n"
	srv := fakeLogServer(t, content, "")
	text, offset, err := FetchHTTPLogTail(context.Background(), srv.URL, "", 12, 0)
	if err != nil {
		t.Fatal(err)
	}
	if offset != int64(len(content)) {
		t.Fatalf("want offset %d, got %d", len(content), offset)
	}
	if text != "line4\nline5\n" {
		t.Fatalf("unexpected tail: %q", text)
	}
}

func TestFetchHTTPLogTail_FollowFromOffset(t *testing.T) {
	content := "line1\nline2\n"
	srv := fakeLogServer(t, content, "")
	// Simulate having already read up to the current end of file.
	_, offset, err := FetchHTTPLogTail(context.Background(), srv.URL, "", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	// No new data yet: server returns 416, which must be reported as "no
	// new data" (empty text, same offset), not an error.
	text, offset2, err := FetchHTTPLogTail(context.Background(), srv.URL, "", 0, offset)
	if err != nil {
		t.Fatal(err)
	}
	if text != "" || offset2 != offset {
		t.Fatalf("expected no new data, got text=%q offset=%d", text, offset2)
	}
}

func TestFetchHTTPLogTail_RequiresToken(t *testing.T) {
	srv := fakeLogServer(t, "secret log content\n", "SWIPER_JANGAN_MENCURI")

	// Wrong/missing token -> clear error, not a crash or empty success.
	if _, _, err := FetchHTTPLogTail(context.Background(), srv.URL, "", 100, 0); err == nil {
		t.Fatal("expected an error when the token is missing")
	}
	if _, _, err := FetchHTTPLogTail(context.Background(), srv.URL, "wrong", 100, 0); err == nil {
		t.Fatal("expected an error when the token is wrong")
	}

	// Correct token succeeds.
	text, _, err := FetchHTTPLogTail(context.Background(), srv.URL, "SWIPER_JANGAN_MENCURI", 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	if text != "secret log content\n" {
		t.Fatalf("unexpected content: %q", text)
	}
}

func TestFetchHTTPLogTail_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)

	if _, _, err := FetchHTTPLogTail(context.Background(), srv.URL, "", 100, 0); err == nil {
		t.Fatal("expected an error for a 404 log URL")
	}
}

func TestSearchHTTPLog_FiltersByKeyword(t *testing.T) {
	var lines []string
	for i := 0; i < 500; i++ {
		lines = append(lines, "line "+strconv.Itoa(i)+" ok")
	}
	lines[100] = "line 100 FAILED to process"
	lines[250] = "line 250 request failed badly"
	content := strings.Join(lines, "\n") + "\n"
	srv := fakeLogServer(t, content, "")

	result, err := SearchHTTPLog(context.Background(), srv.URL, "", "failed")
	if err != nil {
		t.Fatal(err)
	}
	if result.Matches != 2 {
		t.Fatalf("want 2 matches, got %d: %+v", result.Matches, result.Lines)
	}
	// Oldest first: line 100 appears before line 250 in the file.
	if !strings.Contains(result.Lines[0], "line 100") || !strings.Contains(result.Lines[1], "line 250") {
		t.Fatalf("unexpected order/content: %+v", result.Lines)
	}
}

func TestSearchHTTPLog_EmptyQueryReturnsEveryLine(t *testing.T) {
	content := "alpha\nbeta\ngamma\n"
	srv := fakeLogServer(t, content, "")

	result, err := SearchHTTPLog(context.Background(), srv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if result.Matches != 3 {
		t.Fatalf("want 3 lines, got %d: %+v", result.Matches, result.Lines)
	}
	if result.Lines[0] != "alpha" || result.Lines[2] != "gamma" {
		t.Fatalf("expected oldest-first order, got %+v", result.Lines)
	}
}

func TestSearchHTTPLog_RequiresToken(t *testing.T) {
	srv := fakeLogServer(t, "a\nb\n", "SWIPER_JANGAN_MENCURI")
	if _, err := SearchHTTPLog(context.Background(), srv.URL, "wrong", "a"); err == nil {
		t.Fatal("expected an error for a wrong token")
	}
	result, err := SearchHTTPLog(context.Background(), srv.URL, "SWIPER_JANGAN_MENCURI", "a")
	if err != nil {
		t.Fatal(err)
	}
	if result.Matches != 1 {
		t.Fatalf("want 1 match, got %d", result.Matches)
	}
}

func TestSearchHTTPLog_CrossesChunkBoundary(t *testing.T) {
	// A line must not be cut in half at a chunk boundary: build content
	// bigger than httpLogSearchChunk with a unique match line placed right
	// around where a chunk boundary would fall.
	pad := strings.Repeat("x", 100)
	var sb strings.Builder
	for sb.Len() < httpLogSearchChunk+1000 {
		sb.WriteString(pad + "\n")
	}
	sb.WriteString("UNIQUE_NEEDLE_LINE\n")
	content := sb.String()
	srv := fakeLogServer(t, content, "")

	result, err := SearchHTTPLog(context.Background(), srv.URL, "", "unique_needle")
	if err != nil {
		t.Fatal(err)
	}
	if result.Matches != 1 || result.Lines[0] != "UNIQUE_NEEDLE_LINE" {
		t.Fatalf("expected exactly 1 intact match, got %+v", result)
	}
}

// A service with a LogURL configured (see /admin/production's "Log URL"
// field) must report HasLogs() = true even when it is otherwise marked
// noLogs (e.g. a production-like systemd service or a manually-overridden
// staging service with no real Docker container).
func TestService_HasLogs_WithLogURL(t *testing.T) {
	svc := Service{Name: "fisherman", noLogs: true}
	if svc.HasLogs() {
		t.Fatal("service with no LogURL and noLogs=true must report HasLogs()=false")
	}
	svc.LogURL = "https://pos-staging-07.pos-parkee.local/_internal/logs/fisherman/agent-webhook.log"
	if !svc.HasLogs() {
		t.Fatal("service with a LogURL must report HasLogs()=true even if noLogs is set")
	}
}
