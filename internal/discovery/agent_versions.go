package discovery

import (
	"context"
	"crypto/tls"
	"errors"
	"log"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"parkee/staging-platform/internal/store"
)

// agentVersionsTimeout bounds one MinIO ListObjects call for an env. Kept
// short since this runs once per env per dashboard scan cycle, alongside the
// usual actuator probes.
const agentVersionsTimeout = 8 * time.Second

// agentBucket/agentPrefix are fixed: deploy.sh (the script QA/engineers run
// to upload a build) always uploads to this exact path on every env's MinIO,
// regardless of location - see upload_jar() in deploy.sh:
// "$location/agent-parkee-app/agent/$zip_name".
const (
	agentBucket = "agent-parkee-app"
	agentPrefix = "agent/"
)

// agentZipRe matches deploy.sh's upload_jar() naming: "agent-<full git
// commit hash>.zip" directly under the agent/ prefix - NOT the dependencies/
// or sound/ subfolders, nor server.properties, which live under the same
// prefix but are not versioned builds.
var agentZipRe = regexp.MustCompile(`^agent-([0-9a-f]{40})\.zip$`)

// AgentVersion is one uploaded "parkee-agent" build found in MinIO.
type AgentVersion struct {
	CommitHash   string // full 40-char git commit hash, parsed from the object name
	SizeBytes    int64
	LastModified time.Time
}

// ListAgentVersions lists every Agent build uploaded to this env's MinIO
// (bucket agent-parkee-app, prefix agent/), newest first. Unlike the other
// probes in this package, there is no "most recent only" shortcut here on
// purpose: QA/engineers need to pick an older build to test against too (see
// user request - Agent runs on client machines, not a server this platform
// can probe for a live version).
func ListAgentVersions(ctx context.Context, cfg store.MinIOConfig) ([]AgentVersion, error) {
	ctx, cancel := context.WithTimeout(ctx, agentVersionsTimeout)
	defer cancel()

	opts := &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure: cfg.UseSSL,
		Region: "us-east-1",
	}
	// Internal ".local" names use self-signed certificates (same rule as
	// insecureProbeClient for details.json probes); public names keep full
	// verification.
	if cfg.UseSSL && isLocalHost(cfg.Endpoint) {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
		opts.Transport = tr
	}
	client, err := minio.New(cfg.Endpoint, opts)
	if err != nil {
		return nil, err
	}

	var out []AgentVersion
	for obj := range client.ListObjects(ctx, agentBucket, minio.ListObjectsOptions{Prefix: agentPrefix}) {
		if obj.Err != nil {
			return nil, obj.Err
		}
		name := strings.TrimPrefix(obj.Key, agentPrefix)
		m := agentZipRe.FindStringSubmatch(name)
		if m == nil {
			continue // dependencies/, sound/, server.properties, etc.
		}
		out = append(out, AgentVersion{
			CommitHash:   m[1],
			SizeBytes:    obj.Size,
			LastModified: obj.LastModified,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastModified.After(out[j].LastModified) })
	return out, nil
}

// isLocalHost reports whether a "host[:port]" endpoint is an internal
// ".local" name.
func isLocalHost(endpoint string) bool {
	host := endpoint
	if h, _, err := net.SplitHostPort(endpoint); err == nil {
		host = h
	}
	return strings.HasSuffix(strings.ToLower(host), ".local")
}

// agentVersionsErrorText turns a MinIO lookup error into a short line for
// the dashboard card. Secrets never appear in these errors (minio-go does
// not echo credentials), but the text is still capped so a long XML/HTTP
// error can't blow up the card layout.
func agentVersionsErrorText(err error) string {
	var resp minio.ErrorResponse
	msg := err.Error()
	switch {
	case errors.As(err, &resp) && resp.Code != "":
		msg = resp.Code
		if resp.Message != "" {
			msg += ": " + resp.Message
		}
	case errors.Is(err, context.DeadlineExceeded):
		msg = "timeout"
	}
	const maxLen = 160
	if len(msg) > maxLen {
		msg = msg[:maxLen] + "…"
	}
	return msg
}

// probeSlots runs the service health probes and the Agent-versions MinIO
// lookups at the same time, so a slow/unreachable MinIO adds nothing on top
// of the probe timeout instead of up to agentVersionsTimeout more per scan.
// Safe to run concurrently: probeServices only writes slots[i].Services[j],
// attachAgentVersions only writes slots[i].AgentVersions.
func probeSlots(ctx context.Context, host string, slots []Slot, minioByName map[string]*store.MinIOConfig) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		attachAgentVersions(ctx, slots, minioByName)
	}()
	probeServices(ctx, host, slots)
	wg.Wait()
}

// attachAgentVersions fills Slot.AgentVersions for every slot whose env has
// MinIO credentials configured, concurrently (one MinIO ListObjects call per
// env, same pattern as probeServices). A lookup failure (bad credentials,
// unreachable endpoint, timeout) is logged and leaves AgentVersions nil for
// that slot - it never fails the whole dashboard scan.
//
// An env stopped on purpose is skipped: env power stops every container of
// the env, its own MinIO included, so asking it would only cost a full
// timeout and a log line on every scan.
func attachAgentVersions(ctx context.Context, slots []Slot, minioByName map[string]*store.MinIOConfig) {
	var wg sync.WaitGroup
	for i := range slots {
		cfg := minioByName[slots[i].Name]
		if cfg == nil || slots[i].IsStopped() {
			continue
		}
		wg.Add(1)
		go func(slot *Slot, cfg store.MinIOConfig) {
			defer wg.Done()
			versions, err := ListAgentVersions(ctx, cfg)
			if err != nil {
				log.Printf("discovery: list agent versions for %s: %v", slot.Name, err)
				slot.AgentVersionsError = agentVersionsErrorText(err)
				return
			}
			slot.AgentVersions = versions
		}(&slots[i], *cfg)
	}
	wg.Wait()
}
