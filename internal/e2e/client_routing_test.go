package e2e_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/revfanc/boxpanel/internal/subscription"
)

// A TUN receives an IP packet after the application resolves a name. Simulate
// that input with a local UDP listener so this also runs without TUN privileges.
func TestSubscriptionRoutesResolvedIP(t *testing.T) {
	if testing.Short() {
		t.Skip("loopback integration test disabled by -short")
	}
	binary := singboxBinary(t)
	f := newFixture(t, handshakeServer(t))
	store := subscription.Store{DB: f.reader}
	data, err := store.Load(t.Context(), 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	data.Rules.Preset = "gfw_only"
	raw, err := subscription.Render(data.Snapshot, subscription.Singbox)
	if err != nil {
		t.Fatal(err)
	}
	client := decode(t, raw)
	const domain = "voice.example.test"
	const ip = "203.0.113.25"
	// Supply the domain list and DNS answer offline. Keep the generated DNS
	// rules, reverse mapping, selector and destination rules under test.
	client["route"].(object)["rule_set"] = []object{{"type": "inline", "tag": "geosite-gfw", "rules": []object{{"domain": domain}}}}
	client["dns"].(object)["servers"] = []object{
		{"type": "hosts", "tag": "dns-remote", "predefined": object{domain: ip}},
		{"type": "hosts", "tag": "dns-local"},
	}
	route := client["route"].(object)
	delete(route, "auto_detect_interface")
	// Prevent a missed proxy rule from reaching the WAN through the default.
	route["rules"] = append(route["rules"].([]any), object{"ip_cidr": ip + "/32", "action": "reject"})
	target, echo := reserveDualPort(t)
	serverRoute := f.server["route"].(object)
	serverRoute["rules"] = append([]any{object{"ip_cidr": ip + "/32", "port": target.port(), "action": "route",
		"outbound": "direct", "override_address": "127.0.0.1"}}, serverRoute["rules"].([]any)...)
	server := startCore(t, binary, "entry", f.server, f.releaseServerPorts, f.secrets)
	server.waitTCP(t, f.realityAddress)

	dnsPort, dnsUDP := reserveDualPort(t)
	appPort, appUDP := reserveDualPort(t)
	client["inbounds"] = []object{
		{"type": "direct", "tag": "dns-query", "listen": "127.0.0.1", "listen_port": dnsPort.port(), "network": "udp", "override_port": 53},
		{"type": "direct", "tag": "ip-packet", "listen": "127.0.0.1", "listen_port": appPort.port(), "network": "udp", "override_address": ip, "override_port": target.port()},
	}
	core := startCore(t, binary, "client", client, func() { _ = dnsUDP.Close(); _ = appUDP.Close() }, f.secrets)
	core.waitUDP(t, dnsPort.address())
	resolver := net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, dnsPort.address())
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ips, err := resolver.LookupIP(ctx, "ip4", domain+".")
	if err != nil || len(ips) != 1 || ips[0].String() != ip {
		t.Fatalf("expected a real DNS answer, got %v: %v", ips, err)
	}
	checkExitDatagram(t, appPort.address(), echo)
}
