package discovery

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"parkee/staging-platform/internal/config"
	"parkee/staging-platform/internal/store"
)

const (
	DefaultLogTail   = 200
	MaxLogTail       = 1000
	MaxLogStreamTail = 500
)

var (
	maxLogBytes          = 2 << 20  // 2 MiB cap for one-shot fetch
	maxLogLineBytes      = 64 << 10 // 64 KiB cap per streamed line
	logFetchTimeout      = 30 * time.Second
	logStreamMaxDuration = 10 * time.Minute
	logWaitDelay         = 3 * time.Second
	// logSearchTimeout bounds one Search (docker logs --since/--until, no
	// --tail) request. Longer than logFetchTimeout because a wide time range
	// on a busy env can mean scanning well past MaxSearchMatches worth of
	// lines before finding enough that match Query.
	logSearchTimeout = 90 * time.Second
)

// AllowedLogSince lists the accepted --since presets for container log queries.
var AllowedLogSince = []string{"5m", "15m", "1h", "6h", "24h"}

// LogOptions controls how `docker logs` is invoked on demand.
type LogOptions struct {
	Tail   int    // 1..MaxLogTail, defaults to DefaultLogTail
	Since  string // "" or one of AllowedLogSince
	Follow bool
}

// ValidLogSince reports whether s is empty or one of the allowed --since presets.
func ValidLogSince(s string) bool {
	if s == "" {
		return true
	}
	for _, allowed := range AllowedLogSince {
		if s == allowed {
			return true
		}
	}
	return false
}

// MaxSearchMatches and maxSearchBytes bound a Search() call so a very wide
// time range or a very common keyword can't exhaust the platform container's
// memory (mem_limit: 192m) or hang the request forever - results are cut off
// (Truncated=true) rather than growing unbounded. The UI should tell the
// user to narrow the time range or keyword if they hit this.
const (
	MaxSearchMatches = 5000
	maxSearchBytes   = 8 << 20 // 8 MiB of matched text
)

// LogSearchOptions controls a Search() call: a (From, To) time range plus an
// optional case-insensitive substring Query, similar in spirit to
// `docker logs --since <From> --until <To> | grep -i <Query>` (see
// SearchLogs) - used for browsing a wide window (e.g. "16:00-17:00,
// 50,000 lines") for a keyword (e.g. "failed") without ever pulling the
// whole range to the browser.
type LogSearchOptions struct {
	From  string // RFC3339 timestamp, inclusive; "" = DefaultSearchWindow ago
	To    string // RFC3339 timestamp, inclusive; "" = now
	Query string // case-insensitive substring filter; "" = every line in range
}

// DefaultSearchWindow bounds how far back a Search() call reads when From is
// not given, so a bare keyword search (no explicit range) can't accidentally
// ask Docker to scan a container's entire lifetime.
const DefaultSearchWindow = 24 * time.Hour

// LogSearchResult is what Search() (docker/SSH) and SearchHTTPLog (Log URL)
// both return, so the web layer can render either the same way.
type LogSearchResult struct {
	Lines     []string // matching lines, oldest first
	Matches   int      // len(Lines) - kept as a field for a future "total seen" split
	Truncated bool     // hit MaxSearchMatches or maxSearchBytes; narrow the query/range
}

// ValidLogTimestamp reports whether s is empty or a valid RFC3339 timestamp,
// as used by Search()'s From/To fields (an HTML <input type="datetime-local">
// value plus a fixed offset is converted to RFC3339 before reaching here -
// see web/logs_handlers.go).
func ValidLogTimestamp(s string) bool {
	if s == "" {
		return true
	}
	_, err := time.Parse(time.RFC3339, s)
	return err == nil
}

// ValidLogService reports whether service is a configured container service
// (excluding static services such as wbo) with a safe name.
func (d *Discoverer) ValidLogService(service string) bool {
	if !composeNameRe.MatchString(service) {
		return false
	}
	for _, svc := range d.cfg.Services {
		if svc == service {
			return true
		}
	}
	return false
}

// ContainerName validates server/env/service and returns the Docker container name.
func (d *Discoverer) ContainerName(server, env, service string, auto config.Automation) (string, error) {
	if !envNameRe.MatchString(env) {
		return "", fmt.Errorf("invalid env name %q", env)
	}
	if !d.ValidLogService(service) {
		return "", fmt.Errorf("unknown log service %q", service)
	}
	var infix string
	switch server {
	case store.ServerStaging:
		infix = "-"
	case store.ServerAutomation:
		infix = "-" + auto.ContainerInfix
	default:
		return "", fmt.Errorf("unknown server %q", server)
	}
	name := service + infix + env
	if !composeNameRe.MatchString(name) {
		return "", fmt.Errorf("invalid container name %q", name)
	}
	return name, nil
}

func (d *Discoverer) buildLogCmd(ctx context.Context, server, env, service string, auto config.Automation, opts LogOptions) (*exec.Cmd, string, error) {
	container, err := d.ContainerName(server, env, service, auto)
	if err != nil {
		return nil, "", err
	}
	if !ValidLogSince(opts.Since) {
		return nil, "", fmt.Errorf("invalid since value %q", opts.Since)
	}
	tail := opts.Tail
	if tail <= 0 {
		tail = DefaultLogTail
	}
	maxTail := MaxLogTail
	if opts.Follow {
		maxTail = MaxLogStreamTail
	}
	if tail > maxTail {
		tail = maxTail
	}

	args := []string{"logs", "--tail", strconv.Itoa(tail)}
	if opts.Since != "" {
		args = append(args, "--since", opts.Since)
	}
	if opts.Follow {
		args = append(args, "--follow")
	}
	args = append(args, container)

	var cmd *exec.Cmd
	switch server {
	case store.ServerStaging:
		cmd = exec.CommandContext(ctx, d.cfg.DockerBin, args...)
	case store.ServerAutomation:
		quoted := make([]string, len(args))
		for i, a := range args {
			quoted[i] = shellQuote(a)
		}
		sshA, err := sshArgs(auto, "docker "+strings.Join(quoted, " "))
		if err != nil {
			return nil, "", err
		}
		cmd = exec.CommandContext(ctx, auto.SSH.Bin, sshA...)
	default:
		return nil, "", fmt.Errorf("unknown server %q", server)
	}
	cmd.WaitDelay = logWaitDelay
	return cmd, container, nil
}

// buildSearchCmd is buildLogCmd's counterpart for Search(): no --tail (a
// time range, not a line count, bounds how much is read), and --since/
// --until instead of the Tail-mode --since preset.
func (d *Discoverer) buildSearchCmd(ctx context.Context, server, env, service string, auto config.Automation, opts LogSearchOptions) (*exec.Cmd, string, error) {
	container, err := d.ContainerName(server, env, service, auto)
	if err != nil {
		return nil, "", err
	}
	if !ValidLogTimestamp(opts.From) || !ValidLogTimestamp(opts.To) {
		return nil, "", fmt.Errorf("invalid time range")
	}
	from := opts.From
	if from == "" {
		from = time.Now().Add(-DefaultSearchWindow).UTC().Format(time.RFC3339)
	}

	args := []string{"logs", "--timestamps", "--since", from}
	if opts.To != "" {
		args = append(args, "--until", opts.To)
	}
	args = append(args, container)

	var cmd *exec.Cmd
	switch server {
	case store.ServerStaging:
		cmd = exec.CommandContext(ctx, d.cfg.DockerBin, args...)
	case store.ServerAutomation:
		quoted := make([]string, len(args))
		for i, a := range args {
			quoted[i] = shellQuote(a)
		}
		sshA, err := sshArgs(auto, "docker "+strings.Join(quoted, " "))
		if err != nil {
			return nil, "", err
		}
		cmd = exec.CommandContext(ctx, auto.SSH.Bin, sshA...)
	default:
		return nil, "", fmt.Errorf("unknown server %q", server)
	}
	cmd.WaitDelay = logWaitDelay
	return cmd, container, nil
}

// Search reads container logs within a (From, To) time range, line by line,
// keeping only lines that contain Query (case-insensitive substring; every
// line if Query is empty). Unlike FetchLogs, the full range is never
// buffered: Docker itself only emits lines within [From, To] (--since/
// --until, at the log-driver level), and this scans that stream once without
// holding more than one line in memory at a time - the --timestamps prefix
// Docker adds to every line is stripped before matching/returning it. This
// is the concept behind "browse 50,000 lines from 16:00-17:00 for the word
// failed": Docker does the time filtering, this does the keyword filtering,
// and only matches ever reach the caller.
//
// --until is NOT trusted blindly: some Docker Engine/API versions silently
// ignore it (accept the flag, filter nothing) instead of erroring, which
// would otherwise make a "16:00-17:00" search quietly return the entire
// log. The line's own --timestamps-added RFC3339Nano prefix is parsed and
// re-checked against [From, To] here before the line is considered at all,
// so correctness never depends on the remote Docker version/behavior.
func (d *Discoverer) Search(ctx context.Context, server, env, service string, auto config.Automation, opts LogSearchOptions) (LogSearchResult, error) {
	runCtx, cancel := context.WithTimeout(ctx, logSearchTimeout)
	defer cancel()

	cmd, container, err := d.buildSearchCmd(runCtx, server, env, service, auto, opts)
	if err != nil {
		return LogSearchResult{}, err
	}

	from := opts.From
	if from == "" {
		from = time.Now().Add(-DefaultSearchWindow).UTC().Format(time.RFC3339)
	}
	fromT, _ := time.Parse(time.RFC3339, from)
	var toT time.Time
	hasTo := opts.To != ""
	if hasTo {
		toT, _ = time.Parse(time.RFC3339, opts.To)
	}

	pr, pw, err := os.Pipe()
	if err != nil {
		return LogSearchResult{}, err
	}
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		return LogSearchResult{}, formatLogExecErr(server, container, auto, err, "")
	}
	pw.Close()

	query := strings.ToLower(opts.Query)
	var result LogSearchResult
	var matchedBytes int
	var lastLine string
	sc := bufio.NewScanner(pr)
	sc.Buffer(make([]byte, 0, 64*1024), maxLogLineBytes)
	for sc.Scan() {
		raw := sc.Text()
		if raw == "" {
			continue
		}
		lastLine = raw
		ts, line := splitDockerTimestamp(raw)
		// Re-check the time range ourselves instead of trusting --since/
		// --until to have actually filtered anything (see doc comment).
		if !ts.IsZero() {
			if ts.Before(fromT) {
				continue
			}
			if hasTo && ts.After(toT) {
				continue
			}
		}
		if query != "" && !strings.Contains(strings.ToLower(line), query) {
			continue
		}
		matchedBytes += len(line) + 1
		result.Lines = append(result.Lines, line)
		result.Matches++
		if result.Matches >= MaxSearchMatches || matchedBytes >= maxSearchBytes {
			result.Truncated = true
			cancel() // stop docker from producing more than we'll use
			break
		}
	}
	scanErr := sc.Err()
	pr.Close()
	waitErr := cmd.Wait()

	if result.Truncated {
		// A deliberate stop, not a real failure - the caller already has
		// MaxSearchMatches worth of results and was told to narrow down.
		return result, nil
	}
	if scanErr != nil {
		return result, formatLogExecErr(server, container, auto, scanErr, lastLine)
	}
	if waitErr != nil {
		return result, formatLogExecErr(server, container, auto, waitErr, lastLine)
	}
	return result, nil
}

// splitDockerTimestamp splits off and parses the RFC3339Nano prefix `docker
// logs --timestamps` adds to every line (e.g.
// "2026-12-15T09:00:00.123456789Z the app's own log line here"), returning
// the parsed time and the rest of the line. --timestamps is added so
// Search() can re-check each line's time against (From, To) itself (see
// Search's doc comment on why --since/--until alone isn't trusted); the
// app's own log lines already carry their own human timestamp, so the
// Docker-added one is just noise once filtering is done and is always
// stripped from the returned line. If the line has no valid timestamp
// prefix (unexpected, but shouldn't happen with --timestamps), the zero
// Time is returned alongside the original, unmodified line.
func splitDockerTimestamp(line string) (time.Time, string) {
	sp := strings.IndexByte(line, ' ')
	if sp <= 0 {
		return time.Time{}, line
	}
	ts, err := time.Parse(time.RFC3339Nano, line[:sp])
	if err != nil {
		return time.Time{}, line
	}
	return ts, line[sp+1:]
}

func formatLogExecErr(server, container string, auto config.Automation, waitErr error, detail string) error {
	detail = strings.TrimSpace(detail)
	if server == store.ServerAutomation {
		if detail != "" {
			return fmt.Errorf("ssh %s@%s docker logs %s: %w: %s", auto.SSH.User, auto.Host, container, waitErr, detail)
		}
		return fmt.Errorf("ssh %s@%s docker logs %s: %w", auto.SSH.User, auto.Host, container, waitErr)
	}
	if detail != "" {
		return fmt.Errorf("docker logs %s: %w: %s", container, waitErr, detail)
	}
	return fmt.Errorf("docker logs %s: %w", container, waitErr)
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if t := strings.TrimSpace(lines[i]); t != "" {
			return t
		}
	}
	return ""
}

// FetchLogs reads container logs on demand without storing them.
// It returns the captured output, whether output was truncated at maxLogBytes, and any error.
func (d *Discoverer) FetchLogs(ctx context.Context, server, env, service string, auto config.Automation, opts LogOptions) (string, bool, error) {
	opts.Follow = false
	runCtx, cancel := context.WithTimeout(ctx, logFetchTimeout)
	defer cancel()

	cmd, container, err := d.buildLogCmd(runCtx, server, env, service, auto, opts)
	if err != nil {
		return "", false, err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return "", false, err
	}
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		return "", false, formatLogExecErr(server, container, auto, err, "")
	}
	pw.Close()

	buf, readErr := io.ReadAll(io.LimitReader(pr, int64(maxLogBytes+1)))
	truncated := false
	if len(buf) > maxLogBytes {
		truncated = true
		buf = buf[:maxLogBytes]
		cancel()
	}
	pr.Close()
	waitErr := cmd.Wait()

	if !truncated {
		if readErr != nil {
			return "", false, formatLogExecErr(server, container, auto, readErr, lastNonEmptyLine(string(buf)))
		}
		if waitErr != nil {
			return "", false, formatLogExecErr(server, container, auto, waitErr, lastNonEmptyLine(string(buf)))
		}
	}
	return string(buf), truncated, nil
}

// StreamLogs streams container logs line by line via `docker logs --follow`.
// Lines longer than maxLogLineBytes are split cleanly to bound memory usage.
func (d *Discoverer) StreamLogs(ctx context.Context, server, env, service string, auto config.Automation, opts LogOptions, onLine func(string) error) error {
	opts.Follow = true
	runCtx, cancel := context.WithTimeout(ctx, logStreamMaxDuration)
	defer cancel()

	cmd, container, err := d.buildLogCmd(runCtx, server, env, service, auto, opts)
	if err != nil {
		return err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		return formatLogExecErr(server, container, auto, err, "")
	}
	pw.Close()

	br := bufio.NewReaderSize(pr, 8192)
	var pending []byte
	var lastLine string
	emit := func(raw []byte) error {
		line := strings.TrimRight(string(raw), "\r\n")
		if strings.TrimSpace(line) != "" {
			lastLine = line
		}
		return onLine(line)
	}

	var callbackErr error
	for {
		frag, err := br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			space := maxLogLineBytes - len(pending)
			if space > len(frag) {
				pending = append(pending, frag...)
				continue
			}
			pending = append(pending, frag[:space]...)
			if cbErr := emit(pending); cbErr != nil {
				callbackErr = cbErr
				break
			}
			pending = pending[:0]
			rest := frag[space:]
			for len(rest) >= maxLogLineBytes {
				if cbErr := emit(rest[:maxLogLineBytes]); cbErr != nil {
					callbackErr = cbErr
					break
				}
				rest = rest[maxLogLineBytes:]
			}
			if callbackErr != nil {
				break
			}
			pending = append(pending, rest...)
			continue
		}

		if len(pending) > 0 || len(frag) > 0 {
			var combined []byte
			if len(pending) > 0 {
				combined = append(pending, frag...)
				pending = pending[:0]
			} else {
				combined = frag
			}
			// If a line with pending exceeded maxLogLineBytes right at '\n', split cleanly.
			for len(combined) > maxLogLineBytes {
				if cbErr := emit(combined[:maxLogLineBytes]); cbErr != nil {
					callbackErr = cbErr
					break
				}
				combined = combined[maxLogLineBytes:]
			}
			if callbackErr != nil {
				break
			}
			// Do not emit an empty trailing slice on EOF without newline.
			if err == nil || len(bytes.TrimRight(combined, "\r\n")) > 0 {
				if cbErr := emit(combined); cbErr != nil {
					callbackErr = cbErr
					break
				}
			}
		}

		if err != nil {
			break
		}
	}

	if callbackErr != nil {
		cancel()
		pr.Close()
		_ = cmd.Wait()
		return callbackErr
	}

	pr.Close()
	waitErr := cmd.Wait()
	if runCtx.Err() != nil {
		return runCtx.Err()
	}
	if waitErr != nil {
		return formatLogExecErr(server, container, auto, waitErr, lastLine)
	}
	return nil
}
