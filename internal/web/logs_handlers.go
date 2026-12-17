package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"parkee/staging-platform/internal/auth"
	"parkee/staging-platform/internal/discovery"
	"parkee/staging-platform/internal/store"
)

type logsPage struct {
	Username        string
	IsAdmin         bool
	StagingEnvs     []string
	AutomationEnvs  []string
	ProductionEnvs  []string
	Services        []string
	SelectedEnv     string
	SelectedServer  string
	SelectedService string
	ContainerName   string
	Tail            int
	TailOptions     []int
	Since           string
	SinceOptions    []string
	Log             string
	Truncated       bool
	FetchedAt       string
	Error           string
	StreamURL       string
	DownloadURL     string
	// UsingLogURL is true when the selected service's logs come from an admin
	// configured Log URL (see store.Environment.LogURLs / /admin/production)
	// instead of docker/SSH - Since (time filtering) doesn't apply to it, and
	// Tail means "last N KB" instead of "last N lines".
	UsingLogURL bool
	// UsingLogSSHPath is the same idea as UsingLogURL, for a service read
	// directly over SSH (see store.Environment.LogSSHPaths /
	// /admin/production's "Log Path (SSH)" field) instead of HTTP or
	// docker/SSH-docker.
	UsingLogSSHPath bool
	// SearchURL is the base URL the "Browse / Search" panel's JS calls (with
	// from/to/q query params added client-side) - see handleLogsSearch. Empty
	// (panel hidden) until an env+service is selected.
	SearchURL string
	// SupportsTimeRange is false for a Log URL or Log Path (SSH) source: a
	// plain file has no per-line timestamp metadata to filter by
	// server-side (see discovery.SearchHTTPLog/SearchSSHLog), so only the
	// keyword field makes sense.
	SupportsTimeRange bool
}

func (s *Server) resolveLogTarget(envName, serviceName string) (*store.Environment, string, error) {
	env, svc, _, _, err := s.resolveLogTargetWithURL(envName, serviceName)
	return env, svc, err
}

// resolveLogTargetWithURL is resolveLogTarget plus the service's configured
// Log URL (see store.Environment.LogURLs / /admin/production's "Log URL"
// field) and/or Log Path over SSH (see store.Environment.LogSSHPaths /
// /admin/production's "Log Path (SSH)" field), if either is set. A non-empty
// logURL means the caller must fetch logs over HTTP (see
// discovery.FetchHTTPLogTail); a non-empty logSSHPath means over SSH
// password auth instead (see discovery.FetchSSHLogTail) - both take
// priority over every other check below (opted into by an admin for exactly
// the envs/services that have no other way to read logs, e.g. a custom
// systemd/VM env like "0eu" or a staging env on its own VM like
// "development-07"). At most one of logURL/logSSHPath is ever non-empty
// (logURL is checked first if an admin somehow fills both for the same
// service).
func (s *Server) resolveLogTargetWithURL(envName, serviceName string) (env *store.Environment, service, logURL, logSSHPath string, err error) {
	envName = strings.TrimSpace(envName)
	serviceName = strings.TrimSpace(serviceName)
	if envName == "" {
		return nil, "", "", "", errors.New("env is required")
	}
	env, err = s.st.GetEnvironment(envName)
	if err != nil {
		return nil, "", "", "", err
	}
	if env == nil || env.Status != store.EnvActive {
		return nil, "", "", "", fmt.Errorf("unknown or inactive env %q", envName)
	}
	dbHidden, _ := s.st.HiddenSlots()
	if s.cfg.Hidden(env.Name) || dbHidden[env.Name] {
		return nil, "", "", "", fmt.Errorf("unknown or hidden env %q", envName)
	}
	if url := env.LogURLs[serviceName]; url != "" {
		return env, serviceName, url, "", nil
	}
	if path := env.LogSSHPaths[serviceName]; path != "" {
		return env, serviceName, "", path, nil
	}
	// Production-like envs (see config.Production) run plain systemd
	// services, not Docker: there is no container to read logs from. Reject
	// here with a clear message instead of letting it fall through to
	// ContainerName's generic "unknown server" error.
	if env.Server == store.ServerProduction {
		return nil, "", "", "", fmt.Errorf("logs are not available for production-like env %q (no Docker container on that host; configure a Log URL or Log Path (SSH) on /admin/production to read its logs)", envName)
	}
	if !s.disc.ValidLogService(serviceName) {
		return nil, "", "", "", fmt.Errorf("logs are not available for service %q", serviceName)
	}
	// A staging/automation service with a manual probe URL override (see
	// /admin/production: used when an env's host doesn't share the usual
	// probe host, e.g. development-07) is checked over HTTP, not a local
	// docker container - so there is nothing for `docker logs` to read.
	if env.ProbeURLs[serviceName] != "" {
		return nil, "", "", "", fmt.Errorf("logs are not available for %q on env %q (checked by a manual probe URL, not a Docker container; configure a Log URL or Log Path (SSH) on /admin/production to read its logs)", serviceName, envName)
	}
	return env, serviceName, "", "", nil
}

func parseLogOptions(r *http.Request, defaultTail, maxTail int) (discovery.LogOptions, error) {
	opts := discovery.LogOptions{Tail: defaultTail}
	if raw := strings.TrimSpace(r.URL.Query().Get("tail")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return opts, fmt.Errorf("invalid tail %q", raw)
		}
		if n > maxTail {
			n = maxTail
		}
		opts.Tail = n
	}
	since := strings.TrimSpace(r.URL.Query().Get("since"))
	if !discovery.ValidLogSince(since) {
		return opts, fmt.Errorf("invalid since %q", since)
	}
	opts.Since = since
	return opts, nil
}

func buildLogsQuery(env, service string, opts discovery.LogOptions) string {
	q := url.Values{}
	q.Set("env", env)
	q.Set("service", service)
	q.Set("tail", strconv.Itoa(opts.Tail))
	if opts.Since != "" {
		q.Set("since", opts.Since)
	}
	return q.Encode()
}

func (s *Server) handleLogsPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	u := auth.UserFrom(r.Context())
	services := s.cfg.Discovery.Services
	q := r.URL.Query()
	selectedEnv := strings.TrimSpace(q.Get("env"))
	selectedService := strings.TrimSpace(q.Get("service"))
	if selectedEnv != "" && selectedService == "" && len(services) > 0 {
		selectedService = services[0]
	}

	opts, optErr := parseLogOptions(r, discovery.DefaultLogTail, discovery.MaxLogTail)
	data := logsPage{
		Username:        u.Username,
		IsAdmin:         u.IsAdmin(),
		StagingEnvs:     s.envNames(store.ServerStaging),
		AutomationEnvs:  s.envNames(store.ServerAutomation),
		ProductionEnvs:  s.envNames(store.ServerProduction),
		Services:        services,
		SelectedEnv:     selectedEnv,
		SelectedService: selectedService,
		Tail:            opts.Tail,
		TailOptions:     []int{100, 200, 500, 1000},
		Since:           opts.Since,
		SinceOptions:    discovery.AllowedLogSince,
	}

	if selectedEnv != "" {
		env, svc, logURL, logSSHPath, err := s.resolveLogTargetWithURL(selectedEnv, selectedService)
		if err != nil {
			data.Error = err.Error()
		} else if optErr != nil {
			data.Error = optErr.Error()
		} else {
			data.SelectedServer = env.Server
			data.UsingLogURL = logURL != ""
			data.UsingLogSSHPath = logSSHPath != ""
			data.SupportsTimeRange = logURL == "" && logSSHPath == ""
			if logURL == "" && logSSHPath == "" {
				data.ContainerName, _ = s.disc.ContainerName(env.Server, env.Name, svc, s.cfg.Automation)
			}

			streamOpts := opts
			if streamOpts.Tail > discovery.MaxLogStreamTail {
				streamOpts.Tail = discovery.MaxLogStreamTail
			}
			data.StreamURL = "/logs/stream?" + buildLogsQuery(env.Name, svc, streamOpts)
			data.DownloadURL = "/logs/download?" + buildLogsQuery(env.Name, svc, opts)
			data.SearchURL = "/logs/search?" + url.Values{"env": {env.Name}, "service": {svc}}.Encode()

			select {
			case s.logFetchSem <- struct{}{}:
				defer func() { <-s.logFetchSem }()
				var out string
				var trunc bool
				var fetchErr error
				switch {
				case logURL != "":
					out, _, fetchErr = discovery.FetchHTTPLogTail(r.Context(), logURL, s.cfg.Discovery.LogToken, discovery.LogHTTPTailDefault, 0)
				case logSSHPath != "":
					out, _, fetchErr = discovery.FetchSSHLogTail(r.Context(), s.cfg.Production.SSH, logSSHPath, discovery.LogSSHTailDefault, 0)
				default:
					out, trunc, fetchErr = s.disc.FetchLogs(r.Context(), env.Server, env.Name, svc, s.cfg.Automation, opts)
				}
				if fetchErr != nil {
					data.Error = fetchErr.Error()
				} else {
					data.Log = out
					data.Truncated = trunc
					data.FetchedAt = time.Now().Local().Format("2006-01-02 15:04:05")
				}
			default:
				data.Error = "Too many log requests in progress; please retry in a moment."
			}
		}
	}

	s.render(w, "logs.html", data)
}

func (s *Server) handleLogsDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	env, svc, logURL, logSSHPath, err := s.resolveLogTargetWithURL(q.Get("env"), q.Get("service"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	opts, err := parseLogOptions(r, discovery.DefaultLogTail, discovery.MaxLogTail)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	select {
	case s.logFetchSem <- struct{}{}:
		defer func() { <-s.logFetchSem }()
	default:
		http.Error(w, "too many log requests in progress; please retry shortly", http.StatusTooManyRequests)
		return
	}

	var out string
	var trunc bool
	switch {
	case logURL != "":
		out, _, err = discovery.FetchHTTPLogTail(r.Context(), logURL, s.cfg.Discovery.LogToken, discovery.LogHTTPTailMax, 0)
	case logSSHPath != "":
		out, _, err = discovery.FetchSSHLogTail(r.Context(), s.cfg.Production.SSH, logSSHPath, discovery.LogSSHTailMax, 0)
	default:
		out, trunc, err = s.disc.FetchLogs(r.Context(), env.Server, env.Name, svc, s.cfg.Automation, opts)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", env.Name+"-"+svc+".log"))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write([]byte(out))
	if trunc {
		_, _ = w.Write([]byte("\n... [output truncated at 2 MiB limit] ...\n"))
	}
}

func (s *Server) handleLogsStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	env, svc, logURL, logSSHPath, err := s.resolveLogTargetWithURL(q.Get("env"), q.Get("service"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	opts, err := parseLogOptions(r, discovery.DefaultLogTail, discovery.MaxLogStreamTail)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	select {
	case s.logStreamSem <- struct{}{}:
		defer func() { <-s.logStreamSem }()
	default:
		http.Error(w, "too many active live log streams; try again shortly", http.StatusTooManyRequests)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	fmt.Fprintf(w, "event: ready\ndata: connected\n\n")
	flusher.Flush()

	streamCtx, cancel := context.WithCancel(r.Context())
	defer cancel()

	if logURL != "" {
		s.streamHTTPLog(streamCtx, w, flusher, logURL)
		return
	}
	if logSSHPath != "" {
		s.streamSSHLog(streamCtx, w, flusher, logSSHPath)
		return
	}

	lines := make(chan string, 64)
	done := make(chan error, 1)
	go func() {
		done <- s.disc.StreamLogs(streamCtx, env.Server, env.Name, svc, s.cfg.Automation, opts, func(line string) error {
			select {
			case lines <- line:
				return nil
			case <-streamCtx.Done():
				return streamCtx.Err()
			}
		})
	}()

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case line := <-lines:
			fmt.Fprintf(w, "event: log\ndata: %s\n\n", sanitizeSSE(line))
			flusher.Flush()
		case streamErr := <-done:
		drain:
			for {
				select {
				case line := <-lines:
					fmt.Fprintf(w, "event: log\ndata: %s\n\n", sanitizeSSE(line))
				default:
					break drain
				}
			}
			switch {
			case errors.Is(streamErr, context.DeadlineExceeded):
				fmt.Fprintf(w, "event: done\ndata: Live stream stopped after 10 minutes to keep the server lightweight. Click Start live to reconnect.\n\n")
			case streamErr == nil:
				fmt.Fprintf(w, "event: done\ndata: Container log stream ended.\n\n")
			case !errors.Is(streamErr, context.Canceled):
				fmt.Fprintf(w, "event: stream_error\ndata: %s\n\n", sanitizeSSE(streamErr.Error()))
			}
			flusher.Flush()
			return
		case <-keepalive.C:
			fmt.Fprintf(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

// httpLogPollInterval is how often streamHTTPLog re-fetches a Log URL while
// "live" is on. There is no native follow/push for a plain HTTP file (unlike
// `docker logs --follow`), so this simulates it by polling with a growing
// Range offset - see discovery.FetchHTTPLogTail.
const httpLogPollInterval = 3 * time.Second

// streamHTTPLog is handleLogsStream's branch for a service with a Log URL
// (see store.Environment.LogURLs): it polls the URL every httpLogPollInterval
// for bytes past the last seen offset and emits each new line as an SSE
// "log" event, so the existing logs.html EventSource handling (live toggle,
// client-side filter, auto-scroll) works unchanged. It starts from the
// current end of file (does not replay the whole file) so "Start live" only
// shows what's new from that point on, matching docker's --follow behavior.
func (s *Server) streamHTTPLog(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, logURL string) {
	// Find the current end of file without printing it, so live mode starts
	// from "now" like docker logs --follow does.
	_, offset, err := discovery.FetchHTTPLogTail(ctx, logURL, s.cfg.Discovery.LogToken, 1, 0)
	if err != nil {
		fmt.Fprintf(w, "event: stream_error\ndata: %s\n\n", sanitizeSSE(err.Error()))
		flusher.Flush()
		return
	}

	ticker := time.NewTicker(httpLogPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			text, newOffset, err := discovery.FetchHTTPLogTail(ctx, logURL, s.cfg.Discovery.LogToken, discovery.LogHTTPTailDefault, offset)
			if err != nil {
				fmt.Fprintf(w, "event: stream_error\ndata: %s\n\n", sanitizeSSE(err.Error()))
				flusher.Flush()
				return
			}
			if newOffset < offset {
				// The file shrank (rotated to a fresh file under the same
				// name) - restart from its new end instead of erroring out.
				offset = newOffset
				continue
			}
			offset = newOffset
			for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
				if line == "" {
					continue
				}
				fmt.Fprintf(w, "event: log\ndata: %s\n\n", sanitizeSSE(line))
			}
			flusher.Flush()
		}
	}
}

// sshLogPollInterval is streamSSHLog's counterpart to httpLogPollInterval.
// Slightly longer than the HTTP one: each poll opens a brand-new SSH
// connection (via sshpass, see discovery.FetchSSHLogTail), which is heavier
// than a plain HTTP request - polling too fast would load the remote host
// and this platform's container with constant SSH handshakes for no real
// benefit (log lines on "0eu" don't appear faster than every few seconds
// anyway).
const sshLogPollInterval = 5 * time.Second

// streamSSHLog is handleLogsStream's branch for a service with a Log Path
// (SSH) configured (see store.Environment.LogSSHPaths): mirrors
// streamHTTPLog exactly, just backed by discovery.FetchSSHLogTail (password
// SSH) instead of an HTTP Range request - there is no native follow/push
// for a plain file over SSH either, so this simulates it by polling with a
// growing byte offset.
func (s *Server) streamSSHLog(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, logSSHPath string) {
	_, offset, err := discovery.FetchSSHLogTail(ctx, s.cfg.Production.SSH, logSSHPath, 1, 0)
	if err != nil {
		fmt.Fprintf(w, "event: stream_error\ndata: %s\n\n", sanitizeSSE(err.Error()))
		flusher.Flush()
		return
	}

	ticker := time.NewTicker(sshLogPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			text, newOffset, err := discovery.FetchSSHLogTail(ctx, s.cfg.Production.SSH, logSSHPath, discovery.LogSSHTailDefault, offset)
			if err != nil {
				fmt.Fprintf(w, "event: stream_error\ndata: %s\n\n", sanitizeSSE(err.Error()))
				flusher.Flush()
				return
			}
			if newOffset < offset {
				// The file shrank (rotated/truncated) - restart from its new
				// end instead of erroring out.
				offset = newOffset
				continue
			}
			offset = newOffset
			for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
				if line == "" {
					continue
				}
				fmt.Fprintf(w, "event: log\ndata: %s\n\n", sanitizeSSE(line))
			}
			flusher.Flush()
		}
	}
}

func sanitizeSSE(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	return strings.ReplaceAll(s, "\n", " ")
}

// logsSearchResponse is handleLogsSearch's JSON body. Lines are returned
// oldest-first, matching LogSearchResult, so the UI can append them in
// reading order for its virtual-scroll list.
type logsSearchResponse struct {
	Lines     []string `json:"lines"`
	Matches   int      `json:"matches"`
	Truncated bool     `json:"truncated"`
	Error     string   `json:"error,omitempty"`
}

// handleLogsSearch is the "Browse / Search" panel's backend: given an env,
// service, optional (from, to) RFC3339 time range, and an optional keyword,
// it returns only the matching lines as JSON - never the whole range. This
// is what makes browsing a 50,000-line window for one keyword (e.g.
// "failed") practical: Docker filters by time server-side (--since/
// --until), this filters by keyword server-side too (discovery.Search), and
// only the (typically much smaller) result set ever reaches the browser.
// For a service with a configured Log URL (see store.Environment.LogURLs),
// the time range is ignored (see discovery.SearchHTTPLog's doc comment) and
// only the keyword is applied.
func (s *Server) handleLogsSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	env, svc, logURL, logSSHPath, err := s.resolveLogTargetWithURL(q.Get("env"), q.Get("service"))
	if err != nil {
		writeLogsSearchError(w, http.StatusBadRequest, err)
		return
	}
	query := strings.TrimSpace(q.Get("q"))

	select {
	case s.logFetchSem <- struct{}{}:
		defer func() { <-s.logFetchSem }()
	default:
		writeLogsSearchError(w, http.StatusTooManyRequests, errors.New("too many log requests in progress; please retry shortly"))
		return
	}

	var result discovery.LogSearchResult
	switch {
	case logURL != "":
		result, err = discovery.SearchHTTPLog(r.Context(), logURL, s.cfg.Discovery.LogToken, query)
	case logSSHPath != "":
		result, err = discovery.SearchSSHLog(r.Context(), s.cfg.Production.SSH, logSSHPath, query)
	default:
		opts := discovery.LogSearchOptions{
			From:  strings.TrimSpace(q.Get("from")),
			To:    strings.TrimSpace(q.Get("to")),
			Query: query,
		}
		if !discovery.ValidLogTimestamp(opts.From) || !discovery.ValidLogTimestamp(opts.To) {
			writeLogsSearchError(w, http.StatusBadRequest, errors.New("invalid time range"))
			return
		}
		result, err = s.disc.Search(r.Context(), env.Server, env.Name, svc, s.cfg.Automation, opts)
	}
	if err != nil {
		writeLogsSearchError(w, http.StatusBadGateway, err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(logsSearchResponse{Lines: result.Lines, Matches: result.Matches, Truncated: result.Truncated})
}

func writeLogsSearchError(w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(logsSearchResponse{Error: err.Error()})
}
