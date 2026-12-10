package web

import (
	"net/http"
	"net/url"
	"regexp"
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

type productionEnvRow struct {
	Name      string
	ProbeURLs map[string]string // service name (+ "wbo") -> URL, may be empty
	Overall   string            // live status badge, best-effort (may be "unknown" if never scanned)
}

type adminProductionPage struct {
	Username string
	IsAdmin  bool
	Services []string // from config.Discovery.Services, e.g. watersheep/fisherman
	Envs     []productionEnvRow
	Notice   string
	Error    string
}

// handleAdminProduction lists every admin-managed "production"-server env
// (see store.ServerProduction) and shows the form to add a new one. These
// envs have no docker/SSH discovery at all - only the health-check URLs
// entered here - and deploy through the exact same Jenkins jobs as staging
// (see deploy.Service.Start: only ServerAutomation gets the "-automation"
// job suffix, so a production env's ENV param just reaches the pipeline's
// own per-env branch, e.g. "0eu").
func (s *Server) handleAdminProduction(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFrom(r.Context())
	envs, _ := s.st.ListEnvironments(store.ServerProduction)
	live := map[string]string{}
	for _, sl := range s.cachedProductionStatus() {
		live[sl.Name] = sl.Overall()
	}
	rows := make([]productionEnvRow, 0, len(envs))
	for _, e := range envs {
		if e.Status != store.EnvActive {
			continue
		}
		overall := live[e.Name]
		if overall == "" {
			overall = "unknown"
		}
		rows = append(rows, productionEnvRow{Name: e.Name, ProbeURLs: e.ProbeURLs, Overall: overall})
	}
	s.render(w, "admin_production.html", adminProductionPage{
		Username: u.Username,
		IsAdmin:  true, // route is admin-only
		Services: s.cfg.Discovery.Services,
		Envs:     rows,
		Notice:   r.URL.Query().Get("notice"),
		Error:    r.URL.Query().Get("error"),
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
	probeURLs := s.collectProbeURLs(r)
	if err := validateProbeURLs(probeURLs); err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	if err := s.st.CreateProductionEnv(name, probeURLs); err != nil {
		if err == store.ErrEnvExists {
			redirectTo(w, r, "/admin/production", "", "an environment named \""+name+"\" already exists")
			return
		}
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	_ = s.st.Audit(actor.ID, actor.Username, "CREATE_PRODUCTION_ENV", "env", name,
		map[string]any{"probeURLs": probeURLs})
	go s.refreshStatus(r.Context())
	redirectTo(w, r, "/admin/production", "Created environment \""+name+"\". Deploys use the same Jenkins job as staging (ENV="+name+").", "")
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
	if err := s.st.UpdateProbeURLs(name, probeURLs); err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	_ = s.st.Audit(actor.ID, actor.Username, "UPDATE_PRODUCTION_ENV", "env", name,
		map[string]any{"probeURLs": probeURLs})
	go s.refreshStatus(r.Context())
	redirectTo(w, r, "/admin/production", "Updated probe URLs for \""+name+"\".", "")
}

func (s *Server) handleAdminProductionDelete(w http.ResponseWriter, r *http.Request) {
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
	if err := s.st.DeleteProductionEnv(name); err != nil {
		redirectTo(w, r, "/admin/production", "", err.Error())
		return
	}
	_ = s.st.Audit(actor.ID, actor.Username, "DELETE_PRODUCTION_ENV", "env", name, nil)
	redirectTo(w, r, "/admin/production", "Deleted environment \""+name+"\".", "")
}

// validateProbeURLs rejects anything that is not a well-formed http(s) URL,
// so a typo doesn't silently get curled by the background status loop.
func validateProbeURLs(urls map[string]string) error {
	for svc, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return &probeURLError{svc: svc, raw: raw}
		}
	}
	return nil
}

type probeURLError struct {
	svc, raw string
}

func (e *probeURLError) Error() string {
	return "invalid probe URL for \"" + e.svc + "\": \"" + e.raw + "\" (must be a full http(s) URL)"
}
