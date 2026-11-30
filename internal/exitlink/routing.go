package exitlink

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	DirectTarget      = "direct"
	DefaultTarget     = "default"
	MaxNamedOutbounds = 16
)

type RoutePolicy struct {
	Default string      `json:"default"`
	Rules   []RouteStep `json:"rules"`
}
type RouteStep struct {
	Match    Rules  `json:"match"`
	Outbound string `json:"outbound"`
}

func ValidOutboundName(name string) bool {
	if name == "" || name == DefaultTarget || name == DirectTarget || !utf8.ValidString(name) || len(name) > 64 || strings.TrimSpace(name) != name {
		return false
	}
	for _, c := range name {
		if !unicode.IsLetter(c) && !unicode.IsNumber(c) && !strings.ContainsRune(" _-", c) {
			return false
		}
	}
	return true
}
func validTarget(name string) bool {
	return name == DirectTarget || name == DefaultTarget || ValidOutboundName(name)
}

func (p *RoutePolicy) Normalize() error {
	if !validTarget(p.Default) || len(p.Rules) > 32 {
		return fmt.Errorf("select a default outbound and at most 32 routing rules")
	}
	if p.Rules == nil {
		p.Rules = []RouteStep{}
	}
	for i := range p.Rules {
		step := &p.Rules[i]
		policy := Policy{Mode: Split, Rules: step.Match}
		if !validTarget(step.Outbound) || policy.Normalize() != nil || len(policy.Rules.Domains)+len(policy.Rules.DomainSuffixes)+len(policy.Rules.Presets) == 0 {
			return fmt.Errorf("select an outbound and at least one valid destination in rule %d", i+1)
		}
		step.Match = policy.Rules
	}
	return nil
}

func (c Configuration) HasInboundRouting() bool { return len(c.Named) > 0 || len(c.Routes) > 0 }
func (c Configuration) UsesPreset(name string) bool {
	if c.Outgoing.UsesPreset(name) {
		return true
	}
	for _, p := range c.Routes {
		for _, step := range p.Rules {
			if slices.Contains(step.Match.Presets, name) {
				return true
			}
		}
	}
	return false
}
func (c Configuration) OutboundNamed(name string) *Outbound {
	if name == DefaultTarget {
		return c.Outgoing
	}
	for i := range c.Named {
		if c.Named[i].Name == name {
			return &c.Named[i]
		}
	}
	return nil
}
