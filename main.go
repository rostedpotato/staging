// Command staging-platform serves the staging self-service platform:
// dashboard, bookings, deploys and env stop/start.
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"parkee/staging-platform/internal/auth"
	"parkee/staging-platform/internal/config"
	"parkee/staging-platform/internal/deploy"
	"parkee/staging-platform/internal/discovery"
	"parkee/staging-platform/internal/jenkins"
	"parkee/staging-platform/internal/store"
	"parkee/staging-platform/internal/web"
)

func main() {
	cfgPath := flag.String("config", "config.json", "path to config file")
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("store: %v", err)
	}
	defer st.Close()

	// Periodically drop expired sessions.
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for range t.C {
			st.PurgeExpiredSessions()
		}
	}()

	authn := auth.New(cfg, st)
	bootstrapAdmin(st)

	jc := jenkins.New(cfg.Deploy.JenkinsURL, cfg.Deploy.JenkinsUser, cfg.Deploy.JenkinsToken)
	dep := deploy.New(cfg, st, jc)
	if n := dep.ResumeActive(); n > 0 {
		log.Printf("deploy: resumed %d deployment(s) left running by the previous start", n)
	}
	if cfg.Deploy.Enabled && (cfg.Deploy.JenkinsURL == "" || cfg.Deploy.JenkinsToken == "") {
		log.Printf("WARNING: deploy.enabled but Jenkins URL/token missing -> deploys will fail")
	}

	disc := discovery.New(cfg.Discovery)
	if cfg.Automation.Host == "" {
		log.Printf("WARNING: automation.host not set -> automation discovery and status checks will fail")
	}
	seedEnvironments(st, disc, cfg)
	syncProductionEnvs(st, cfg)
	if err := st.FailStaleDiscoveryRuns(); err != nil {
		log.Printf("discovery: close stale runs: %v", err)
	}
	srv, err := web.NewServer(cfg, disc, authn, st, dep)
	if err != nil {
		log.Fatalf("web: %v", err)
	}

	// Status checks (curl /actuator/info) run on their own schedule so page
	// loads never wait on them. Discovery is admin-triggered only.
	statusCtx, stopStatus := context.WithCancel(context.Background())
	defer stopStatus()
	srv.StartStatusLoop(statusCtx)
	// Automatic stop/start of idle envs; does nothing until an admin switches
	// it on at /admin/envs.
	srv.StartAutoPowerLoop(statusCtx)
	startBackupLoop(statusCtx, st, cfg.Backup)

	httpSrv := &http.Server{
		Addr:    cfg.Listen,
		Handler: srv.Handler(),
		// Guard against slow/hung clients piling up connections. No global
		// WriteTimeout: the deploy log SSE stream is intentionally long-lived
		// and a write deadline would sever it.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		log.Printf("staging-platform listening on %s (config %s)", cfg.Listen, *cfgPath)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
	log.Println("shut down")
}

// startBackupLoop writes a database backup (store.Backup, one file kept)
// shortly after startup and then every cfg.IntervalHours. Disabled when
// cfg.Dir is empty. A failed backup is only logged: the app keeps running
// and the previous backup file is left untouched.
func startBackupLoop(ctx context.Context, st *store.Store, cfg config.Backup) {
	if cfg.Dir == "" {
		log.Printf("backup: disabled (set backup.dir in config.json to enable)")
		return
	}
	interval := time.Duration(cfg.IntervalHours) * time.Hour
	backup := func() {
		start := time.Now()
		path, err := st.Backup(cfg.Dir)
		if err != nil {
			log.Printf("backup: FAILED: %v", err)
			return
		}
		log.Printf("backup: wrote %s in %s", path, time.Since(start).Round(time.Millisecond))
	}
	go func() {
		// Not right at startup: let the status loop's first scan finish first.
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
		backup()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				backup()
			}
		}
	}()
	log.Printf("backup: every %s to %s (one file kept)", interval, cfg.Dir)
}

// seedEnvironments fills an empty inventory from slot .env files and
// automation.slots, so the dashboard works before the first discovery run.
func seedEnvironments(st *store.Store, disc *discovery.Discoverer, cfg *config.Config) {
	n, err := st.CountEnvironments()
	if err != nil || n > 0 {
		return
	}
	seed := disc.SeedEnvs(cfg.Automation)
	if err := st.ApplyEnvChanges(seed); err != nil {
		log.Printf("seed environments: %v", err)
		return
	}
	log.Printf("seeded %d environments (run discovery from /admin/discovery to refresh)", len(seed))
}

// syncProductionEnvs is a one-time, legacy migration for config.json files
// that still carry a "production.slots" block from before /admin/production
// existed. The database (environments.probe_urls) is now the only source of
// truth for these envs - admins add/edit them at /admin/production - so this
// only creates envs that are not already in the DB (never overwrites an
// admin's edits) and does nothing once every configured slot has been
// imported. New config.json files don't need a "production" block at all.
func syncProductionEnvs(st *store.Store, cfg *config.Config) {
	if len(cfg.Production.Slots) == 0 {
		return
	}
	imported := 0
	for _, s := range cfg.Production.Slots {
		existing, err := st.GetEnvironment(s.Name)
		if err != nil {
			log.Printf("sync production environments: %s: %v", s.Name, err)
			continue
		}
		if existing != nil {
			continue // already in the DB (imported before, or admin-created) - don't touch it
		}
		probeURLs := map[string]string{}
		for svc, url := range s.ProbeURLs {
			probeURLs[svc] = url
		}
		if s.WBOURL != "" {
			probeURLs["wbo"] = s.WBOURL
		}
		if err := st.CreateProductionEnv(s.Name, probeURLs); err != nil {
			log.Printf("sync production environments: %s: %v", s.Name, err)
			continue
		}
		imported++
	}
	if imported > 0 {
		log.Printf("imported %d production environment(s) from config.json into the database (one-time; manage them at /admin/production from now on)", imported)
	}
}

// bootstrapAdmin creates the very first admin account if the database has no
// users at all yet, so the platform is never locked out. The temp password is
// printed to the log (operator must relay it, then the user resets on first
// login). This never runs again once at least one account exists.
func bootstrapAdmin(st *store.Store) {
	n, err := st.CountUsers()
	if err != nil {
		log.Printf("bootstrap check failed: %v", err)
		return
	}
	if n > 0 {
		return
	}
	temp, err := store.GenerateTempPassword()
	if err != nil {
		log.Fatalf("bootstrap: generate password: %v", err)
	}
	u, err := st.CreateUser("admin", "Administrator", store.RoleAdmin, temp)
	if err != nil {
		log.Fatalf("bootstrap: create admin: %v", err)
	}
	log.Printf("======================================================================")
	log.Printf("No accounts found. Created initial admin account:")
	log.Printf("  username: %s", u.Username)
	log.Printf("  password: %s   (must be changed on first login)", temp)
	log.Printf("======================================================================")
}
