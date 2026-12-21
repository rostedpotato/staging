package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	ServerStaging    = "staging"
	ServerAutomation = "automation"
	// ServerProduction is a manually-configured, production-like env (plain
	// systemd services via Jenkins, not Docker). See config.Production.
	ServerProduction = "production"

	EnvActive  = "active"
	EnvMissing = "missing"

	DesiredRunning = "running"
	DesiredStopped = "stopped"
)

// Environment is one known env (slot) and the ports its services publish.
type Environment struct {
	Name   string
	Server string
	Ports  map[string]int
	Status string
	// DesiredState is "stopped" when an admin switched the env off on purpose.
	DesiredState string
	// DesiredChangedAt is when DesiredState last changed (zero if never).
	DesiredChangedAt time.Time
	// ProbeURLs holds health-check URLs for a ServerProduction env, keyed by
	// service name (plus the special key "wbo"). Empty for staging/automation
	// envs, which are checked by port/docker discovery instead.
	ProbeURLs map[string]string
	// LogURLs holds a raw-log-text fetch URL per service, for any env/category
	// whose logs this platform can't read via `docker logs` (e.g. a custom
	// systemd/VM env like "0eu", or a staging env living on its own VM like
	// "development-07"). Admin-managed via /admin/production's "Log URL"
	// field. Empty for a normal docker-discovered service, which keeps using
	// `docker logs`/SSH instead. See discovery.FetchHTTPLogTail.
	LogURLs map[string]string
	// LogSSHPaths holds an absolute log file path per service, for an
	// env/service with no HTTP log endpoint at all - read directly over SSH
	// (password auth, see config.Production.SSH) instead, e.g. "0eu"'s plain
	// systemd services (/var/log/agent/watersheep/parkeews.log). Admin-managed
	// via /admin/production's "Log Path (SSH)" field. See
	// discovery.FetchSSHLogTail.
	LogSSHPaths map[string]string
	// MinIOConfig holds credentials for this env's own MinIO instance (every
	// env has a separate one), used only to list "parkee-agent" versions
	// uploaded by deploy.sh (see discovery.ListAgentVersions). Nil if not
	// configured, in which case no Agent versions dropdown is shown on the
	// dashboard card for this env. Admin-managed via /admin/production's
	// "MinIO (Agent versions)" field.
	MinIOConfig *MinIOConfig
	FirstSeen   string
	LastSeen    string
}

// LastSeenTime parses LastSeen (stored as RFC3339 UTC) for display in local
// time; zero if unparseable.
func (e Environment) LastSeenTime() time.Time { return parseTime(e.LastSeen) }

// MinIOConfig is the connection info for one env's MinIO instance. The
// bucket/prefix are not configurable: deploy.sh always uses the fixed
// "agent-parkee-app/agent/" path (see internal/discovery/agent_versions.go).
type MinIOConfig struct {
	Endpoint  string `json:"endpoint"`  // host:port, no scheme, e.g. "10.20.0.201:6014"
	AccessKey string `json:"accessKey"` // SECRET-ish (shared per-env, not a real user credential)
	SecretKey string `json:"secretKey"` // SECRET
	UseSSL    bool   `json:"useSSL"`
}

// EnvChange is one row of a discovery diff.
type EnvChange struct {
	Name     string         `json:"name"`
	Server   string         `json:"server"`
	Kind     string         `json:"kind"` // new | changed | missing | unchanged | back
	OldPorts map[string]int `json:"oldPorts,omitempty"`
	Ports    map[string]int `json:"ports,omitempty"`
}

// ListEnvironments returns envs ordered by server then name. If server is
// non-empty, only that server's envs are returned.
func (s *Store) ListEnvironments(server string) ([]Environment, error) {
	q := `SELECT name, server, ports, status, desired_state, desired_changed_at, probe_urls, log_urls, log_ssh_paths, minio_config, first_seen, last_seen FROM environments`
	var args []any
	if server != "" {
		q += ` WHERE server = ?`
		args = append(args, server)
	}
	q += ` ORDER BY server DESC, name`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Environment
	for rows.Next() {
		var e Environment
		var ports, changed, probeURLs, logURLs, logSSHPaths, minioConfig string
		if err := rows.Scan(&e.Name, &e.Server, &ports, &e.Status, &e.DesiredState, &changed, &probeURLs, &logURLs, &logSSHPaths, &minioConfig, &e.FirstSeen, &e.LastSeen); err != nil {
			return nil, err
		}
		e.DesiredChangedAt = parseTime(changed)
		e.Ports = map[string]int{}
		_ = json.Unmarshal([]byte(ports), &e.Ports)
		e.ProbeURLs = map[string]string{}
		_ = json.Unmarshal([]byte(probeURLs), &e.ProbeURLs)
		e.LogURLs = map[string]string{}
		_ = json.Unmarshal([]byte(logURLs), &e.LogURLs)
		e.LogSSHPaths = map[string]string{}
		_ = json.Unmarshal([]byte(logSSHPaths), &e.LogSSHPaths)
		if minioConfig != "" {
			var mc MinIOConfig
			if json.Unmarshal([]byte(minioConfig), &mc) == nil {
				e.MinIOConfig = &mc
			}
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// GetEnvironment returns one env by name, or nil if it is not in the inventory.
func (s *Store) GetEnvironment(name string) (*Environment, error) {
	envs, err := s.ListEnvironments("")
	if err != nil {
		return nil, err
	}
	for i := range envs {
		if envs[i].Name == name {
			return &envs[i], nil
		}
	}
	return nil, nil
}

// SetDesiredState records whether an env should be running or deliberately
// stopped. It reports sql.ErrNoRows-like absence as an error so a typo'd env
// name can't silently do nothing.
func (s *Store) SetDesiredState(name, state string) error {
	if state != DesiredRunning && state != DesiredStopped {
		return errors.New("invalid desired state")
	}
	now := nowUTC()
	res, err := s.db.Exec(`UPDATE environments SET desired_state = ?, desired_changed_at = ?, updated_at = ? WHERE name = ?`,
		state, now, now, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("unknown env " + name)
	}
	return nil
}

// EnvironmentServer returns which server an env lives on, or "" if unknown.
func (s *Store) EnvironmentServer(name string) (string, error) {
	var server string
	err := s.db.QueryRow(`SELECT server FROM environments WHERE name = ?`, name).Scan(&server)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return server, err
}

// CountEnvironments is used to decide whether to seed the inventory.
func (s *Store) CountEnvironments() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM environments`).Scan(&n)
	return n, err
}

// ApplyEnvChanges writes a reviewed discovery diff in one transaction:
// new/changed/back envs are upserted as active, missing ones are flagged.
func (s *Store) ApplyEnvChanges(changes []EnvChange) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := nowUTC()
	for _, c := range changes {
		switch c.Kind {
		case "missing":
			if _, err := tx.Exec(`UPDATE environments SET status = ?, updated_at = ? WHERE name = ?`,
				EnvMissing, now, c.Name); err != nil {
				return err
			}
		default:
			ports, _ := json.Marshal(c.Ports)
			if _, err := tx.Exec(`
				INSERT INTO environments (name, server, ports, status, first_seen, last_seen, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(name) DO UPDATE SET
					server = excluded.server, ports = excluded.ports, status = excluded.status,
					last_seen = excluded.last_seen, updated_at = excluded.updated_at`,
				c.Name, c.Server, string(ports), EnvActive, now, now, now); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// DiffEnvironments compares what discovery found on the given servers with
// the stored inventory. Envs on a server that was NOT scanned (or whose scan
// failed) are left out, so they are never wrongly marked missing.
func DiffEnvironments(stored []Environment, found []EnvChange, scanned map[string]bool) []EnvChange {
	byName := map[string]Environment{}
	for _, e := range stored {
		byName[e.Name] = e
	}
	seen := map[string]bool{}
	var out []EnvChange
	for _, f := range found {
		seen[f.Name] = true
		old, ok := byName[f.Name]
		// A stopped container publishes no ports in `docker ps`, so a service
		// that was found without a port keeps the one already stored.
		ports := map[string]int{}
		for svc, p := range old.Ports {
			ports[svc] = p
		}
		for svc, p := range f.Ports {
			ports[svc] = p
		}
		f.Ports = ports
		c := EnvChange{Name: f.Name, Server: f.Server, Ports: f.Ports, OldPorts: old.Ports}
		switch {
		case !ok:
			c.Kind = "new"
		case old.Status == EnvMissing:
			c.Kind = "back"
		case !samePorts(old.Ports, f.Ports) || old.Server != f.Server:
			c.Kind = "changed"
		default:
			c.Kind = "unchanged"
		}
		out = append(out, c)
	}
	for _, e := range stored {
		if seen[e.Name] || !scanned[e.Server] || e.Status == EnvMissing {
			continue
		}
		out = append(out, EnvChange{Name: e.Name, Server: e.Server, Kind: "missing", OldPorts: e.Ports})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Server != out[j].Server {
			return out[i].Server > out[j].Server
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func samePorts(a, b map[string]int) bool {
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

// ErrEnvExists is returned by CreateManualEnv for a name already in use.
var ErrEnvExists = errors.New("an environment with that name already exists")

// validServer reports whether server is one of the three known categories.
func validServer(server string) bool {
	return server == ServerStaging || server == ServerAutomation || server == ServerProduction
}

// CreateManualEnv adds a new admin-managed env (via /admin/production) on any
// of the three categories:
//   - ServerStaging / ServerAutomation: checked by port, like a
//     docker-discovered env (watersheep/fisherman HostPort), so ports is what
//     matters; probeURLs is ignored by the status checker for these.
//   - ServerProduction: checked by curling full URLs (probeURLs, keyed by
//     service name plus the special key "wbo"); ports is ignored.
//
// Both maps are always stored (whichever doesn't apply to the chosen
// category is simply unused by discovery), so switching a manually-added
// env's category later never loses previously entered values.
func (s *Store) CreateManualEnv(name, server string, ports map[string]int, probeURLs map[string]string) error {
	return s.CreateManualEnvWithLogs(name, server, ports, probeURLs, nil)
}

// CreateManualEnvWithLogs is CreateManualEnv plus logURLs: a raw-log-text
// fetch URL per service (see Environment.LogURLs), for any category whose
// logs this platform can't read via `docker logs` (a custom systemd/VM env
// like "0eu", or a staging env on its own VM like "development-07").
func (s *Store) CreateManualEnvWithLogs(name, server string, ports map[string]int, probeURLs, logURLs map[string]string) error {
	return s.CreateManualEnvFull(name, server, ports, probeURLs, logURLs, nil)
}

// CreateManualEnvFull is CreateManualEnvWithLogs plus logSSHPaths: an
// absolute log file path per service (see Environment.LogSSHPaths), for a
// service with no HTTP log endpoint at all - read directly over SSH
// (password auth, see config.Production.SSH), e.g. "0eu"'s plain systemd
// services.
func (s *Store) CreateManualEnvFull(name, server string, ports map[string]int, probeURLs, logURLs, logSSHPaths map[string]string) error {
	if !validServer(server) {
		return fmt.Errorf("invalid server %q", server)
	}
	if ports == nil {
		ports = map[string]int{}
	}
	if probeURLs == nil {
		probeURLs = map[string]string{}
	}
	if logURLs == nil {
		logURLs = map[string]string{}
	}
	if logSSHPaths == nil {
		logSSHPaths = map[string]string{}
	}
	portsRaw, err := json.Marshal(ports)
	if err != nil {
		return err
	}
	probeRaw, err := json.Marshal(probeURLs)
	if err != nil {
		return err
	}
	logRaw, err := json.Marshal(logURLs)
	if err != nil {
		return err
	}
	logSSHRaw, err := json.Marshal(logSSHPaths)
	if err != nil {
		return err
	}
	now := nowUTC()
	_, err = s.db.Exec(`
		INSERT INTO environments (name, server, ports, status, probe_urls, log_urls, log_ssh_paths, first_seen, last_seen, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		name, server, string(portsRaw), EnvActive, string(probeRaw), string(logRaw), string(logSSHRaw), now, now, now)
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed") {
		return ErrEnvExists
	}
	return err
}

// CreateProductionEnv is CreateManualEnv for the production category only,
// kept as a convenience wrapper (also used by main.go's one-time config.json
// import and existing tests).
func (s *Store) CreateProductionEnv(name string, probeURLs map[string]string) error {
	return s.CreateManualEnv(name, ServerProduction, nil, probeURLs)
}

// UpdateProbeURLs replaces the stored health-check URLs for an env (normally
// a production one, but harmless to call on any server - staging/automation
// status checks simply ignore this column).
func (s *Store) UpdateProbeURLs(name string, probeURLs map[string]string) error {
	if probeURLs == nil {
		probeURLs = map[string]string{}
	}
	raw, err := json.Marshal(probeURLs)
	if err != nil {
		return err
	}
	now := nowUTC()
	res, err := s.db.Exec(`UPDATE environments SET probe_urls = ?, updated_at = ? WHERE name = ?`,
		string(raw), now, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("unknown env " + name)
	}
	return nil
}

// UpdateLogURLs replaces the stored raw-log-text fetch URLs for an env (see
// Environment.LogURLs). Harmless to call on any env/category - the /logs
// page simply falls back to normal docker logs/SSH for a service with no
// entry here.
func (s *Store) UpdateLogURLs(name string, logURLs map[string]string) error {
	if logURLs == nil {
		logURLs = map[string]string{}
	}
	raw, err := json.Marshal(logURLs)
	if err != nil {
		return err
	}
	now := nowUTC()
	res, err := s.db.Exec(`UPDATE environments SET log_urls = ?, updated_at = ? WHERE name = ?`,
		string(raw), now, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("unknown env " + name)
	}
	return nil
}

// UpdateLogSSHPaths replaces the stored SSH log file paths for an env (see
// Environment.LogSSHPaths). Harmless to call on any env/category - the
// /logs page simply falls back to normal docker logs/SSH or a Log URL (if
// any) for a service with no entry here.
func (s *Store) UpdateLogSSHPaths(name string, logSSHPaths map[string]string) error {
	if logSSHPaths == nil {
		logSSHPaths = map[string]string{}
	}
	raw, err := json.Marshal(logSSHPaths)
	if err != nil {
		return err
	}
	now := nowUTC()
	res, err := s.db.Exec(`UPDATE environments SET log_ssh_paths = ?, updated_at = ? WHERE name = ?`,
		string(raw), now, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("unknown env " + name)
	}
	return nil
}

// UpdateMinIOConfig replaces the stored MinIO credentials for an env (see
// Environment.MinIOConfig). Pass nil to clear it (removes the Agent versions
// dropdown from the dashboard card for this env). Harmless to call on any
// env/category.
func (s *Store) UpdateMinIOConfig(name string, cfg *MinIOConfig) error {
	raw := ""
	if cfg != nil {
		b, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		raw = string(b)
	}
	now := nowUTC()
	res, err := s.db.Exec(`UPDATE environments SET minio_config = ?, updated_at = ? WHERE name = ?`,
		raw, now, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("unknown env " + name)
	}
	return nil
}

// UpdatePorts replaces the stored ports for a manually-managed staging or
// automation env (the port number the status checker curls on the fixed
// probe host / automation host - see discovery.portServices).
func (s *Store) UpdatePorts(name string, ports map[string]int) error {
	if ports == nil {
		ports = map[string]int{}
	}
	raw, err := json.Marshal(ports)
	if err != nil {
		return err
	}
	now := nowUTC()
	res, err := s.db.Exec(`UPDATE environments SET ports = ?, updated_at = ? WHERE name = ?`,
		string(raw), now, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("unknown env " + name)
	}
	return nil
}

// DeleteManualEnv permanently removes an admin-added env (any of the three
// categories, see CreateManualEnv). It refuses if any booking or deployment
// still references it, since those rows carry the env name as a plain string
// (no foreign key) and would otherwise point at nothing. Unlike
// docker-discovered staging/automation envs (which are only ever marked
// "missing", never deleted, see ApplyEnvChanges), envs added through
// /admin/production are fully admin-managed, so a real delete is appropriate
// once truly unused.
func (s *Store) DeleteManualEnv(name, server string) error {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM reservations WHERE slot = ?`, name).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("cannot delete %q: it has %d booking(s) in history", name, n)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM deployments WHERE slot = ?`, name).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("cannot delete %q: it has %d deployment(s) in history", name, n)
	}
	res, err := s.db.Exec(`DELETE FROM environments WHERE name = ? AND server = ?`, name, server)
	if err != nil {
		return err
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		return errors.New("unknown env " + name)
	}
	return nil
}

// DeleteProductionEnv is DeleteManualEnv for the production category only,
// kept as a convenience wrapper (existing tests use this name).
func (s *Store) DeleteProductionEnv(name string) error {
	return s.DeleteManualEnv(name, ServerProduction)
}
