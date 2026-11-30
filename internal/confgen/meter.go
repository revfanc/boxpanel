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

func inboundPolicy(s Snapshot, in Inbound) exitlink.RoutePolicy {
	if p, ok := s.Exit.Routes[in.ID]; ok {
		return p
	}
	p := exitlink.RoutePolicy{Default: exitlink.DirectTarget}
	if o := s.Exit.Outgoing; o != nil {
		if o.Mode == exitlink.All {
			p.Default = exitlink.DefaultTarget
		} else if len(o.Rules.Domains)+len(o.Rules.DomainSuffixes)+len(o.Rules.Presets) > 0 {
			p.Rules = []exitlink.RouteStep{{Match: o.Rules, Outbound: exitlink.DefaultTarget}}
		}
	}
	return p
}

func outcome(s Snapshot, target string) (string, *exitlink.Outbound) {
	if target == exitlink.DirectTarget {
		return target, nil
	}
	o := s.Exit.OutboundNamed(target)
	if o == nil {
		return "", nil
	}
	probe := s.NamedProbes[o.ID]
	if target == exitlink.DefaultTarget {
		probe = s.ExitProbe
	}
	if !probe.DownFor(o.Revision) {
		return target, o
	}
	if o.Failure == exitlink.Fallback {
		return "fallback/" + target, nil
	}
	return "", nil
}

func MeterKeys(s Snapshot, now int64) []MeterKey {
	var keys []MeterKey
	for _, in := range s.Inbounds {
		if !in.Enabled || in.ServerID != s.ServerID {
			continue
		}
		p := inboundPolicy(s, in)
		targets := []string{p.Default}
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
		p := inboundPolicy(s, in)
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
					ob := outboundConfig{Type: "direct", Tag: tag, RoutingMark: mark}
					if out != nil {
						ob = exitOutbound(*out, tag, mark)
					}
					cfg.Outbounds = append(cfg.Outbounds, ob)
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
