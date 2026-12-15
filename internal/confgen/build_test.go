package confgen

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/revfanc/boxpanel/internal/exitlink"
	"github.com/revfanc/boxpanel/internal/reality"
)

var update = flag.Bool("update", false, "update configuration golden files")

func jsonOptions(t *testing.T, options any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(options)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func fixture(t *testing.T) (Snapshot, Options) {
	t.Helper()
	// Public, deterministic TEST credentials, never use in a real deployment.
	raw := bytes.Repeat([]byte{0x11}, 32)
	raw[0], raw[31] = 0x10, 0x51
	private := base64.RawURLEncoding.EncodeToString(raw)
	public, err := reality.PublicKey(private)
	if err != nil {
		t.Fatal(err)
	}
	r := RealityOptions{ServerName: "www.example.com", HandshakeServer: "www.example.com", HandshakePort: 443,
		PrivateKey: private, PublicKey: public, ShortIDs: []string{"0123456789abcdef", "12345678"}, Fingerprint: "chrome"}
	h := Hysteria2Options{SNI: "www.bing.com", CertMode: "self_signed", PortHopping: PortHopping{Start: 20000, End: 30000}}
	snapshot := Snapshot{
		BlockBittorrent: true,
		Inbounds: []Inbound{
			{ID: 2, Tag: "hy2-8443", Protocol: "hysteria2", Port: 8443, Enabled: true, Options: jsonOptions(t, h)},
			{ID: 1, Tag: "vless-reality-443", Protocol: "vless_reality", Port: 443, Enabled: true, Options: jsonOptions(t, r)},
			{ID: 3, Tag: "disabled", Protocol: "future", Port: 0, Enabled: false, Options: json.RawMessage(`null`)},
		},
		Users: []User{
			{ID: 2, Name: "bob", UUID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", Password: "test-only-bob-password", Enabled: true},
			{ID: 1, Name: "alice", UUID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", Password: "test-only-alice-password", Enabled: true},
		},
	}
	opts := Options{UserRoutingMarks: true, Now: time.Unix(1804766400, 0), ClashAPIPort: 19090, ClashAPISecret: "test-only-clash-secret",
		Hysteria2TLS: map[int64]CertificateFiles{2: {CertificatePath: "/etc/boxpanel/certs/hy2.crt", KeyPath: "/etc/boxpanel/certs/hy2.key"}}}
	return snapshot, opts
}

func TestServerGolden(t *testing.T) {
	type goldenCase struct {
		name   string
		change func(*Snapshot, *Options)
	}
	cases := []goldenCase{
		{"inbound_access", func(s *Snapshot, o *Options) {
			s.InboundGrants = map[int64][]int64{s.Users[0].ID: {1}, s.Users[1].ID: {2}}
			o.RouteMeters = map[MeterKey]int64{}
			for i, k := range MeterKeys(*s, *o) {
				o.RouteMeters[k] = int64(i + 1)
			}
			if len(o.RouteMeters) != 2 {
				t.Fatal("expected one meter per authorized combination")
			}
		}},
		{"shared_reality", func(s *Snapshot, opts *Options) {
			a := s.Inbounds[1]
			b := a
			b.ID, b.Tag = 4, "second-reality"
			var r RealityOptions
			if err := json.Unmarshal(b.Options, &r); err != nil {
				t.Fatal(err)
			}
			r.ServerName, r.HandshakeServer = "another.example.org", "another.example.org"
			b.Options = jsonOptions(t, r)
			s.Inbounds = []Inbound{a, b}
			opts.RealityPorts = map[string]int{a.Tag: 39100, b.Tag: 39101}
		}},
		{"vless_metered", func(s *Snapshot, o *Options) {
			s.Inbounds = s.Inbounds[1:2]
			o.RouteMeters = map[MeterKey]int64{}
			for _, key := range MeterKeys(*s, *o) {
				o.RouteMeters[key] = key.UserID
			}
		}},
		{"vless", func(s *Snapshot, _ *Options) { s.Inbounds = s.Inbounds[1:2] }},
		{"hysteria2", func(s *Snapshot, _ *Options) { s.Inbounds = s.Inbounds[:1] }},
		{"dual", func(_ *Snapshot, _ *Options) {}},
		{"no_users", func(s *Snapshot, _ *Options) { s.Users = nil }},
		{"filtered_users", func(s *Snapshot, o *Options) {
			s.Users[0].TrafficLimit, s.Users[0].TrafficUp, s.Users[0].TrafficDown = 100, 40, 59
			s.Users[0].ExpireAt = o.Now.Unix() + 1
			s.Users[1].TrafficUp, s.Users[1].TrafficDown = math.MaxInt64, math.MaxInt64 // unlimited
			s.Users = append(s.Users,
				User{ID: 3, Name: "disabled", Enabled: false},
				User{ID: 4, Name: "at_limit", Enabled: true, TrafficLimit: 100, TrafficUp: 40, TrafficDown: 60},
				User{ID: 5, Name: "over_limit", Enabled: true, TrafficLimit: 100, TrafficUp: 101},
				User{ID: 6, Name: "overflow", Enabled: true, TrafficLimit: math.MaxInt64, TrafficUp: math.MaxInt64 - 1, TrafficDown: 10},
				User{ID: 7, Name: "at_expiry", Enabled: true, ExpireAt: o.Now.Unix()},
				User{ID: 8, Name: "expired", Enabled: true, ExpireAt: o.Now.Unix() - 1},
			)
		}},
		{"unavailable_targets", func(s *Snapshot, o *Options) {
			s.Exit.Targets = []exitlink.Instance{{Revision: exitlink.Revision{Target: "s:5", Version: 3}, Kind: "server", Unavailable: true},
				{Revision: exitlink.Revision{Target: "p:5", Version: 9}, Kind: "https", External: &exitlink.ProxyEndpoint{Type: "https", Host: "proxy.example.org", Port: 443}}}
			rules := []exitlink.RouteStep{{Match: exitlink.Rules{Domains: []string{"media.example.org"}}, Target: "p:5"}}
			s.Exit.Routes = map[int64]exitlink.RoutePolicy{1: {Default: "s:5", Rules: rules, Failure: exitlink.Block}, 2: {Default: "s:5", Rules: rules, Failure: exitlink.Fallback}}
			o.RouteMeters = map[MeterKey]int64{}
			for i, k := range MeterKeys(*s, *o) {
				if k.Target != "p:5" && !(k.InboundID == 2 && k.Target == "fallback/s:5") {
					t.Fatalf("unexpected unavailable target meter %+v", k)
				}
				o.RouteMeters[k] = int64(i + 1)
			}
			if len(o.RouteMeters) != 6 {
				t.Fatal("missing unaffected proxy or fallback meters")
			}
		}},
		{"bt_off", func(s *Snapshot, _ *Options) { s.BlockBittorrent = false }},
		{"hy2_options", func(s *Snapshot, _ *Options) {
			s.Inbounds = s.Inbounds[:1]
			s.Inbounds[0].Options = jsonOptions(t, Hysteria2Options{SNI: "www.bing.com", CertMode: "self_signed",
				UpMbps: 100, DownMbps: 200, ObfsPassword: "test-only-obfs-password", PortHopping: PortHopping{Enabled: true, Start: 20000, End: 30000}})
		}},
		{"no_inbounds", func(s *Snapshot, _ *Options) { s.Inbounds = nil }},
	}
	for _, name := range []string{"managed_route", "ordered_routes", "socks5_udp_ipv4", "external_socks5", "external_http", "external_https", "probe_down_direct", "probe_down_block", "udp_fallback_metered", "tcp_down_split", "route_meters", "live_exit_health"} {
		cases = append(cases, goldenCase{name, func(s *Snapshot, o *Options) {
			s.Inbounds, s.Users = s.Inbounds[1:2], s.Users[1:2]
			hop := exitlink.Instance{Revision: exitlink.Revision{Target: "s:32", Version: 1}, Kind: "server", Address: "198.51.100.2", Port: 20000, Password: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x6a}, 32))}
			s.Exit.Targets = []exitlink.Instance{hop}
			p := exitlink.RoutePolicy{Default: hop.Target}
			switch name {
			case "managed_route":
				s.Exit.Incoming = []exitlink.Inbound{{ID: 34, Source: "2001:db8::2", Port: 20001, Password: hop.Password}}
			case "ordered_routes":
				s.PresetRules = map[string]exitlink.DestinationRules{"ai": {Domains: []string{"ai.example.org"}, Prefixes: []string{"203.0.113.5/32"}}}
				p = exitlink.RoutePolicy{Rules: []exitlink.RouteStep{{Match: exitlink.Rules{Domains: []string{"direct.example.org"}}, Target: exitlink.Direct}, {Match: exitlink.Rules{Presets: []string{"ai"}}, Target: hop.Target}}}
			default:
				kind := "socks5"
				if strings.HasPrefix(name, "external_") {
					kind = strings.TrimPrefix(name, "external_")
				}
				ext := exitlink.Instance{Revision: exitlink.Revision{Target: "p:71", Version: 3}, Kind: kind, External: &exitlink.ProxyEndpoint{Type: kind, Host: "proxy.example.org", Port: 8080, Username: "fixture", Password: "fixture-proxy-pass"}}
				if name == "socks5_udp_ipv4" {
					ext.External.UDPIPv4 = true
				}
				if name == "probe_down_direct" {
					p.Failure = "direct"
				}
				if name == "probe_down_direct" || name == "probe_down_block" {
					s.Probes = map[exitlink.Target]exitlink.Probe{ext.Target: {Target: ext.Target, Version: ext.Version, PolicyDown: true, UDP: exitlink.UDPSample{PolicyDown: true}}}
				}
				if name == "udp_fallback_metered" || name == "tcp_down_split" {
					p.Failure = exitlink.Fallback
					s.Probes = map[exitlink.Target]exitlink.Probe{ext.Target: {Target: ext.Target, Version: ext.Version, PolicyDown: name == "tcp_down_split", UDP: exitlink.UDPSample{CheckedAt: 100, PolicyDown: name == "udp_fallback_metered"}}}
					if name == "tcp_down_split" {
						p.Rules = []exitlink.RouteStep{{Match: exitlink.Rules{Domains: []string{"direct.example"}}, Target: exitlink.Direct}}
					}
				}
				s.Exit.Targets = []exitlink.Instance{ext}
				p.Default = ext.Target
			}
			s.Exit.Routes = map[int64]exitlink.RoutePolicy{1: p}
			if name == "live_exit_health" {
				o.ExitHealthDir = "/etc/boxpanel/exit-health"
				p.Failure = exitlink.Fallback
				s.Exit.Routes[1] = p
			}
			if name == "socks5_udp_ipv4" || name == "route_meters" || name == "udp_fallback_metered" || name == "live_exit_health" {
				o.RouteMeters = map[MeterKey]int64{}
				for i, k := range MeterKeys(*s, *o) {
					o.RouteMeters[k] = int64(i + 1)
				}
				if name == "udp_fallback_metered" && len(o.RouteMeters) != 2 {
					t.Fatal("expected separate UDP fallback and TCP exit meters")
				}
			}
		}})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, opts := fixture(t)
			tc.change(&snapshot, &opts)
			before, _ := json.Marshal(snapshot)
			actual, err := Build(snapshot, opts)
			if err != nil {
				t.Fatal(err)
			}
			after, _ := json.Marshal(snapshot)
			if !bytes.Equal(before, after) {
				t.Fatal("Build mutated input")
			}
			// A different query order must not change the serialized output.
			slices.Reverse(snapshot.Inbounds)
			slices.Reverse(snapshot.Users)
			again, err := Build(snapshot, opts)
			if err != nil || !bytes.Equal(actual, again) {
				t.Fatal("unstable output after reordering input")
			}
			compareGolden(t, tc.name, actual)
		})
	}
}

func compareGolden(t *testing.T, name string, actual []byte) {
	t.Helper()
	path := filepath.Join("testdata", name+".golden")
	if *update {
		if err := os.WriteFile(path, actual, 0644); err != nil {
			t.Fatal(err)
		}
	}
	golden, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err, "; regenerate with go test ./internal/confgen -update")
	}
	if !bytes.Equal(actual, golden) {
		t.Fatal("golden mismatch; review change before running go test ./internal/confgen -update")
	}
}

func TestServerIPProbeGolden(t *testing.T) {
	target := exitlink.Instance{Revision: exitlink.Revision{Target: "s:5", Version: 1}, Kind: "server", Address: "8.8.8.8", Port: 20005, Password: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x11}, 32))}
	raw, err := ProbeConfig(target)
	if err != nil {
		t.Fatal(err)
	}
	var formatted bytes.Buffer
	if err := json.Indent(&formatted, raw, "", "  "); err != nil {
		t.Fatal(err)
	}
	formatted.WriteByte('\n')
	compareGolden(t, "probe_managed", formatted.Bytes())
}

func TestFilteringAndServerFields(t *testing.T) {
	snapshot, opts := fixture(t)
	snapshot.Users[0].Enabled = false
	snapshot.Users[1].ExpireAt = opts.Now.Unix()
	output, err := Build(snapshot, opts)
	if err != nil {
		t.Fatal(err)
	}
	var cfg config
	if err := json.Unmarshal(output, &cfg); err != nil {
		t.Fatal(err)
	}
	for _, in := range cfg.Inbounds {
		if in.Users == nil || len(in.Users) != 0 {
			t.Fatal("all filtered users must produce users:[]")
		}
	}
	for _, forbidden := range []string{"public_key", "fingerprint", "port_hopping", "cert_mode", "test-only-bob-password", "test-only-alice-password"} {
		if bytes.Contains(output, []byte(forbidden)) {
			t.Fatalf("unexpected server field or credential: %s", forbidden)
		}
	}
	want := []routeRule{{Action: "sniff"}, {Protocol: "bittorrent", Action: "reject"}, {Action: "resolve", Server: "dns-local"}, {IPIsPrivate: true, Action: "reject"}}
	if !reflect.DeepEqual(cfg.Route.Rules, want) {
		t.Fatal("private destination guard or rule order changed")
	}
	if cfg.Inbounds[0].Type != "vless" || cfg.Inbounds[1].Type != "hysteria2" || !cfg.Inbounds[1].IgnoreClientBandwidth {
		t.Fatal("incorrect inbound order or unlimited bandwidth policy")
	}
	if cfg.Experimental.ClashAPI.ExternalController != "127.0.0.1:19090" {
		t.Fatal("Clash API must bind to loopback")
	}
}

func TestInvalidSnapshots(t *testing.T) {
	cases := []struct {
		name   string
		change func(*Snapshot, *Options)
	}{
		{"clock", func(_ *Snapshot, o *Options) { o.Now = time.Time{} }},
		{"controller_port", func(_ *Snapshot, o *Options) { o.ClashAPIPort = 65536 }},
		{"controller_secret", func(_ *Snapshot, o *Options) { o.ClashAPISecret = "" }},
		{"controller_collision", func(_ *Snapshot, o *Options) { o.ClashAPIPort = 443 }},
		{"cert_paths", func(_ *Snapshot, o *Options) { o.Hysteria2TLS = nil }},
		{"same_cert_path", func(_ *Snapshot, o *Options) { o.Hysteria2TLS[2] = CertificateFiles{"/tmp/same", "/tmp/same"} }},
		{"relative_cert_path", func(_ *Snapshot, o *Options) { o.Hysteria2TLS[2] = CertificateFiles{"cert.pem", "key.pem"} }},
		{"inbound_id", func(s *Snapshot, _ *Options) { s.Inbounds[0].ID = 0 }},
		{"duplicate_inbound_id", func(s *Snapshot, _ *Options) { s.Inbounds[0].ID = 1 }},
		{"duplicate_port", func(s *Snapshot, _ *Options) { s.Inbounds[0].Port = 443 }},
		{"duplicate_tag", func(s *Snapshot, _ *Options) { s.Inbounds[0].Tag = s.Inbounds[1].Tag }},
		{"port", func(s *Snapshot, _ *Options) { s.Inbounds[0].Port = 65536 }},
		{"protocol", func(s *Snapshot, _ *Options) { s.Inbounds[0].Protocol = "future" }},
		{"user_id", func(s *Snapshot, _ *Options) { s.Users[0].ID = 0 }},
		{"duplicate_user_id", func(s *Snapshot, _ *Options) { s.Users[0].ID = 1 }},
		{"duplicate_user_name", func(s *Snapshot, _ *Options) { s.Users[0].Name = "alice" }},
		{"user_name", func(s *Snapshot, _ *Options) { s.Users[0].Name = "bad name" }},
		{"uuid", func(s *Snapshot, _ *Options) { s.Users[0].UUID = "secret-invalid-uuid" }},
		{"duplicate_uuid", func(s *Snapshot, _ *Options) { s.Users[0].UUID = strings.ToUpper(s.Users[1].UUID) }},
		{"password", func(s *Snapshot, _ *Options) { s.Users[0].Password = "" }},
		{"duplicate_password", func(s *Snapshot, _ *Options) { s.Users[0].Password = s.Users[1].Password }},
		{"negative_limit", func(s *Snapshot, _ *Options) { s.Users[0].TrafficLimit = -1 }},
		{"negative_up", func(s *Snapshot, _ *Options) { s.Users[0].TrafficUp = -1 }},
		{"negative_down", func(s *Snapshot, _ *Options) { s.Users[0].TrafficDown = -1 }},
		{"negative_expiry", func(s *Snapshot, _ *Options) { s.Users[0].ExpireAt = -1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, o := fixture(t)
			tc.change(&s, &o)
			out, err := Build(s, o)
			if err == nil || out != nil {
				t.Fatal("accepted invalid snapshot")
			}
			if strings.Contains(err.Error(), "secret-invalid-uuid") || strings.Contains(err.Error(), "test-only") {
				t.Fatal("error leaked credentials")
			}
		})
	}
}

func TestInvalidProtocolOptions(t *testing.T) {
	cases := []struct {
		name  string
		index int
		field string
		value any
	}{
		{"reality_name", 1, "server_name", "https://example.com"},
		{"reality_handshake", 1, "handshake_server", ""},
		{"reality_port", 1, "handshake_port", 0},
		{"reality_private", 1, "private_key", "secret-private-key"},
		{"reality_public", 1, "public_key", "secret-public-key"},
		{"no_short_ids", 1, "short_ids", []string{}},
		{"short_id_hex", 1, "short_ids", []string{"secret-short-id"}},
		{"short_id_odd", 1, "short_ids", []string{"123456789"}},
		{"short_id_short", 1, "short_ids", []string{"123456"}},
		{"short_id_long", 1, "short_ids", []string{"0123456789abcdef00"}},
		{"sni", 0, "sni", "fe80::1%en0"},
		{"acme", 0, "cert_mode", "acme"},
		{"up_mbps", 0, "up_mbps", -1},
		{"down_mbps", 0, "down_mbps", -1},
		{"port_hopping", 0, "port_hopping", PortHopping{Enabled: true, Start: 30000, End: 20000}},
		{"unknown_field", 0, "secret-unknown-field", "secret-value"},
		{"wrong_type", 0, "up_mbps", "secret-wrong-type"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, o := fixture(t)
			var fields map[string]any
			if err := json.Unmarshal(s.Inbounds[tc.index].Options, &fields); err != nil {
				t.Fatal(err)
			}
			fields[tc.field] = tc.value
			s.Inbounds[tc.index].Options = jsonOptions(t, fields)
			out, err := Build(s, o)
			if err == nil || out != nil {
				t.Fatal("accepted invalid protocol option")
			}
			if strings.Contains(err.Error(), "secret-") {
				t.Fatal("error leaked option contents")
			}
		})
	}
	for _, raw := range []string{"", "null", "[]", "{", `{} {}`, `{"private_key":"secret",}`} {
		s, o := fixture(t)
		s.Inbounds[1].Options = json.RawMessage(raw)
		if _, err := Build(s, o); err == nil {
			t.Fatal("accepted invalid JSON options")
		}
	}
}

func TestPerUserRoutingPreservesSecurityOrder(t *testing.T) {
	snapshot, opts := fixture(t)
	raw, err := Build(snapshot, opts)
	if err != nil {
		t.Fatal(err)
	}
	var cfg config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Route.Rules) < 4 {
		t.Fatal("missing security rules")
	}
	if cfg.Route.Rules[0].Action != "sniff" || cfg.Route.Rules[1].Protocol != "bittorrent" || cfg.Route.Rules[1].Action != "reject" || cfg.Route.Rules[2].Action != "resolve" || !cfg.Route.Rules[3].IPIsPrivate || cfg.Route.Rules[3].Action != "reject" {
		t.Fatal("security order changed")
	}
	eligible, err := eligibleUsers(snapshot.Users, opts.Now.Unix())
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Outbounds) != len(eligible)+1 || len(cfg.Route.Rules) != len(eligible)+4 {
		t.Fatal("unexpected accounting routes")
	}
	for i, u := range eligible {
		rule, out := cfg.Route.Rules[i+4], cfg.Outbounds[i+1]
		if len(rule.AuthUser) != 1 || rule.AuthUser[0] != u.Name || rule.Action != "route" || rule.Outbound != UserOutboundTag(u.ID) || out.Type != "direct" || out.Tag != rule.Outbound {
			t.Fatal("incorrect user attribution")
		}
	}
}

// Byte equality is the Apply shortcut's contract, including route/outbound order
// and map-backed certificate options. No wall clock or random data enters Build.
func TestBuildDeterministicBytes(t *testing.T) {
	s, opts := fixture(t)
	extra := s.Inbounds[0]
	extra.ID, extra.Tag, extra.Port = 4, "hy2-extra", 9443
	s.Inbounds = append(s.Inbounds, extra)
	opts.Hysteria2TLS[4] = CertificateFiles{CertificatePath: "/etc/boxpanel/certs/extra.crt", KeyPath: "/etc/boxpanel/certs/extra.key"}
	expected, err := Build(s, opts)
	if err != nil {
		t.Fatal(err)
	}
	before, err := json.Marshal(struct {
		Snapshot Snapshot
		Options  Options
	}{s, opts})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 32; i++ {
		actual, err := Build(s, opts)
		if err != nil || !bytes.Equal(expected, actual) {
			t.Fatal("same snapshot generated different bytes", err)
		}
	}
	after, err := json.Marshal(struct {
		Snapshot Snapshot
		Options  Options
	}{s, opts})
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("Build mutated inputs", err)
	}
	for i := 0; i < 16; i++ {
		slices.Reverse(s.Users)
		slices.Reverse(s.Inbounds)
		// Rebuild maps in alternate insertion order and reserialize options from maps.
		certs := map[int64]CertificateFiles{}
		ids := []int64{2, 4}
		if i%2 == 0 {
			slices.Reverse(ids)
		}
		for _, id := range ids {
			certs[id] = opts.Hysteria2TLS[id]
		}
		opts.Hysteria2TLS = certs
		for n := range s.Inbounds {
			if !s.Inbounds[n].Enabled {
				continue
			}
			var fields map[string]any
			if err := json.Unmarshal(s.Inbounds[n].Options, &fields); err != nil {
				t.Fatal(err)
			}
			s.Inbounds[n].Options = jsonOptions(t, fields)
		}
		actual, err := Build(s, opts)
		if err != nil || !bytes.Equal(expected, actual) {
			t.Fatal("input order/map serialization changed generated bytes", err)
		}
	}
}

func TestUserRoutingMarksBoundsAndPlatformOption(t *testing.T) {
	s, opts := fixture(t)
	data, err := Build(s, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(`"routing_mark": 3070230529`)) {
		t.Fatal("missing stable numeric Linux mark")
	}
	opts.UserRoutingMarks = false
	data, err = Build(s, opts)
	if err != nil || bytes.Contains(data, []byte(`routing_mark`)) {
		t.Fatal("non-Linux emitted routing mark", err)
	}
	opts.UserRoutingMarks = true
	s.Users[0].ID = 0x1000000
	if _, err := Build(s, opts); err == nil {
		t.Fatal("user mark overflow accepted")
	}
}

func TestBuildFiltersByServer(t *testing.T) {
	s, opts := fixture(t)
	s.ServerID = 7
	s.Inbounds[0].ServerID = 8
	s.Inbounds[1].ServerID = 7
	got, err := Build(s, opts)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/vless.golden")
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal("other server affected generated config", err)
	}
}
