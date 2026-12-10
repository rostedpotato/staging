package web

import (
	"context"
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
}

func (s *Server) resolveLogTarget(envName, serviceName string) (*store.Environment, string, error) {
	envName = strings.TrimSpace(envName)
	serviceName = strings.TrimSpace(serviceName)
	if envName == "" {
		return nil, "", errors.New("env is required")
	}
	env, err := s.st.GetEnvironment(envName)
	if err != nil {
		return nil, "", err
	}
	if env == nil || env.Status != store.EnvActive {
		return nil, "", fmt.Errorf("unknown or inactive env %q", envName)
	}
	dbHidden, _ := s.st.HiddenSlots()
	if s.cfg.Hidden(env.Name) || dbHidden[env.Name] {
		return nil, "", fmt.Errorf("unknown or hidden env %q", envName)
	}
	// Production-like envs (see config.Production) run plain systemd
	// services, not Docker: there is no container to read logs from. Reject
	// here with a clear message instead of letting it fall through to
	// ContainerName's generic "unknown server" error.
	if env.Server == store.ServerProduction {
		return nil, "", fmt.Errorf("logs are not available for production-like env %q (no Docker container on that host)", envName)
	}
	if !s.disc.ValidLogService(serviceName) {
		return nil, "", fmt.Errorf("logs are not available for service %q", serviceName)
	}
	// A staging/automation service with a manual probe URL override (see
	// /admin/production: used when an env's host doesn't share the usual
	// probe host, e.g. development-07) is checked over HTTP, not a local
	// docker container - so there is nothing for `docker logs` to read.
	if env.ProbeURLs[serviceName] != "" {
		return nil, "", fmt.Errorf("logs are not available for %q on env %q (checked by a manual probe URL, not a Docker container)", serviceName, envName)
	}
	return env, serviceName, nil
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
		Services:        services,
		SelectedEnv:     selectedEnv,
		SelectedService: selectedService,
		Tail:            opts.Tail,
		TailOptions:     []int{100, 200, 500, 1000},
		Since:           opts.Since,
		SinceOptions:    discovery.AllowedLogSince,
	}

	if selectedEnv != "" {
		env, svc, err := s.resolveLogTarget(selectedEnv, selectedService)
		if err != nil {
			data.Error = err.Error()
		} else if optErr != nil {
			data.Error = optErr.Error()
		} else {
			data.SelectedServer = env.Server
			data.ContainerName, _ = s.disc.ContainerName(env.Server, env.Name, svc, s.cfg.Automation)

			streamOpts := opts
			if streamOpts.Tail > discovery.MaxLogStreamTail {
				streamOpts.Tail = discovery.MaxLogStreamTail
			}
			data.StreamURL = "/logs/stream?" + buildLogsQuery(env.Name, svc, streamOpts)
			data.DownloadURL = "/logs/download?" + buildLogsQuery(env.Name, svc, opts)

			select {
			case s.logFetchSem <- struct{}{}:
				defer func() { <-s.logFetchSem }()
				out, trunc, fetchErr := s.disc.FetchLogs(r.Context(), env.Server, env.Name, svc, s.cfg.Automation, opts)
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
	env, svc, err := s.resolveLogTarget(q.Get("env"), q.Get("service"))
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

	out, trunc, err := s.disc.FetchLogs(r.Context(), env.Server, env.Name, svc, s.cfg.Automation, opts)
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
	env, svc, err := s.resolveLogTarget(q.Get("env"), q.Get("service"))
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

func sanitizeSSE(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	return strings.ReplaceAll(s, "\n", " ")
}
