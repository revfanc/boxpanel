package confgen

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/revfanc/boxpanel/internal/exitlink"
	"github.com/revfanc/boxpanel/internal/reality"
)

// proxyFixture builds one VLESS inbound with one user so the test runs on any
// host platform (no certificate paths are required).
func proxyFixture(t *testing.T) (Snapshot, Options) {
	t.Helper()
	raw := bytes.Repeat([]byte{0x11}, 32)
	raw[0], raw[31] = 0x10, 0x51
	private := base64.RawURLEncoding.EncodeToString(raw)
	public, err := reality.PublicKey(private)
	if err != nil {
		t.Fatal(err)
	}
	options := RealityOptions{ServerName: "www.example.com", HandshakeServer: "www.example.com", HandshakePort: 443,
		PrivateKey: private, PublicKey: public, ShortIDs: []string{"0123456789abcdef"}, Fingerprint: "chrome"}
	snapshot := Snapshot{
		Inbounds: []Inbound{{ID: 1, Tag: "vless-reality-443", Protocol: "vless_reality", Port: 443, Enabled: true, Options: jsonOptions(t, options)}},
		Users:    []User{{ID: 1, Name: "alice", UUID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", Enabled: true}},
	}
	opts := Options{Now: time.Unix(1804766400, 0), ClashAPIPort: 19090, ClashAPISecret: "test-only-clash-secret"}
	return snapshot, opts
}

func proxyExit(kind string) exitlink.Instance {
	return exitlink.Instance{
		Revision: exitlink.Revision{Target: "p:71", Version: 3},
		Kind:     kind,
		External: &exitlink.ProxyEndpoint{Type: kind, Host: "proxy.example.org", Port: 8080},
	}
}

func managedExit() exitlink.Instance {
	return exitlink.Instance{
		Revision: exitlink.Revision{Target: "s:32", Version: 1},
		Kind:     "server",
		Address:  "198.51.100.2",
		Port:     20000,
		Password: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x6a}, 32)),
	}
}

func buildWithExit(t *testing.T, target exitlink.Instance, metered bool) []routeRule {
	t.Helper()
	snapshot, opts := proxyFixture(t)
	snapshot.Exit.Targets = []exitlink.Instance{target}
	snapshot.Exit.Routes = map[int64]exitlink.RoutePolicy{1: {Default: target.Target}}
	if metered {
		opts.RouteMeters = map[MeterKey]int64{}
		for _, key := range MeterKeys(snapshot, opts) {
			opts.RouteMeters[key] = key.UserID
		}
	}
	output, err := Build(snapshot, opts)
	if err != nil {
		t.Fatal(err)
	}
	var cfg config
	if err := json.Unmarshal(output, &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg.Route.Rules
}

func networkUDP() routeRule { return routeRule{Network: []string{"udp"}} }

// routeAndGuard returns the route rule for the exit and the rule emitted right
// before it.
func routeAndGuard(t *testing.T, rules []routeRule) (route, guard routeRule) {
	t.Helper()
	for i, rule := range rules {
		if rule.Action != "route" || rule.Outbound == "" {
			continue
		}
		if i == 0 {
			t.Fatal("route rule without preceding guard")
		}
		return rule, rules[i-1]
	}
	t.Fatal("no exit route rule generated")
	return routeRule{}, routeRule{}
}

func TestTCPOnlyExitRejectsUDP(t *testing.T) {
	for _, metered := range []bool{false, true} {
		for _, kind := range []string{"http", "https"} {
			name := kind
			if metered {
				name += "_metered"
			}
			t.Run(name, func(t *testing.T) {
				route, guard := routeAndGuard(t, buildWithExit(t, proxyExit(kind), metered))
				// Meters route per user, so the UDP guard covers every user of
				// the same destination and carries no auth_user item.
				want := slices.DeleteFunc(slices.Clone(route.Rules), func(rule routeRule) bool {
					return metered && len(rule.AuthUser) > 0
				})
				want = append(want, networkUDP())
				if !reflect.DeepEqual(guard, routeRule{Type: "logical", Mode: "and", Action: "reject", Rules: want}) {
					t.Fatalf("unexpected UDP guard: %+v", guard)
				}
			})
		}
	}
}

func TestUDPCapableExitKeepsRoutingUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name    string
		target  exitlink.Instance
		metered bool
	}{
		{name: "socks5", target: proxyExit("socks5")},
		{name: "socks5_metered", target: proxyExit("socks5"), metered: true},
		{name: "managed", target: managedExit()},
		{name: "managed_metered", target: managedExit(), metered: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, rule := range buildWithExit(t, tc.target, tc.metered) {
				if len(rule.Network) > 0 {
					t.Fatalf("UDP-capable outbound must not reject UDP: %+v", rule)
				}
			}
		})
	}
}

func TestUDPIPv4ScopedToSelectedProxy(t *testing.T) {
	for _, metered := range []bool{false, true} {
		s, opts := proxyFixture(t)
		v4, normal := proxyExit("socks5"), proxyExit("socks5")
		v4.External.UDPIPv4 = true
		normal.Target = "p:72"
		s.Exit.Targets = []exitlink.Instance{v4, normal}
		s.Exit.Routes = map[int64]exitlink.RoutePolicy{1: {Default: normal.Target, Rules: []exitlink.RouteStep{{Match: exitlink.Rules{Domains: []string{"udp.example.org"}}, Target: v4.Target}}}}
		if metered {
			opts.RouteMeters = map[MeterKey]int64{}
			for i, key := range MeterKeys(s, opts) {
				opts.RouteMeters[key] = int64(i + 1)
			}
		}
		raw, err := Build(s, opts)
		if err != nil {
			t.Fatal(err)
		}
		var cfg config
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatal(err)
		}
		count := 0
		for i, r := range cfg.Route.Rules {
			if r.Strategy != "ipv4_only" {
				continue
			}
			count++
			guard := cfg.Route.Rules[i+1]
			if r.Action != "resolve" || r.Server != "dns-local" || !slices.Equal(r.Rules[1].Domain, []string{"udp.example.org"}) || !reflect.DeepEqual(r.Rules[len(r.Rules)-1], networkUDP()) ||
				guard.Action != "reject" || !guard.Rules[len(guard.Rules)-1].IPIsPrivate || !reflect.DeepEqual(guard.Rules[:len(guard.Rules)-1], r.Rules) || cfg.Route.Rules[i+2].Action != "route" {
				t.Fatalf("incorrect UDP resolution scope or guard: %+v", r)
			}
		}
		if count != 1 {
			t.Fatalf("expected one IPv4 resolution, got %d", count)
		}
	}
}
