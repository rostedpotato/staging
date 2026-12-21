package discovery

import (
	"context"
	"net/url"
	"sort"
	"strconv"

	"parkee/staging-platform/internal/config"
	"parkee/staging-platform/internal/store"
)

// StatusAutomation builds dashboard cards for automation envs from the stored
// inventory: /actuator/info on each port at auto.Host, and WBO via its
// details.json URL (auto.WBOURL). There is no git or nginx info for that
// server, so cards only carry status, versions and the WBO domain.
func (d *Discoverer) StatusAutomation(ctx context.Context, auto config.Automation, envs []store.Environment) []Slot {
	slots := make([]Slot, 0, len(envs))
	for _, e := range envs {
		urls := wboURLsFor(nil, auto.WBOURL, e.Name)
		if override := e.ProbeURLs[wboProbeKey]; override != "" {
			urls = []string{override}
		}
		svcs := d.portServices(e.Ports, e.ProbeURLs, e.LogURLs, e.LogSSHPaths)
		wbo := newWBOService(urls)
		wbo.LogSSHPath = e.LogSSHPaths[wboProbeKey]
		slot := Slot{Name: e.Name, Desired: e.DesiredState, Services: append(svcs, wbo)}
		for _, raw := range urls {
			if u, err := url.Parse(raw); err == nil && u.Host != "" {
				slot.Domains = append(slot.Domains, u.Host)
			}
		}
		slots = append(slots, slot)
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i].Name < slots[j].Name })
	probeSlots(ctx, auto.Host, slots, minioConfigByName(envs))
	for i := range slots {
		slots[i].markStopped()
	}
	return slots
}

// portServices makes one down-by-default Service per configured service
// name. By default it is checked by port on the server's fixed probe host
// (ports, from docker discovery or a manually entered port - see
// /admin/production). If overrideURLs has a non-empty entry for that
// service, it is checked by curling that full URL instead - used for a
// manually-added env whose host doesn't share the usual probe host (e.g.
// development-07 living on a different VM/port than the rest of staging).
// logURLs (also from /admin/production's "Log URL" field) and logSSHPaths
// (the "Log Path (SSH)" field) are applied independently of the
// health-check method: an env can be probed by port but still have its logs
// read over HTTP or SSH, or vice versa.
func (d *Discoverer) portServices(ports map[string]int, overrideURLs, logURLs, logSSHPaths map[string]string) []Service {
	var out []Service
	for _, name := range d.cfg.Services {
		svc := Service{Name: name, Found: true, State: "down", Health: "none", LogURL: logURLs[name], LogSSHPath: logSSHPaths[name]}
		switch {
		case overrideURLs[name] != "":
			svc.ProbeURL = overrideURLs[name]
		case ports[name] > 0:
			svc.HostPort = strconv.Itoa(ports[name])
		default:
			svc.Status = "no port found by discovery"
		}
		out = append(out, svc)
	}
	return out
}
