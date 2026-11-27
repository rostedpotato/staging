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
	maxLogBytes          = 2 << 20        // 2 MiB cap for one-shot fetch
	maxLogLineBytes      = 64 << 10       // 64 KiB cap per streamed line
	logFetchTimeout      = 30 * time.Second
	logStreamMaxDuration = 10 * time.Minute
	logWaitDelay         = 3 * time.Second
)

// AllowedLogSince lists the accepted --since presets for container log queries.
var AllowedLogSince = []string{"5m", "15m", "1h", "6h", "24h"}

// LogOptions controls how `docker logs` is invoked on demand.
type LogOptions struct {
	Tail       int    // 1..MaxLogTail, defaults to DefaultLogTail
	Since      string // "" or one of AllowedLogSince
	Timestamps bool
	Follow     bool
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
	if opts.Timestamps {
		args = append(args, "--timestamps")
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
