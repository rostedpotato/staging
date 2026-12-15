package discovery

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// logHTTPTailBytes bounds are sized in bytes, not lines: unlike `docker logs
// --tail N`, a raw HTTP file fetch has no concept of "N lines" without
// parsing every line first (see /admin/production's "Log URL" field).
const (
	LogHTTPTailDefault = 100 << 10 // 100 KiB
	LogHTTPTailMax     = 2 << 20   // 2 MiB cap, same ballpark as maxLogBytes
)

// FetchHTTPLogTail fetches part of a raw log file served over HTTP(S) (see
// Environment.LogURLs / /admin/production's "Log URL" field), used for a
// service whose logs this platform can't read via `docker logs` at all
// (e.g. a custom systemd/VM env like "0eu", or a staging env living on its
// own VM like "development-07", read back through an admin-added nginx
// `location` on that VM guarded by an X-Log-Token header). offset, if > 0,
// fetches from that byte forward instead of from the end (used by
// live-follow polling, so only new data is transferred). It returns the
// new offset (the file's total size after this fetch, from the
// Content-Range response header) to pass as offset on the next poll.
func FetchHTTPLogTail(ctx context.Context, rawURL, token string, tailBytes int, offset int64) (text string, newOffset int64, err error) {
	if tailBytes <= 0 {
		tailBytes = LogHTTPTailDefault
	}
	if tailBytes > LogHTTPTailMax {
		tailBytes = LogHTTPTailMax
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", 0, fmt.Errorf("bad log url: %w", err)
	}
	if token != "" {
		req.Header.Set("X-Log-Token", token)
	}
	if offset > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(offset, 10)+"-")
	} else {
		req.Header.Set("Range", "bytes=-"+strconv.Itoa(tailBytes))
	}

	client := clientFor(rawURL)
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("fetch log: %s", probeReason(err))
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusRequestedRangeNotSatisfiable: // 416: no new data since offset
		return "", offset, nil
	case http.StatusOK, http.StatusPartialContent:
		// ok
	case http.StatusUnauthorized, http.StatusForbidden:
		return "", 0, fmt.Errorf("log server rejected the request (HTTP %d) - check the log token", resp.StatusCode)
	case http.StatusNotFound:
		return "", 0, fmt.Errorf("log file not found on the remote server (HTTP 404) - check the Log URL path")
	default:
		return "", 0, fmt.Errorf("unexpected response from log server: HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(LogHTTPTailMax+1)))
	if err != nil {
		return "", 0, fmt.Errorf("read log response: %w", err)
	}

	total := totalFromContentRange(resp.Header.Get("Content-Range"))
	if total == 0 {
		// Server answered 200 (no Range support) or omitted Content-Range:
		// fall back to what we actually received.
		total = offset + int64(len(body))
	}
	return string(body), total, nil
}

// httpLogSearchChunk is how much of the file SearchHTTPLog reads per Range
// request while scanning backward for matches - a middle ground between too
// many small round-trips and holding a huge chunk in memory at once.
const httpLogSearchChunk = 4 << 20 // 4 MiB

// SearchHTTPLog is Search()'s counterpart for a service with a Log URL (see
// store.Environment.LogURLs): since a plain HTTP file has no per-line
// timestamp metadata the server can filter by (unlike Docker's log driver,
// used by Search), the From/To of a LogSearchOptions-shaped call are not
// applicable here - only query (a case-insensitive substring) is applied,
// scanning backward from the end of the file in httpLogSearchChunk pieces
// until MaxSearchMatches/maxSearchBytes is hit or the whole file has been
// scanned. Matches are returned oldest first, same as Search(), so the web
// layer can render both the same way.
func SearchHTTPLog(ctx context.Context, rawURL, token, query string) (LogSearchResult, error) {
	// Find the current end of file first (a 1-byte tail request reports the
	// total size via Content-Range) without holding its body.
	_, total, err := FetchHTTPLogTail(ctx, rawURL, token, 1, 0)
	if err != nil {
		return LogSearchResult{}, err
	}

	query = strings.ToLower(query)
	var matches []string // reverse order (newest first) while scanning back
	var matchedBytes int
	var leftover string // a line fragment cut at the start of the previous chunk
	truncated := false

	end := total
	for end > 0 {
		start := end - httpLogSearchChunk
		if start < 0 {
			start = 0
		}
		chunk, _, err := fetchHTTPRange(ctx, rawURL, token, start, end-1)
		if err != nil {
			return LogSearchResult{}, err
		}
		text := chunk + leftover
		lines := strings.Split(text, "\n")
		// The first element is a partial line unless this chunk starts at
		// byte 0 (the true beginning of the file) - carry it to the next,
		// earlier chunk instead of treating it as a complete line.
		if start > 0 {
			leftover = lines[0]
			lines = lines[1:]
		} else {
			leftover = ""
		}
		for i := len(lines) - 1; i >= 0; i-- {
			line := strings.TrimRight(lines[i], "\r")
			if line == "" {
				continue
			}
			if query != "" && !strings.Contains(strings.ToLower(line), query) {
				continue
			}
			matches = append(matches, line)
			matchedBytes += len(line) + 1
			if len(matches) >= MaxSearchMatches || matchedBytes >= maxSearchBytes {
				truncated = true
				break
			}
		}
		if truncated {
			break
		}
		end = start
	}

	// Reverse back to oldest-first.
	for i, j := 0, len(matches)-1; i < j; i, j = i+1, j-1 {
		matches[i], matches[j] = matches[j], matches[i]
	}
	return LogSearchResult{Lines: matches, Matches: len(matches), Truncated: truncated}, nil
}

// fetchHTTPRange fetches exactly [start, end] (inclusive) of rawURL, used by
// SearchHTTPLog to walk the file backward in fixed-size chunks
// (FetchHTTPLogTail only supports "last N bytes" or "from offset to EOF",
// not an arbitrary bounded range).
func fetchHTTPRange(ctx context.Context, rawURL, token string, start, end int64) (string, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", 0, fmt.Errorf("bad log url: %w", err)
	}
	if token != "" {
		req.Header.Set("X-Log-Token", token)
	}
	req.Header.Set("Range", "bytes="+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(end, 10))

	resp, err := clientFor(rawURL).Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("fetch log: %s", probeReason(err))
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent:
	case http.StatusUnauthorized, http.StatusForbidden:
		return "", 0, fmt.Errorf("log server rejected the request (HTTP %d) - check the log token", resp.StatusCode)
	case http.StatusRequestedRangeNotSatisfiable:
		return "", 0, nil
	default:
		return "", 0, fmt.Errorf("unexpected response from log server: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, httpLogSearchChunk+1))
	if err != nil {
		return "", 0, fmt.Errorf("read log response: %w", err)
	}
	return string(body), totalFromContentRange(resp.Header.Get("Content-Range")), nil
}

// totalFromContentRange parses "bytes 100-199/200" -> 200. Returns 0 if the
// header is absent or malformed (e.g. "bytes */200" on some servers, or no
// header at all when Range isn't honored).
func totalFromContentRange(h string) int64 {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0
	}
	i := strings.LastIndex(h, "/")
	if i < 0 || i == len(h)-1 {
		return 0
	}
	n, err := strconv.ParseInt(h[i+1:], 10, 64)
	if err != nil {
		return 0
	}
	return n
}
