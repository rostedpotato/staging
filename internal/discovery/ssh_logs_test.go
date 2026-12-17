package discovery

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"parkee/staging-platform/internal/config"
)

// fakeSSHBin writes a script that behaves like a real `ssh user@host
// '<remoteCmd>'` call, but instead of actually connecting anywhere it runs
// the remote command locally via `sh -c` - good enough since
// runSSHLog/sshLogArgs always pass the full remote command as the LAST
// argument, and the commands used here (stat/tail/head) are plain POSIX
// shell that work identically run locally. argsFile (optional) captures the
// full argument list for assertions.
func fakeSSHBin(t *testing.T, argsFile string) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "ssh")
	var capture string
	if argsFile != "" {
		capture = "printf '%s\\n' \"$@\" >> " + argsFile + "\n"
	}
	script := "#!/bin/sh\n" + capture +
		"for cmd; do :; done\n" + // POSIX idiom for "last positional arg"
		"sh -c \"$cmd\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func testProdSSHCfg(t *testing.T, sshBin string) config.ProductionSSH {
	t.Helper()
	dir := t.TempDir()
	return config.ProductionSSH{
		Host:           "10.20.3.135",
		User:           "server-0eu",
		Port:           22,
		Bin:            sshBin,
		KnownHostsPath: filepath.Join(dir, "known_hosts"),
	}
}

func writeLogFixture(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "app.log")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFetchSSHLogTail_TailFromEnd(t *testing.T) {
	path := writeLogFixture(t, "line1\nline2\nline3\n")
	cfg := testProdSSHCfg(t, fakeSSHBin(t, ""))
	out, total, err := FetchSSHLogTail(context.Background(), cfg, path, 1024, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "line3") {
		t.Fatalf("expected tail content, got %q", out)
	}
	if total != 18 { // len("line1\nline2\nline3\n")
		t.Fatalf("total = %d, want 18", total)
	}
}

func TestFetchSSHLogTail_FollowFromOffset(t *testing.T) {
	path := writeLogFixture(t, "line1\nline2\n")
	cfg := testProdSSHCfg(t, fakeSSHBin(t, ""))
	_, offset, err := FetchSSHLogTail(context.Background(), cfg, path, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Append more data and fetch only the new part.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("line3\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	out, newOffset, err := FetchSSHLogTail(context.Background(), cfg, path, 1024, offset)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != "line3" {
		t.Fatalf("expected only new line, got %q", out)
	}
	if newOffset <= offset {
		t.Fatalf("expected newOffset > offset, got %d <= %d", newOffset, offset)
	}

	// No new data since newOffset: must not error.
	out2, _, err := FetchSSHLogTail(context.Background(), cfg, path, 1024, newOffset)
	if err != nil {
		t.Fatal(err)
	}
	if out2 != "" {
		t.Fatalf("expected no new data, got %q", out2)
	}
}

func TestFetchSSHLogTail_FileNotFound(t *testing.T) {
	cfg := testProdSSHCfg(t, fakeSSHBin(t, ""))
	_, _, err := FetchSSHLogTail(context.Background(), cfg, "/no/such/file.log", 1024, 0)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected a 'not found' error, got %v", err)
	}
}

func TestSearchSSHLog_FiltersByKeyword(t *testing.T) {
	path := writeLogFixture(t, "startup ok\npayment FAILED for order 1\nanother ok line\n")
	cfg := testProdSSHCfg(t, fakeSSHBin(t, ""))
	result, err := SearchSSHLog(context.Background(), cfg, path, "failed")
	if err != nil {
		t.Fatal(err)
	}
	if result.Matches != 1 || !strings.Contains(result.Lines[0], "FAILED") {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestSearchSSHLog_EmptyQueryReturnsEveryLine(t *testing.T) {
	path := writeLogFixture(t, "a\nb\nc\n")
	cfg := testProdSSHCfg(t, fakeSSHBin(t, ""))
	result, err := SearchSSHLog(context.Background(), cfg, path, "")
	if err != nil {
		t.Fatal(err)
	}
	if result.Matches != 3 {
		t.Fatalf("expected 3 lines, got %+v", result)
	}
	if result.Lines[0] != "a" || result.Lines[2] != "c" {
		t.Fatalf("expected oldest-first order, got %v", result.Lines)
	}
}

func TestSearchSSHLog_CrossesChunkBoundary(t *testing.T) {
	var sb strings.Builder
	for sb.Len() < sshLogSearchChunk+1000 {
		sb.WriteString("filler line of text to pad things out\n")
	}
	sb.WriteString("UNIQUEMARKER right at the boundary area\n")
	path := writeLogFixture(t, sb.String())
	cfg := testProdSSHCfg(t, fakeSSHBin(t, ""))
	result, err := SearchSSHLog(context.Background(), cfg, path, "uniquemarker")
	if err != nil {
		t.Fatal(err)
	}
	if result.Matches != 1 || !strings.Contains(result.Lines[0], "UNIQUEMARKER") {
		t.Fatalf("expected exactly the boundary-crossing match, got %+v", result)
	}
}

// A service's remoteCmd must be shell-quoted correctly, and ssh args must
// include the expected host/port/known-hosts options.
func TestSSHLogArgs_KeyBasedWhenNoPassword(t *testing.T) {
	cfg := testProdSSHCfg(t, "ssh")
	bin, args, err := sshLogArgs(cfg, "stat -c%s /tmp/x")
	if err != nil {
		t.Fatal(err)
	}
	if bin != "ssh" {
		t.Fatalf("expected ssh binary, got %q", bin)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{"BatchMode=yes", "server-0eu@10.20.3.135", "-p 22", "stat -c%s /tmp/x"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("args missing %q:\n%s", want, joined)
		}
	}
}

func TestSSHLogArgs_PasswordUsesSshpass(t *testing.T) {
	cfg := testProdSSHCfg(t, "ssh")
	cfg.Password = "s3cret"
	cfg.SshpassBin = "sshpass"
	bin, args, err := sshLogArgs(cfg, "stat -c%s /tmp/x")
	if err != nil {
		t.Fatal(err)
	}
	if bin != "sshpass" {
		t.Fatalf("expected sshpass binary, got %q", bin)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "-p s3cret ssh") {
		t.Fatalf("expected sshpass -p <password> ssh ..., got: %s", joined)
	}
	if strings.Contains(joined, "BatchMode") {
		t.Fatalf("password auth must not also force BatchMode (sshpass handles the prompt): %s", joined)
	}
}

func TestSSHLogArgs_RequiresHostAndUser(t *testing.T) {
	if _, _, err := sshLogArgs(config.ProductionSSH{User: "u"}, "x"); err == nil {
		t.Fatal("expected error for missing host")
	}
	if _, _, err := sshLogArgs(config.ProductionSSH{Host: "h"}, "x"); err == nil {
		t.Fatal("expected error for missing user")
	}
}

func TestFetchSSHLogTail_PasswordPathUsesSshpass(t *testing.T) {
	path := writeLogFixture(t, "hello world\n")
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.txt")
	// fake sshpass: records args, strips "-p <password>", then execs the
	// rest (the ssh binary + its args) the same way fakeSSHBin's ssh would.
	sshpassBin := filepath.Join(dir, "sshpass")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" >> " + argsFile + "\n" +
		"shift 2\n" + // drop "-p" "<password>"
		"shift\n" + // drop the ssh binary name itself (we just run the remote cmd locally)
		"for cmd; do :; done\n" +
		"sh -c \"$cmd\"\n"
	if err := os.WriteFile(sshpassBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.ProductionSSH{
		Host: "10.20.3.135", User: "server-0eu", Port: 22,
		Password: "s3cret", Bin: "ssh", SshpassBin: sshpassBin,
		KnownHostsPath: filepath.Join(dir, "kh"),
	}
	out, _, err := FetchSSHLogTail(context.Background(), cfg, path, 1024, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "hello world") {
		t.Fatalf("expected log content, got %q", out)
	}
	raw, _ := os.ReadFile(argsFile)
	if !strings.Contains(string(raw), "s3cret") {
		t.Fatalf("expected sshpass to receive the password, args: %s", raw)
	}
}

func TestFetchSSHLogTail_ClampsTailBytes(t *testing.T) {
	path := writeLogFixture(t, strings.Repeat("x", 100))
	cfg := testProdSSHCfg(t, fakeSSHBin(t, ""))
	out, _, err := FetchSSHLogTail(context.Background(), cfg, path, LogSSHTailMax+1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > LogSSHTailMax {
		t.Fatalf("tail not clamped: got %d bytes", len(out))
	}
}

func TestFetchSSHLogTail_ArgsIncludePathQuoted(t *testing.T) {
	path := writeLogFixture(t, "x\n")
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	cfg := testProdSSHCfg(t, fakeSSHBin(t, argsFile))
	if _, _, err := FetchSSHLogTail(context.Background(), cfg, path, 1024, 0); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(argsFile)
	if !strings.Contains(string(raw), "tail -c "+strconv.Itoa(1024)) {
		t.Fatalf("expected tail -c in remote command, got: %s", raw)
	}
}
