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

func outcome(s Snapshot, id exitlink.Target, failure string) (string, *exitlink.Instance) {
	if id == "" || id == exitlink.Direct {
		return "direct", nil
	}
	o := s.Exit.Instance(id)
	key := string(id)
	if o != nil && !o.Unavailable && !s.Probes[id].DownFor(o.Revision) {
		return key, o
	}
	if failure == exitlink.Fallback {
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
		targets := []exitlink.Target{p.Default}
		for _, step := range p.Rules {
			targets = append(targets, step.Target)
		}
		slices.Sort(targets)
		for _, name := range slices.Compact(targets) {
			target, _ := outcome(s, name, p.Failure)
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
		steps := append(p.Rules, exitlink.RouteStep{Target: p.Default})
		for i, step := range steps {
			parts := []routeRule{{Inbound: []string{in.Tag}}}
			if i < len(p.Rules) {
				r, err := inboundDestination(cfg, s, step.Match, presets)
				if err != nil {
					return err
				}
				parts = append(parts, r)
			}
			target, out := outcome(s, step.Target, p.Failure)
			base := routeRule{Type: "logical", Mode: "and", Rules: parts}
			if target == "" {
				base.Action = "reject"
				cfg.Route.Rules = append(cfg.Route.Rules, base)
				continue
			}
			if out != nil && !out.ForwardsUDP() {
				// A TCP-only exit cannot dial UDP at all; rejecting here keeps
				// one kernel error per packet out of the log and tells clients
				// to fall back to TCP immediately.
				udp := base
				udp.Action = "reject"
				udp.Rules = append(slices.Clone(parts), routeRule{Network: []string{"udp"}})
				cfg.Route.Rules = append(cfg.Route.Rules, udp)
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
						cfg.Outbounds = append(cfg.Outbounds, exitOutbound(*out, tag, mark))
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
