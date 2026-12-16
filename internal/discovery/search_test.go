package discovery

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"parkee/staging-platform/internal/config"
	"parkee/staging-platform/internal/store"
)

// fakeLogsBin writes a fake `docker` that, for a `logs` call, prints output
// verbatim (already including the --timestamps prefix the real test cases
// embed) and records every invocation so the test can assert the --since/
// --until args Search() builds.
func fakeLogsBin(t *testing.T, output string) (bin, argsLog string) {
	t.Helper()
	dir := t.TempDir()
	argsLog = filepath.Join(dir, "calls.log")
	bin = filepath.Join(dir, "fakebin")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + argsLog + "\n" +
		"cat <<'EOF'\n" + output + "\nEOF\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, argsLog
}

func TestSearch_FiltersByKeywordCaseInsensitive(t *testing.T) {
	output := strings.Join([]string{
		"2026-12-15T09:00:00.000000000Z INFO startup ok",
		"2026-12-15T09:05:00.000000000Z ERROR payment FAILED for order 123",
		"2026-12-15T09:10:00.000000000Z INFO another line",
		"2026-12-15T09:15:00.000000000Z WARN retry after failed webhook",
	}, "\n")
	bin, argsLog := fakeLogsBin(t, output)
	d := newTestDisc(bin)

	result, err := d.Search(context.Background(), store.ServerStaging, "dev-04", "fisherman", config.Automation{}, LogSearchOptions{
		From:  "2026-12-15T08:00:00Z",
		To:    "2026-12-15T10:00:00Z",
		Query: "failed",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Matches != 2 {
		t.Fatalf("want 2 matches, got %d: %+v", result.Matches, result.Lines)
	}
	for _, l := range result.Lines {
		if strings.Contains(l, "T09:") {
			t.Fatalf("docker --timestamps prefix must be stripped from returned lines, got %q", l)
		}
	}
	if !strings.Contains(result.Lines[0], "FAILED") || !strings.Contains(result.Lines[1], "failed") {
		t.Fatalf("unexpected lines: %+v", result.Lines)
	}

	raw, _ := os.ReadFile(argsLog)
	call := string(raw)
	if !strings.Contains(call, "--since 2026-12-15T08:00:00Z") || !strings.Contains(call, "--until 2026-12-15T10:00:00Z") {
		t.Fatalf("expected --since/--until to be passed to docker logs, got: %s", call)
	}
	if !strings.Contains(call, "--timestamps") {
		t.Fatalf("expected --timestamps to be passed so lines can be time-filtered, got: %s", call)
	}
	if strings.Contains(call, "--tail") {
		t.Fatalf("Search must not use --tail (a time range, not a line count, bounds it), got: %s", call)
	}
}

func TestSearch_EmptyQueryReturnsEveryLineInRange(t *testing.T) {
	output := "2026-12-15T09:00:00.000000000Z line one\n2026-12-15T09:01:00.000000000Z line two\n"
	bin, _ := fakeLogsBin(t, output)
	d := newTestDisc(bin)

	result, err := d.Search(context.Background(), store.ServerStaging, "dev-04", "fisherman", config.Automation{}, LogSearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Matches != 2 {
		t.Fatalf("want 2 lines with an empty query, got %d", result.Matches)
	}
}

func TestSearch_DefaultsFromWhenMissing(t *testing.T) {
	bin, argsLog := fakeLogsBin(t, "")
	d := newTestDisc(bin)

	if _, err := d.Search(context.Background(), store.ServerStaging, "dev-04", "fisherman", config.Automation{}, LogSearchOptions{Query: "x"}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(argsLog)
	if !strings.Contains(string(raw), "--since") {
		t.Fatalf("expected a default --since to be applied when From is empty, got: %s", string(raw))
	}
}

func TestSearch_RejectsInvalidTimestamp(t *testing.T) {
	bin, _ := fakeLogsBin(t, "")
	d := newTestDisc(bin)

	if _, err := d.Search(context.Background(), store.ServerStaging, "dev-04", "fisherman", config.Automation{}, LogSearchOptions{From: "not-a-time"}); err == nil {
		t.Fatal("expected an error for an invalid From timestamp")
	}
}

func TestSearch_TruncatesAtMaxMatches(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < MaxSearchMatches+50; i++ {
		sb.WriteString("2026-12-15T09:00:00.000000000Z match line\n")
	}
	bin, _ := fakeLogsBin(t, sb.String())
	d := newTestDisc(bin)

	result, err := d.Search(context.Background(), store.ServerStaging, "dev-04", "fisherman", config.Automation{}, LogSearchOptions{Query: "match"})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Truncated {
		t.Fatal("expected Truncated=true when matches exceed MaxSearchMatches")
	}
	if result.Matches != MaxSearchMatches {
		t.Fatalf("want exactly %d matches when truncated, got %d", MaxSearchMatches, result.Matches)
	}
}

func TestSplitDockerTimestamp(t *testing.T) {
	cases := map[string]string{
		"2026-12-15T09:00:00.123456789Z hello world": "hello world",
		"no timestamp here at all":                   "no timestamp here at all",
		"":                                           "",
	}
	for in, want := range cases {
		ts, line := splitDockerTimestamp(in)
		if line != want {
			t.Fatalf("splitDockerTimestamp(%q) line = %q, want %q", in, line, want)
		}
		hasTS := strings.HasPrefix(in, "2026-")
		if hasTS && ts.IsZero() {
			t.Fatalf("splitDockerTimestamp(%q) expected a parsed timestamp", in)
		}
		if !hasTS && !ts.IsZero() {
			t.Fatalf("splitDockerTimestamp(%q) expected a zero timestamp, got %v", in, ts)
		}
	}
}

// Search() must re-check each line's own timestamp against (From, To) even
// if Docker's --since/--until silently filtered nothing (some Engine/API
// versions do this) - lines outside the requested range must never be
// returned as "matches".
func TestSearch_ReappliesTimeRangeRegardlessOfDockerFiltering(t *testing.T) {
	// Simulate a Docker that ignored --since/--until and returned everything,
	// including lines well outside [From, To].
	output := strings.Join([]string{
		"2026-12-15T07:00:00.000000000Z too early, outside range",
		"2026-12-15T09:05:00.000000000Z inside range: payment failed",
		"2026-12-15T11:00:00.000000000Z too late, outside range",
	}, "\n")
	bin, _ := fakeLogsBin(t, output)
	d := newTestDisc(bin)

	result, err := d.Search(context.Background(), store.ServerStaging, "dev-04", "fisherman", config.Automation{}, LogSearchOptions{
		From: "2026-12-15T08:00:00Z",
		To:   "2026-12-15T10:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Matches != 1 {
		t.Fatalf("want exactly 1 line inside the range, got %d: %+v", result.Matches, result.Lines)
	}
	if !strings.Contains(result.Lines[0], "inside range") {
		t.Fatalf("unexpected line returned: %q", result.Lines[0])
	}
}

func TestValidLogTimestamp(t *testing.T) {
	if !ValidLogTimestamp("") {
		t.Fatal("empty string must be valid (no filter)")
	}
	if !ValidLogTimestamp(time.Now().Format(time.RFC3339)) {
		t.Fatal("a valid RFC3339 timestamp must be accepted")
	}
	if ValidLogTimestamp("2026-12-15 09:00:00") {
		t.Fatal("a non-RFC3339 timestamp must be rejected")
	}
}
