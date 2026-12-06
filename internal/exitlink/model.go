// Package exitlink defines exit targets and the private dial configuration shared between
// the main panel, its agents and the sing-box configuration generator.
package exitlink

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	Method        = "2022-blake3-aes-256-gcm"
	InboundPrefix = "bp.exit-in."
	ForwardTag    = "bp-exit-forward"
	probeTag      = "bp-exit-probe"
	PortFirst     = 20000
	PortLast      = 29999

	Block        = "block"
	Fallback     = "direct"
	ProbeEvery   = 30 * time.Second
	ProbeExpires = 2 * time.Minute
)

const (
	AIPreset        = "ai"
	StreamingPreset = "streaming"
)

type Rules struct {
	Presets        []string `json:"presets"`
	Domains        []string `json:"domains"`
	DomainSuffixes []string `json:"domain_suffixes"`
}

func (p *Rules) Normalize() error {
	p.Presets = sortedUnique(p.Presets)
	for _, name := range p.Presets {
		if name != AIPreset && name != StreamingPreset {
			return errors.New("choose AI or streaming presets")
		}
	}
	for _, list := range []*[]string{&p.Domains, &p.DomainSuffixes} {
		if len(*list) > 128 {
			return errors.New("use at most 128 domains per list")
		}
		normalized := make([]string, 0, len(*list))
		for _, raw := range *list {
			value := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
			if !validDomain(value) {
				return errors.New("use DNS names without wildcards, ports or URLs")
			}
			normalized = append(normalized, value)
		}
		*list = sortedUnique(normalized)
	}
	return nil
}

func validDomain(name string) bool {
	if len(name) > 253 || !strings.ContainsRune(name, '.') {
		return false
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func sortedUnique(values []string) []string {
	out := append([]string{}, values...)
	slices.Sort(out)
	return slices.Compact(out)
}

type Revision struct {
	Target  Target `json:"target"`
	Version int64  `json:"revision"`
}

func (r Revision) ProbeTag() string {
	return probeTag + "-" + string(r.Target) + "-" + strconv.FormatInt(r.Version, 10)
}

type Inbound struct {
	ID       int64  `json:"id"`
	Source   string `json:"source"`
	Port     int    `json:"port"`
	Password string `json:"password"`
}

// Proxy is the controller's saved external proxy.
type Proxy struct {
	ID       int64
	Name     string
	External ProxyEndpoint
}

type Instance struct {
	Revision
	Kind        string         `json:"kind"`
	External    *ProxyEndpoint `json:"proxy,omitempty"`
	Address     string         `json:"address,omitempty"`
	Port        int            `json:"port,omitempty"`
	Password    string         `json:"password,omitempty"`
	Unavailable bool           `json:"unavailable,omitempty"`
}
type Configuration struct {
	Targets  []Instance            `json:"targets,omitempty"`
	Routes   map[int64]RoutePolicy `json:"routes,omitempty"`
	Incoming []Inbound             `json:"incoming,omitempty"`
}

func (c Configuration) Empty() bool { return len(c.Targets)+len(c.Routes)+len(c.Incoming) == 0 }
func (i Inbound) Validate() error {
	if i.ID <= 0 {
		return errors.New("invalid exit inbound identity")
	}
	return validateEndpoint(i.Source, i.Port, i.Password)
}

func (o Instance) Validate() error {
	if !o.Target.Remote() || o.Version <= 0 || (o.Kind == "server") != o.Target.Server() {
		return errors.New("invalid exit target revision or kind")
	}
	if o.Kind != "server" && o.Kind != "http" && o.Kind != "https" && o.Kind != "socks5" {
		return errors.New("invalid exit target kind")
	}
	if o.Unavailable {
		if o.Address != "" || o.External != nil || o.Port != 0 || o.Password != "" {
			return errors.New("unavailable target contains dial parameters")
		}
		return nil
	}
	if o.External != nil {
		if o.Kind != o.External.Type || o.Address != "" || o.Password != "" || o.Port != 0 {
			return errors.New("invalid external outbound")
		}
		if err := o.External.Validate(); err != nil {
			return err
		}
	} else if o.Kind != "server" {
		return errors.New("invalid managed outbound")
	} else if err := validateEndpoint(o.Address, o.Port, o.Password); err != nil {
		return err
	}
	return nil
}

// ForwardsUDP reports whether the generated outbound can carry UDP at all.
// HTTP and HTTPS proxies tunnel TCP only, so sing-box rejects every UDP flow
// routed there; managed links use Shadowsocks and SOCKS5 is left to the
// upstream to accept or refuse.
func (o Instance) ForwardsUDP() bool {
	return o.External == nil || o.External.Type == "socks5"
}

func validateEndpoint(address string, port int, password string) error {
	ip, err := netip.ParseAddr(address)
	if err != nil || !ip.IsValid() || ip.Zone() != "" || ip.Is4In6() || ip.IsUnspecified() || ip.IsMulticast() {
		return errors.New("invalid exit link IP address")
	}
	if port < 1 || port > 65535 {
		return errors.New("invalid exit link port")
	}
	value, err := base64.StdEncoding.Strict().DecodeString(password)
	if err != nil || len(value) != 32 || base64.StdEncoding.EncodeToString(value) != password {
		return errors.New("invalid exit link credential; recreate the link")
	}
	return nil
}

func NewPassword() (string, error) {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return "", fmt.Errorf("generate exit link key: %w", err)
	}
	return base64.StdEncoding.EncodeToString(key[:]), nil
}

type Probe struct {
	IPCheckedAt int64  `json:"ip_checked_at,omitempty"`
	Target      Target `json:"target"`
	Version     int64  `json:"revision"`
	ExitIP      string `json:"exit_ip,omitempty"`
	CheckedAt   int64  `json:"checked_at"`
	Failures    int    `json:"failures"`
	Available   *bool  `json:"available,omitempty"`
	PolicyDown  bool   `json:"policy_down,omitempty"`
}

func (p Probe) Revision() Revision { return Revision{p.Target, p.Version} }

func (p Probe) DownFor(revision Revision) bool {
	return p.Revision() == revision && p.PolicyDown
}

// WithResult waits for two failures before changing the policy. A successful
// probe recovers immediately.
func (p Probe) WithResult(revision Revision, now time.Time, success bool) Probe {
	if p.Revision() != revision {
		p = Probe{Target: revision.Target, Version: revision.Version}
	}
	p.CheckedAt = now.Unix()
	if success {
		p.Failures, p.Available = 0, new(true)
	} else {
		p.Failures = min(2, p.Failures+1)
		if p.Failures == 2 {
			p.Available = new(false)
		}
	}
	return p
}

type Totals struct {
	Up   int64 `json:"up"`
	Down int64 `json:"down"`
}

func (t Totals) Valid() bool { return t.Up >= 0 && t.Down >= 0 }
