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

type pathDecision struct {
	target  string
	out     *exitlink.Instance
	network string
}

// Emit a UDP-specific decision first only when it differs from TCP. The final
// unrestricted decision also preserves the existing single-rule config.
func decisions(s Snapshot, id exitlink.Target, failure string) []pathDecision {
	if id == "" || id == exitlink.Direct {
		return []pathDecision{{target: "direct"}}
	}
	down := pathDecision{}
	if failure == exitlink.Fallback {
		down.target = "fallback/" + string(id)
	}
	out := s.Exit.Instance(id)
	if out == nil || out.Unavailable {
		return []pathDecision{down}
	}
	probe := s.Probes[id]
	if probe.Revision() != out.Revision {
		probe = exitlink.Probe{}
	}
	up := pathDecision{target: string(id), out: out}
	tcp, udp := up, up
	applied := probe.AppliedCapabilities(out.Kind)
	if applied.TCP == exitlink.Unavailable {
		tcp = down
	}
	switch applied.UDP {
	case exitlink.Unsupported:
		// Only a confirmed outage permits the configured direct fallback.
		udp = pathDecision{}
		if applied.TCP == exitlink.Unavailable {
			udp = down
		}
	case exitlink.Unavailable:
		udp = down
	}
	if tcp == udp {
		return []pathDecision{tcp}
	}
	udp.network = "udp"
	return []pathDecision{udp, tcp}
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
			for _, path := range decisions(s, name, p.Failure) {
				target := path.target
				if target == "" {
					continue
				}
				for _, u := range s.Users {
					if UserEligible(u, now) && s.allowsInbound(u.ID, in.ID) {
						keys = append(keys, MeterKey{in.ID, in.Tag, u.ID, target})
					}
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
			for _, path := range decisions(s, step.Target, p.Failure) {
				target, out := path.target, path.out
				conditions := parts
				if path.network != "" {
					conditions = append(slices.Clone(parts), routeRule{Network: []string{path.network}})
				}
				base := routeRule{Type: "logical", Mode: "and", Rules: conditions}
				if target == "" {
					base.Action = "reject"
					cfg.Route.Rules = append(cfg.Route.Rules, base)
					continue
				}
				if out == nil {
					resolve := base
					resolve.Action, resolve.Server = "resolve", "dns-local"
					guard := base
					guard.Rules = append(slices.Clone(conditions), routeRule{IPIsPrivate: true})
					guard.Action = "reject"
					cfg.Route.Rules = append(cfg.Route.Rules, resolve, guard)
				}
				for _, u := range users {
					if !s.allowsInbound(u.ID, in.ID) {
						continue
					}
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
					rule.Rules = append(slices.Clone(conditions), routeRule{AuthUser: []string{u.Name}})
					rule.Action, rule.Outbound = "route", tag
					cfg.Route.Rules = append(cfg.Route.Rules, rule)
				}
			}
		}
	}
	return nil
}
