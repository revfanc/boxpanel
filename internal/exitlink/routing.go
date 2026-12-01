package exitlink

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const MaxOutbounds = 64
const GlobalOutboundProtocol = 7

type RoutePolicy struct {
	Default int64       `json:"default"`
	Rules   []RouteStep `json:"rules"`
}
type RouteStep struct {
	Match    Rules `json:"match"`
	Outbound int64 `json:"outbound"`
}

func ValidOutboundName(name string) bool {
	if name == "" || name == "default" || name == "direct" || !utf8.ValidString(name) || len(name) > 64 || strings.TrimSpace(name) != name {
		return false
	}
	for _, c := range name {
		if !unicode.IsLetter(c) && !unicode.IsNumber(c) && !strings.ContainsRune(" _-", c) {
			return false
		}
	}
	return true
}
func (p *RoutePolicy) Normalize() error {
	if p.Default < 0 || len(p.Rules) > 32 {
		return fmt.Errorf("select a default outbound and at most 32 routing rules")
	}
	if p.Rules == nil {
		p.Rules = []RouteStep{}
	}
	for i := range p.Rules {
		step := &p.Rules[i]
		if step.Outbound < 0 || step.Match.Normalize() != nil || len(step.Match.Domains)+len(step.Match.DomainSuffixes)+len(step.Match.Presets) == 0 {
			return fmt.Errorf("select an outbound and at least one valid destination in rule %d", i+1)
		}
	}
	return nil
}

func (c Configuration) UsesPreset(name string) bool {
	for _, p := range c.Routes {
		for _, step := range p.Rules {
			if slices.Contains(step.Match.Presets, name) {
				return true
			}
		}
	}
	return false
}
func (c Configuration) Instance(id int64) *Instance {
	for i := range c.Outbounds {
		if c.Outbounds[i].ID == id {
			return &c.Outbounds[i]
		}
	}
	return nil
}
