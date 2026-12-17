package discovery

import (
	"context"
	"sort"

	"parkee/staging-platform/internal/store"
)

// wboProbeKey is the map key under which the WBO details.json URL is stored
// in an Environment's ProbeURLs, alongside the regular service keys.
const wboProbeKey = "wbo"

// StatusProduction builds dashboard cards for admin-managed, production-like
// env(s) (see store.ServerProduction / /admin/production): no docker, no
// SSH, no git/nginx info - just a generic HTTP health check per service, from
// each env's stored ProbeURLs, plus WBO via its own details.json URL (stored
// under the "wbo" key). A service with no URL configured yet is shown
// "unknown" (grey, does not turn the slot red) until it is filled in.
func (d *Discoverer) StatusProduction(ctx context.Context, envs []store.Environment) []Slot {
	slots := make([]Slot, 0, len(envs))
	for _, e := range envs {
		services := make([]Service, 0, len(d.cfg.Services)+1)
		for _, name := range d.cfg.Services {
			svc := Service{Name: name, Found: true, noLogs: true, LogURL: e.LogURLs[name], LogSSHPath: e.LogSSHPaths[name]}
			if url := e.ProbeURLs[name]; url != "" {
				svc.ProbeURL = url
				svc.State, svc.Health = "down", "none"
			} else {
				svc.State, svc.Health = "unknown", "none"
				svc.Status = "no probe URL configured yet (edit this env on /admin/production)"
			}
			services = append(services, svc)
		}
		var wboURLs []string
		if url := e.ProbeURLs[wboProbeKey]; url != "" {
			wboURLs = []string{url}
		}
		wbo := newWBOService(wboURLs)
		wbo.noLogs = true
		wbo.LogURL = e.LogURLs[wboProbeKey]
		wbo.LogSSHPath = e.LogSSHPaths[wboProbeKey]
		if len(wboURLs) == 0 {
			wbo.Status = "no probe URL configured yet (edit this env on /admin/production)"
		}
		services = append(services, wbo)
		slots = append(slots, Slot{Name: e.Name, Desired: e.DesiredState, Services: services})
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i].Name < slots[j].Name })
	probeServices(ctx, "", slots)
	for i := range slots {
		slots[i].markStopped()
	}
	return slots
}
