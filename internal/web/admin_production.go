package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"parkee/staging-platform/internal/auth"
	"parkee/staging-platform/internal/store"
)

// prodEnvNameRe mirrors discovery's (unexported) envNameRe: lowercase
// letters/digits/hyphen, starting with a letter or digit, max 41 chars. Kept
// as a separate copy since the two packages don't share unexported
// identifiers, and this package must validate the name before it ever
// reaches discovery/the database.
var prodEnvNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)

// wboFieldKey is the special ProbeURLs map key for the web backoffice
// details.json check, alongside the configured discovery.services keys.
const wboFieldKey = "wbo"

// serverOption is one choice in the "category" dropdown of the add-env form.
type serverOption struct{ Value, Label string }

// manualServerLabels lists the three categories a manually-added env can be
// created in, in the order shown on the form, each with its own meaning for
// the status checker (see discovery.StatusStaging/StatusAutomation/
// StatusProduction):
//   - staging: checked by curling <probeHost>:<port>/actuator/info, same as a
//     docker-discovered staging env (no docker/git/nginx info though, since
//     there is no container to inspect for a manually-added one).
//   - automation: checked by curling <automation.host>:<port>/actuator/info,
//     same as a staging-automation env found via SSH discovery.
//   - production: checked by curling the full URL(s) entered for it (no fixed
//     host/port assumption at all - can be anywhere, e.g. over ZeroTier).
var manualServerLabels = []serverOption{
	{store.ServerStaging, "Staging"},
	{store.ServerAutomation, "Staging Automation"},
	{store.ServerProduction, "Production-like"},
}

type manualEnvRow struct {
	Name        string
	Server      string
	Ports       map[string]int    // service name -> port (staging/automation only)
	ProbeURLs   map[string]string // service name (+ "wbo") -> URL (production only)
	LogURLs     map[string]string // service name (+ "wbo") -> raw-log-text fetch URL, any category
	LogSSHPaths map[string]string // service name (+ "wbo") -> absolute log file path, read over SSH, any category
	// MinIOConfigured is whether this env already has MinIO credentials
	// saved (see store.Environment.MinIOConfig). The secret/access keys
	// themselves are never sent back to the browser once saved - the
	// edit form always starts blank, and leaving it blank on update keeps
	// the existing value (see handleAdminProductionUpdate).
	MinIOConfigured bool
	MinIOEndpoint   string // shown as-is (not secret); blank if never configured
	MinIOUseSSL     bool
	Overall         string // live status badge, best-effort (may be "unknown" if never scanned)
}

type adminProductionPage struct {
	Username     string
	IsAdmin      bool
	Services     []string // from config.Discovery.Services, e.g. watersheep/fisherman
	ServerLabels []serverOption
	Envs         []manualEnvRow
	Notice       string
	Error        string
}

// handleAdminProduction lists every admin-added env (any category - staging,
// staging automation, or production-like, see store.CreateManualEnv) and
// shows the form to add a new one. Deploy always goes through the same
// Jenkins job family as staging/automation already do (see deploy.Service.
// Start: only ServerAutomation gets the "-automation" job suffix), so an env
// added here with category "Staging" behaves exactly like one found by
// normal docker discovery, deploy-wise.
func (s *Server) handleAdminProduction(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFrom(r.Context())
	envs, _ := s.st.ListEnvironments("")
	staging, automation, _ := s.cachedStatus()
	live := map[string]string{}
	for _, sl := range staging {
		live[sl.Name] = sl.Overall()
	}
	for _, sl := range automation {
		live[sl.Name] = sl.Overall()
	}
	for _, sl := range s.cachedProductionStatus() {
		live[sl.Name] = sl.Overall()
	}
	rows := make([]manualEnvRow, 0, len(envs))
	for _, e := range envs {
		if e.Status != store.EnvActive {
			continue
		}
		overall := live[e.Name]
		if overall == "" {
			overall = "unknown"
		}
		row := manualEnvRow{Name: e.Name, Server: e.Server, Ports: e.Ports, ProbeURLs: e.ProbeURLs, LogURLs: e.LogURLs, LogSSHPaths: e.LogSSHPaths, Overall: overall}
		if e.MinIOConfig != nil {
			row.MinIOConfigured = true
			row.MinIOEndpoint = e.MinIOConfig.Endpoint
			row.MinIOUseSSL = e.MinIOConfig.UseSSL
		}
		rows = append(rows, row)
	}
	s.render(w, "admin_production.html", adminProductionPage{
		Username:     u.Username,
		IsAdmin:      true, // route is admin-only
		Services:     s.cfg.Discovery.Services,
		ServerLabels: manualServerLabels,
		Envs:         rows,
		Notice:       r.URL.Query().Get("notice"),
		Error:        r.URL.Query().Get("error"),
	})
}

// collectProbeURLs reads probeurl_<service> form fields (plus probeurl_wbo)
// into a map, trimming whitespace and dropping empty values so an env's
// ProbeURLs only ever contains keys that are actually configured.
func (s *Server) collectProbeURLs(r *http.Request) map[string]string {
	out := map[string]string{}
	keys := append(append([]string{}, s.cfg.Discovery.Services...), wboFieldKey)
	for _, svc := range keys {
		if v := strings.TrimSpace(r.FormValue("probeurl_" + svc)); v != "" {
			out[svc] = v
		}
	}
	return out
}

// collectLogURLs reads logurl_<service> form fields (plus logurl_wbo) into a
// map the same way collectProbeURLs does. A "Log URL" is a raw-log-text
// fetch endpoint (see Environment.LogURLs) an admin pastes in for any env
// whose logs this platform can't read via `docker logs` - e.g. a custom
// systemd/VM env like "0eu", or a staging env on its own VM like
// "development-07" (read back through an nginx `location` guarded by an
// X-Log-Token header, see discovery.FetchHTTPLogTail).
func (s *Server) collectLogURLs(r *http.Request) map[string]string {
	out := map[string]string{}
	keys := append(append([]string{}, s.cfg.Discovery.Services...), wboFieldKey)
	for _, svc := range keys {
		if v := strings.TrimSpace(r.FormValue("logurl_" + svc)); v != "" {
			out[svc] = v
		}
	}
	return out
}

// collectLogSSHPaths reads logpath_<service> form fields (plus logpath_wbo)
// into a map, the same way collectLogURLs does. A "Log Path (SSH)" is an
// absolute file path on the shared config.Production.SSH host (see
// Environment.LogSSHPaths) an admin pastes in for a service with no HTTP log
// endpoint at all - e.g. "0eu"'s plain systemd services writing to
// /var/log/... (read directly over SSH password auth, see
// discovery.FetchSSHLogTail).
func (s *Server) collectLogSSHPaths(r *http.Request) map[string]string {
	out := map[string]string{}
	keys := append(append([]string{}, s.cfg.Discovery.Services...), wboFieldKey)
	for _, svc := range keys {
		if v := strings.TrimSpace(r.FormValue("logpath_" + svc)); v != "" {
			out[svc] = v
		}
	}
	return out
}

// minioForm is the "MinIO (Agent versions)" fieldset of the create/edit
// forms, after normalization (see collectMinIOConfig).
type minioForm struct {
	Endpoint  string // normalized host[:port], no scheme; "" = not set / no change
	AccessKey string
	SecretKey string
	UseSSL    bool
	Clear     bool // "Clear MinIO config" checkbox (edit form only)
}

// collectMinIOConfig reads and normalizes the minio_* form fields for one
// env. A blank endpoint means "don't configure / don't change". Because the
// access/secret key are never echoed back into the edit form once saved, a
// blank key on update means "keep the existing one" - that merge is done by
// resolveMinIOUpdate, not here.
func collectMinIOConfig(r *http.Request) (minioForm, error) {
	f := minioForm{
		AccessKey: strings.TrimSpace(r.FormValue("minio_accesskey")),
		SecretKey: strings.TrimSpace(r.FormValue("minio_secretkey")),
		UseSSL:    r.FormValue("minio_ssl") == "1",
		Clear:     r.FormValue("minio_clear") == "1",
	}
	endpoint, scheme, err := normalizeMinIOEndpoint(r.FormValue("minio_endpoint"))
	if err != nil {
		return minioForm{}, err
	}
	f.Endpoint = endpoint
	// An explicit scheme wins over the checkbox: "https://..." pasted
	// straight from server.properties must not silently be dialed as http.
	switch scheme {
	case "https":
		f.UseSSL = true
	case "http":
		f.UseSSL = false
	}
	return f, nil
}

// normalizeMinIOEndpoint turns what an admin is likely to paste into the
// bare "host[:port]" minio.New expects. The value in each env's
// server.properties looks like "minio.endpoint=http://10.20.0.201:6014", and
// minio.New rejects anything with a scheme - so accepting it as-is would save
// fine but make every scan fail silently (only a server log line). The
// scheme, if any, is returned so the caller can derive UseSSL from it.
func normalizeMinIOEndpoint(raw string) (endpoint, scheme string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", nil
	}
	bad := func() (string, string, error) {
		return "", "", errors.New("invalid MinIO endpoint \"" + raw + "\": use host:port, e.g. \"10.20.0.201:6014\" (an http:// or https:// prefix is also accepted, but no path)")
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return bad()
	}
	toParse := raw
	if i := strings.Index(raw, "://"); i >= 0 {
		scheme = strings.ToLower(raw[:i])
		if scheme != "http" && scheme != "https" {
			return bad()
		}
	} else {
		toParse = "//" + raw
	}
	u, perr := url.Parse(toParse)
	if perr != nil || u.Host == "" || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return bad()
	}
	if p := u.Port(); p != "" {
		n, convErr := strconv.Atoi(p)
		if convErr != nil || n < 1 || n > 65535 {
			return bad()
		}
	}
	return u.Host, scheme, nil
}

// resolveMinIOUpdate decides what to store for an edit-form submission.
// Returns (cfg, change, err): change=false means "leave the stored value
// alone" (nothing entered); change=true with cfg=nil means "clear it".
// Blank keys fall back to the existing stored ones - but only if there IS an
// existing config: setting an endpoint for the first time without keys
// would store a config that can never authenticate.
func resolveMinIOUpdate(f minioForm, existing *store.MinIOConfig) (*store.MinIOConfig, bool, error) {
	if f.Clear {
		return nil, true, nil
	}
	if f.Endpoint == "" {
		return nil, false, nil
	}
	cfg := &store.MinIOConfig{Endpoint: f.Endpoint, AccessKey: f.AccessKey, SecretKey: f.SecretKey, UseSSL: f.UseSSL}
	if existing != nil {
		if cfg.AccessKey == "" {
			cfg.AccessKey = existing.AccessKey
		}
		if cfg.SecretKey == "" {
			cfg.SecretKey = existing.SecretKey
		}
	}
	if cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, false, errors.New("MinIO access key and secret key are required when setting an endpoint for the first time")
	}
	return cfg, true, nil
}

// validateLogSSHPaths rejects anything that is not an absolute path, so a
// typo (e.g. a relative path, or an accidentally pasted URL) doesn't
// silently fail every SSH call later with a confusing error.
func validateLogSSHPaths(paths map[string]string) error {
	for svc, raw := range paths {
		if !strings.HasPrefix(raw, "/") || strings.ContainsAny(raw, "\n\r") {
			return &logSSHPathError{svc: svc, raw: raw}
		}
	}
	return nil
}

type logSSHPathError struct{ svc, raw string }

func (e *logSSHPathError) Error() string {
	return "invalid Log Path (SSH) for \"" + e.svc + "\": \"" + e.raw + "\" (must be an absolute path, e.g. /var/log/agent/watersheep/parkeews.log)"
}

// collectPorts reads port_<service> form fields into a map, skipping blanks.
// Returns an error naming the field if a non-empty value isn't a valid port.
func (s *Server) collectPorts(r *http.Request) (map[string]int, error) {
	out := map[string]int{}
	for _, svc := range s.cfg.Discovery.Services {
		v := strings.TrimSpace(r.FormValue("port_" + svc))
		if v == "" {
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 65535 {
			return nil, &portFieldError{svc: svc, raw: v}
		}
		out[svc] = n
	}
	return out, nil
}

type portFieldError struct{ svc, raw string }

func (e *portFieldError) Error() string {
	return "invalid port for \"" + e.svc + "\": \"" + e.raw + "\" (must be 1-65535)"
}

func (s *Server) handleAdminProductionCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/admin/production", http.StatusSeeOther)
		return
	}
	actor := auth.UserFrom(r.Context())
	name := strings.ToLower(strings.TrimSpace(r.FormValue("name")))
	if !prodEnvNameRe.MatchString(name) {
		redirectTo(w, r, "/admin/production", "", "env name must be lowercase letters/digits/hyphens, starting with a letter or digit (max 41 chars)")
		return
	}
	server := r.FormValue("server")
	if server == "" {
		server = store.ServerProduction
	}
	valid := false
	for _, l := range manualServerLabels {
		valid = valid || l.Value == server
	}
	if !valid {
		redirectTo(w, r, "/admin/production", "", "invalid category")
		return
	}

	probeURLs := s.collectProbeURLs(r)
	if err := validateProbeURLs(probeURLs); err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	logURLs := s.collectLogURLs(r)
	if err := validateURLMap(logURLs, "Log URL"); err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	logSSHPaths := s.collectLogSSHPaths(r)
	if err := validateLogSSHPaths(logSSHPaths); err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	ports, err := s.collectPorts(r)
	if err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	minio, err := collectMinIOConfig(r)
	if err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	// No existing config on create, so resolveMinIOUpdate requires both keys
	// whenever an endpoint is given (the "Clear" checkbox isn't on this form).
	minio.Clear = false
	minioCfg, minioSet, err := resolveMinIOUpdate(minio, nil)
	if err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}

	if err := s.st.CreateManualEnvFull(name, server, ports, probeURLs, logURLs, logSSHPaths); err != nil {
		if err == store.ErrEnvExists {
			redirectTo(w, r, "/admin/production", "", "an environment named \""+name+"\" already exists")
			return
		}
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	minioNote := ""
	if minioSet {
		if err := s.st.UpdateMinIOConfig(name, minioCfg); err != nil {
			minioSet = false
			minioNote = " WARNING: MinIO config was not saved (" + err.Error() + ") - set it again via Edit."
		}
	}
	_ = s.st.Audit(actor.ID, actor.Username, "CREATE_MANUAL_ENV", "env", name,
		map[string]any{"server": server, "ports": ports, "probeURLs": probeURLs, "logURLs": logURLs, "logSSHPaths": logSSHPaths, "minioConfigured": minioSet})
	// NOT r.Context(): it is cancelled as soon as this handler returns (right
	// after the redirect below), which would abort every in-flight probe (for
	// EVERY env, staging/automation/production alike - refreshStatus scans all
	// three at once) and show them all as down/timeout for one cycle.
	go s.refreshStatus(context.Background())
	redirectTo(w, r, "/admin/production", "Created environment \""+name+"\" ("+server+"). Deploys use the same Jenkins job as staging (ENV="+name+")."+minioNote, "")
}

func (s *Server) handleAdminProductionUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/admin/production", http.StatusSeeOther)
		return
	}
	actor := auth.UserFrom(r.Context())
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		redirectTo(w, r, "/admin/production", "", "env name required")
		return
	}
	probeURLs := s.collectProbeURLs(r)
	if err := validateProbeURLs(probeURLs); err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	logURLs := s.collectLogURLs(r)
	if err := validateURLMap(logURLs, "Log URL"); err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	logSSHPaths := s.collectLogSSHPaths(r)
	if err := validateLogSSHPaths(logSSHPaths); err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	ports, err := s.collectPorts(r)
	if err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	// Resolve MinIO before writing anything, so an invalid MinIO field
	// rejects the whole update instead of leaving it half-applied.
	minio, err := collectMinIOConfig(r)
	if err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	var existingMinIO *store.MinIOConfig
	if env, err := s.st.GetEnvironment(name); err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	} else if env != nil {
		existingMinIO = env.MinIOConfig
	}
	minioCfg, minioChange, err := resolveMinIOUpdate(minio, existingMinIO)
	if err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	if err := s.st.UpdateProbeURLs(name, probeURLs); err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	if err := s.st.UpdateLogURLs(name, logURLs); err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	if err := s.st.UpdateLogSSHPaths(name, logSSHPaths); err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	if minioChange {
		if err := s.st.UpdateMinIOConfig(name, minioCfg); err != nil {
			redirectTo(w, r, "/admin/production", "", err.Error())
			return
		}
	}
	if err := s.st.UpdatePorts(name, ports); err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	_ = s.st.Audit(actor.ID, actor.Username, "UPDATE_MANUAL_ENV", "env", name,
		map[string]any{"ports": ports, "probeURLs": probeURLs, "logURLs": logURLs, "logSSHPaths": logSSHPaths,
			"minioCleared": minioChange && minioCfg == nil, "minioConfigured": minioChange && minioCfg != nil})
	// See the comment in handleAdminProductionCreate: must not use r.Context().
	go s.refreshStatus(context.Background())
	redirectTo(w, r, "/admin/production", "Updated \""+name+"\".", "")
}

func (s *Server) handleAdminProductionDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/admin/production", http.StatusSeeOther)
		return
	}
	actor := auth.UserFrom(r.Context())
	name := strings.TrimSpace(r.FormValue("name"))
	server := strings.TrimSpace(r.FormValue("server"))
	if name == "" || server == "" {
		redirectTo(w, r, "/admin/production", "", "env name and category required")
		return
	}
	if err := s.st.DeleteManualEnv(name, server); err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	_ = s.st.Audit(actor.ID, actor.Username, "DELETE_MANUAL_ENV", "env", name, map[string]any{"server": server})
	redirectTo(w, r, "/admin/production", "Deleted environment \""+name+"\".", "")
}

// validateProbeURLs rejects anything that is not a well-formed http(s) URL,
// so a typo doesn't silently get curled by the background status loop (also
// used for logURLs - see validateURLMap).
func validateProbeURLs(urls map[string]string) error {
	return validateURLMap(urls, "probe URL")
}

// validateURLMap is shared validation for any service-keyed map of full
// http(s) URLs (ProbeURLs and LogURLs alike): kind names the field in the
// error message, e.g. "probe URL" or "Log URL".
func validateURLMap(urls map[string]string, kind string) error {
	for svc, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return &probeURLError{kind: kind, svc: svc, raw: raw}
		}
	}
	return nil
}

type probeURLError struct {
	kind, svc, raw string
}

func (e *probeURLError) Error() string {
	return "invalid " + e.kind + " for \"" + e.svc + "\": \"" + e.raw + "\" (must be a full http(s) URL)"
}
