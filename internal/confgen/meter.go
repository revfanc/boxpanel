package confgen

import (
	"path/filepath"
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
	downRule string
	target   string
	out      *exitlink.Instance
	network  string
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

// The down branch runs before the normal route. A local rule set matches
// only the affected transports, independently for each target revision.
func meteredDecisions(s Snapshot, id exitlink.Target, failure, healthDir string) []pathDecision {
	if healthDir == "" {
		return decisions(s, id, failure)
	}
	out := s.Exit.Instance(id)
	if out == nil || out.Unavailable {
		return decisions(s, id, failure)
	}
	down := pathDecision{downRule: ExitHealthTag(out.Revision)}
	if failure == exitlink.Fallback {
		down.target = "fallback/" + string(id)
	}
	s.Probes = nil
	return append([]pathDecision{down}, decisions(s, id, failure)...)
}

func ExitHealthTag(rev exitlink.Revision) string {
	return "bp-down-" + string(rev.Target) + "-" + strconv.FormatInt(rev.Version, 10)
}

// ExitMeterGroup identifies live connections using one side of a target's
// failure policy. Direct and probe outbounds never belong to these groups.
func ExitMeterGroup(rev exitlink.Revision, fallback bool) string {
	if fallback {
		return ExitHealthTag(rev) + "/fallback"
	}
	return ExitHealthTag(rev) + "/forward"
}

func MeterKeys(s Snapshot, opts Options) []MeterKey {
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
			for _, path := range meteredDecisions(s, name, p.Failure, opts.ExitHealthDir) {
				target := path.target
				if target == "" {
					continue
				}
				for _, u := range s.Users {
					if UserEligible(u, opts.Now.Unix()) && s.allowsInbound(u.ID, in.ID) {
						keys = append(keys, MeterKey{in.ID, in.Tag, u.ID, target})
					}
				}
			}
		}
	}
	return keys
}

// A matching direct decision resolves locally, rejects private results, then
// routes immediately. IPv4 compatibility resolves only matching UDP traffic.
func addMeteredRoutes(cfg *config, s Snapshot, opts Options, ins []Inbound, users []User) error {
	loadedRuleSets := map[string]bool{}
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
				r, err := inboundDestination(cfg, s, step.Match, loadedRuleSets)
				if err != nil {
					return err
				}
				parts = append(parts, r)
			}
			for _, path := range meteredDecisions(s, step.Target, p.Failure, opts.ExitHealthDir) {
				target, out := path.target, path.out
				conditions := parts
				if path.downRule != "" {
					if !loadedRuleSets[path.downRule] {
						cfg.Route.RuleSet = append(cfg.Route.RuleSet, ruleSetConfig{Type: "local", Tag: path.downRule, Path: filepath.Join(opts.ExitHealthDir, path.downRule+".json")})
						loadedRuleSets[path.downRule] = true
					}
					conditions = append(slices.Clone(parts), routeRule{RuleSet: []string{path.downRule}})
				}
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
				} else {
					addUDPIPv4Rules(cfg, base, out)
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
					if opts.ExitHealthDir != "" {
						if hop := s.Exit.Instance(step.Target); hop != nil && !hop.Unavailable {
							tag = ExitMeterGroup(hop.Revision, out == nil) + "/" + strconv.FormatInt(id, 10)
						}
					}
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
