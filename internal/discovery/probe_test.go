package discovery

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"parkee/staging-platform/internal/config"
	"parkee/staging-platform/internal/store"
)

func portNum(t *testing.T, srv *httptest.Server) int {
	t.Helper()
	return srv.Listener.Addr().(*net.TCPAddr).Port
}

func upServer(t *testing.T, version string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/actuator/info":
			w.Write([]byte(`{"build":{"version":"` + version + `"}}`))
		case "/details.json":
			w.Write([]byte(`{"version":"v1.18.0-44924546","location_name":"unknown"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// closedPort returns a port that was just released: connection refused.
func closedPort(t *testing.T) int {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	p := portNum(t, srv)
	srv.Close()
	return p
}

func TestStatusStagingProbesStoredPorts(t *testing.T) {
	up := upServer(t, "v3.10.0-abc")
	d := New(config.Discovery{
		AppRoot: t.TempDir(), SlotDirPrefix: "agent-",
		NginxSitesDir: t.TempDir(), Services: []string{"watersheep", "fisherman"},
		ProbeHost: "127.0.0.1",
	})
	slots := d.StatusStaging(context.Background(), []store.Environment{
		{Name: "dev-01", Ports: map[string]int{"watersheep": portNum(t, up), "fisherman": closedPort(t)}},
	})
	if len(slots) != 1 {
		t.Fatalf("want 1 slot, got %d", len(slots))
	}
	byName := map[string]Service{}
	for _, s := range slots[0].Services {
		byName[s.Name] = s
	}
	if ws := byName["watersheep"]; ws.State != "running" || ws.RunningVersion != "v3.10.0-abc" {
		t.Fatalf("watersheep should be running with version, got %+v", ws)
	}
	if fs := byName["fisherman"]; fs.State != "down" || fs.Status != "no response: connection refused" {
		t.Fatalf("fisherman should be down/refused, got %+v", fs)
	}
	if got := slots[0].Overall(); got != "down" {
		t.Fatalf("one dead service must make the slot down, got %q", got)
	}
}

// A staging env added manually with a per-service probe URL override (see
// /admin/production: used when the env's host doesn't share the usual
// probeHost, e.g. development-07 on a different VM/port) must be checked by
// curling that URL instead of <probeHost>:<port>, and must not expose a
// container name (no real docker container backs it).
func TestStatusStaging_ManualProbeURLOverride(t *testing.T) {
	up := upServer(t, "v9.9.9-manual")
	d := New(config.Discovery{
		AppRoot: t.TempDir(), SlotDirPrefix: "agent-",
		NginxSitesDir: t.TempDir(), Services: []string{"watersheep", "fisherman"},
		// ProbeHost deliberately wrong/unreachable: the override must bypass it.
		ProbeHost: "127.0.0.1",
	})
	slots := d.StatusStaging(context.Background(), []store.Environment{
		{
			Name:      "development-07",
			Ports:     map[string]int{"fisherman": closedPort(t)}, // would fail if used
			ProbeURLs: map[string]string{"fisherman": up.URL + "/actuator/info"},
		},
	})
	if len(slots) != 1 {
		t.Fatalf("want 1 slot, got %d", len(slots))
	}
	var fs Service
	for _, svc := range slots[0].Services {
		if svc.Name == "fisherman" {
			fs = svc
		}
	}
	if fs.State != "running" || fs.RunningVersion != "v9.9.9-manual" {
		t.Fatalf("expected fisherman running via manual override, got %+v", fs)
	}
	if fs.Container != "" {
		t.Fatalf("manual override service must have no container name, got %q", fs.Container)
	}
	if fs.HasLogs() {
		t.Fatalf("manual override service must not expose a logs link")
	}
}

func TestStatusStaging_ManualWBOOverride(t *testing.T) {
	up := upServer(t, "v3.16.0-ws")
	d := New(config.Discovery{
		AppRoot: t.TempDir(), SlotDirPrefix: "agent-",
		NginxSitesDir: t.TempDir(), Services: []string{"watersheep"},
		ProbeHost: "127.0.0.1",
	})
	slots := d.StatusStaging(context.Background(), []store.Environment{
		{
			Name:      "development-07",
			ProbeURLs: map[string]string{"watersheep": up.URL + "/actuator/info", "wbo": up.URL + "/details.json"},
		},
	})
	if len(slots) != 1 || slots[0].Overall() != "healthy" {
		t.Fatalf("expected development-07 healthy via manual WBO override, got %+v", slots)
	}
	var wbo Service
	for _, svc := range slots[0].Services {
		if svc.Name == "wbo" {
			wbo = svc
		}
	}
	if wbo.State != "running" || wbo.RunningVersion != "v1.18.0-44924546" {
		t.Fatalf("expected WBO running with version from override URL, got %+v", wbo)
	}
	if len(slots[0].Domains) != 1 {
		t.Fatalf("expected domain pill from WBO override URL, got %v", slots[0].Domains)
	}
}

func TestStatusAutomationMissingPort(t *testing.T) {
	up := upServer(t, "v2.95.4-988a036d9c")
	d := New(config.Discovery{Services: []string{"watersheep", "fisherman"}})
	slots := d.StatusAutomation(context.Background(), config.Automation{Host: "127.0.0.1", WBOURL: up.URL + "/details.json"}, []store.Environment{
		{Name: "0vt", Ports: map[string]int{"watersheep": portNum(t, up), "fisherman": portNum(t, up)}},
		{Name: "0pv", Ports: map[string]int{"watersheep": portNum(t, up)}},
	})
	if got := slots[1].Overall(); got != "healthy" { // sorted: 0pv, 0vt
		t.Fatalf("0vt should be healthy, got %q", got)
	}
	if got := slots[0].Overall(); got != "down" {
		t.Fatalf("0pv lacks a fisherman port, want down, got %q", got)
	}
	if s := slots[0].Services[1].Status; s != "no port found by discovery" {
		t.Fatalf("missing port status = %q", s)
	}
	// WBO is checked through details.json and reports its version.
	var wbo Service
	for _, svc := range slots[1].Services {
		if svc.Name == "wbo" {
			wbo = svc
		}
	}
	if wbo.State != "running" || wbo.RunningVersion != "v1.18.0-44924546" {
		t.Fatalf("wbo should be running with version, got %+v", wbo)
	}
}

// Real `docker ps --format '{{.Names}}|{{.Ports}}'` lines from both servers.
const stagingPs = `staging-platform|0.0.0.0:8088->8088/tcp, :::8088->8088/tcp
watersheep-development-04|0.0.0.0:9011->9005/tcp, :::9011->9005/tcp
fisherman-development-04|0.0.0.0:4011->8888/tcp, :::4011->8888/tcp
kafka-development-04|0.0.0.0:10011->9092/tcp, :::10011->9092/tcp
migration-service-development-09|
watersheep-06r|0.0.0.0:9007->9005/tcp, :::9007->9005/tcp
fisherman-06r|0.0.0.0:4007->8888/tcp, :::4007->8888/tcp
kafka-06r|10.20.1.12:10007->9092/tcp
fisherman-development-10|0.0.0.0:4021->8888/tcp, :::4021->8888/tcp
watersheep-development-10|0.0.0.0:9021->9005/tcp, :::9021->9005/tcp
watersheep-ho|`

const automationPs = `watersheep-automation-0vt|0.0.0.0:9004->9005/tcp, :::9004->9005/tcp
fisherman-automation-0vt|0.0.0.0:4004->8888/tcp, :::4004->8888/tcp
kafka-automation-0vt|0.0.0.0:10004->9092/tcp, :::10004->9092/tcp
watersheep-automation-0pv|0.0.0.0:9000->9005/tcp, :::9000->9005/tcp
fisherman-automation-0pv|0.0.0.0:4000->8888/tcp, :::4000->8888/tcp
postgres-automation-0pv|0.0.0.0:5000->5432/tcp, :::5000->5432/tcp`

func envMap(envs []store.EnvChange) map[string]map[string]int {
	m := map[string]map[string]int{}
	for _, e := range envs {
		m[e.Name] = e.Ports
	}
	return m
}

func TestParseDockerPsStaging(t *testing.T) {
	got := envMap(parseDockerPs(stagingPs, store.ServerStaging, "-", []string{"watersheep", "fisherman"}))
	want := map[string]map[string]int{
		"development-04": {"watersheep": 9011, "fisherman": 4011},
		"06r":            {"watersheep": 9007, "fisherman": 4007},
		"development-10": {"watersheep": 9021, "fisherman": 4021},
		"ho":             {}, // stopped container: env exists, no published port
	}
	if len(got) != len(want) {
		t.Fatalf("envs = %v, want %v", got, want)
	}
	for name, ports := range want {
		if !samePortMap(got[name], ports) {
			t.Fatalf("%s ports = %v, want %v", name, got[name], ports)
		}
	}
}

func TestParseDockerPsAutomation(t *testing.T) {
	got := envMap(parseDockerPs(automationPs, store.ServerAutomation, "-automation-", []string{"watersheep", "fisherman"}))
	if len(got) != 2 || got["0vt"]["watersheep"] != 9004 || got["0pv"]["fisherman"] != 4000 {
		t.Fatalf("automation envs = %v", got)
	}
}

func samePortMap(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// TestDiscoverAutomationOverSSH swaps the ssh binary for a script that checks
// the arguments it gets and prints canned docker ps output.
func TestDiscoverAutomationOverSSH(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	fake := filepath.Join(dir, "ssh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argsFile + "\ncat <<'EOF'\n" + automationPs + "\nEOF\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d := New(config.Discovery{Services: []string{"watersheep", "fisherman"}})
	envs, err := d.DiscoverAutomation(context.Background(), config.Automation{
		Host: "10.20.3.142", ContainerInfix: "automation-",
		SSH: config.AutomationSSH{User: "parkee", Port: 22, Bin: fake, KnownHostsPath: filepath.Join(dir, "kh")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(envs) != 2 || envs[0].Server != store.ServerAutomation {
		t.Fatalf("envs = %+v", envs)
	}
	args, _ := os.ReadFile(argsFile)
	for _, want := range []string{"BatchMode=yes", "parkee@10.20.3.142", "docker ps -a --format '{{.Names}}|{{.Ports}}'"} {
		if !strings.Contains(string(args), want) {
			t.Fatalf("ssh args missing %q:\n%s", want, args)
		}
	}
}

func TestDiscoverAutomationSSHFailure(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "ssh")
	script := "#!/bin/sh\necho 'parkee@10.20.3.142: Permission denied (publickey).' >&2\nexit 255\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d := New(config.Discovery{Services: []string{"watersheep"}})
	_, err := d.DiscoverAutomation(context.Background(), config.Automation{
		Host: "10.20.3.142", ContainerInfix: "automation-",
		SSH: config.AutomationSSH{User: "parkee", Port: 22, Bin: fake},
	})
	if err == nil || !strings.Contains(err.Error(), "Permission denied") {
		t.Fatalf("want ssh stderr in error, got %v", err)
	}
}

func TestDiffEnvironments(t *testing.T) {
	stored := []store.Environment{
		{Name: "ho", Server: store.ServerStaging, Ports: map[string]int{"watersheep": 9000}, Status: store.EnvActive},
		{Name: "06r", Server: store.ServerStaging, Ports: map[string]int{"watersheep": 9007}, Status: store.EnvActive},
		{Name: "dev-old", Server: store.ServerStaging, Status: store.EnvActive},
		{Name: "0vt", Server: store.ServerAutomation, Ports: map[string]int{"watersheep": 9004}, Status: store.EnvActive},
	}
	found := []store.EnvChange{
		{Name: "ho", Server: store.ServerStaging, Ports: map[string]int{"watersheep": 9000}},
		{Name: "06r", Server: store.ServerStaging, Ports: map[string]int{"watersheep": 9017}},
		{Name: "dev-new", Server: store.ServerStaging, Ports: map[string]int{"watersheep": 9030}},
	}
	// Automation was not reachable: 0vt must NOT be reported missing.
	diff := store.DiffEnvironments(stored, found, map[string]bool{store.ServerStaging: true})
	kinds := map[string]string{}
	for _, c := range diff {
		kinds[c.Name] = c.Kind
	}
	want := map[string]string{"ho": "unchanged", "06r": "changed", "dev-new": "new", "dev-old": "missing"}
	for name, k := range want {
		if kinds[name] != k {
			t.Fatalf("%s: kind %q, want %q (all: %v)", name, kinds[name], k, kinds)
		}
	}
	if _, ok := kinds["0vt"]; ok {
		t.Fatalf("0vt is on an unscanned server and must be left out, got %q", kinds["0vt"])
	}
}

// A stopped env's containers show no ports in `docker ps`; discovery must not
// wipe the stored ports (that would break its status checks once started).
func TestDiffEnvironments_StoppedContainersKeepPorts(t *testing.T) {
	stored := []store.Environment{{Name: "06r", Server: store.ServerStaging, Status: store.EnvActive,
		Ports: map[string]int{"watersheep": 9007, "fisherman": 4007}}}
	ps := "watersheep-06r|\nfisherman-06r|\n"
	found := parseDockerPs(ps, store.ServerStaging, "-", []string{"watersheep", "fisherman"})
	diff := store.DiffEnvironments(stored, found, map[string]bool{store.ServerStaging: true})
	if len(diff) != 1 || diff[0].Kind != "unchanged" {
		t.Fatalf("stopped env should be unchanged, got %+v", diff)
	}
	if diff[0].Ports["watersheep"] != 9007 || diff[0].Ports["fisherman"] != 4007 {
		t.Fatalf("ports lost: %v", diff[0].Ports)
	}
}

func TestWBOURLsFor(t *testing.T) {
	// Real nginx names for env 06r: public, a second public domain, an internal one.
	domains := []string{"pos-staging-06r.parkee.app", "pos-staging-06r.pos-parkee.local", "pos-staging-06r.sistemparkiran.com"}
	got := wboURLsFor(domains, "https://x-{env}.example.com/details.json", "06r")
	if len(got) != 1 || got[0] != "https://pos-staging-06r.sistemparkiran.com/details.json" {
		t.Fatalf("want the sistemparkiran.com domain only, got %v", got)
	}
	// Internal-only env: the .local name is used, ahead of the template.
	got = wboURLsFor([]string{"a.pos-parkee.local"}, "https://x-{env}.example.com/details.json", "ho")
	if len(got) != 1 || got[0] != "https://a.pos-parkee.local/details.json" {
		t.Fatalf("want the .local name, got %v", got)
	}
	// Regex and .internal names are never used; the template takes over.
	got = wboURLsFor([]string{`~^(?<app>.+)\.pos-parkee\.internal$`, "a.pos-parkee.internal"}, "https://pos-staging-automation-{env}.sistemparkiran.com/details.json", "0vt")
	if len(got) != 1 || got[0] != "https://pos-staging-automation-0vt.sistemparkiran.com/details.json" {
		t.Fatalf("want template fallback, got %v", got)
	}
	// A public domain still wins over a .local one.
	got = wboURLsFor([]string{"pos-staging-06r.pos-parkee.local", "pos-staging-06r.sistemparkiran.com"}, "", "06r")
	if len(got) != 1 || got[0] != "https://pos-staging-06r.sistemparkiran.com/details.json" {
		t.Fatalf("public domain should win, got %v", got)
	}
	if got := wboURLsFor(nil, "", "x"); got != nil {
		t.Fatalf("no domain and no template must give no URL, got %v", got)
	}
}

func TestParseRunningCommit(t *testing.T) {
	cases := []struct{ version, want string }{
		{"v3.17.0-252c29e434", "252c29e434"},
		{"v1.18.0-44924546", "44924546"},
		{"v9.9.9-manual", ""},    // "manual" isn't hex, so not a real commit
		{"v1.2.0-rc1", ""},       // too short / not hex-shaped enough to trust
		{"", ""},                 // nothing to parse
		{"justahash1234567", ""}, // no leading "-" at all
		{"v2.0.0", ""},           // no suffix
		{"v2.0.0-abc123def", "abc123def"},
	}
	for _, c := range cases {
		if got := parseRunningCommit(c.version); got != c.want {
			t.Fatalf("parseRunningCommit(%q) = %q, want %q", c.version, got, c.want)
		}
	}
}

func TestService_DisplayVersion(t *testing.T) {
	svc := Service{RunningVersion: "v3.17.0-252c29e434", RunningCommit: "252c29e434"}
	if got := svc.DisplayVersion(); got != "v3.17.0" {
		t.Fatalf("DisplayVersion() = %q, want %q", got, "v3.17.0")
	}
	// No parsed commit: falls back to the raw string unchanged.
	svc2 := Service{RunningVersion: "v9.9.9-manual"}
	if got := svc2.DisplayVersion(); got != "v9.9.9-manual" {
		t.Fatalf("DisplayVersion() with no RunningCommit = %q, want unchanged %q", got, "v9.9.9-manual")
	}
}

func TestProbeDetailsVersionAndFailures(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"version":"v1.18.0-44924546","location_name":"unknown","location_code":"unknown"}`))
	}))
	defer ok.Close()
	if r := probeDetails(context.Background(), ok.URL+"/details.json"); !r.Up || r.Version != "v1.18.0-44924546" {
		t.Fatalf("details.json should be up with version, got %+v", r)
	}
	notFound := httptest.NewServer(http.NotFoundHandler())
	defer notFound.Close()
	if r := probeDetails(context.Background(), notFound.URL); r.Up || r.Status != "HTTP 404" {
		t.Fatalf("404 must be down, got %+v", r)
	}
	// An SPA fallback answers 200 with HTML: still up, but no version.
	spa := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("<html></html>"))
	}))
	defer spa.Close()
	if r := probeDetails(context.Background(), spa.URL); !r.Up || r.Version != "" {
		t.Fatalf("html fallback should be up with empty version, got %+v", r)
	}
}

func TestClientForSkipsVerificationOnlyForLocal(t *testing.T) {
	for url, want := range map[string]*http.Client{
		"https://pos-staging-ho.pos-parkee.local/details.json":      insecureProbeClient,
		"https://pos-staging-ho.pos-parkee.local:8443/details.json": insecureProbeClient,
		"https://pos-staging-06r.sistemparkiran.com/details.json":   probeClient,
		"https://evil.example.com/x.local/details.json":             probeClient,
		"https://notlocal.example.com/details.json":                 probeClient,
	} {
		if got := clientFor(url); got != want {
			t.Fatalf("%s: wrong client (insecure=%v)", url, got == insecureProbeClient)
		}
	}
}

func TestProbeDetailsSelfSignedCertificate(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"version":"v1.18.0-44924546"}`))
	}))
	defer srv.Close()
	url := srv.URL + "/details.json"

	// Strict client (what every non-.local host gets): refuses, with a clear reason.
	if r := probeDetailsWith(context.Background(), probeClient, url); r.Up || r.Status != "no response: certificate not trusted" {
		t.Fatalf("self-signed cert must be refused by the strict client, got %+v", r)
	}
	// The .local client accepts it and still reads the version.
	if r := probeDetailsWith(context.Background(), insecureProbeClient, url); !r.Up || r.Version != "v1.18.0-44924546" {
		t.Fatalf("insecure client should accept the self-signed cert, got %+v", r)
	}
}

func TestSlotWithUncheckableWBOIsNotDown(t *testing.T) {
	healthy := func(name string) Service {
		return Service{Name: name, Found: true, State: "running", Health: "healthy"}
	}
	wbo := newWBOService(nil) // no url: cannot be checked
	if wbo.State != "unknown" {
		t.Fatalf("wbo without url should be unknown, got %q", wbo.State)
	}

	slot := Slot{Services: []Service{healthy("watersheep"), healthy("fisherman"), wbo}}
	if got := slot.Overall(); got != "healthy" {
		t.Fatalf("all checkable services up, wbo unknown: want healthy, got %q", got)
	}
	// A service that was checked and failed still turns the slot red.
	slot.Services[0] = Service{Name: "watersheep", Found: true, State: "down"}
	if got := slot.Overall(); got != "down" {
		t.Fatalf("a failed check must still be down, got %q", got)
	}
	// A WBO that was curled and failed is down, not unknown.
	bad := newWBOService([]string{"https://x.example.com/details.json"})
	if bad.State != "down" {
		t.Fatalf("wbo with a url that has not answered must be down, got %q", bad.State)
	}
	// Nothing checkable at all.
	if got := (Slot{Services: []Service{wbo}}).Overall(); got != "unknown" {
		t.Fatalf("nothing checkable: want unknown, got %q", got)
	}
}

func TestProbeServices_RetriesOnceOnTimeout(t *testing.T) {
	origTimeout := probeClient.Timeout
	probeClient.Timeout = 60 * time.Millisecond
	t.Cleanup(func() { probeClient.Timeout = origTimeout })

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			time.Sleep(150 * time.Millisecond) // force first attempt to time out
		}
		w.Write([]byte(`{"build":{"version":"v3.0.12-ok"}}`))
	}))
	defer srv.Close()

	d := New(config.Discovery{Services: []string{"watersheep"}})
	slots := d.StatusProduction(context.Background(), []store.Environment{{
		Name: "0eu", Server: store.ServerProduction, Status: store.EnvActive,
		ProbeURLs: map[string]string{"watersheep": srv.URL + "/actuator/info"},
	}})

	if len(slots) != 1 || slots[0].Overall() != "healthy" {
		t.Fatalf("expected 0eu healthy after timeout retry, got %+v", slots)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 2 attempts (1 timeout + 1 retry), got %d", got)
	}
	ws := slots[0].Services[0]
	if ws.RunningVersion != "v3.0.12-ok" {
		t.Fatalf("expected version v3.0.12-ok, got %+v", ws)
	}
}

func TestStatusProduction_WBOProbeURLPopulatesDomainPill(t *testing.T) {
	d := New(config.Discovery{Services: []string{"watersheep"}})
	slots := d.StatusProduction(context.Background(), []store.Environment{{
		Name: "0eu", Server: store.ServerProduction, Status: store.EnvActive,
		ProbeURLs: map[string]string{"wbo": "https://pos-0eu.example.com/details.json"},
	}})

	if len(slots) != 1 {
		t.Fatalf("expected 1 slot, got %d", len(slots))
	}
	if len(slots[0].Domains) != 1 || slots[0].Domains[0] != "pos-0eu.example.com" {
		t.Fatalf("expected domain pill pos-0eu.example.com, got %v", slots[0].Domains)
	}
}

func TestStatusProduction_NoWBOProbeURLNoDomainPill(t *testing.T) {
	d := New(config.Discovery{Services: []string{"watersheep"}})
	slots := d.StatusProduction(context.Background(), []store.Environment{{
		Name: "0eu", Server: store.ServerProduction, Status: store.EnvActive,
	}})

	if len(slots) != 1 {
		t.Fatalf("expected 1 slot, got %d", len(slots))
	}
	if len(slots[0].Domains) != 0 {
		t.Fatalf("expected no domain pill when wbo probe url unset, got %v", slots[0].Domains)
	}
}
