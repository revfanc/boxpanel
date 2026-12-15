package confgen

import (
	"fmt"
	"slices"
	"strconv"

	"github.com/revfanc/boxpanel/internal/exitlink"
)

type inboundRoute struct {
	inboundID int64
	match     routeRule
	network   string
	outbound  *exitlink.Instance // nil blocks a missing or unavailable target
}

// Compile matches once per snapshot. Multiple users and inbounds share the
// same preset data and each user needs only one socket mark per destination.
func compileInboundRoutes(cfg *config, s Snapshot, inbounds []Inbound) ([]inboundRoute, error) {
	seen := map[exitlink.Target]bool{}
	for _, out := range s.Exit.Targets {
		if err := out.Validate(); err != nil {
			return nil, err
		}
		if seen[out.Target] {
			return nil, fmt.Errorf("duplicate exit target")
		}
		seen[out.Target] = true
		if !out.Unavailable {
			cfg.Outbounds = append(cfg.Outbounds, exitOutbound(out, out.ProbeTag(), 0))
		}
	}
	presets := make(map[string]bool)
	var routes []inboundRoute
	for _, in := range inbounds {
		policy, ok := s.Exit.Routes[in.ID]
		if !ok || !in.Enabled || in.ServerID != s.ServerID {
			continue
		}
		policy.Rules = slices.Clone(policy.Rules)
		if err := policy.Normalize(); err != nil {
			return nil, err
		}
		// A direct match must fall through to the normal local resolve and
		// private-address checks. Exclude it from subsequent outbound rules.
		var directMatches []routeRule
		steps := append(policy.Rules, exitlink.RouteStep{Target: policy.Default})
		for i, step := range steps {
			match := routeRule{}
			conditional := i < len(policy.Rules)
			if conditional {
				var err error
				match, err = inboundDestination(cfg, s, step.Match, presets)
				if err != nil {
					return nil, err
				}
			}
			for _, path := range decisions(s, step.Target, policy.Failure) {
				if path.out == nil && path.target != "" {
					var exclude routeRule
					switch {
					case conditional && path.network != "":
						exclude = routeRule{Type: "logical", Mode: "and", Rules: []routeRule{match, {Network: []string{path.network}}}}
					case conditional:
						exclude = match
					case path.network != "":
						exclude = routeRule{Network: []string{path.network}}
					default:
						continue
					}
					exclude.Invert = true
					directMatches = append(directMatches, exclude)
					continue
				}
				parts := []routeRule{{Inbound: []string{in.Tag}}}
				if conditional {
					parts = append(parts, match)
				}
				parts = append(parts, directMatches...)
				routes = append(routes, inboundRoute{in.ID, routeRule{Type: "logical", Mode: "and", Rules: parts}, path.network, path.out})
			}
		}
	}
	return routes, nil
}

func inboundDestination(cfg *config, s Snapshot, match exitlink.Rules, loaded map[string]bool) (routeRule, error) {
	var items []routeRule
	if len(match.Domains)+len(match.DomainSuffixes) > 0 {
		items = append(items, routeRule{Domain: match.Domains, Suffix: match.DomainSuffixes})
	}
	for _, name := range match.Presets {
		tag := "bp-route-" + name
		if !loaded[name] {
			rules, exists := s.PresetRules[name]
			if !exists {
				var err error
				if name == exitlink.AIPreset {
					rules, err = exitlink.BundledAIRules()
				} else {
					rules, err = exitlink.BundledStreamingRules()
				}
				if err != nil {
					return routeRule{}, err
				}
			}
			if len(rules.Domains)+len(rules.Suffixes) == 0 || len(rules.Prefixes) == 0 {
				return routeRule{}, fmt.Errorf("incomplete %s destination rules", name)
			}
			cfg.Route.RuleSet = append(cfg.Route.RuleSet, ruleSetConfig{Type: "inline", Tag: tag, Rules: []exitlink.DestinationRules{rules}})
			loaded[name] = true
		}
		items = append(items, routeRule{RuleSet: []string{tag}})
	}
	if len(items) == 1 {
		return items[0], nil
	}
	return routeRule{Type: "logical", Mode: "or", Rules: items}, nil
}

// sing-box sends an IPv6 UDP ASSOCIATE for domain destinations. Resolve
// only the UDP leg selected by this rule, after earlier routes and fallback.
// Keep the destination name for routing and reject private DNS answers.
func addUDPIPv4Rules(cfg *config, match routeRule, out *exitlink.Instance) {
	if out.External == nil || !out.External.UDPIPv4 {
		return
	}
	if !slices.ContainsFunc(match.Rules, func(r routeRule) bool { return len(r.Network) > 0 }) {
		match.Rules = append(slices.Clone(match.Rules), routeRule{Network: []string{"udp"}})
	}
	resolve := match
	resolve.Action, resolve.Server, resolve.Strategy = "resolve", "dns-local", "ipv4_only"
	guard := match
	guard.Rules = append(slices.Clone(match.Rules), routeRule{IPIsPrivate: true})
	guard.Action = "reject"
	cfg.Route.Rules = append(cfg.Route.Rules, resolve, guard)
}

func addInboundUserRoutes(cfg *config, s Snapshot, routes []inboundRoute, user User, mark uint32) {
	emitted := map[exitlink.Target]bool{}
	for _, route := range routes {
		if !s.allowsInbound(user.ID, route.inboundID) {
			continue
		}
		match := route.match
		match.Rules = append(slices.Clone(match.Rules), routeRule{AuthUser: []string{user.Name}})
		if route.network != "" {
			match.Rules = append(match.Rules, routeRule{Network: []string{route.network}})
		}
		if out := route.outbound; out != nil {
			addUDPIPv4Rules(cfg, match, out)
			tag := "bp-route-" + string(out.Target) + "-u" + strconv.FormatInt(user.ID, 10)
			if !emitted[out.Target] {
				cfg.Outbounds = append(cfg.Outbounds, exitOutbound(*out, tag, mark))
				emitted[out.Target] = true
			}
			match.Action, match.Outbound = "route", tag
		} else {
			match.Action = "reject"
		}
		cfg.Route.Rules = append(cfg.Route.Rules, match)
	}
}
