// Package config loads the platform configuration from a JSON file.
package config

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type Discovery struct {
	AppRoot        string   `json:"appRoot"`
	SlotDirPrefix  string   `json:"slotDirPrefix"`
	NginxSitesDir  string   `json:"nginxSitesDir"`
	DockerBin      string   `json:"dockerBin"`
	Services       []string `json:"services"`
	RefreshSeconds int      `json:"refreshSeconds"`
	// ProbeHost is where service ports are curled for /actuator/info. From
	// inside the platform container this must be the Docker host
	// ("host.docker.internal"); use "127.0.0.1" when running on the host.
	ProbeHost string `json:"probeHost"`
	// StatusSeconds is how often every known env is curled for up/down.
	StatusSeconds int `json:"statusSeconds"`
	// WBOURL is the details.json URL used for an env when nginx has no domain
	// for it; "{env}" is replaced by the env name.
	WBOURL string `json:"wboUrl"`
	// LogToken is sent as the X-Log-Token header on every request to a
	// service's LogURL (see store.Environment.LogURLs / /admin/production's
	// "Log URL" field). It must match the token an admin's nginx `location`
	// block checks for on the remote host, e.g.:
	//
	//   location /_internal/logs/<service>/ {
	//       if ($http_x_log_token != "<this value>") { return 403; }
	//       alias /path/to/log/dir/;
	//   }
	//
	// Shared by every env/service that uses a Log URL - there is one token
	// for the whole platform, not one per env.
	LogToken string `json:"logToken"`
}

type Auth struct {
	// SessionTTLHours controls how long a login session lasts.
	SessionTTLHours int `json:"sessionTTLHours"`
	// Secure marks session cookies Secure (set true when served over HTTPS).
	Secure bool `json:"secure"`
}

// DeployService maps a logical service to its Jenkins job and allowed refs.
type DeployService struct {
	Key      string `json:"key"`      // ws | fs | wbo | agent
	Label    string `json:"label"`    // display name
	Job      string `json:"job"`      // Jenkins job name, e.g. deploy-ws
	TagParam bool   `json:"tagParam"` // whether TAG is allowed (WBO/Agent = false)
	// NoAutomationSuffix stops deploy.Service.Start from appending
	// "-automation" to Job for automation-category envs. ws/fs/wbo each have
	// a separate "<job>-automation" Jenkins job for automation envs, but
	// "deploy-agent" is a single job that already accepts any env (staging,
	// automation, or production-like like 0eu) via its ENV choice parameter,
	// so it must always be called as-is.
	NoAutomationSuffix bool `json:"noAutomationSuffix"`
}

type Deploy struct {
	// Enabled turns the deploy feature on. If false, UI shows it as unavailable.
	Enabled bool `json:"enabled"`
	// JenkinsURL base, e.g. https://jenkins-agent.sistemparkiran.com
	JenkinsURL string `json:"jenkinsURL"`
	// JenkinsUser + JenkinsToken for Basic Auth (token is a SECRET). Shared by
	// all deploy jobs.
	JenkinsUser  string `json:"jenkinsUser"`
	JenkinsToken string `json:"jenkinsToken"`
	// Slots that may be deployed (defaults to discovered slots if empty).
	Slots []string `json:"slots"`
	// Services deployable via Jenkins.
	Services []DeployService `json:"services"`
	// PollSeconds: how often to poll Jenkins for build status.
	PollSeconds int `json:"pollSeconds"`
	// RequireBooking: block deploy unless the user holds an active booking.
	RequireBooking bool `json:"requireBooking"`
}

// AutomationSlot is a staging-automation env used only to seed the env
// inventory on first start, before an admin has run discovery.
type AutomationSlot struct {
	Name string `json:"name"` // e.g. "0vt"
	// Ports maps a service name (as in discovery.services) to its published
	// port on the automation host, e.g. {"watersheep": 9004, "fisherman": 4004}.
	Ports map[string]int `json:"ports"`
}

// AutomationSSH is how discovery reaches the automation server: it runs
// `ssh <user>@<host> docker ps -a ...` with the system ssh client.
type AutomationSSH struct {
	User string `json:"user"`
	Port int    `json:"port"`
	// KeyPath is the private key file. Empty = ssh's default (~/.ssh/id_*),
	// which works when the platform runs directly on the host as that user.
	KeyPath string `json:"keyPath"`
	// KnownHostsPath stores the automation server's host key (learned on the
	// first connection). Defaults to known_hosts next to the database.
	KnownHostsPath string `json:"knownHostsPath"`
	Bin            string `json:"bin"`
}

// Automation describes the staging-automation server (separate from the
// staging server this platform runs on). Deploys to these envs use the
// "<job>-automation" Jenkins jobs.
type Automation struct {
	// Host is the IP/hostname used for both SSH discovery and status curls.
	Host string        `json:"host"`
	SSH  AutomationSSH `json:"ssh"`
	// ContainerInfix sits between the service and env name in container
	// names on that server: watersheep-automation-0vt -> "automation-".
	ContainerInfix string `json:"containerInfix"`
	// WBOURL is the WBO details.json URL per env; "{env}" is replaced by the
	// env name, e.g. https://pos-staging-automation-{env}.sistemparkiran.com/details.json
	WBOURL string `json:"wboUrl"`
	// Slots seeds the inventory on first start (see AutomationSlot).
	Slots []AutomationSlot `json:"slots"`
}

// Production describes a dedicated env that closely mirrors production
// infrastructure: plain systemd services restarted by Jenkins
// (`systemctl restart watersheep`/`fisherman`), not Docker. The platform
// itself never SSHes to this host and never discovers it automatically -
// there is no docker ps, no stop/start, and no container log viewer for it.
// Its slots are synced (always upserted, not just on first start) from this
// config on every boot, so adding one is just editing config.json + restart.
type Production struct {
	// Host is informational only (shown in the UI), e.g. "server-0eu".
	Host string `json:"host"`
	// SSH is the shared credential used to read log files directly off a
	// production-like host over SSH (see Environment.LogSSHPaths /
	// /admin/production's "Log Path (SSH)" field, e.g. "0eu": plain systemd
	// services with no HTTP log endpoint at all). One set of credentials for
	// every env/host that uses a Log Path - if different envs end up needing
	// different users/passwords, this would need to become per-env.
	SSH ProductionSSH `json:"ssh"`
	// Slots lists the envs on this host.
	Slots []ProductionSlot `json:"slots"`
}

// ProductionSSH is how discovery reads a log file directly off a
// production-like host: `ssh <user>@<host> 'stat -c%s ...; tail -c ...'`
// (see discovery/ssh_logs.go). Unlike AutomationSSH (key-based, BatchMode),
// this uses password auth via the external `sshpass` binary, since the
// production host (e.g. "0eu") doesn't have this platform's key
// provisioned and the user asked for password auth to avoid touching that
// host's config at all.
type ProductionSSH struct {
	// Host is the actual address SSH connects to, e.g. "10.20.3.135" (unlike
	// Production.Host above, which is just a display label like "server-0eu"
	// and may not even be resolvable from this platform's container).
	Host string `json:"host"`
	User string `json:"user"`
	// Password is a SECRET. Left empty, SSH falls back to key-based auth
	// (BatchMode=yes, same posture as AutomationSSH) instead of sshpass.
	Password string `json:"password"`
	Port     int    `json:"port"`
	// Bin is the ssh binary (default "ssh").
	Bin string `json:"bin"`
	// SshpassBin is the sshpass binary used only when Password is set
	// (default "sshpass").
	SshpassBin string `json:"sshpassBin"`
	// KnownHostsPath pins the host key, learned on first connect (separate
	// file from Automation's, so a mismatch on one host never blocks the
	// other). Defaults to known_hosts_production next to the database.
	KnownHostsPath string `json:"knownHostsPath"`
}

// ProductionSlot is one env on the production-like host.
type ProductionSlot struct {
	Name string `json:"name"` // e.g. "0eu"
	// ProbeURLs maps a service name (as in discovery.services) to the full URL
	// curled for its health check. Must answer like a Spring Boot
	// /actuator/info endpoint: HTTP 2xx = up, optional JSON body
	// {"build":{"version":"..."}} for the version shown on the dashboard
	// (e.g. "http://10.20.x.x:8080/actuator/info", or a reverse-proxied path
	// such as "https://internal-0eu.example.com/watersheep/actuator/info").
	// Leave empty until the real URL is known: the service then shows
	// "no probe URL configured" instead of being probed.
	ProbeURLs map[string]string `json:"probeURLs"`
	// WBOURL is the full details.json URL for this slot's web backoffice,
	// e.g. "https://0et.pos-parkee.local/details.json". Unlike Automation's
	// WBOURL this is not a "{env}" template: each production slot may live on
	// a completely different domain, so the full URL is given directly. Only
	// the top-level "version" field is read (other fields such as
	// location_name are ignored); empty means WBO is not checked for this
	// slot yet.
	WBOURL string `json:"wboUrl"`
}

// APIKey is a static key for the machine-facing /api/v1 endpoints. Only the
// SHA-256 of the key is stored, so a leaked config.json does not reveal it.
type APIKey struct {
	// Name identifies the key holder in logs (not secret).
	Name string `json:"name"`
	// Hash is "sha256:<64 hex chars>" of the raw key.
	Hash string `json:"hash"`
	// Scopes limits what the key may call, e.g. ["bookings:read"].
	Scopes []string `json:"scopes"`
}

type API struct {
	Keys []APIKey `json:"keys"`
}

// Backup configures the automatic SQLite backup (see store.Backup). Exactly
// one backup file is kept: each run replaces <dir>/platform-backup.db.
type Backup struct {
	// Dir is where the backup is written, as seen from inside the container
	// (mount a host directory there). Empty = backups disabled.
	Dir string `json:"dir"`
	// IntervalHours between backups (default 24). One is also taken shortly
	// after startup.
	IntervalHours int `json:"intervalHours"`
}

type Config struct {
	Listen      string     `json:"listen"`
	DBPath      string     `json:"dbPath"`
	Discovery   Discovery  `json:"discovery"`
	Automation  Automation `json:"automation"`
	Production  Production `json:"production"`
	Auth        Auth       `json:"auth"`
	Deploy      Deploy     `json:"deploy"`
	API         API        `json:"api"`
	Backup      Backup     `json:"backup"`
	HiddenSlots []string   `json:"hiddenSlots"`
}

// withDefaults fills sensible defaults so a partial config still works.
func (c *Config) withDefaults() {
	if c.Listen == "" {
		c.Listen = ":8088"
	}
	if c.Discovery.AppRoot == "" {
		c.Discovery.AppRoot = "/data/app"
	}
	if c.Discovery.SlotDirPrefix == "" {
		c.Discovery.SlotDirPrefix = "agent-"
	}
	if c.Discovery.NginxSitesDir == "" {
		c.Discovery.NginxSitesDir = "/etc/nginx/sites-enabled"
	}
	if c.Discovery.DockerBin == "" {
		c.Discovery.DockerBin = "docker"
	}
	if len(c.Discovery.Services) == 0 {
		c.Discovery.Services = []string{"watersheep", "fisherman"}
	}
	if c.Discovery.RefreshSeconds <= 0 {
		c.Discovery.RefreshSeconds = 900
	}
	if c.Discovery.ProbeHost == "" {
		c.Discovery.ProbeHost = "host.docker.internal"
	}
	if c.Discovery.StatusSeconds <= 0 {
		c.Discovery.StatusSeconds = 120
	}
	if c.DBPath == "" {
		c.DBPath = "data/platform.db"
	}
	if c.Automation.SSH.User == "" {
		c.Automation.SSH.User = "parkee"
	}
	if c.Automation.SSH.Port <= 0 {
		c.Automation.SSH.Port = 22
	}
	if c.Automation.SSH.Bin == "" {
		c.Automation.SSH.Bin = "ssh"
	}
	if c.Automation.SSH.KnownHostsPath == "" {
		c.Automation.SSH.KnownHostsPath = filepath.Join(filepath.Dir(c.DBPath), "known_hosts")
	}
	if c.Automation.WBOURL == "" {
		c.Automation.WBOURL = "https://pos-staging-automation-{env}.sistemparkiran.com/details.json"
	}
	if c.Automation.ContainerInfix == "" {
		c.Automation.ContainerInfix = "automation-"
	}
	if c.Production.SSH.Port <= 0 {
		c.Production.SSH.Port = 22
	}
	if c.Production.SSH.Bin == "" {
		c.Production.SSH.Bin = "ssh"
	}
	if c.Production.SSH.SshpassBin == "" {
		c.Production.SSH.SshpassBin = "sshpass"
	}
	if c.Production.SSH.KnownHostsPath == "" {
		c.Production.SSH.KnownHostsPath = filepath.Join(filepath.Dir(c.DBPath), "known_hosts_production")
	}
	if c.Auth.SessionTTLHours <= 0 {
		c.Auth.SessionTTLHours = 12
	}
	if c.Deploy.PollSeconds <= 0 {
		c.Deploy.PollSeconds = 5
	}
	if c.Backup.IntervalHours <= 0 {
		c.Backup.IntervalHours = 24
	}
	if len(c.Deploy.Services) == 0 {
		c.Deploy.Services = []DeployService{
			{Key: "ws", Label: "Watersheep", Job: "deploy-ws", TagParam: true},
			{Key: "fs", Label: "Fisherman", Job: "deploy-fs", TagParam: true},
			{Key: "wbo", Label: "Web Backoffice", Job: "deploy-wbo", TagParam: false},
			{Key: "agent", Label: "Agent", Job: "deploy-agent", TagParam: false, NoAutomationSuffix: true},
		}
	}
}

// ServiceByKey returns the deploy service config for a key (ws/fs/wbo).
func (c *Config) ServiceByKey(key string) *DeployService {
	for i := range c.Deploy.Services {
		if c.Deploy.Services[i].Key == key {
			return &c.Deploy.Services[i]
		}
	}
	return nil
}

// Load reads and validates the config file at path.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	c.withDefaults()
	if err := c.validateAPI(); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return &c, nil
}

// validateAPI rejects malformed API key entries at startup rather than
// silently never matching (or worse, matching an empty hash).
func (c *Config) validateAPI() error {
	seenName := map[string]bool{}
	seenHash := map[string]bool{}
	for i := range c.API.Keys {
		k := &c.API.Keys[i]
		if k.Name == "" {
			return fmt.Errorf("api.keys[%d]: name is required", i)
		}
		if seenName[k.Name] {
			return fmt.Errorf("api.keys[%d]: duplicate name %q", i, k.Name)
		}
		seenName[k.Name] = true
		h := strings.ToLower(strings.TrimPrefix(k.Hash, "sha256:"))
		if len(h) != 64 {
			return fmt.Errorf("api.keys[%d] (%s): hash must be \"sha256:\" + 64 hex chars", i, k.Name)
		}
		if _, err := hex.DecodeString(h); err != nil {
			return fmt.Errorf("api.keys[%d] (%s): hash is not valid hex", i, k.Name)
		}
		if seenHash[h] {
			return fmt.Errorf("api.keys[%d] (%s): duplicate hash", i, k.Name)
		}
		seenHash[h] = true
		k.Hash = "sha256:" + h
		if len(k.Scopes) == 0 {
			return fmt.Errorf("api.keys[%d] (%s): at least one scope is required", i, k.Name)
		}
	}
	return nil
}

// Hidden reports whether a slot name is configured to be hidden.
func (c *Config) Hidden(slot string) bool {
	for _, h := range c.HiddenSlots {
		if h == slot {
			return true
		}
	}
	return false
}
