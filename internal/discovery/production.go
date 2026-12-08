package discovery

import (
	"context"
	"sort"

	"parkee/staging-platform/internal/config"
	"parkee/staging-platform/internal/store"
)

// StatusProduction builds dashboard cards for the production-like env(s)
// (see config.Production): no docker, no SSH, no git/nginx info - just a
// generic HTTP health check per service, from each slot's configured
// ProbeURLs, plus WBO via its own details.json URL (WBOURL). A service with
// no URL configured yet is shown "unknown" (grey, does not turn the slot red)
// until its placeholder is filled in.
func (d *Discoverer) StatusProduction(ctx context.Context, prod config.Production, envs []store.Environment) []Slot {
	bySlot := map[string]config.ProductionSlot{}
	for _, s := range prod.Slots {
		bySlot[s.Name] = s
	}
	slots := make([]Slot, 0, len(envs))
	for _, e := range envs {
		cfgSlot := bySlot[e.Name]
		services := make([]Service, 0, len(d.cfg.Services)+1)
		for _, name := range d.cfg.Services {
			svc := Service{Name: name, Found: true, noLogs: true}
			if url := cfgSlot.ProbeURLs[name]; url != "" {
				svc.ProbeURL = url
				svc.State, svc.Health = "down", "none"
			} else {
				svc.State, svc.Health = "unknown", "none"
				svc.Status = "no probe URL configured yet (set production.slots[].probeURLs." + name + " in config.json)"
			}
			services = append(services, svc)
		}
		var wboURLs []string
		if cfgSlot.WBOURL != "" {
			wboURLs = []string{cfgSlot.WBOURL}
		}
		wbo := newWBOService(wboURLs)
		wbo.noLogs = true
		if len(wboURLs) == 0 {
			wbo.Status = "no probe URL configured yet (set production.slots[].wboUrl in config.json)"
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
