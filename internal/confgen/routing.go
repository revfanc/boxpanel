package confgen

import (
	"fmt"
	"slices"
	"strconv"

	"github.com/revfanc/boxpanel/internal/exitlink"
)

type inboundRoute struct {
	match    routeRule
	outbound *exitlink.Instance // nil blocks a missing or unavailable target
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
			target, out := outcome(s, step.Target, policy.Failure)
			direct := out == nil && target != ""
			if direct {
				if conditional {
					match.Invert = true
					directMatches = append(directMatches, match)
				}
				continue
			}
			parts := []routeRule{{Inbound: []string{in.Tag}}}
			if conditional {
				parts = append(parts, match)
			}
			parts = append(parts, directMatches...)
			routes = append(routes, inboundRoute{routeRule{Type: "logical", Mode: "and", Rules: parts}, out})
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
			cfg.Route.RuleSet = append(cfg.Route.RuleSet, inlineRuleSet{Type: "inline", Tag: tag, Rules: []exitlink.DestinationRules{rules}})
			loaded[name] = true
		}
		items = append(items, routeRule{RuleSet: []string{tag}})
	}
	if len(items) == 1 {
		return items[0], nil
	}
	return routeRule{Type: "logical", Mode: "or", Rules: items}, nil
}

func addInboundUserRoutes(cfg *config, routes []inboundRoute, user User, mark uint32) {
	emitted := map[exitlink.Target]bool{}
	for _, route := range routes {
		match := route.match
		match.Rules = append(slices.Clone(match.Rules), routeRule{AuthUser: []string{user.Name}})
		if out := route.outbound; out != nil {
			tag := "bp-route-" + string(out.Target) + "-u" + strconv.FormatInt(user.ID, 10)
			if !out.ForwardsUDP() {
				// HTTP(S) exits only tunnel TCP; rejecting UDP for the same
				// match avoids one kernel error per packet and lets clients
				// fall back to TCP.
				udp := match
				udp.Rules = append(slices.Clone(match.Rules), routeRule{Network: []string{"udp"}})
				udp.Action, udp.Outbound = "reject", ""
				cfg.Route.Rules = append(cfg.Route.Rules, udp)
			}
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
