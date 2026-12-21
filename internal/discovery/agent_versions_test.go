package discovery

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"parkee/staging-platform/internal/store"
)

// fakeMinIOServer simulates just enough of the S3 ListObjectsV2 API for
// minio-go's client to parse a response: an XML body listing objects under
// the agent/ prefix, mixing real Agent build zips with the other files
// deploy.sh also uploads to the same prefix (dependencies/, sound/,
// server.properties) which must be filtered out.
func fakeMinIOServer(t *testing.T) *httptest.Server {
	t.Helper()
	const body = `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>agent-parkee-app</Name>
  <Prefix>agent/</Prefix>
  <KeyCount>4</KeyCount>
  <MaxKeys>1000</MaxKeys>
  <IsTruncated>false</IsTruncated>
  <Contents>
    <Key>agent/agent-7e9dfaebb976f15f5d23e3f73882b205ef7464e7.zip</Key>
    <LastModified>2026-12-11T07:27:20.000Z</LastModified>
    <ETag>"abc"</ETag>
    <Size>23592960</Size>
    <StorageClass>STANDARD</StorageClass>
  </Contents>
  <Contents>
    <Key>agent/agent-8d9fd4822e60401a232b5ea599b9a6b543bafbed.zip</Key>
    <LastModified>2026-12-15T06:20:51.000Z</LastModified>
    <ETag>"def"</ETag>
    <Size>23592960</Size>
    <StorageClass>STANDARD</StorageClass>
  </Contents>
  <Contents>
    <Key>agent/server.properties</Key>
    <LastModified>2026-12-14T02:36:46.000Z</LastModified>
    <ETag>"ghi"</ETag>
    <Size>1100</Size>
    <StorageClass>STANDARD</StorageClass>
  </Contents>
  <Contents>
    <Key>agent/dependencies/some-lib.jar</Key>
    <LastModified>2026-12-01T00:00:00.000Z</LastModified>
    <ETag>"jkl"</ETag>
    <Size>5000</Size>
    <StorageClass>STANDARD</StorageClass>
  </Contents>
</ListBucketResult>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestListAgentVersions_FiltersAndSortsNewestFirst(t *testing.T) {
	srv := fakeMinIOServer(t)
	endpoint := srv.Listener.Addr().String()

	versions, err := ListAgentVersions(context.Background(), store.MinIOConfig{
		Endpoint: endpoint, AccessKey: "minioadmin", SecretKey: "minioadmin", UseSSL: false,
	})
	if err != nil {
		t.Fatalf("ListAgentVersions: %v", err)
	}
	if len(versions) != 2 {
		t.Fatalf("expected 2 agent zip versions (server.properties/dependencies filtered out), got %d: %+v", len(versions), versions)
	}
	if versions[0].CommitHash != "8d9fd4822e60401a232b5ea599b9a6b543bafbed" {
		t.Fatalf("expected newest (Dec 15) first, got %q", versions[0].CommitHash)
	}
	if versions[1].CommitHash != "7e9dfaebb976f15f5d23e3f73882b205ef7464e7" {
		t.Fatalf("expected oldest (Dec 11) second, got %q", versions[1].CommitHash)
	}
	if versions[0].SizeBytes != 23592960 {
		t.Fatalf("expected size parsed, got %d", versions[0].SizeBytes)
	}
	wantTime := time.Date(2026, 12, 15, 6, 20, 51, 0, time.UTC)
	if !versions[0].LastModified.Equal(wantTime) {
		t.Fatalf("expected LastModified %v, got %v", wantTime, versions[0].LastModified)
	}
}

// B3: an env stopped on purpose has its MinIO container stopped too, so it
// must not be asked at all (it would only cost a full timeout every scan).
func TestAttachAgentVersions_SkipsStoppedEnvs(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>agent-parkee-app</Name><IsTruncated>false</IsTruncated></ListBucketResult>`))
	}))
	defer srv.Close()
	cfg := &store.MinIOConfig{Endpoint: srv.Listener.Addr().String(), AccessKey: "a", SecretKey: "s"}

	slots := []Slot{{Name: "off", Desired: "stopped"}}
	attachAgentVersions(context.Background(), slots, map[string]*store.MinIOConfig{"off": cfg})
	if n := hits.Load(); n != 0 {
		t.Fatalf("stopped env must not be queried, got %d MinIO request(s)", n)
	}

	slots = []Slot{{Name: "on", Desired: "running"}}
	attachAgentVersions(context.Background(), slots, map[string]*store.MinIOConfig{"on": cfg})
	if hits.Load() == 0 {
		t.Fatal("running env must be queried")
	}
}

// B4: a slow MinIO must overlap the service probes instead of adding its own
// wait on top of them.
func TestProbeSlots_MinIOOverlapsServiceProbes(t *testing.T) {
	const delay = 400 * time.Millisecond
	slowMinIO := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		w.Header().Set("Content-Type", "application/xml")
		w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>agent-parkee-app</Name><IsTruncated>false</IsTruncated></ListBucketResult>`))
	}))
	defer slowMinIO.Close()
	slowProbe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		w.Write([]byte(`{"build":{"version":"v1.0.0"}}`))
	}))
	defer slowProbe.Close()

	slots := []Slot{{Name: "a", Desired: "running", Services: []Service{{Name: "watersheep", ProbeURL: slowProbe.URL + "/actuator/info"}}}}
	minio := map[string]*store.MinIOConfig{"a": {Endpoint: slowMinIO.Listener.Addr().String(), AccessKey: "a", SecretKey: "s"}}

	start := time.Now()
	probeSlots(context.Background(), "", slots, minio)
	elapsed := time.Since(start)

	if slots[0].Services[0].State != "running" {
		t.Fatalf("service probe did not complete: %+v", slots[0].Services[0])
	}
	if elapsed >= 2*delay {
		t.Fatalf("MinIO lookup and service probe ran sequentially (%v >= %v)", elapsed, 2*delay)
	}
}

// A failed lookup must leave a short, readable reason on the slot instead of
// the dropdown silently disappearing.
func TestAttachAgentVersions_RecordsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>InvalidAccessKeyId</Code><Message>The Access Key Id you provided does not exist in our records.</Message></Error>`))
	}))
	defer srv.Close()

	slots := []Slot{{Name: "a", Desired: "running"}}
	cfg := &store.MinIOConfig{Endpoint: srv.Listener.Addr().String(), AccessKey: "bad", SecretKey: "bad"}
	attachAgentVersions(context.Background(), slots, map[string]*store.MinIOConfig{"a": cfg})

	if slots[0].AgentVersions != nil {
		t.Fatalf("expected no versions on error, got %+v", slots[0].AgentVersions)
	}
	if !strings.HasPrefix(slots[0].AgentVersionsError, "InvalidAccessKeyId") {
		t.Fatalf("expected error code in AgentVersionsError, got %q", slots[0].AgentVersionsError)
	}
	if strings.Contains(slots[0].AgentVersionsError, "bad") {
		t.Fatalf("error text must not contain credentials, got %q", slots[0].AgentVersionsError)
	}
}

func TestIsLocalHost(t *testing.T) {
	cases := map[string]bool{
		"minio.pos-parkee.local:9000": true,
		"MINIO.LOCAL":                 true,
		"10.20.0.201:6014":            false,
		"minio.example.com:443":       false,
		"local:9000":                  false,
	}
	for in, want := range cases {
		if got := isLocalHost(in); got != want {
			t.Errorf("isLocalHost(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestAgentZipRe(t *testing.T) {
	cases := []struct {
		name  string
		match bool
	}{
		{"agent-7e9dfaebb976f15f5d23e3f73882b205ef7464e7.zip", true},
		{"server.properties", false},
		{"dependencies/some-lib.jar", false},
		{"sound/beep.mp3", false},
		{"agent-shorthash.zip", false},                                // not 40 hex chars
		{"agent-7E9DFAEBB976F15F5D23E3F73882B205EF7464E7.zip", false}, // uppercase not matched (commit hashes are lowercase)
	}
	for _, c := range cases {
		if got := agentZipRe.MatchString(c.name); got != c.match {
			t.Errorf("agentZipRe.MatchString(%q) = %v, want %v", c.name, got, c.match)
		}
	}
}
