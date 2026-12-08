package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/revfanc/boxpanel/internal/agent"
	"github.com/revfanc/boxpanel/internal/auth"
	"github.com/revfanc/boxpanel/internal/confgen"
	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/reality"
	"github.com/revfanc/boxpanel/internal/sysinfo"
)

func TestSharedRealityCreateEditAndCollapse(t *testing.T) {
	f := newResources(t, false)
	create := func(name string, status int) inboundRecord {
		w := f.call(t, "POST", "inbounds", fmt.Sprintf(`{"protocol":"vless_reality","port":443,"options":{"server_name":%q}}`, name), status)
		if status == 409 {
			if !bytes.Contains(w.Body.Bytes(), []byte("shared_reality_sni_conflict")) {
				t.Fatal("missing SNI conflict hint")
			}
			return inboundRecord{}
		}
		return decodeResult[inboundRecord](t, w)
	}
	first := create("first.example", 201)
	f.busy[sysinfo.Socket{Proto: "tcp", Port: 443}] = true
	second := create("second.example", 201)
	if first.Tag != "vless-reality-443" || second.Tag != "vless-reality-443-2" || len(f.firewall.plan.Ports) != 1 || f.firewall.plan.Ports[0].Port != 443 {
		t.Fatal("invalid shared port, tags or firewall plan")
	}
	ports, err := db.GetSetting(t.Context(), f.conn, db.RealityLoopbackPorts)
	if err != nil || len(ports) != 2 || ports[first.Tag] == ports[second.Tag] {
		t.Fatal("invalid private listeners", err)
	}
	create("First.Example", 409)
	create("1.1.1.1", 409)
	f.call(t, "POST", "inbounds", `{"protocol":"hysteria2","port":443}`, 409)
	f.call(t, "PUT", "inbounds/2", `{"options":{"server_name":"FIRST.example"}}`, 409)
	f.unchanged(t, "PUT", "inbounds/1", `{"remark":"shared first"}`, 200)
	f.write(t, "POST", "inbounds/2/toggle", `{"enabled":false}`, 200)
	create("second.example", 409)
	f.write(t, "POST", "inbounds/2/toggle", `{"enabled":true}`, 200)
	f.write(t, "DELETE", "inbounds/2", "", 204)
	if ports, err = db.GetSetting(t.Context(), f.conn, db.RealityLoopbackPorts); err != nil || len(ports) != 0 || len(f.firewall.plan.Ports) != 1 {
		t.Fatal("failed to restore single public listener", err)
	}
	got := decodeResult[inboundRecord](t, f.call(t, "GET", "inbounds/1", "", 200))
	if !bytes.Equal(first.Options, got.Options) {
		t.Fatal("shared port changed existing client credentials")
	}
}

func TestRemoteSharedRealityRequiresCompatibleNode(t *testing.T) {
	f := newResources(t, false)
	_, err := f.conn.Exec("INSERT INTO servers(id,name,public_host,status,protocol) VALUES(2,'remote','example.com','online',?)", agent.SharedRealityProtocol-1)
	if err != nil {
		t.Fatal(err)
	}
	post := func(sni string, code int) {
		f.call(t, "POST", "inbounds", fmt.Sprintf(`{"server_id":2,"protocol":"vless_reality","port":443,"options":{"server_name":%q}}`, sni), code)
	}
	post("old.example", 201)
	post("new.example", 409)
	if _, err = f.conn.Exec("UPDATE servers SET protocol=? WHERE id=2", agent.SharedRealityProtocol); err != nil {
		t.Fatal(err)
	}
	post("new.example", 201)
	// Different servers own independent listeners, including the same SNI.
	f.call(t, "POST", "inbounds", `{"protocol":"vless_reality","port":443,"options":{"server_name":"old.example"}}`, 201)
	if _, err = f.conn.Exec("UPDATE inbounds SET options=json_set(options,'$.server_name','OLD.EXAMPLE') WHERE id=2"); err == nil {
		t.Fatal("database accepted duplicate SNI")
	}
	var count int
	if err := f.conn.QueryRow("SELECT count(*) FROM inbounds WHERE server_id=2 AND port=443").Scan(&count); err != nil || count != 2 {
		t.Fatal("remote records were lost", err)
	}
}

func TestAutomaticSharedRealityPortAndUnusedTarget(t *testing.T) {
	f := newResources(t, true)
	service, err := auth.New(f.conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	builtins := strings.Split(reality.CandidateDomains, ",")
	f.h = New(service, Options{DB: f.conn, Dev: true, Applier: f.apply, PanelPort: 2053, RealityProbe: func(_ context.Context, name string, port int) reality.Target {
		r := reality.Target{Server: name, OK: true, H2: true, TLS13: true, Locality: "prefix", LatencyMS: 1}
		switch name {
		case builtins[0]:
			r.LatencyMS = 20
		case builtins[1]:
			r.LatencyMS = 8
		case builtins[2]:
			r.Locality = ""
		default:
			if !strings.HasSuffix(name, ".example") {
				r.OK = false
			}
		}
		return r
	}, ListeningPorts: func(context.Context) (map[sysinfo.Socket]bool, error) { return f.busy, nil }})
	// All three fastest targets are occupied. Include an inactive one and an
	// assignment on a different port that the automatic selector must skip.
	for i, name := range []string{"A.example", "b.example", "c.example"} {
		f.call(t, "POST", "inbounds", fmt.Sprintf(`{"protocol":"vless_reality","port":%d,"enabled":%t,"options":{"server_name":%q}}`, 443+i, i != 1, name), 201)
	}
	f.busy[sysinfo.Socket{Proto: "tcp", Port: 443}] = true
	type suggestion struct {
		Port    int
		Options confgen.RealityOptions
		Targets []reality.Target
		Hint    string
	}
	suggest := func() suggestion {
		t.Helper()
		return decodeResult[suggestion](t, f.call(t, "POST", "inbounds/suggest", `{"protocol":"vless_reality","include_targets":true}`, 200))
	}
	s := suggest()
	if s.Port != 443 || len(s.Targets) != 3 || s.Options.ServerName != builtins[1] || s.Options.HandshakeServer != builtins[1] ||
		s.Targets[0].Server != builtins[1] || s.Targets[1].Server != builtins[0] || s.Targets[2].Server != builtins[2] {
		t.Fatal("incorrect available candidates or port")
	}
	for _, name := range []string{builtins[1], builtins[0], builtins[2]} {
		row := decodeResult[inboundRecord](t, f.call(t, "POST", "inbounds", `{"protocol":"vless_reality"}`, 201))
		var o confgen.RealityOptions
		if json.Unmarshal(row.Options, &o) != nil || row.Port != 443 || o.ServerName != name || o.HandshakeServer != name {
			t.Fatal("incorrect automatic creation")
		}
	}
	s = suggest()
	if s.Port != 443 || len(s.Targets) != 0 || s.Options.ServerName != "" || s.Hint == "" {
		t.Fatal("no manual fallback after exhaustion")
	}
	f.call(t, "POST", "inbounds", `{"protocol":"vless_reality"}`, 409)
}

func TestRealitySuggestionDoesNotShareForeignListener(t *testing.T) {
	f := newResources(t, true)
	f.busy[sysinfo.Socket{Proto: "tcp", Port: 443}] = true
	got := decodeResult[struct{ Port int }](t, f.call(t, "POST", "inbounds/suggest", `{"protocol":"vless_reality"}`, 200))
	if got.Port == 443 {
		t.Fatal("suggested a port owned by an unrelated process")
	}
}
