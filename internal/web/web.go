// Package web serves the dashboard, bookings, deploys and admin pages.
package web

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/dustin/go-humanize"

	"parkee/staging-platform/internal/auth"
	"parkee/staging-platform/internal/config"
	"parkee/staging-platform/internal/deploy"
	"parkee/staging-platform/internal/discovery"
	"parkee/staging-platform/internal/store"
)

//go:embed templates/*.html
var templatesFS embed.FS

//go:embed static/*
var staticFS embed.FS

type Server struct {
	cfg    *config.Config
	disc   *discovery.Discoverer
	auth   *auth.Authenticator
	st     *store.Store
	deploy *deploy.Service
	tmpl   *template.Template

	// apiKeys authenticates /api/v1 (see api_v1.go).
	apiKeys auth.APIKeyLookup

	// statusMu guards the cached status of every known env (staging and
	// automation). It's refreshed by a background loop (StartStatusLoop) that
	// only curls /actuator/info, so page loads never wait on it.
	statusMu         sync.RWMutex
	statusAt         time.Time
	stagingStatus    []discovery.Slot
	automationStatus []discovery.Slot
	// productionStatus covers the production-like env(s) (config.Production):
	// a separate cache so a slow/misconfigured probe URL there never taints
	// or blocks the staging/automation dashboards.
	productionStatus []discovery.Slot

	// discoverMu makes sure only one admin-triggered discovery runs at a time.
	discoverMu sync.Mutex

	// powerMu guards power: the in-flight stop/start per env (see env_power.go).
	powerMu sync.Mutex
	power   map[string]*powerState

	// Semaphores bound concurrent on-demand docker/ssh log processes.
	logFetchSem  chan struct{}
	logStreamSem chan struct{}
}

func NewServer(cfg *config.Config, disc *discovery.Discoverer, a *auth.Authenticator, st *store.Store, dep *deploy.Service) (*Server, error) {
	funcs := template.FuncMap{
		"fmtTime": func(t time.Time) string {
			if t.IsZero() {
				return "—"
			}
			return t.Local().Format("2006-01-02 15:04")
		},
		"fmtDate": func(t time.Time) string {
			if t.IsZero() {
				return "—"
			}
			return t.Local().Format("2006-01-02")
		},
		// fmtTimeSec is fmtTime with seconds, for logs where order within a
		// minute matters (audit log, discovery runs).
		"fmtTimeSec": func(t time.Time) string {
			if t.IsZero() {
				return "—"
			}
			return t.Local().Format("2006-01-02 15:04:05")
		},
		// tzName is the local zone abbreviation (e.g. "WIB" with
		// TZ=Asia/Jakarta), for column headers.
		"tzName":      func() string { return time.Now().Local().Format("MST") },
		"linearLabel": linearIssueLabel,
		"humanSize": func(n int64) string {
			if n < 0 {
				n = 0
			}
			// Binary units (MiB) to match what the MinIO console shows.
			return humanize.IBytes(uint64(n))
		},
	}
	tmpl, err := template.New("").Funcs(funcs).ParseFS(templatesFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	return &Server{cfg: cfg, disc: disc, auth: a, st: st, deploy: dep, tmpl: tmpl,
		apiKeys:      auth.NewConfigKeys(cfg.API.Keys),
		power:        map[string]*powerState{},
		logFetchSem:  make(chan struct{}, 8),
		logStreamSem: make(chan struct{}, 6)}, nil
}

func (s *Server) renderBookings(w http.ResponseWriter, data bookingsPage) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, "bookings.html", data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	sub, _ := fs.Sub(staticFS, "static")
	mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.FS(sub))))

	// Public endpoints.
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	})
	s.auth.Routes(mux)

	// Machine-facing JSON API (API key, no cookies) and its public docs.
	s.apiRoutes(mux)
	s.docsRoutes(mux)

	// Protected endpoints (login required).
	mux.Handle("/api/slots", s.auth.RequireUser(http.HandlerFunc(s.handleAPISlots)))
	mux.Handle("/audit", s.auth.RequireAdmin(http.HandlerFunc(s.handleAudit)))
	mux.Handle("/audit/export", s.auth.RequireAdmin(http.HandlerFunc(s.handleAuditExport)))
	mux.Handle("/bookings", s.auth.RequireUser(http.HandlerFunc(s.handleBookings)))
	mux.Handle("/bookings/create", s.auth.RequireUser(http.HandlerFunc(s.handleBookingCreate)))
	mux.Handle("/bookings/release", s.auth.RequireUser(http.HandlerFunc(s.handleBookingRelease)))
	mux.Handle("/bookings/collab/request", s.auth.RequireUser(http.HandlerFunc(s.handleCollabRequest)))
	mux.Handle("/bookings/collab/decide", s.auth.RequireUser(http.HandlerFunc(s.handleCollabDecide)))
	mux.Handle("/bookings/collab/leave", s.auth.RequireUser(http.HandlerFunc(s.handleCollabLeave)))
	mux.Handle("/bookings/collab/revoke", s.auth.RequireUser(http.HandlerFunc(s.handleCollabRevoke)))
	mux.Handle("/deploy", s.auth.RequireUser(http.HandlerFunc(s.handleDeployPage)))
	mux.Handle("/deploy/start", s.auth.RequireUser(http.HandlerFunc(s.handleDeployStart)))
	mux.Handle("/deployments", s.auth.RequireUser(http.HandlerFunc(s.handleDeployHistory)))
	mux.Handle("/deployments/", s.auth.RequireUser(http.HandlerFunc(s.handleDeployDetail)))
	mux.Handle("/deployments/stream/", s.auth.RequireUser(http.HandlerFunc(s.handleDeployStream)))
	mux.Handle("/deploy/rollback", s.auth.RequireUser(http.HandlerFunc(s.handleDeployRollback)))
	mux.Handle("/logs", s.auth.RequireUser(http.HandlerFunc(s.handleLogsPage)))
	mux.Handle("/logs/stream", s.auth.RequireUser(http.HandlerFunc(s.handleLogsStream)))
	mux.Handle("/logs/download", s.auth.RequireUser(http.HandlerFunc(s.handleLogsDownload)))
	mux.Handle("/logs/search", s.auth.RequireUser(http.HandlerFunc(s.handleLogsSearch)))

	// Admin-only management.
	mux.Handle("/admin/users", s.auth.RequireAdmin(http.HandlerFunc(s.handleAdminUsers)))
	mux.Handle("/admin/users/create", s.auth.RequireAdmin(http.HandlerFunc(s.handleAdminUserCreate)))
	mux.Handle("/admin/users/role", s.auth.RequireAdmin(http.HandlerFunc(s.handleAdminUserRole)))
	mux.Handle("/admin/users/status", s.auth.RequireAdmin(http.HandlerFunc(s.handleAdminUserStatus)))
	mux.Handle("/admin/users/reset-password", s.auth.RequireAdmin(http.HandlerFunc(s.handleAdminUserResetPassword)))
	mux.Handle("/admin/slots", s.auth.RequireAdmin(http.HandlerFunc(s.handleAdminSlots)))
	mux.Handle("/admin/production", s.auth.RequireAdmin(http.HandlerFunc(s.handleAdminProduction)))
	mux.Handle("/admin/production/create", s.auth.RequireAdmin(http.HandlerFunc(s.handleAdminProductionCreate)))
	mux.Handle("/admin/production/update", s.auth.RequireAdmin(http.HandlerFunc(s.handleAdminProductionUpdate)))
	mux.Handle("/admin/production/delete", s.auth.RequireAdmin(http.HandlerFunc(s.handleAdminProductionDelete)))
	mux.Handle("/admin/envs", s.auth.RequireAdmin(http.HandlerFunc(s.handleAdminEnvs)))
	mux.Handle("/admin/envs/stop", s.auth.RequireAdmin(http.HandlerFunc(s.handleAdminEnvStop)))
	mux.Handle("/admin/envs/start", s.auth.RequireAdmin(http.HandlerFunc(s.handleAdminEnvStart)))
	mux.Handle("/admin/envs/auto", s.auth.RequireAdmin(http.HandlerFunc(s.handleAdminEnvAuto)))
	mux.Handle("/admin/slots/toggle", s.auth.RequireAdmin(http.HandlerFunc(s.handleAdminSlotToggle)))
	mux.Handle("/admin/discovery", s.auth.RequireAdmin(http.HandlerFunc(s.handleDiscoveryPage)))
	mux.Handle("/admin/discovery/run", s.auth.RequireAdmin(http.HandlerFunc(s.handleDiscoveryRun)))
	mux.Handle("/admin/discovery/decide", s.auth.RequireAdmin(http.HandlerFunc(s.handleDiscoveryDecide)))

	mux.Handle("/", s.auth.RequireUser(http.HandlerFunc(s.handleDashboard)))

	// LoadUser wraps everything so handlers can read the current user.
	// recoverPanic is the outermost layer so a panic in any single request
	// never takes the whole server (and thus every other user) down.
	return recoverPanic(s.auth.LoadUser(mux))
}

// recoverPanic turns a panic in any handler into a 500 for that one request
// instead of crashing the process, so one bad request can't take the server
// down for everyone.
func recoverPanic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("panic in %s %s: %v", r.Method, r.URL.Path, rec)
				http.Error(w, "internal server error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type pageData struct {
	Slots           []slotView
	ScannedAt       string
	RefreshSeconds  int
	Error           string
	Username        string
	IsAdmin         bool
	BookingHistory  []historyRow
	HistorySlot     string
	HistorySort     string
	HistoryShow     string // active (default) | past | released | all
	HistorySlotOpts []string
	Matrix          matrixData

	// Automation* describe the staging-automation envs (0pv/0vt/076), listed
	// in config and checked by curl. AutomationEnabled is false when no
	// automation slots are configured, so the section is hidden.
	AutomationEnabled   bool
	AutomationSlots     []slotView
	AutomationScannedAt string

	// Production* describe the production-like env(s) (config.Production):
	// plain systemd services on a dedicated host, deployed via Jenkins +
	// systemctl, not Docker. No env power / logs for these (see discovery
	// package doc). ProductionEnabled is false when none are configured.
	ProductionEnabled   bool
	ProductionSlots     []slotView
	ProductionScannedAt string
}

// slotView pairs a discovered slot with its current active booking (if any)
// and, when auto power is on, the next automatic stop/start.
type slotView struct {
	discovery.Slot
	Booking *store.Reservation
	Plan    powerPlan
	// LinearLinks lists every person currently holding this slot (the
	// booking's owner, plus any approved co-owners) alongside their Linear
	// issue link, for the dashboard card's "Linear" dropdown. Empty when the
	// slot has no current booking.
	LinearLinks []linearLink
}

// linearLink is one entry in a slotcard's "Linear" dropdown: a person's
// display name and all Linear issue URLs they attached to their
// booking/co-owner request.
type linearLink struct {
	Name string
	URLs []string
}

var linearIssueKeyRe = regexp.MustCompile(`/issue/([A-Za-z0-9][A-Za-z0-9-]*)(?:/|$|\?)`)

// linearIssueLabel formats a Linear URL for compact display (e.g. "DVOS-583"
// when the URL has /issue/<KEY>, else "Issue" or "Issue #2" when multiple).
func linearIssueLabel(rawURL string, idx, total int) string {
	if m := linearIssueKeyRe.FindStringSubmatch(rawURL); len(m) == 2 {
		return strings.ToUpper(m[1])
	}
	if total > 1 {
		return fmt.Sprintf("Issue #%d", idx+1)
	}
	return "Issue"
}

// StartStatusLoop checks every known env once synchronously (so the first
// page load has data) and then every discovery.statusSeconds until ctx is
// cancelled. It only curls /actuator/info - finding which envs exist is the
// separate, admin-triggered discovery.
func (s *Server) StartStatusLoop(ctx context.Context) {
	s.refreshStatus(ctx)
	go func() {
		t := time.NewTicker(time.Duration(s.cfg.Discovery.StatusSeconds) * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.refreshStatus(ctx)
			}
		}
	}()
}

// refreshStatus re-checks every active env in the inventory and swaps the
// cached result in one go.
func (s *Server) refreshStatus(ctx context.Context) {
	staging, _ := s.st.ListEnvironments(store.ServerStaging)
	automation, _ := s.st.ListEnvironments(store.ServerAutomation)
	production, _ := s.st.ListEnvironments(store.ServerProduction)
	// The three categories are independent (different hosts, no shared
	// state), so check them at once: the scan then costs the slowest one's
	// timeout, not the sum of all three.
	var stagingSlots, automationSlots, productionSlots []discovery.Slot
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); stagingSlots = s.disc.StatusStaging(ctx, activeOnly(staging)) }()
	go func() {
		defer wg.Done()
		automationSlots = s.disc.StatusAutomation(ctx, s.cfg.Automation, activeOnly(automation))
	}()
	go func() { defer wg.Done(); productionSlots = s.disc.StatusProduction(ctx, activeOnly(production)) }()
	wg.Wait()

	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	s.statusAt = time.Now()
	s.stagingStatus = stagingSlots
	s.automationStatus = automationSlots
	s.productionStatus = productionSlots
	s.settleWarmups(stagingSlots)
	s.settleWarmups(automationSlots)
	s.settleWarmups(productionSlots)
}

func activeOnly(envs []store.Environment) []store.Environment {
	out := envs[:0:0]
	for _, e := range envs {
		if e.Status == store.EnvActive {
			out = append(out, e)
		}
	}
	return out
}

// cachedStatus returns the last status snapshot.
func (s *Server) cachedStatus() (staging, automation []discovery.Slot, at time.Time) {
	s.statusMu.RLock()
	defer s.statusMu.RUnlock()
	return s.stagingStatus, s.automationStatus, s.statusAt
}

// cachedProductionStatus returns the last production-env status snapshot.
func (s *Server) cachedProductionStatus() []discovery.Slot {
	s.statusMu.RLock()
	defer s.statusMu.RUnlock()
	return s.productionStatus
}

// visible drops slots hidden by config or by the in-app admin setting. The
// filter is applied on every read so show/hide toggles take effect at once.
func (s *Server) visible(slots []discovery.Slot) []discovery.Slot {
	dbHidden, _ := s.st.HiddenSlots()
	out := make([]discovery.Slot, 0, len(slots))
	for _, sl := range slots {
		if s.cfg.Hidden(sl.Name) || dbHidden[sl.Name] {
			continue
		}
		s.applyTransition(&sl)
		out = append(out, sl)
	}
	return out
}

// envNames lists active env names on one server, hidden ones excluded.
func (s *Server) envNames(server string) []string {
	envs, _ := s.st.ListEnvironments(server)
	dbHidden, _ := s.st.HiddenSlots()
	var names []string
	for _, e := range envs {
		if e.Status != store.EnvActive || s.cfg.Hidden(e.Name) || dbHidden[e.Name] {
			continue
		}
		names = append(names, e.Name)
	}
	return names
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	u := auth.UserFrom(r.Context())
	stagingSlots, automationSlots, statusAt := s.cachedStatus()
	slots := s.visible(stagingSlots)

	// Attach the current active booking per slot for the "who's using it" view.
	active, _ := s.st.ListActive()
	current := map[string]*store.Reservation{}
	now := time.Now()
	var currentIDs []int64
	for i := range active {
		res := active[i]
		if !res.Start.After(now) && res.End.After(now) {
			r := res
			current[res.Slot] = &r
			currentIDs = append(currentIDs, res.ID)
		}
	}
	// Only current (not upcoming) bookings need their co-owners resolved,
	// since only a current booking's Linear links are shown on a slotcard.
	// This is a single batch query (CollaboratorsForReservations), not one
	// call per slot - see its doc comment on why that matters for page load
	// time once there are many active bookings.
	approvedByRes, _ := s.st.CollaboratorsForReservations(currentIDs)
	linearLinksForSlot := func(name string) []linearLink {
		res := current[name]
		if res == nil {
			return nil
		}
		out := []linearLink{{Name: bookingDisplayName(*res), URLs: res.LinearLinks()}}
		for _, c := range approvedByRes[res.ID] {
			if c.Status != store.CollabApproved {
				continue
			}
			name := c.Name
			if name == "" {
				name = c.Username
			}
			if c.Team != "" {
				name += " (" + c.Team + ")"
			}
			out = append(out, linearLink{Name: name, URLs: c.LinearLinks()})
		}
		return out
	}

	plans := s.powerPlans(now)
	views := make([]slotView, 0, len(slots))
	for _, sl := range slots {
		views = append(views, slotView{Slot: sl, Booking: current[sl.Name], Plan: plans[sl.Name], LinearLinks: linearLinksForSlot(sl.Name)})
	}

	// Rolling 7-days-back .. 7-days-forward booking window. The matrix shows
	// every env at a glance; the table below it lists the bookings (back-to-back
	// days of one person merged into one row) with the release time, filterable
	// by env and status and sortable.
	historySlot := r.URL.Query().Get("hslot")
	historySort := r.URL.Query().Get("hsort")
	if historySort == "" {
		historySort = "date_desc"
	}
	historyShow := r.URL.Query().Get("hshow")
	switch historyShow {
	case "past", "released", "all":
	default:
		historyShow = "active"
	}
	from := midnight(now).AddDate(0, 0, -historyDaysBack)
	to := midnight(now).AddDate(0, 0, historyDaysFwd+1)
	window, _ := s.st.ListHistory(from, to, "", "date_asc")
	var tableSrc []store.Reservation
	for _, res := range window {
		if historySlot == "" || res.Slot == historySlot {
			tableSrc = append(tableSrc, res)
		}
	}
	var meID int64
	if u != nil {
		meID = u.ID
	}

	slotOpts := s.slotNames()
	data := pageData{
		Slots:           views,
		ScannedAt:       statusAt.Local().Format("2006-01-02 15:04:05"),
		RefreshSeconds:  s.cfg.Discovery.StatusSeconds,
		BookingHistory:  filterHistory(groupHistory(tableSrc, now, historySort), historyShow),
		HistorySlot:     historySlot,
		HistorySort:     historySort,
		HistoryShow:     historyShow,
		HistorySlotOpts: slotOpts,
		Matrix:          buildMatrix(slotOpts, window, now, meID),
	}
	if u != nil {
		data.Username = u.Username
		data.IsAdmin = u.IsAdmin()
	}
	autoSlots := s.visible(automationSlots)
	if data.AutomationEnabled = len(autoSlots) > 0; data.AutomationEnabled {
		autoViews := make([]slotView, 0, len(autoSlots))
		for _, sl := range autoSlots {
			autoViews = append(autoViews, slotView{Slot: sl, Booking: current[sl.Name], Plan: plans[sl.Name], LinearLinks: linearLinksForSlot(sl.Name)})
		}
		data.AutomationSlots = autoViews
		data.AutomationScannedAt = data.ScannedAt
	}
	prodSlots := s.visible(s.cachedProductionStatus())
	if data.ProductionEnabled = len(prodSlots) > 0; data.ProductionEnabled {
		prodViews := make([]slotView, 0, len(prodSlots))
		for _, sl := range prodSlots {
			prodViews = append(prodViews, slotView{Slot: sl, Booking: current[sl.Name], Plan: plans[sl.Name], LinearLinks: linearLinksForSlot(sl.Name)})
		}
		data.ProductionSlots = prodViews
		data.ProductionScannedAt = data.ScannedAt
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, "dashboard.html", data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *Server) handleAPISlots(w http.ResponseWriter, r *http.Request) {
	staging, automation, at := s.cachedStatus()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"checkedAt":  at.Format(time.RFC3339),
		"staging":    s.visible(staging),
		"automation": s.visible(automation),
	})
}

func errStr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
