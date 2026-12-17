package web

import (
	"context"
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
	Overall     string            // live status badge, best-effort (may be "unknown" if never scanned)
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
		rows = append(rows, manualEnvRow{Name: e.Name, Server: e.Server, Ports: e.Ports, ProbeURLs: e.ProbeURLs, LogURLs: e.LogURLs, LogSSHPaths: e.LogSSHPaths, Overall: overall})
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

	if err := s.st.CreateManualEnvFull(name, server, ports, probeURLs, logURLs, logSSHPaths); err != nil {
		if err == store.ErrEnvExists {
			redirectTo(w, r, "/admin/production", "", "an environment named \""+name+"\" already exists")
			return
		}
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	_ = s.st.Audit(actor.ID, actor.Username, "CREATE_MANUAL_ENV", "env", name,
		map[string]any{"server": server, "ports": ports, "probeURLs": probeURLs, "logURLs": logURLs, "logSSHPaths": logSSHPaths})
	// NOT r.Context(): it is cancelled as soon as this handler returns (right
	// after the redirect below), which would abort every in-flight probe (for
	// EVERY env, staging/automation/production alike - refreshStatus scans all
	// three at once) and show them all as down/timeout for one cycle.
	go s.refreshStatus(context.Background())
	redirectTo(w, r, "/admin/production", "Created environment \""+name+"\" ("+server+"). Deploys use the same Jenkins job as staging (ENV="+name+").", "")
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
	if err := s.st.UpdatePorts(name, ports); err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	_ = s.st.Audit(actor.ID, actor.Username, "UPDATE_MANUAL_ENV", "env", name,
		map[string]any{"ports": ports, "probeURLs": probeURLs, "logURLs": logURLs, "logSSHPaths": logSSHPaths})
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
