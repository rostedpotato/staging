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
	resp = post(t, admin, ts.URL+"/admin/production/delete", url.Values{"name": {"0eu"}})
	resp.Body.Close()
	if e, _ := st.GetEnvironment("0eu"); e != nil {
		t.Fatalf("env should be deleted, got %+v", e)
	}
}
