package web

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"parkee/staging-platform/internal/store"
)

func fakeLogBin(t *testing.T, output string) (bin, argsLog string) {
	t.Helper()
	dir := t.TempDir()
	argsLog = filepath.Join(dir, "calls.log")
	bin = filepath.Join(dir, "fakebin")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + argsLog + "\n" +
		"cat <<'EOF'\n" + output + "\nEOF\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, argsLog
}

// fakeSSHLogBin stands in for both "ssh" and "sshpass" (see
// config.ProductionSSH / testConfig.productionSSHBin): the remote command is
// always its last argument, so it just execs that command locally via
// `sh -c` - good enough since Environment.LogSSHPaths' whole point is
// reading a real local file (stat/tail/head), not actually testing SSH
// itself.
func fakeSSHLogBin(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "ssh")
	script := "#!/bin/sh\n" +
		"for cmd; do :; done\n" +
		"sh -c \"$cmd\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestLogs_AuthRequired(t *testing.T) {
	ts, _ := newTestServer(t, "dev-04")
	jar, _ := cookiejar.New(nil)
	anon := &http.Client{
		Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	for _, p := range []string{"/logs", "/logs?env=dev-04&service=watersheep", "/logs/stream?env=dev-04&service=watersheep", "/logs/download?env=dev-04&service=watersheep"} {
		resp, err := anon.Get(ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		loc := resp.Header.Get("Location")
		resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther || !strings.Contains(loc, "/login") {
			t.Fatalf("%s: want 303 -> /login, got %d (%q)", p, resp.StatusCode, loc)
		}
	}
}

// The env <select> on /logs must list production-like envs (e.g. "0eu") in
// their own optgroup too, not just staging/staging-automation - a service
// with a Log Path (SSH)/Log URL configured on a ServerProduction env is
// otherwise impossible to pick from the UI even though the backend fully
// supports it (see resolveLogTargetWithURL).
func TestLogs_ListsProductionEnvs(t *testing.T) {
	ts, st := newTestServer(t)
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)
	if err := st.CreateManualEnv("0eu", store.ServerProduction, nil, nil); err != nil {
		t.Fatal(err)
	}

	resp, err := admin.Get(ts.URL + "/logs")
	if err != nil {
		t.Fatal(err)
	}
	respBody := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, respBody)
	}
	if !strings.Contains(respBody, `Production-like`) || !strings.Contains(respBody, `value="0eu"`) {
		t.Fatalf("expected 0eu under a Production-like optgroup, got: %s", respBody)
	}
}

func TestLogs_StagingEngineeringAndAdminWithEscaping(t *testing.T) {
	bin, argsLog := fakeLogBin(t, "2026-11-27 INFO ready\n<script>alert(1)</script>")
	ts, st := newTestServerWith(t, func(c *testConfig) { c.dockerBin = bin }, "dev-04")
	eng := provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)

	for _, tc := range []struct {
		name   string
		client *http.Client
		svc    string
		want   string
	}{
		{"eng-watersheep", eng, "watersheep", "logs --tail 200 watersheep-dev-04"},
		{"admin-fisherman", admin, "fisherman", "logs --tail 200 fisherman-dev-04"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := tc.client.Get(ts.URL + "/logs?env=dev-04&service=" + tc.svc)
			if err != nil {
				t.Fatal(err)
			}
			body := readBody(t, resp)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d", resp.StatusCode)
			}
			if !strings.Contains(body, "2026-11-27 INFO ready") {
				t.Fatalf("missing log output in body")
			}
			if strings.Contains(body, "<script>alert(1)</script>") {
				t.Fatal("raw <script> tag must be HTML-escaped")
			}
			if !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") {
				t.Fatal("expected escaped script tag in log output")
			}
			raw, _ := os.ReadFile(argsLog)
			if !strings.Contains(string(raw), tc.want) {
				t.Fatalf("expected docker args %q, got %q", tc.want, string(raw))
			}
		})
	}
}

func TestLogs_AutomationSSH(t *testing.T) {
	dir := t.TempDir()
	sshArgsLog := filepath.Join(dir, "ssh_calls.log")
	sshBin := filepath.Join(dir, "ssh")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > " + sshArgsLog + "\n" +
		"echo 'automation watersheep ok'\n"
	if err := os.WriteFile(sshBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	ts, st := newTestServerWith(t, func(c *testConfig) { c.sshBin = sshBin })
	if err := st.ApplyEnvChanges([]store.EnvChange{{Name: "0vt", Server: store.ServerAutomation, Kind: "new"}}); err != nil {
		t.Fatal(err)
	}
	eng := provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)

	resp, err := eng.Get(ts.URL + "/logs?env=0vt&service=watersheep")
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "automation watersheep ok") {
		t.Fatalf("unexpected automation logs response (%d): %s", resp.StatusCode, body)
	}
	raw, _ := os.ReadFile(sshArgsLog)
	if !strings.Contains(string(raw), "docker 'logs' '--tail' '200' 'watersheep-automation-0vt'") {
		t.Fatalf("unexpected ssh command: %s", string(raw))
	}
}

// A staging env created with a manual probe URL override for a service (see
// /admin/production, used e.g. for development-07 living on a different
// VM/port) has no real docker container for that service, so /logs must
// reject it with a clear message instead of calling docker.
func TestLogs_RejectsManualProbeURLOverride(t *testing.T) {
	bin, _ := fakeLogBin(t, "should not run")
	ts, st := newTestServerWith(t, func(c *testConfig) { c.dockerBin = bin }, "dev-04")
	if err := st.UpdateProbeURLs("dev-04", map[string]string{"watersheep": "http://10.20.0.201:30007/actuator/info"}); err != nil {
		t.Fatal(err)
	}
	eng := provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)

	resp, err := eng.Get(ts.URL + "/logs?env=dev-04&service=watersheep")
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp)
	if strings.Contains(body, "should not run") {
		t.Fatal("fake docker should not have been called for a manual probe URL override")
	}
	if !strings.Contains(body, "banner error") || !strings.Contains(body, "manual probe URL") {
		t.Fatalf("expected a clear error banner, got: %s", body)
	}
}

// fakeLogHTTPServer serves a raw log body over HTTP, honoring a Range header
// and requiring a matching X-Log-Token - standing in for an admin-added
// nginx `location` on a custom env's own host (see /admin/production's
// "Log URL" field, e.g. development-07's agent-webhook.log).
func fakeLogHTTPServer(t *testing.T, content, requireToken string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requireToken != "" && r.Header.Get("X-Log-Token") != requireToken {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		total := int64(len(content))
		w.Header().Set("Content-Range", "bytes 0-"+strconv.FormatInt(total-1, 10)+"/"+strconv.FormatInt(total, 10))
		w.WriteHeader(http.StatusPartialContent)
		w.Write([]byte(content))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A service with a Log URL configured (see /admin/production, used for a
// custom env like "0eu" or a staging env on its own VM like
// "development-07") must have /logs fetch it over HTTP with the configured
// token, instead of ever calling docker/SSH.
func TestLogs_UsesConfiguredLogURL(t *testing.T) {
	logSrv := fakeLogHTTPServer(t, "2026-12-15 hello from fisherman\n", "SWIPER_JANGAN_MENCURI")
	dockerBin, argsLog := fakeLogBin(t, "should not run")
	ts, st := newTestServerWith(t, func(c *testConfig) {
		c.dockerBin = dockerBin
		c.logToken = "SWIPER_JANGAN_MENCURI"
	}, "dev-04")
	if err := st.UpdateLogURLs("dev-04", map[string]string{"fisherman": logSrv.URL}); err != nil {
		t.Fatal(err)
	}
	eng := provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)

	resp, err := eng.Get(ts.URL + "/logs?env=dev-04&service=fisherman")
	if err != nil {
		t.Fatal(err)
	}
	respBody := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, respBody)
	}
	if !strings.Contains(respBody, "hello from fisherman") {
		t.Fatalf("expected log content in body, got: %s", respBody)
	}
	if !strings.Contains(respBody, "via Log URL") {
		t.Fatalf("expected a Log URL indicator in body, got: %s", respBody)
	}
	if raw, _ := os.ReadFile(argsLog); strings.Contains(string(raw), "should not run") || len(raw) > 0 {
		t.Fatalf("docker must never be called for a service with a Log URL, got calls: %s", string(raw))
	}

	// Download also goes through the Log URL.
	dlResp, err := eng.Get(ts.URL + "/logs/download?" + url.Values{"env": {"dev-04"}, "service": {"fisherman"}}.Encode())
	if err != nil {
		t.Fatal(err)
	}
	dlBody := readBody(t, dlResp)
	if dlResp.StatusCode != http.StatusOK || !strings.Contains(dlBody, "hello from fisherman") {
		t.Fatalf("download via Log URL failed: status=%d body=%s", dlResp.StatusCode, dlBody)
	}
}

// A wrong/missing log token must surface as a clear error, not a blank page
// or a misleading docker-related message.
func TestLogs_LogURLWrongToken(t *testing.T) {
	logSrv := fakeLogHTTPServer(t, "secret\n", "SWIPER_JANGAN_MENCURI")
	ts, st := newTestServerWith(t, func(c *testConfig) {
		c.logToken = "WRONG_TOKEN"
	}, "dev-04")
	if err := st.UpdateLogURLs("dev-04", map[string]string{"fisherman": logSrv.URL}); err != nil {
		t.Fatal(err)
	}
	eng := provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)

	resp, err := eng.Get(ts.URL + "/logs?env=dev-04&service=fisherman")
	if err != nil {
		t.Fatal(err)
	}
	respBody := readBody(t, resp)
	if !strings.Contains(respBody, "banner error") {
		t.Fatalf("expected an error banner for a wrong log token, got: %s", respBody)
	}
}

// A service with a Log Path (SSH) configured (see /admin/production, used
// for an env with no HTTP log endpoint at all, e.g. "0eu") must have /logs
// fetch it over SSH instead of ever calling docker.
func TestLogs_UsesConfiguredLogSSHPath(t *testing.T) {
	logDir := t.TempDir()
	logPath := filepath.Join(logDir, "app.log")
	if err := os.WriteFile(logPath, []byte("2026-12-17 hello from 0eu fisherman\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dockerBin, argsLog := fakeLogBin(t, "should not run")
	sshBin := fakeSSHLogBin(t)
	ts, st := newTestServerWith(t, func(c *testConfig) {
		c.dockerBin = dockerBin
		c.productionSSHBin = sshBin
	}, "0eu")
	if err := st.UpdateLogSSHPaths("0eu", map[string]string{"fisherman": logPath}); err != nil {
		t.Fatal(err)
	}
	eng := provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)

	resp, err := eng.Get(ts.URL + "/logs?env=0eu&service=fisherman")
	if err != nil {
		t.Fatal(err)
	}
	respBody := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, respBody)
	}
	if !strings.Contains(respBody, "hello from 0eu fisherman") {
		t.Fatalf("expected log content in body, got: %s", respBody)
	}
	if !strings.Contains(respBody, "via Log Path (SSH)") {
		t.Fatalf("expected a Log Path (SSH) indicator in body, got: %s", respBody)
	}
	if raw, _ := os.ReadFile(argsLog); len(raw) > 0 {
		t.Fatalf("docker must never be called for a service with a Log Path (SSH), got calls: %s", string(raw))
	}

	// Download also goes through SSH.
	dlResp, err := eng.Get(ts.URL + "/logs/download?" + url.Values{"env": {"0eu"}, "service": {"fisherman"}}.Encode())
	if err != nil {
		t.Fatal(err)
	}
	dlBody := readBody(t, dlResp)
	if dlResp.StatusCode != http.StatusOK || !strings.Contains(dlBody, "hello from 0eu fisherman") {
		t.Fatalf("download via Log Path (SSH) failed: status=%d body=%s", dlResp.StatusCode, dlBody)
	}
}

// The /logs page's hint text under the log output must correctly describe
// a Log Path (SSH) source, not fall through to the generic "fetched
// directly on demand from Docker" text meant for a real container.
func TestLogs_LogSSHPathShowsCorrectHintText(t *testing.T) {
	logDir := t.TempDir()
	logPath := filepath.Join(logDir, "app.log")
	if err := os.WriteFile(logPath, []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sshBin := fakeSSHLogBin(t)
	ts, st := newTestServerWith(t, func(c *testConfig) {
		c.productionSSHBin = sshBin
	}, "0eu")
	if err := st.UpdateLogSSHPaths("0eu", map[string]string{"fisherman": logPath}); err != nil {
		t.Fatal(err)
	}
	eng := provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)

	resp, err := eng.Get(ts.URL + "/logs?env=0eu&service=fisherman")
	if err != nil {
		t.Fatal(err)
	}
	respBody := readBody(t, resp)
	if !strings.Contains(respBody, "fetched over SSH from an admin-configured Log Path") {
		t.Fatalf("expected the Log Path (SSH) hint text, got: %s", respBody)
	}
	if strings.Contains(respBody, "fetched directly on demand from Docker") {
		t.Fatalf("must not show the Docker hint text for a Log Path (SSH) source: %s", respBody)
	}
}

// /logs/search ("Browse / Search") for a service with a Log Path (SSH) must
// use SearchSSHLog (keyword only, no time range) instead of docker.
func TestLogsSearch_LogSSHPathEnv(t *testing.T) {
	logDir := t.TempDir()
	logPath := filepath.Join(logDir, "app.log")
	if err := os.WriteFile(logPath, []byte("alpha\nbeta failed\ngamma\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sshBin := fakeSSHLogBin(t)
	ts, st := newTestServerWith(t, func(c *testConfig) {
		c.productionSSHBin = sshBin
	}, "0eu")
	if err := st.UpdateLogSSHPaths("0eu", map[string]string{"fisherman": logPath}); err != nil {
		t.Fatal(err)
	}
	eng := provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)

	resp, err := eng.Get(ts.URL + "/logs/search?" + url.Values{
		"env": {"0eu"}, "service": {"fisherman"}, "q": {"failed"},
	}.Encode())
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, readBody(t, resp))
	}
	var out struct {
		Lines     []string `json:"lines"`
		Matches   int      `json:"matches"`
		Truncated bool     `json:"truncated"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if out.Matches != 1 || !strings.Contains(out.Lines[0], "failed") {
		t.Fatalf("unexpected search result: %+v", out)
	}
}

// A missing/unreachable log file over SSH must surface as a clear error.
func TestLogs_LogSSHPathFileNotFound(t *testing.T) {
	sshBin := fakeSSHLogBin(t)
	ts, st := newTestServerWith(t, func(c *testConfig) {
		c.productionSSHBin = sshBin
	}, "0eu")
	if err := st.UpdateLogSSHPaths("0eu", map[string]string{"fisherman": "/no/such/file.log"}); err != nil {
		t.Fatal(err)
	}
	eng := provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)

	resp, err := eng.Get(ts.URL + "/logs?env=0eu&service=fisherman")
	if err != nil {
		t.Fatal(err)
	}
	respBody := readBody(t, resp)
	if !strings.Contains(respBody, "banner error") || !strings.Contains(respBody, "not found") {
		t.Fatalf("expected a 'not found' error banner, got: %s", respBody)
	}
}

// /logs/search ("Browse / Search") must return only lines matching the
// keyword within the given time range as JSON, never the whole range - see
// handleLogsSearch.
func TestLogsSearch_DockerEnv(t *testing.T) {
	output := "2026-12-15T09:00:00.000000000Z startup ok\n" +
		"2026-12-15T09:05:00.000000000Z payment FAILED for order 1\n" +
		"2026-12-15T09:10:00.000000000Z another ok line\n"
	bin, _ := fakeLogBin(t, output)
	ts, st := newTestServerWith(t, func(c *testConfig) { c.dockerBin = bin }, "dev-04")
	eng := provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)

	resp, err := eng.Get(ts.URL + "/logs/search?" + url.Values{
		"env": {"dev-04"}, "service": {"fisherman"},
		"from": {"2026-12-15T08:00:00Z"}, "to": {"2026-12-15T10:00:00Z"},
		"q": {"failed"},
	}.Encode())
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, readBody(t, resp))
	}
	var out struct {
		Lines     []string `json:"lines"`
		Matches   int      `json:"matches"`
		Truncated bool     `json:"truncated"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if out.Matches != 1 || !strings.Contains(out.Lines[0], "FAILED") {
		t.Fatalf("unexpected search result: %+v", out)
	}
}

// For a service with a configured Log URL, /logs/search must use
// SearchHTTPLog (keyword only) instead of docker - from/to are accepted but
// ignored for this source.
func TestLogsSearch_LogURLEnv(t *testing.T) {
	logSrv := fakeLogHTTPServer(t, "alpha\nbeta failed\ngamma\n", "SWIPER_JANGAN_MENCURI")
	ts, st := newTestServerWith(t, func(c *testConfig) { c.logToken = "SWIPER_JANGAN_MENCURI" }, "dev-04")
	if err := st.UpdateLogURLs("dev-04", map[string]string{"fisherman": logSrv.URL}); err != nil {
		t.Fatal(err)
	}
	eng := provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)

	resp, err := eng.Get(ts.URL + "/logs/search?" + url.Values{
		"env": {"dev-04"}, "service": {"fisherman"}, "q": {"failed"},
	}.Encode())
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, readBody(t, resp))
	}
	var out struct {
		Lines   []string `json:"lines"`
		Matches int      `json:"matches"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if out.Matches != 1 || out.Lines[0] != "beta failed" {
		t.Fatalf("unexpected search result: %+v", out)
	}
}

func TestLogsSearch_AuthRequired(t *testing.T) {
	ts, _ := newTestServer(t, "dev-04")
	jar, _ := cookiejar.New(nil)
	anon := &http.Client{
		Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := anon.Get(ts.URL + "/logs/search?env=dev-04&service=watersheep")
	if err != nil {
		t.Fatal(err)
	}
	loc := resp.Header.Get("Location")
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(loc, "/login") {
		t.Fatalf("want 303 -> /login, got %d (%q)", resp.StatusCode, loc)
	}
}

func TestLogs_RejectsInvalidAndHiddenTargets(t *testing.T) {
	bin, _ := fakeLogBin(t, "should not run")
	srv, ts, st := newTestServerFull(t, func(c *testConfig) { c.dockerBin = bin }, "dev-04", "dev-hidden", "dev-cfg-hidden", "dev-missing")
	if err := st.SetSlotHidden("dev-hidden", true); err != nil {
		t.Fatal(err)
	}
	srv.cfg.HiddenSlots = []string{"dev-cfg-hidden"}
	if err := st.ApplyEnvChanges([]store.EnvChange{{Name: "dev-missing", Server: store.ServerStaging, Kind: "missing"}}); err != nil {
		t.Fatal(err)
	}
	eng := provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)

	badQueries := []string{
		"env=dev-04&service=wbo",
		"env=dev-04&service=postgres",
		"env=no-such-env&service=watersheep",
		"env=dev-missing&service=watersheep",
		"env=dev-hidden&service=watersheep",
		"env=dev-cfg-hidden&service=watersheep",
	}
	for _, q := range badQueries {
		resp, err := eng.Get(ts.URL + "/logs?" + q)
		if err != nil {
			t.Fatal(err)
		}
		body := readBody(t, resp)
		if strings.Contains(body, "should not run") {
			t.Fatalf("%s: fake docker should not have been called", q)
		}
		if !strings.Contains(body, "banner error") {
			t.Fatalf("%s: expected error banner on /logs", q)
		}

		dl, err := eng.Get(ts.URL + "/logs/download?" + q)
		if err != nil {
			t.Fatal(err)
		}
		dl.Body.Close()
		if dl.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: /logs/download want 400, got %d", q, dl.StatusCode)
		}

		stResp, err := eng.Get(ts.URL + "/logs/stream?" + q)
		if err != nil {
			t.Fatal(err)
		}
		stResp.Body.Close()
		if stResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: /logs/stream want 400, got %d", q, stResp.StatusCode)
		}
	}
}

func TestLogs_Download(t *testing.T) {
	bin, _ := fakeLogBin(t, "download-line-1\ndownload-line-2")
	ts, st := newTestServerWith(t, func(c *testConfig) { c.dockerBin = bin }, "dev-04")
	eng := provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)

	resp, err := eng.Get(ts.URL + "/logs/download?env=dev-04&service=watersheep")
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("Content-Type=%q", ct)
	}
	wantDisp := `attachment; filename="dev-04-watersheep.log"`
	if cd := resp.Header.Get("Content-Disposition"); cd != wantDisp {
		t.Fatalf("Content-Disposition=%q, want %q", cd, wantDisp)
	}
	if !strings.Contains(body, "download-line-1") {
		t.Fatalf("unexpected download body: %q", body)
	}
}

func TestLogs_StreamAndLimit(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "docker")
	script := "#!/bin/sh\necho 'stream-one'\necho 'stream-two'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	srv, ts, st := newTestServerFull(t, func(c *testConfig) { c.dockerBin = bin }, "dev-04")
	eng := provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/logs/stream?env=dev-04&service=watersheep", nil)
	resp, err := eng.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status=%d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type=%q", ct)
	}

	var events []string
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		events = append(events, sc.Text())
	}
	joined := strings.Join(events, "\n")
	if !strings.Contains(joined, "event: ready") || !strings.Contains(joined, "data: stream-one") || !strings.Contains(joined, "data: stream-two") {
		t.Fatalf("missing expected SSE events in:\n%s", joined)
	}

	// Fill stream semaphore and verify 429 is returned.
	for i := 0; i < cap(srv.logStreamSem); i++ {
		srv.logStreamSem <- struct{}{}
	}
	t.Cleanup(func() {
		for len(srv.logStreamSem) > 0 {
			<-srv.logStreamSem
		}
	})
	resp429, err := eng.Get(ts.URL + "/logs/stream?env=dev-04&service=watersheep")
	if err != nil {
		t.Fatal(err)
	}
	resp429.Body.Close()
	if resp429.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("when semaphore full: want 429, got %d", resp429.StatusCode)
	}
}

func TestDashboard_ShowsLogsLinksForContainersOnly(t *testing.T) {
	ts, st := newTestServer(t, "dev-04")
	eng := provisionAndLogin(t, ts, st, "dev", store.RoleEngineering)

	resp, err := eng.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("dashboard status=%d", resp.StatusCode)
	}
	if !strings.Contains(body, `/logs?env=dev-04&amp;service=watersheep`) {
		t.Fatal("dashboard missing watersheep logs link")
	}
	if !strings.Contains(body, `/logs?env=dev-04&amp;service=fisherman`) {
		t.Fatal("dashboard missing fisherman logs link")
	}
	if strings.Contains(body, `service=wbo`) {
		t.Fatal("dashboard must not render logs link for static wbo service")
	}
}

// An env with MinIO credentials configured shows a dropdown of every
// uploaded Agent build (see discovery.ListAgentVersions / admin_production's
// "MinIO (Agent versions)" field) - not just the newest one, since QA/
// engineers need to pick an older build to test against too.
func TestDashboard_ShowsAgentVersionsDropdown(t *testing.T) {
	const body = `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>agent-parkee-app</Name>
  <Prefix>agent/</Prefix>
  <Contents>
    <Key>agent/agent-7e9dfaebb976f15f5d23e3f73882b205ef7464e7.zip</Key>
    <LastModified>2026-12-11T07:27:20.000Z</LastModified>
    <ETag>"a"</ETag>
    <Size>23592960</Size>
  </Contents>
  <Contents>
    <Key>agent/agent-8d9fd4822e60401a232b5ea599b9a6b543bafbed.zip</Key>
    <LastModified>2026-12-15T06:20:51.000Z</LastModified>
    <ETag>"b"</ETag>
    <Size>23592960</Size>
  </Contents>
</ListBucketResult>`
	minioSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.Write([]byte(body))
	}))
	defer minioSrv.Close()

	ts, st := newTestServer(t, "dev-04")
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)

	resp := post(t, admin, ts.URL+"/admin/production/update", url.Values{
		"name":            {"dev-04"},
		"minio_endpoint":  {minioSrv.Listener.Addr().String()},
		"minio_accesskey": {"ak"},
		"minio_secretkey": {"sk"},
	})
	resp.Body.Close()

	// Wait for refreshStatus (triggered by the update handler) to complete.
	deadline := time.Now().Add(5 * time.Second)
	var page string
	for time.Now().Before(deadline) {
		r, err := admin.Get(ts.URL + "/")
		if err != nil {
			t.Fatal(err)
		}
		page = readBody(t, r)
		if strings.Contains(page, "Agent versions") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(page, "Agent versions") {
		t.Fatal("dashboard missing Agent versions dropdown")
	}
	if !strings.Contains(page, "8d9fd4822e60401a232b5ea599b9a6b543bafbed") {
		t.Fatal("dashboard missing newest agent commit hash")
	}
	if !strings.Contains(page, "7e9dfaebb976f15f5d23e3f73882b205ef7464e7") {
		t.Fatal("dashboard missing older agent commit hash")
	}
	// Binary units like the MinIO console (23592960 B = 22.5 MiB), not SI "24 MB".
	if !strings.Contains(page, "22 MiB") {
		t.Fatal("dashboard should show agent build size in MiB")
	}
}

// A MinIO that is configured but failing shows a reason on the card instead
// of the dropdown silently disappearing.
func TestDashboard_ShowsAgentVersionsError(t *testing.T) {
	minioSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied.</Message></Error>`))
	}))
	defer minioSrv.Close()

	ts, st := newTestServer(t, "dev-04")
	admin := provisionAndLogin(t, ts, st, "boss", store.RoleAdmin)
	resp := post(t, admin, ts.URL+"/admin/production/update", url.Values{
		"name":            {"dev-04"},
		"minio_endpoint":  {minioSrv.Listener.Addr().String()},
		"minio_accesskey": {"ak"},
		"minio_secretkey": {"sk"},
	})
	resp.Body.Close()

	deadline := time.Now().Add(5 * time.Second)
	var page string
	for time.Now().Before(deadline) {
		r, err := admin.Get(ts.URL + "/")
		if err != nil {
			t.Fatal(err)
		}
		page = readBody(t, r)
		if strings.Contains(page, "MinIO error") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(page, "Agent versions: MinIO error (AccessDenied") {
		t.Fatal("dashboard missing MinIO error line for a failing lookup")
	}
}
