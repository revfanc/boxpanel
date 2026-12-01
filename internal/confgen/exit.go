package confgen

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strconv"

	"github.com/revfanc/boxpanel/internal/exitlink"
	"github.com/revfanc/boxpanel/internal/fwmark"
)

func addExitInbounds(cfg *config, incoming []exitlink.Inbound, opts Options, tags map[string]bool, ports map[int]bool) ([]routeRule, error) {
	if len(incoming) == 0 {
		return nil, nil
	}
	incoming = slices.Clone(incoming)
	slices.SortFunc(incoming, func(a, b exitlink.Inbound) int { return compareID(a.ID, b.ID) })
	forwardRoutes := make([]routeRule, 0, len(incoming))
	for _, in := range incoming {
		if err := in.Validate(); err != nil {
			return nil, err
		}
		tag := exitlink.InboundPrefix + strconv.FormatInt(in.ID, 10)
		if tags[tag] || ports[in.Port] || in.Port == opts.ClashAPIPort {
			return nil, fmt.Errorf("exit inbound needs a unique tag and a port distinct from the Clash API and user inbounds")
		}
		tags[tag], ports[in.Port] = true, true
		cfg.Inbounds = append(cfg.Inbounds, inboundConfig{
			Type: "shadowsocks", Tag: tag, Listen: "::", ListenPort: in.Port,
			Method: exitlink.Method, Password: in.Password,
		})
		ip := netip.MustParseAddr(in.Source)
		cfg.Route.Rules = append(cfg.Route.Rules, routeRule{Type: "logical", Mode: "and", Action: "reject", Rules: []routeRule{
			{Inbound: []string{tag}}, {SourceIP: []string{netip.PrefixFrom(ip, ip.BitLen()).String()}, Invert: true},
		}})
		destination := exitlink.ForwardTag + "-" + strconv.FormatInt(in.ID, 10)
		forward := outboundConfig{Type: "direct", Tag: destination}
		if opts.UserRoutingMarks {
			forward.RoutingMark = fwmark.ForwardPort(in.Port)
		}
		cfg.Outbounds = append(cfg.Outbounds, forward)
		forwardRoutes = append(forwardRoutes, routeRule{Inbound: []string{tag}, Action: "route", Outbound: destination})
	}
	return forwardRoutes, nil
}

// detour ignores dial fields on the outer proxy. Put the socket mark on the
// managed hop that actually opens the connection.
func appendExitOutbound(cfg *config, exits exitlink.Configuration, exit exitlink.Instance, tag string, mark uint32) {
	out := exitOutbound(exit, tag, mark)
	if exit.Via != "" {
		via := exits.Instance(exit.Via)
		out.Detour = via.ProbeTag()
		if mark != 0 {
			out.Detour = tag + "-via-" + string(via.Target)
			cfg.Outbounds = append(cfg.Outbounds, exitOutbound(*via, out.Detour, mark))
		}
		out.RoutingMark = 0
		out.ConnectTimeout = ""
	}
	cfg.Outbounds = append(cfg.Outbounds, out)
}
func exitOutbound(exit exitlink.Instance, tag string, mark uint32) outboundConfig {
	if proxy := exit.External; proxy != nil {
		out := outboundConfig{Type: "http", Tag: tag, RoutingMark: mark, ConnectTimeout: "4s",
			Server: proxy.Host, ServerPort: proxy.Port, Username: proxy.Username, Password: proxy.Password}
		switch proxy.Type {
		case "socks5":
			out.Type, out.Version = "socks", "5"
		case "https":
			out.TLS = &tlsConfig{Enabled: true, ServerName: proxy.Host}
		}
		return out
	}
	return outboundConfig{
		Type: "shadowsocks", Tag: tag, RoutingMark: mark, Server: exit.Address,
		ServerPort: exit.Port, Method: exitlink.Method, Password: exit.Password, ConnectTimeout: "4s",
	}
}

// ProbeConfig produces an isolated dial-only config for sing-box tools fetch.
// It opens no listeners and never touches the running configuration.
func ProbeConfig(proxy *exitlink.ProxyEndpoint, managed exitlink.Instance) ([]byte, error) {
	if managed.Kind != "server" || managed.Unavailable {
		return nil, fmt.Errorf("invalid test hop")
	}
	if err := managed.Validate(); err != nil {
		return nil, err
	}
	cfg := config{}
	h := exitOutbound(managed, "test", 0)
	if proxy != nil {
		if err := proxy.Validate(); err != nil {
			return nil, err
		}
		h.Tag = "via"
		cfg.Outbounds = append(cfg.Outbounds, h)
		p := exitOutbound(exitlink.Instance{External: proxy}, "test", 0)
		p.Detour = "via"
		p.ConnectTimeout = ""
		cfg.Outbounds = append(cfg.Outbounds, p)
	} else {
		cfg.Outbounds = append(cfg.Outbounds, h)
	}
	return json.Marshal(map[string]any{"log": map[string]any{"disabled": true}, "outbounds": cfg.Outbounds})
}
