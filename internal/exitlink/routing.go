package exitlink

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const MaxProxies = 64
const (
	ExitTargetProtocol = 8
	UDPProbeProtocol   = 9
)

type Target string

const Direct Target = "direct"

func ServerTarget(id int64) Target { return Target("s:" + strconv.FormatInt(id, 10)) }
func ProxyTarget(id int64) Target  { return Target("p:" + strconv.FormatInt(id, 10)) }
func (t Target) ID() int64 {
	if len(t) < 3 || (t[:2] != "s:" && t[:2] != "p:") {
		return 0
	}
	n, err := strconv.ParseInt(string(t[2:]), 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != string(t[2:]) {
		return 0
	}
	return n
}

// A missing policy default normalizes to direct. An explicitly supplied target
// must name a destination, including when decoded from a node's desired state.
func (t *Target) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return fmt.Errorf("decode exit target: %w", err)
	}
	target := Target(value)
	if target != Direct && !target.Remote() {
		return fmt.Errorf("invalid exit target")
	}
	*t = target
	return nil
}

func (t Target) Remote() bool { return t.ID() > 0 }
func (t Target) Server() bool { return t.Remote() && t[0] == 's' }

type RoutePolicy struct {
	Default Target      `json:"default"`
	Failure string      `json:"failure"`
	Rules   []RouteStep `json:"rules"`
}
type RouteStep struct {
	Match  Rules  `json:"match"`
	Target Target `json:"target"`
}

func ValidProxyName(name string) bool {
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
	if p.Default == "" {
		p.Default = Direct
	}
	if p.Failure == "" {
		p.Failure = Block
	}
	if (p.Failure != Block && p.Failure != Fallback) || (p.Default != Direct && !p.Default.Remote()) || len(p.Rules) > 32 {
		return fmt.Errorf("select a default exit target and at most 32 routing rules")
	}
	if p.Rules == nil {
		p.Rules = []RouteStep{}
	}
	for i := range p.Rules {
		step := &p.Rules[i]
		if (step.Target != Direct && !step.Target.Remote()) || step.Match.Normalize() != nil || len(step.Match.Domains)+len(step.Match.DomainSuffixes)+len(step.Match.Presets) == 0 {
			return fmt.Errorf("select an exit target and at least one valid destination in rule %d", i+1)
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
func (c Configuration) Instance(id Target) *Instance {
	for i := range c.Targets {
		if c.Targets[i].Target == id {
			return &c.Targets[i]
		}
	}
	return nil
}
