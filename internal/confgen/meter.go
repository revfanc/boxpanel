package confgen

import (
	"slices"
	"strconv"

	"github.com/revfanc/boxpanel/internal/exitlink"
	"github.com/revfanc/boxpanel/internal/fwmark"
)

type MeterKey struct {
	InboundID int64
	Tag       string
	UserID    int64
	Target    string
}

func outcome(s Snapshot, id int64) (string, *exitlink.Instance) {
	if id == 0 {
		return "direct", nil
	}
	o := s.Exit.Instance(id)
	if o == nil {
		return "", nil
	}
	key := "o" + strconv.FormatInt(id, 10)
	via := s.Exit.Instance(o.Via)
	if !s.Probes[id].DownFor(o.Revision) && (via == nil || !s.Probes[via.ID].DownFor(via.Revision)) {
		return key, o
	}
	if o.Failure == exitlink.Fallback {
		return "fallback/" + key, nil
	}
	return "", nil
}

func MeterKeys(s Snapshot, now int64) []MeterKey {
	var keys []MeterKey
	for _, in := range s.Inbounds {
		if !in.Enabled || in.ServerID != s.ServerID {
			continue
		}
		p := s.Exit.Routes[in.ID]
		targets := []int64{p.Default}
		for _, step := range p.Rules {
			targets = append(targets, step.Outbound)
		}
		slices.Sort(targets)
		for _, name := range slices.Compact(targets) {
			target, _ := outcome(s, name)
			if target == "" {
				continue
			}
			for _, u := range s.Users {
				if UserEligible(u, now) {
					keys = append(keys, MeterKey{in.ID, in.Tag, u.ID, target})
				}
			}
		}
	}
	return keys
}

// A matching direct decision resolves locally, rejects private results, then
// routes immediately. An unmatched forwarding decision never triggers local DNS.
func addMeteredRoutes(cfg *config, s Snapshot, opts Options, ins []Inbound, users []User) error {
	presets := map[string]bool{}
	emitted := map[int64]bool{}
	for _, in := range ins {
		if !in.Enabled || in.ServerID != s.ServerID {
			continue
		}
		p := s.Exit.Routes[in.ID]
		p.Rules = slices.Clone(p.Rules)
		if err := p.Normalize(); err != nil {
			return err
		}
		steps := append(p.Rules, exitlink.RouteStep{Outbound: p.Default})
		for i, step := range steps {
			parts := []routeRule{{Inbound: []string{in.Tag}}}
			if i < len(p.Rules) {
				r, err := inboundDestination(cfg, s, step.Match, presets)
				if err != nil {
					return err
				}
				parts = append(parts, r)
			}
			target, out := outcome(s, step.Outbound)
			base := routeRule{Type: "logical", Mode: "and", Rules: parts}
			if target == "" {
				base.Action = "reject"
				cfg.Route.Rules = append(cfg.Route.Rules, base)
				continue
			}
			if out == nil {
				resolve := base
				resolve.Action, resolve.Server = "resolve", "dns-local"
				guard := base
				guard.Rules = append(slices.Clone(parts), routeRule{IPIsPrivate: true})
				guard.Action = "reject"
				cfg.Route.Rules = append(cfg.Route.Rules, resolve, guard)
			}
			for _, u := range users {
				id := opts.RouteMeters[MeterKey{in.ID, in.Tag, u.ID, target}]
				mark, err := fwmark.Route(id)
				if err != nil {
					return err
				}
				tag := "bp-meter-" + strconv.FormatInt(id, 10)
				if !emitted[id] {
					if out != nil {
						appendExitOutbound(cfg, s.Exit, *out, tag, mark)
					} else {
						cfg.Outbounds = append(cfg.Outbounds, outboundConfig{Type: "direct", Tag: tag, RoutingMark: mark})
					}
					emitted[id] = true
				}
				rule := base
				rule.Rules = append(slices.Clone(parts), routeRule{AuthUser: []string{u.Name}})
				rule.Action, rule.Outbound = "route", tag
				cfg.Route.Rules = append(cfg.Route.Rules, rule)
			}
		}
	}
	return nil
}
