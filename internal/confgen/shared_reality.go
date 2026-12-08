package confgen

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/revfanc/boxpanel/internal/reality"
)

// SharedRealityPorts returns the public listeners that need SNI dispatch.
// A singleton keeps its original VLESS listener and its exact configuration.
func (s Snapshot) SharedRealityPorts() map[int]bool {
	seen, shared := map[int]bool{}, map[int]bool{}
	for _, in := range s.Inbounds {
		if in.ServerID != s.ServerID || !in.Enabled || in.Protocol != "vless_reality" {
			continue
		}
		if seen[in.Port] {
			shared[in.Port] = true
		}
		seen[in.Port] = true
	}
	return shared
}

func wireSharedReality(cfg *config, opts Options, shared, ports map[int]bool, tags map[string]bool) error {
	// Keep all generated rules ahead of ordinary sniffing, egress policy and
	// metering. Only a specific front listener can route to its own backends.
	names := map[int]map[string]bool{}
	var fronts []inboundConfig
	for i := range cfg.Inbounds {
		in := &cfg.Inbounds[i]
		public := in.ListenPort
		if !shared[public] {
			continue
		}
		front := "reality-shared:" + strconv.Itoa(public)
		sni := strings.ToLower(in.TLS.ServerName)
		if !reality.ValidServerName(sni) || names[public][sni] {
			return fmt.Errorf("shared Reality port %d requires distinct DNS server names", public)
		}
		if names[public] == nil {
			if tags[front] {
				return fmt.Errorf("reserved shared Reality listener tag on port %d", public)
			}
			names[public] = map[string]bool{}
			fronts = append(fronts, inboundConfig{Type: "direct", Tag: front, Listen: "::", ListenPort: public, Network: "tcp"})
			cfg.Route.Rules = append(cfg.Route.Rules, routeRule{Inbound: []string{front}, Action: "sniff", Sniffer: []string{"tls"}})
		}
		names[public][sni] = true
		backend := opts.RealityPorts[in.Tag]
		if !validPort(backend) || ports[backend] || backend == opts.ClashAPIPort {
			return fmt.Errorf("shared Reality port %d needs an available loopback port for each inbound", public)
		}
		ports[backend] = true
		in.Listen, in.ListenPort = "127.0.0.1", backend
		cfg.Route.Rules = append(cfg.Route.Rules, routeRule{Inbound: []string{front}, Protocol: "tls", Domain: []string{sni}, Action: "route", Outbound: "direct", OverrideAddress: "127.0.0.1", OverridePort: backend})
	}
	for _, front := range fronts {
		cfg.Route.Rules = append(cfg.Route.Rules, routeRule{Inbound: []string{front.Tag}, Action: "reject"})
	}
	cfg.Inbounds = append(cfg.Inbounds, fronts...)
	return nil
}
