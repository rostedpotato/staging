// Package discovery inspects the staging host (read-only, except lifecycle.go
// which stops/starts an env) to build the list of
// slots, their services, versions, and public domains for the dashboard.
package discovery

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"parkee/staging-platform/internal/config"
	"parkee/staging-platform/internal/store"
)

type Discoverer struct {
	cfg config.Discovery
}

func New(cfg config.Discovery) *Discoverer { return &Discoverer{cfg: cfg} }

// StatusStaging builds dashboard cards for the given staging envs: ports come
// from the stored inventory (set by an admin-run discovery), git/nginx/WBO
// info is read from the slot directory on disk, and every service (ports and
// the WBO details.json) is curled for up/down. It never mutates the host.
func (d *Discoverer) StatusStaging(ctx context.Context, envs []store.Environment) []Slot {
	names := make([]string, 0, len(envs))
	for _, e := range envs {
		names = append(names, e.Name)
	}
	domains := domainsBySlot(d.cfg.NginxSitesDir, d.cfg.AppRoot, d.cfg.SlotDirPrefix, names)
	// WBO URLs come only from configs that serve this slot's dist/ folder, so
	// a name match like portainer-ho.conf can't hand "ho" the wrong site.
	wboDomains := wboDomainsBySlot(d.cfg.NginxSitesDir, d.cfg.AppRoot, d.cfg.SlotDirPrefix)
	broken := brokenLinks(d.cfg.NginxSitesDir)

	slots := make([]Slot, 0, len(envs))
	for _, e := range envs {
		dir := filepath.Join(d.cfg.AppRoot, d.cfg.SlotDirPrefix+e.Name)
		services := d.portServices(e.Ports, e.ProbeURLs, e.LogURLs, e.LogSSHPaths)
		for i := range services {
			// A manually overridden service (checked by URL, not a local
			// container) has no real container to show a log link for -
			// unless an admin also configured a LogURL/LogSSHPath for it,
			// read over HTTP/SSH instead (see /admin/production's "Log URL"
			// / "Log Path (SSH)" fields).
			if services[i].ProbeURL != "" {
				services[i].noLogs = true
				continue
			}
			services[i].Container = services[i].Name + "-" + e.Name
		}
		wboURLs := wboURLsFor(wboDomains[e.Name], d.cfg.WBOURL, e.Name)
		slotDomains := domains[e.Name]
		if override := e.ProbeURLs[wboProbeKey]; override != "" {
			wboURLs = []string{override}
			if u, err := url.Parse(override); err == nil && u.Host != "" && len(slotDomains) == 0 {
				slotDomains = []string{u.Host}
			}
		}
		wbo := newWBOService(wboURLs)
		wbo.LogURL = e.LogURLs[wboProbeKey]
		wbo.LogSSHPath = e.LogSSHPaths[wboProbeKey]
		if len(wbo.wboURLs) == 0 && broken > 0 {
			wbo.Status = fmt.Sprintf("no WBO url: %d nginx config link(s) in %s are unreadable (mount /etc/nginx/sites-available too)", broken, d.cfg.NginxSitesDir)
		}
		slots = append(slots, Slot{
			Name:     e.Name,
			Dir:      dir,
			Domains:  slotDomains,
			Services: append(services, wbo),
			Desired:  e.DesiredState,
		})
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i].Name < slots[j].Name })
	probeSlots(ctx, d.cfg.ProbeHost, slots, minioConfigByName(envs))
	for i := range slots {
		slots[i].markStopped()
	}
	return slots
}

// minioConfigByName maps env name -> MinIOConfig for every env that has one
// configured, for attachAgentVersions.
func minioConfigByName(envs []store.Environment) map[string]*store.MinIOConfig {
	out := map[string]*store.MinIOConfig{}
	for _, e := range envs {
		if e.MinIOConfig != nil {
			out[e.Name] = e.MinIOConfig
		}
	}
	return out
}

// probeServices curls /actuator/info on every port-backed service across all
// slots concurrently, so the scan costs one probe timeout, not N sequential
// ones. A 2xx answer is "running"; anything else is "down".
func probeServices(ctx context.Context, host string, slots []Slot) {
	var wg sync.WaitGroup
	for i := range slots {
		for j := range slots[i].Services {
			svc := &slots[i].Services[j]
			if svc.HostPort == "" && len(svc.wboURLs) == 0 && svc.ProbeURL == "" {
				continue
			}
			wg.Add(1)
			go func(svc *Service) {
				defer wg.Done()
				probeOnce := func() probeResult {
					switch {
					case len(svc.wboURLs) > 0:
						// One URL only: a domain that doesn't answer costs a full
						// probe timeout, so trying several would multiply it.
						return probeDetails(ctx, svc.wboURLs[0])
					case svc.ProbeURL != "":
						// production.slots[].probeURLs point at a Spring Boot
						// /actuator/info-shaped endpoint (same body as the
						// normal docker-based check), unlike wboURLs which parse
						// a WBO details.json.
						return probeActuatorURL(ctx, svc.ProbeURL)
					default:
						return probeActuator(ctx, host, svc.HostPort)
					}
				}
				res := probeOnce()
				// Retry once on timeout (e.g. cold ZeroTier peer link or JVM GC
				// pause on first hit); immediate failures like connection refused
				// are not retried.
				if !res.Up && res.Status == "no response: timeout" && ctx.Err() == nil {
					res = probeOnce()
				}
				svc.Status = res.Status
				if res.Up {
					svc.State, svc.Health = "running", "healthy"
					svc.RunningVersion = res.Version
					svc.RunningCommit = parseRunningCommit(res.Version)
				}
			}(svc)
		}
	}
	wg.Wait()
}

// newWBOService makes the WBO entry for a slot. WBO is a static frontend
// served by nginx, so it has no port: it's checked by curling its
// details.json (see probeServices).
func newWBOService(urls []string) Service {
	svc := Service{Name: "wbo", Container: "(static: nginx)", Found: true, State: "down", Health: "none", wboURLs: urls}
	if len(urls) == 0 {
		// Nothing to curl, so we can't say it is down: "unknown" is shown
		// grey and does not make the whole slot red (see Slot.Overall).
		svc.State = "unknown"
		svc.Status = "no WBO url (no nginx domain and no wboUrl template)"
	}
	return svc
}

// wboURLsFor returns the details.json URL to check for an env, from nginx
// domains that serve its dist/ folder: a public domain first
// (sistemparkiran.com preferred), else an internal ".local" name (reached
// through extra_hosts in compose, certificate not verified), else the template
// with {env} filled in. Regex server_names (~...) and ".internal" names are
// never used. Only one URL is returned on purpose, see probeServices.
func wboURLsFor(domains []string, template, env string) []string {
	var public, internal []string
	for _, d := range domains {
		switch {
		case strings.HasPrefix(d, "~"), strings.HasSuffix(d, ".internal"):
		case strings.HasSuffix(d, ".local"):
			internal = append(internal, d)
		default:
			public = append(public, d)
		}
	}
	sort.SliceStable(public, func(i, j int) bool {
		return strings.HasSuffix(public[i], ".sistemparkiran.com") && !strings.HasSuffix(public[j], ".sistemparkiran.com")
	})
	switch {
	case len(public) > 0:
		return []string{"https://" + public[0] + "/details.json"}
	case len(internal) > 0:
		return []string{"https://" + internal[0] + "/details.json"}
	case template != "":
		return []string{strings.ReplaceAll(template, "{env}", env)}
	}
	return nil
}
