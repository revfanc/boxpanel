package e2e_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/revfanc/boxpanel/internal/subscription"
)

func TestBypassCNForwardsUnlistedDomain(t *testing.T) {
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
	data.Rules.Preset = "bypass_cn"
	data.Rules.DNS.FakeIP = true
	raw, err := subscription.Render(data.Snapshot, subscription.Singbox)
	if err != nil {
		t.Fatal(err)
	}
	const domain = "unlisted.example.test"
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, targetBody)
	}))
	t.Cleanup(target.Close)
	port := target.Listener.Addr().(*net.TCPAddr).Port
	f.server["dns"] = hostsDNS(object{domain: "127.0.0.1"})
	entry := startCore(t, binary, "entry", f.server, f.releaseServerPorts, f.secrets)
	entry.waitTCP(t, f.realityAddress)

	client := decode(t, raw)
	route := client["route"].(object)
	delete(route, "auto_detect_interface")
	route["rule_set"] = []object{
		{"type": "inline", "tag": "geosite-cn", "rules": []object{{"domain_suffix": "cn"}}},
		{"type": "inline", "tag": "geoip-cn", "rules": []object{{"ip_cidr": "192.0.2.0/24"}}},
	}
	// Only the entry knows the real address. A client-side resolve cannot reach the target.
	servers := client["dns"].(object)["servers"].([]any)
	for i, rawServer := range servers {
		server := rawServer.(object)
		if server["type"] != "fakeip" {
			servers[i] = object{"type": "hosts", "tag": server["tag"]}
		}
	}
	mixed := reserveTCP(t)
	dnsPort, dnsUDP := reserveDualPort(t)
	client["inbounds"] = []object{
		{"type": "mixed", "listen": "127.0.0.1", "listen_port": mixed.port()},
		{"type": "direct", "listen": "127.0.0.1", "listen_port": dnsPort.port(), "network": "udp", "override_port": 53},
	}
	core := startCore(t, binary, "client", client, func() { mixed.release(); _ = dnsUDP.Close() }, f.secrets)
	core.waitTCP(t, mixed.address())
	core.waitUDP(t, dnsPort.address())
	ip := lookupClientIPv4(t, dnsPort.address(), domain)
	if !netip.MustParsePrefix("198.18.0.0/15").Contains(ip) {
		t.Fatalf("expected a FakeIP for %s, got %s", domain, ip)
	}
	for _, host := range []string{domain, ip.String()} {
		status, body, err := proxyGET(mixed.address(), fmt.Sprintf("http://%s:%d/", host, port))
		if err != nil || status != http.StatusOK || body != targetBody {
			t.Fatalf("request via %s to port %d failed: status=%d err=%v", host, port, status, err)
		}
	}
}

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
	if got := lookupClientIPv4(t, dnsPort.address(), domain); got.String() != ip {
		t.Fatalf("expected real DNS answer %s, got %s", ip, got)
	}
	checkExitDatagram(t, appPort.address(), echo)
}

func lookupClientIPv4(t *testing.T, dnsAddress, domain string) netip.Addr {
	t.Helper()
	resolver := net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, dnsAddress)
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ips, err := resolver.LookupNetIP(ctx, "ip4", domain+".")
	if err != nil || len(ips) != 1 {
		t.Fatalf("expected one A record for %s, got %v: %v", domain, ips, err)
	}
	return ips[0].Unmap()
}
