package discovery

import "strings"

// Service is one deployable component (e.g. watersheep/fisherman) in a slot.
type Service struct {
	Name      string // logical name, e.g. "watersheep"
	Container string // actual container name, e.g. "watersheep-development-09"
	Image     string
	State     string // docker state: running, exited, ...
	Health    string // healthy, unhealthy, starting, none
	Status    string // human status line from docker, e.g. "Up 2 hours"
	HostPort  string // first published host port, if any
	Found     bool   // whether a matching container was found
	// RunningVersion is the build.version reported by the service's own
	// /actuator/info endpoint, i.e. the version actually serving traffic
	// right now. Empty if the service isn't running or doesn't expose the
	// endpoint. This is the only trustworthy version source: a slot has no
	// single "branch/commit" of its own since watersheep, fisherman and wbo
	// are three independently-deployed repos/jars, so there used to be a
	// slot-level Branch/Commit read from one specific git checkout dir
	// (RepoSubdir) - that only ever reflected the WBO/frontend repo and was
	// misleading for the other two services. It was removed; see
	// RunningCommit below for the per-service replacement.
	RunningVersion string
	// RunningCommit is the short commit hash parsed off the tail of
	// RunningVersion (e.g. "v3.17.0-252c29e434" -> "252c29e434"), when the
	// version string matches that "<version>-<hash>" shape produced by the
	// apps' Gradle build (gradle-git-version + Spring Boot bootBuildInfo).
	// Empty if RunningVersion is empty or doesn't look like that shape.
	RunningCommit string

	// wboURLs are the details.json URLs tried (in order) for the WBO service.
	wboURLs []string
	// ProbeURL is a full URL health-check used by services that aren't backed
	// by a Docker container at all (see config.Production). It is expected to
	// look like a Spring Boot /actuator/info endpoint: HTTP 2xx means up, and
	// an optional {"build":{"version":...}} body is read for the version (see
	// probeActuatorURL). It may point at any host/port/path, e.g. behind a
	// reverse proxy on a different server.
	ProbeURL string
	// LogURL is a raw-log-text URL (see Environment.LogURLs /
	// /admin/production's "Log URL" field) for a service whose logs can be
	// read over HTTP instead of `docker logs` (any category - a custom
	// systemd/VM env like "0eu", or a staging env on its own VM like
	// "development-07"). When set, HasLogs() is still true but /logs reads it
	// via discovery.FetchHTTPLogTail instead of docker/SSH.
	LogURL string
	// LogSSHPath is an absolute log file path (see Environment.LogSSHPaths /
	// /admin/production's "Log Path (SSH)" field) for a service with no HTTP
	// log endpoint at all - read directly over SSH (password auth, see
	// config.Production.SSH), e.g. "0eu"'s plain systemd services. When set,
	// HasLogs() is still true but /logs reads it via
	// discovery.FetchSSHLogTail instead of docker/SSH or a Log URL.
	LogSSHPath string
	// noLogs marks a service with no Docker container to read logs from and
	// no LogURL/LogSSHPath either, so the "logs" link must never be shown
	// even though it isn't WBO.
	noLogs bool
}

// Slot is one parallel staging environment (agent-<name>).
type Slot struct {
	Name     string    // e.g. "development-09"
	Dir      string    // e.g. /data/app/agent-development-09
	Domains  []string  // public domains from nginx
	Services []Service // deployable services in this slot
	// AgentVersions lists every "parkee-agent" build uploaded to this env's
	// MinIO (see ListAgentVersions), newest first. Unlike Services, Agent is
	// not a server-side process this platform can probe for a live version -
	// it runs on client machines - so this is shown as a dropdown of every
	// available build, not a single running version. Nil if the env has no
	// MinIO credentials configured (see store.Environment.MinIOConfig).
	AgentVersions []AgentVersion
	// AgentVersionsError is set when MinIO is configured for this env but the
	// last lookup failed (unreachable, bad credentials, missing bucket...),
	// so the card can say so instead of the dropdown just silently vanishing.
	AgentVersionsError string

	// Desired is the stored desired state ("running" | "stopped"). An env that
	// was stopped on purpose (by an admin or by auto power) is "stopped",
	// which is not a problem.
	Desired string
	// Transition is "stopping" or "starting" while a stop/start is in flight.
	Transition string
}

// IsStopped reports whether the env was stopped on purpose.
func (s Slot) IsStopped() bool { return s.Desired == "stopped" }

// isStatic is true for the WBO entry: nginx serves it, so it keeps working
// while the app containers are stopped.
func (v Service) isStatic() bool { return len(v.wboURLs) > 0 || v.Name == "wbo" }

// DisplayVersion is RunningVersion with the trailing "-<commit>" suffix
// removed (when RunningCommit was parsed out of it), so the dashboard can
// show version and commit as two separate pieces of info instead of one
// opaque string. Falls back to the raw RunningVersion when there's no
// parsed commit to strip.
func (v Service) DisplayVersion() string {
	if v.RunningCommit == "" {
		return v.RunningVersion
	}
	return strings.TrimSuffix(v.RunningVersion, "-"+v.RunningCommit)
}

// HasLogs reports whether the service's logs can be read somehow - either
// via a real Docker container (e.g. watersheep/fisherman), or via an admin
// configured LogURL/LogSSHPath (see Environment.LogURLs/LogSSHPaths) -
// excluding static WBO and any service explicitly marked noLogs with
// neither LogURL nor LogSSHPath set.
func (v Service) HasLogs() bool {
	return !v.isStatic() && (!v.noLogs || v.LogURL != "" || v.LogSSHPath != "")
}

// markStopped relabels port-backed services that are not answering as
// "stopped" (grey) instead of "down" (red) on an env stopped on purpose.
// The WBO entry is left alone: it is still checked and must stay green.
func (s *Slot) markStopped() {
	if !s.IsStopped() {
		return
	}
	for i := range s.Services {
		svc := &s.Services[i]
		if svc.isStatic() || svc.State == "running" {
			continue
		}
		svc.State, svc.Status = "stopped", "stopped (idle)"
	}
}

// Overall reports the coarse health of a slot for the dashboard badge.
func (s Slot) Overall() string {
	if s.Transition != "" {
		return s.Transition
	}
	if s.IsStopped() {
		appsStopped, staticDown := true, false
		for _, svc := range s.Services {
			switch {
			case svc.isStatic():
				staticDown = staticDown || (svc.State != "running" && svc.State != "unknown")
			case svc.State == "running":
				appsStopped = false
			}
		}
		// Only when every app container is really off. If one is still up
		// (stop half-failed, or Jenkins restarted it) fall through and show
		// the real state instead of hiding it.
		if appsStopped {
			if staticDown {
				return "down"
			}
			return "stopped"
		}
	}
	if len(s.Services) == 0 {
		return "unknown"
	}
	anyDown := false
	anyUnhealthy := false
	checked := 0
	for _, svc := range s.Services {
		if svc.State == "unknown" {
			continue // couldn't be checked, so it can't count as down
		}
		checked++
		if !svc.Found || svc.State != "running" {
			anyDown = true
		}
		if svc.Health == "unhealthy" {
			anyUnhealthy = true
		}
	}
	switch {
	case checked == 0:
		return "unknown"
	case anyDown:
		return "down"
	case anyUnhealthy:
		return "degraded"
	default:
		return "healthy"
	}
}
