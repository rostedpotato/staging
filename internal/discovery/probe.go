package discovery

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// probeTimeout bounds one /actuator/info (or details.json) request.
// Staging runs hot and production-like envs are reached over ZeroTier, where
// cold connections have been observed taking ~4s before answering.
const probeTimeout = 6 * time.Second

var probeClient = &http.Client{Timeout: probeTimeout}

// insecureProbeClient skips certificate verification. It is used only for
// internal ".local" names: their nginx blocks use a self-signed certificate
// (the equivalent of `curl -k`). Public domains keep full verification.
var insecureProbeClient = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	return &http.Client{Timeout: probeTimeout, Transport: tr}
}()

// clientFor picks the HTTP client for a details.json URL.
func clientFor(rawURL string) *http.Client {
	if u, err := url.Parse(rawURL); err == nil && strings.HasSuffix(u.Hostname(), ".local") {
		return insecureProbeClient
	}
	return probeClient
}

type probeResult struct {
	Up      bool
	Version string // build.version from /actuator/info
	Status  string // human line shown on the dashboard
}

// runningCommitRe matches the "<version>-<hash>" shape produced by the apps'
// Gradle build (gradle-git-version + Spring Boot bootBuildInfo), e.g.
// "v3.17.0-252c29e434" -> hash "252c29e434". The hash is required to be at
// least 7 hex chars (a real short/long git SHA) so an ordinary semver-ish
// suffix like "v1.2.0-rc1" or "v1.2.0-SNAPSHOT" is never mistaken for one.
var runningCommitRe = regexp.MustCompile(`-([0-9a-f]{7,40})$`)

// parseRunningCommit extracts the trailing commit hash from a RunningVersion
// string, or "" if it doesn't match that shape (e.g. empty, or a version
// with no git-hash suffix at all).
func parseRunningCommit(version string) string {
	m := runningCommitRe.FindStringSubmatch(version)
	if m == nil {
		return ""
	}
	return m[1]
}

// probeActuator does the equivalent of
// `curl http://<host>:<port>/actuator/info`: HTTP 200 means the service is up,
// anything else (refused, timeout, non-2xx) means down.
func probeActuator(ctx context.Context, host, port string) probeResult {
	return probeActuatorURL(ctx, "http://"+net.JoinHostPort(host, port)+"/actuator/info")
}

// probeActuatorURL is probeActuator for a fully-formed URL instead of a
// host:port pair (used for production.slots[].probeURLs, which may point
// anywhere - a different host, a reverse proxy path, https, ...). Same
// request/response shape as a Spring Boot /actuator/info: HTTP 2xx + optional
// {"build":{"version":...}} body.
func probeActuatorURL(ctx context.Context, rawURL string) probeResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return probeResult{Status: "bad probe url"}
	}
	start := time.Now()
	resp, err := clientFor(rawURL).Do(req)
	if err != nil {
		return probeResult{Status: "no response: " + probeReason(err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return probeResult{Status: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	res := probeResult{Up: true, Status: fmt.Sprintf("responding (%dms)", time.Since(start).Milliseconds())}
	var body struct {
		Build struct {
			Version string `json:"version"`
		} `json:"build"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&body) == nil {
		res.Version = body.Build.Version
	}
	return res
}

// probeDetails curls a WBO details.json (e.g. https://pos-staging-06r.../details.json).
// A 2xx answer means the site is served; the version is the top-level
// "version" field. A site that answers 2xx without that JSON (an SPA fallback
// page) still counts as up, with an empty version.
func probeDetails(ctx context.Context, rawURL string) probeResult {
	return probeDetailsWith(ctx, clientFor(rawURL), rawURL)
}

func probeDetailsWith(ctx context.Context, client *http.Client, rawURL string) probeResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return probeResult{Status: "bad probe url"}
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return probeResult{Status: "no response: " + probeReason(err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return probeResult{Status: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	res := probeResult{Up: true, Status: fmt.Sprintf("responding (%dms)", time.Since(start).Milliseconds())}
	var body struct {
		Version string `json:"version"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&body) == nil {
		res.Version = body.Version
	}
	return res
}

func probeReason(err error) string {
	var ne net.Error
	var certErr *tls.CertificateVerificationError
	switch {
	case errors.As(err, &certErr):
		return "certificate not trusted"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	default:
		return "unreachable"
	}
}
