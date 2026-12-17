package discovery

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"parkee/staging-platform/internal/config"
)

// sshLogTimeout bounds one SSH call to a production-like host for a log
// fetch/search chunk - generous enough for a slow network (e.g. the host is
// reached over the public internet, not a local VM) without hanging a
// request forever.
const sshLogTimeout = 20 * time.Second

// LogSSHTailDefault/Max mirror LogHTTPTailDefault/Max (byte-bounded, not
// line-bounded, same as a raw file fetch over HTTP - see http_logs.go).
const (
	LogSSHTailDefault = 100 << 10 // 100 KiB
	LogSSHTailMax     = 2 << 20   // 2 MiB cap
)

// sshLogArgs builds the argument list to run remoteCmd on a production-like
// host (see config.Production.SSH / Environment.LogSSHPaths), either via
// sshpass (password auth, the default the user chose for "0eu" so nothing
// has to be provisioned on that host) or plain ssh with BatchMode (key-based,
// same posture as AutomationSSH) if no password is configured.
func sshLogArgs(cfg config.ProductionSSH, remoteCmd string) (bin string, args []string, err error) {
	if cfg.Host == "" {
		return "", nil, fmt.Errorf("production.ssh.host is not set")
	}
	if cfg.User == "" {
		return "", nil, fmt.Errorf("production.ssh.user is not set")
	}
	sshArgs := []string{
		"-o", "ConnectTimeout=10",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "UserKnownHostsFile=" + cfg.KnownHostsPath,
		"-p", strconv.Itoa(cfg.Port),
		cfg.User + "@" + cfg.Host,
		remoteCmd,
	}
	if cfg.Password != "" {
		sshpassBin := cfg.SshpassBin
		if sshpassBin == "" {
			sshpassBin = "sshpass"
		}
		sshBin := cfg.Bin
		if sshBin == "" {
			sshBin = "ssh"
		}
		full := append([]string{"-p", cfg.Password, sshBin}, sshArgs...)
		return sshpassBin, full, nil
	}
	// No password: fall back to key-based auth (BatchMode so it fails fast
	// instead of hanging on a password prompt that can never be answered).
	sshArgs = append([]string{"-o", "BatchMode=yes"}, sshArgs...)
	sshBin := cfg.Bin
	if sshBin == "" {
		sshBin = "ssh"
	}
	return sshBin, sshArgs, nil
}

// runSSHLog executes remoteCmd on the production SSH host and returns its
// stdout, folding stderr into the error (mirrors discovery's local run/runT
// helpers, kept separate since this uses sshpass/password auth instead of a
// pinned key).
func runSSHLog(ctx context.Context, cfg config.ProductionSSH, remoteCmd string) (string, error) {
	bin, args, err := sshLogArgs(cfg, remoteCmd)
	if err != nil {
		return "", err
	}
	runCtx, cancel := context.WithTimeout(ctx, sshLogTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(runCtx, bin, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("ssh %s@%s: %w: %s", cfg.User, cfg.Host, err, lastLine(msg))
		}
		return "", fmt.Errorf("ssh %s@%s: %w", cfg.User, cfg.Host, err)
	}
	return stdout.String(), nil
}

// statSize runs `stat -c%s <path>` over SSH to get a file's current size in
// bytes, used as "total" by both FetchSSHLogTail (tail-from-end / offset
// bookkeeping) and SearchSSHLog (backward chunk walk) - mirrors how
// FetchHTTPLogTail/SearchHTTPLog learn the file size from Content-Range.
func statSize(ctx context.Context, cfg config.ProductionSSH, path string) (int64, error) {
	// The remote command always exits 0 (stat's own exit code is never
	// trusted) so a non-zero ssh exit can only mean a connection/auth
	// problem, never "file missing" - that is instead signaled by the
	// "__NOTFOUND__" sentinel in stdout, which stat's own stderr text
	// (which varies across coreutils/busybox/toybox) can never be
	// mistaken for.
	q := shellQuote(path)
	out, err := runSSHLog(ctx, cfg, "stat -c%s "+q+" 2>/dev/null || echo __NOTFOUND__")
	if err != nil {
		return 0, err
	}
	out = strings.TrimSpace(out)
	if out == "__NOTFOUND__" {
		return 0, fmt.Errorf("log file not found on the remote host: %s", path)
	}
	n, err := strconv.ParseInt(out, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("unexpected stat output %q", out)
	}
	return n, nil
}

// FetchSSHLogTail fetches part of a log file over SSH (password auth, see
// config.Production.SSH / Environment.LogSSHPaths), for a service with no
// HTTP log endpoint at all (e.g. "0eu"'s plain systemd services writing to
// /var/log/...). Mirrors FetchHTTPLogTail's shape: offset<=0 fetches the
// last tailBytes of the file; offset>0 fetches from that byte forward
// (used by live-follow polling). Returns the new offset (current file size)
// to pass on the next poll.
func FetchSSHLogTail(ctx context.Context, cfg config.ProductionSSH, path string, tailBytes int, offset int64) (text string, newOffset int64, err error) {
	if tailBytes <= 0 {
		tailBytes = LogSSHTailDefault
	}
	if tailBytes > LogSSHTailMax {
		tailBytes = LogSSHTailMax
	}
	total, err := statSize(ctx, cfg, path)
	if err != nil {
		return "", 0, err
	}
	if offset > 0 {
		if offset >= total {
			return "", total, nil // no new data since offset (file hasn't grown)
		}
		if total-offset > int64(tailBytes) {
			// Bound even a forward fetch: a very long poll gap shouldn't
			// pull an unbounded amount in one shot.
			offset = total - int64(tailBytes)
		}
		out, err := runSSHLog(ctx, cfg, "tail -c +"+strconv.FormatInt(offset+1, 10)+" "+shellQuote(path))
		if err != nil {
			return "", 0, err
		}
		return out, total, nil
	}
	out, err := runSSHLog(ctx, cfg, "tail -c "+strconv.Itoa(tailBytes)+" "+shellQuote(path))
	if err != nil {
		return "", 0, err
	}
	return out, total, nil
}

// sshLogSearchChunk mirrors httpLogSearchChunk: how much of the file
// SearchSSHLog reads per SSH round-trip while scanning backward.
const sshLogSearchChunk = 4 << 20 // 4 MiB

// fetchSSHRange fetches exactly [start, end] (inclusive) bytes of path over
// SSH via `tail -c +<start+1> ... | head -c <len>`, used by SearchSSHLog to
// walk the file backward in fixed-size chunks (same approach as
// fetchHTTPRange for a Log URL over HTTP).
func fetchSSHRange(ctx context.Context, cfg config.ProductionSSH, path string, start, end int64) (string, error) {
	n := end - start + 1
	if n <= 0 {
		return "", nil
	}
	cmd := "tail -c +" + strconv.FormatInt(start+1, 10) + " " + shellQuote(path) + " | head -c " + strconv.FormatInt(n, 10)
	return runSSHLog(ctx, cfg, cmd)
}

// SearchSSHLog is Search()/SearchHTTPLog's counterpart for a service with a
// Log Path (SSH) configured (see Environment.LogSSHPaths): like a plain
// file, there is no per-line timestamp metadata to filter by server-side,
// so only query (a case-insensitive substring) is applied, scanning
// backward from the end of the file in sshLogSearchChunk pieces until
// MaxSearchMatches/maxSearchBytes is hit or the whole file has been
// scanned. Matches are returned oldest-first, same as Search()/
// SearchHTTPLog, so the web layer renders all three the same way.
func SearchSSHLog(ctx context.Context, cfg config.ProductionSSH, path, query string) (LogSearchResult, error) {
	total, err := statSize(ctx, cfg, path)
	if err != nil {
		return LogSearchResult{}, err
	}

	query = strings.ToLower(query)
	var matches []string // reverse order (newest first) while scanning back
	var matchedBytes int
	var leftover string
	truncated := false

	end := total
	for end > 0 {
		start := end - sshLogSearchChunk
		if start < 0 {
			start = 0
		}
		chunk, err := fetchSSHRange(ctx, cfg, path, start, end-1)
		if err != nil {
			return LogSearchResult{}, err
		}
		text := chunk + leftover
		lines := strings.Split(text, "\n")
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

	for i, j := 0, len(matches)-1; i < j; i, j = i+1, j-1 {
		matches[i], matches[j] = matches[j], matches[i]
	}
	return LogSearchResult{Lines: matches, Matches: len(matches), Truncated: truncated}, nil
}
