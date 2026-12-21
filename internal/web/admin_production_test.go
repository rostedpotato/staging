package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"parkee/staging-platform/internal/store"
)

func TestAdminProduction_RBAC(t *testing.T) {
	ts, st := newTestServer(t)
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)
	eng := provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)

	r, _ := admin.Get(ts.URL + "/admin/production")
	if r.StatusCode != http.StatusOK {
		t.Fatalf("admin GET /admin/production: want 200, got %d", r.StatusCode)
	}
	r.Body.Close()

	r, _ = eng.Get(ts.URL + "/admin/production")
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("eng GET /admin/production: want 403, got %d", r.StatusCode)
	}
	r.Body.Close()

	r = post(t, eng, ts.URL+"/admin/production/create", url.Values{"name": {"0eu"}})
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("eng POST create: want 403, got %d", r.StatusCode)
	}
	r.Body.Close()
}

func TestAdminProduction_CreateUpdateDelete(t *testing.T) {
	ts, st := newTestServer(t)
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)

	// Create with a watersheep probe URL.
	resp := post(t, admin, ts.URL+"/admin/production/create", url.Values{
		"name":                {"0eu"},
		"probeurl_watersheep": {"http://10.20.3.135:9005/actuator/info"},
	})
	resp.Body.Close()

	env, err := st.GetEnvironment("0eu")
	if err != nil || env == nil {
		t.Fatalf("env not created: %v, %+v", err, env)
	}
	if env.Server != store.ServerProduction {
		t.Fatalf("wrong server: %+v", env)
	}
	if env.ProbeURLs["watersheep"] != "http://10.20.3.135:9005/actuator/info" {
		t.Fatalf("probe url not stored: %+v", env.ProbeURLs)
	}

	// It shows up on the deploy slot list alongside staging (no docker needed).
	page := body(t, admin, ts.URL+"/deploy")
	if !strings.Contains(page, "0eu") {
		t.Fatalf("expected 0eu on /deploy page")
	}

	// Duplicate create is rejected.
	resp = post(t, admin, ts.URL+"/admin/production/create", url.Values{"name": {"0eu"}})
	loc := resp.Header.Get("Location")
	resp.Body.Close()
	if !strings.Contains(loc, "error=") {
		t.Fatalf("expected error redirect for duplicate name, got %s", loc)
	}

	// Invalid probe URL is rejected.
	resp = post(t, admin, ts.URL+"/admin/production/create", url.Values{
		"name":                {"0zz"},
		"probeurl_watersheep": {"not-a-url"},
	})
	loc = resp.Header.Get("Location")
	resp.Body.Close()
	if !strings.Contains(loc, "error=") {
		t.Fatalf("expected error redirect for invalid probe url, got %s", loc)
	}
	if e, _ := st.GetEnvironment("0zz"); e != nil {
		t.Fatalf("env should not have been created with an invalid probe url")
	}

	// Update.
	resp = post(t, admin, ts.URL+"/admin/production/update", url.Values{
		"name":                {"0eu"},
		"probeurl_watersheep": {"http://10.20.3.135:9999/actuator/info"},
		"probeurl_wbo":        {"https://0eu.pos-parkee.local/details.json"},
	})
	resp.Body.Close()
	env, _ = st.GetEnvironment("0eu")
	if env.ProbeURLs["watersheep"] != "http://10.20.3.135:9999/actuator/info" {
		t.Fatalf("update did not persist: %+v", env.ProbeURLs)
	}
	if env.ProbeURLs["wbo"] != "https://0eu.pos-parkee.local/details.json" {
		t.Fatalf("wbo url not persisted: %+v", env.ProbeURLs)
	}

	// Delete.
	resp = post(t, admin, ts.URL+"/admin/production/delete", url.Values{"name": {"0eu"}, "server": {store.ServerProduction}})
	resp.Body.Close()
	if e, _ := st.GetEnvironment("0eu"); e != nil {
		t.Fatalf("env should be deleted, got %+v", e)
	}
}

// Log Path (SSH) (see Environment.LogSSHPaths, used for an env with no HTTP
// log endpoint at all like "0eu") must be collected, validated, persisted
// and updatable the same way Log URL is.
func TestAdminProduction_LogSSHPaths(t *testing.T) {
	ts, st := newTestServer(t)
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)

	resp := post(t, admin, ts.URL+"/admin/production/create", url.Values{
		"name":               {"0eu"},
		"logpath_watersheep": {"/var/log/agent/watersheep/parkeews.log"},
		"logpath_wbo":        {"/var/log/agentweebhook/agent-webhook.log"},
	})
	resp.Body.Close()

	env, err := st.GetEnvironment("0eu")
	if err != nil || env == nil {
		t.Fatalf("env not created: %v, %+v", err, env)
	}
	if env.LogSSHPaths["watersheep"] != "/var/log/agent/watersheep/parkeews.log" {
		t.Fatalf("log ssh path not stored: %+v", env.LogSSHPaths)
	}
	if env.LogSSHPaths["wbo"] != "/var/log/agentweebhook/agent-webhook.log" {
		t.Fatalf("wbo log ssh path not stored: %+v", env.LogSSHPaths)
	}

	// A relative path is rejected.
	resp = post(t, admin, ts.URL+"/admin/production/create", url.Values{
		"name":               {"0zz"},
		"logpath_watersheep": {"relative/path.log"},
	})
	loc := resp.Header.Get("Location")
	resp.Body.Close()
	if !strings.Contains(loc, "error=") {
		t.Fatalf("expected error redirect for a relative log path, got %s", loc)
	}
	if e, _ := st.GetEnvironment("0zz"); e != nil {
		t.Fatalf("env should not have been created with an invalid log path")
	}

	// Update replaces it.
	resp = post(t, admin, ts.URL+"/admin/production/update", url.Values{
		"name":               {"0eu"},
		"logpath_watersheep": {"/var/log/agent/watersheep/new.log"},
	})
	resp.Body.Close()
	env, _ = st.GetEnvironment("0eu")
	if env.LogSSHPaths["watersheep"] != "/var/log/agent/watersheep/new.log" {
		t.Fatalf("update did not persist: %+v", env.LogSSHPaths)
	}
	if env.LogSSHPaths["wbo"] != "" {
		t.Fatalf("expected wbo log path cleared after update omitted it, got %+v", env.LogSSHPaths)
	}
}

// MinIO (Agent versions) credentials must be collected, validated, persisted,
// and never echoed back once saved - leaving access/secret key blank on
// update keeps the existing value (see collectMinIOConfig).
func TestAdminProduction_MinIOConfig(t *testing.T) {
	ts, st := newTestServer(t)
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)

	resp := post(t, admin, ts.URL+"/admin/production/create", url.Values{
		"name":            {"0eu"},
		"minio_endpoint":  {"10.20.0.201:6014"},
		"minio_accesskey": {"superSecretAccessKeyXYZ"},
		"minio_secretkey": {"superSecretSecretKeyXYZ"},
	})
	resp.Body.Close()

	env, err := st.GetEnvironment("0eu")
	if err != nil || env == nil {
		t.Fatalf("env not created: %v, %+v", err, env)
	}
	if env.MinIOConfig == nil || env.MinIOConfig.Endpoint != "10.20.0.201:6014" ||
		env.MinIOConfig.AccessKey != "superSecretAccessKeyXYZ" || env.MinIOConfig.SecretKey != "superSecretSecretKeyXYZ" {
		t.Fatalf("minio config not stored correctly: %+v", env.MinIOConfig)
	}

	// Creating with an endpoint but no keys is rejected (no existing secret
	// to fall back to on create).
	resp = post(t, admin, ts.URL+"/admin/production/create", url.Values{
		"name":           {"0zz"},
		"minio_endpoint": {"10.20.0.201:6099"},
	})
	loc := resp.Header.Get("Location")
	resp.Body.Close()
	if !strings.Contains(loc, "error=") {
		t.Fatalf("expected error redirect for endpoint without keys, got %s", loc)
	}

	// The admin page must never echo the saved access/secret key back out.
	page := body(t, admin, ts.URL+"/admin/production")
	if strings.Contains(page, "superSecretAccessKeyXYZ") || strings.Contains(page, "superSecretSecretKeyXYZ") {
		t.Fatalf("admin page must not echo back the saved MinIO access/secret key")
	}

	// Update with endpoint changed but keys left blank keeps the existing
	// secret (not wiped to empty).
	resp = post(t, admin, ts.URL+"/admin/production/update", url.Values{
		"name":           {"0eu"},
		"minio_endpoint": {"10.20.0.201:6999"},
	})
	resp.Body.Close()
	env, _ = st.GetEnvironment("0eu")
	if env.MinIOConfig.Endpoint != "10.20.0.201:6999" {
		t.Fatalf("endpoint not updated: %+v", env.MinIOConfig)
	}
	if env.MinIOConfig.AccessKey != "superSecretAccessKeyXYZ" || env.MinIOConfig.SecretKey != "superSecretSecretKeyXYZ" {
		t.Fatalf("keys should be unchanged when left blank on update, got %+v", env.MinIOConfig)
	}

	// Clearing removes it entirely.
	resp = post(t, admin, ts.URL+"/admin/production/update", url.Values{
		"name":        {"0eu"},
		"minio_clear": {"1"},
	})
	resp.Body.Close()
	env, _ = st.GetEnvironment("0eu")
	if env.MinIOConfig != nil {
		t.Fatalf("expected MinIOConfig cleared, got %+v", env.MinIOConfig)
	}
}

func TestNormalizeMinIOEndpoint(t *testing.T) {
	cases := []struct {
		raw, wantEndpoint, wantScheme string
		wantErr                       bool
	}{
		{"10.20.0.201:6014", "10.20.0.201:6014", "", false},
		{"  10.20.0.201:6014  ", "10.20.0.201:6014", "", false},
		// Pasted straight from server.properties (minio.endpoint=...).
		{"http://10.20.0.201:6014", "10.20.0.201:6014", "http", false},
		{"http://10.20.0.201:6014/", "10.20.0.201:6014", "http", false},
		{"HTTPS://minio.pos-parkee.local:9000", "minio.pos-parkee.local:9000", "https", false},
		{"minio.local", "minio.local", "", false},
		{"", "", "", false},
		{"ftp://10.20.0.201:6014", "", "", true},
		{"http://10.20.0.201:6014/agent-parkee-app", "", "", true}, // path not allowed
		{"10.20.0.201:99999", "", "", true},                        // bad port
		{"10.20.0.201:abc", "", "", true},
		{"10.20.0.201 6014", "", "", true},
		{"http://", "", "", true},
		{"user:pass@10.20.0.201:6014", "", "", true},
	}
	for _, c := range cases {
		ep, scheme, err := normalizeMinIOEndpoint(c.raw)
		if (err != nil) != c.wantErr {
			t.Errorf("normalizeMinIOEndpoint(%q) err=%v, wantErr=%v", c.raw, err, c.wantErr)
			continue
		}
		if err == nil && (ep != c.wantEndpoint || scheme != c.wantScheme) {
			t.Errorf("normalizeMinIOEndpoint(%q) = (%q, %q), want (%q, %q)", c.raw, ep, scheme, c.wantEndpoint, c.wantScheme)
		}
	}
}

func TestResolveMinIOUpdate(t *testing.T) {
	existing := &store.MinIOConfig{Endpoint: "old:1", AccessKey: "ak", SecretKey: "sk"}

	// Nothing entered: leave the stored value alone.
	if cfg, change, err := resolveMinIOUpdate(minioForm{}, existing); err != nil || change || cfg != nil {
		t.Fatalf("blank form: got (%+v, %v, %v), want no change", cfg, change, err)
	}
	// Clear wins, even with an endpoint typed in.
	if cfg, change, err := resolveMinIOUpdate(minioForm{Endpoint: "x:1", Clear: true}, existing); err != nil || !change || cfg != nil {
		t.Fatalf("clear: got (%+v, %v, %v), want change to nil", cfg, change, err)
	}
	// Blank keys fall back to the existing ones.
	cfg, change, err := resolveMinIOUpdate(minioForm{Endpoint: "new:2"}, existing)
	if err != nil || !change || cfg.Endpoint != "new:2" || cfg.AccessKey != "ak" || cfg.SecretKey != "sk" {
		t.Fatalf("keep keys: got (%+v, %v, %v)", cfg, change, err)
	}
	// First-time setup without keys is rejected (B2): nothing to fall back to.
	if _, _, err := resolveMinIOUpdate(minioForm{Endpoint: "new:2"}, nil); err == nil {
		t.Fatal("expected error for endpoint without keys and no existing config")
	}
	if _, _, err := resolveMinIOUpdate(minioForm{Endpoint: "new:2", AccessKey: "ak"}, nil); err == nil {
		t.Fatal("expected error for endpoint with only an access key and no existing config")
	}
}

// B1: the http:// form found in each env's server.properties must be saved
// as the bare host:port minio.New needs, with UseSSL following the scheme.
// B2: an existing env that never had MinIO configured must reject an
// endpoint without keys on update, and must not be half-updated.
func TestAdminProduction_MinIOEndpointNormalizedAndFirstTimeKeysRequired(t *testing.T) {
	ts, st := newTestServer(t)
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)

	resp := post(t, admin, ts.URL+"/admin/production/create", url.Values{
		"name":            {"0eu"},
		"minio_endpoint":  {"https://10.20.0.201:6014"},
		"minio_accesskey": {"ak"},
		"minio_secretkey": {"sk"},
	})
	resp.Body.Close()
	env, _ := st.GetEnvironment("0eu")
	if env == nil || env.MinIOConfig == nil || env.MinIOConfig.Endpoint != "10.20.0.201:6014" || !env.MinIOConfig.UseSSL {
		t.Fatalf("expected normalized endpoint with SSL from https://, got %+v", env)
	}

	// A path is rejected, and the env is not created.
	resp = post(t, admin, ts.URL+"/admin/production/create", url.Values{
		"name":            {"0zz"},
		"minio_endpoint":  {"http://10.20.0.201:6014/agent-parkee-app"},
		"minio_accesskey": {"ak"},
		"minio_secretkey": {"sk"},
	})
	loc := resp.Header.Get("Location")
	resp.Body.Close()
	if !strings.Contains(loc, "error=") {
		t.Fatalf("expected error redirect for endpoint with a path, got %s", loc)
	}
	if e, _ := st.GetEnvironment("0zz"); e != nil {
		t.Fatal("env must not be created with an invalid MinIO endpoint")
	}

	// An env with no MinIO yet: endpoint without keys on update is rejected,
	// and nothing else in that same submission is applied either.
	resp = post(t, admin, ts.URL+"/admin/production/create", url.Values{
		"name":               {"0ab"},
		"logpath_watersheep": {"/var/log/a.log"},
	})
	resp.Body.Close()
	resp = post(t, admin, ts.URL+"/admin/production/update", url.Values{
		"name":               {"0ab"},
		"logpath_watersheep": {"/var/log/b.log"},
		"minio_endpoint":     {"http://10.20.0.201:6014"},
	})
	loc = resp.Header.Get("Location")
	resp.Body.Close()
	if !strings.Contains(loc, "error=") {
		t.Fatalf("expected error redirect for first-time endpoint without keys, got %s", loc)
	}
	env, _ = st.GetEnvironment("0ab")
	if env.MinIOConfig != nil {
		t.Fatalf("MinIO config must not be stored without keys, got %+v", env.MinIOConfig)
	}
	if env.LogSSHPaths["watersheep"] != "/var/log/a.log" {
		t.Fatalf("rejected update must not be half-applied, got %+v", env.LogSSHPaths)
	}
}

func TestAdminProduction_CreateStagingCategory(t *testing.T) {
	ts, st := newTestServer(t)
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)

	resp := post(t, admin, ts.URL+"/admin/production/create", url.Values{
		"name":            {"manual-staging"},
		"server":          {store.ServerStaging},
		"port_watersheep": {"9099"},
	})
	resp.Body.Close()

	env, err := st.GetEnvironment("manual-staging")
	if err != nil || env == nil {
		t.Fatalf("env not created: %v, %+v", err, env)
	}
	if env.Server != store.ServerStaging {
		t.Fatalf("expected server=staging, got %+v", env)
	}
	if env.Ports["watersheep"] != 9099 {
		t.Fatalf("port not stored: %+v", env.Ports)
	}

	// Appears on the Deploy page's "Staging" optgroup, not an automation one.
	page := body(t, admin, ts.URL+"/deploy")
	if !strings.Contains(page, "manual-staging") {
		t.Fatalf("expected manual-staging on /deploy page")
	}

	// Invalid port is rejected.
	resp = post(t, admin, ts.URL+"/admin/production/create", url.Values{
		"name":            {"manual-bad"},
		"server":          {store.ServerStaging},
		"port_watersheep": {"not-a-port"},
	})
	loc := resp.Header.Get("Location")
	resp.Body.Close()
	if !strings.Contains(loc, "error=") {
		t.Fatalf("expected error redirect for invalid port, got %s", loc)
	}
}

// A "Log URL" (see /admin/production's per-service field) is independent of
// the category and of the Auto/Manual probe mode - it can be set for any
// service in any category (e.g. a custom env like "0eu", or a staging env on
// its own VM like "development-07") and is shown back on the page.
func TestAdminProduction_LogURLs(t *testing.T) {
	ts, st := newTestServer(t)
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)

	resp := post(t, admin, ts.URL+"/admin/production/create", url.Values{
		"name":             {"development-07"},
		"server":           {store.ServerStaging},
		"port_watersheep":  {"9014"},
		"logurl_fisherman": {"https://pos-staging-07.pos-parkee.local/_internal/logs/fisherman/agent-webhook.log"},
	})
	resp.Body.Close()

	env, err := st.GetEnvironment("development-07")
	if err != nil || env == nil {
		t.Fatalf("env not created: %v, %+v", err, env)
	}
	want := "https://pos-staging-07.pos-parkee.local/_internal/logs/fisherman/agent-webhook.log"
	if env.LogURLs["fisherman"] != want {
		t.Fatalf("log url not stored: %+v", env.LogURLs)
	}

	// Shown back on the admin page.
	page := body(t, admin, ts.URL+"/admin/production")
	if !strings.Contains(page, want) {
		t.Fatalf("expected log url to be shown on the page")
	}

	// Update replaces it.
	resp = post(t, admin, ts.URL+"/admin/production/update", url.Values{
		"name":             {"development-07"},
		"port_watersheep":  {"9014"},
		"logurl_fisherman": {"https://pos-staging-07.pos-parkee.local/_internal/logs/fisherman/new.log"},
	})
	resp.Body.Close()
	env, _ = st.GetEnvironment("development-07")
	if env.LogURLs["fisherman"] != "https://pos-staging-07.pos-parkee.local/_internal/logs/fisherman/new.log" {
		t.Fatalf("log url not updated: %+v", env.LogURLs)
	}

	// Invalid log url is rejected.
	resp = post(t, admin, ts.URL+"/admin/production/create", url.Values{
		"name":             {"bad-logurl"},
		"server":           {store.ServerStaging},
		"logurl_fisherman": {"not-a-url"},
	})
	loc := resp.Header.Get("Location")
	resp.Body.Close()
	if !strings.Contains(loc, "error=") {
		t.Fatalf("expected error redirect for invalid log url, got %s", loc)
	}
	if e, _ := st.GetEnvironment("bad-logurl"); e != nil {
		t.Fatalf("env should not have been created with an invalid log url")
	}
}
