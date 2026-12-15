package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/revfanc/boxpanel/internal/agent"
	"github.com/revfanc/boxpanel/internal/auth"
	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/exitlink"
	"github.com/revfanc/boxpanel/internal/exitservice"
)

func TestProxyLifecycle(t *testing.T) {
	f := newResources(t, false)
	if _, err := f.conn.Exec(`INSERT INTO servers(id,name,public_host,status,protocol) VALUES(2,'edge','edge.example','offline',8)`); err != nil {
		t.Fatal(err)
	}
	const draft = `{"name":"office","proxy":{"type":"https","host":"proxy.example.org","port":443,"username":"alice","password":"private-fixture"}}`
	f.call(t, "POST", "proxies", draft, 201)
	f.call(t, "POST", "inbounds", `{"protocol":"vless_reality","route_policy":{"default":"p:1","failure":"direct"}}`, 201)
	f.call(t, "POST", "inbounds", `{"protocol":"vless_reality","route_policy":{"rules":[{"match":{"presets":["ai"]},"target":"p:1"}]}}`, 201)
	f.call(t, "POST", "inbounds", `{"server_id":2,"protocol":"hysteria2","route_policy":{"default":"p:1","rules":[{"match":{"presets":["ai"]},"target":"p:1"}]}}`, 201)
	state := func() exitlink.Configuration {
		c, err := db.ReadLocalExit(t.Context(), f.conn)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if c := state(); len(c.Targets) != 1 || c.Routes[1].Failure != "direct" || c.Routes[2].Failure != "block" {
		t.Fatal("inbounds failed to share proxy with distinct policies")
	}
	view := f.call(t, "GET", "proxies/1", "", 200).Body.String()
	if strings.Contains(view, "private-fixture") || !strings.Contains(view, "has_password") {
		t.Fatal("unsafe proxy view")
	}
	var initial exitservice.ProxyView
	if err := json.Unmarshal([]byte(view), &initial); err != nil || initial.Pending != 2 || initial.Unhealthy != 0 {
		t.Fatal("new paths should be pending once per entry", initial, err)
	}
	var choices struct{ Proxies []struct{ Pending int } }
	if err := json.Unmarshal(f.call(t, "GET", "exit-targets?server_id=1", "", 200).Body.Bytes(), &choices); err != nil || len(choices.Proxies) != 1 || choices.Proxies[0].Pending != 2 {
		t.Fatal("target choices should report pending entries", choices, err)
	}
	if _, err := f.conn.Exec("UPDATE servers SET applied_generation=desired_generation WHERE id=2; UPDATE exit_links SET checked_at=unixepoch(),available=1,policy_down=0; UPDATE exit_links SET available=0,policy_down=1 WHERE entry_id=1"); err != nil {
		t.Fatal(err)
	}
	var summary map[string]any
	if err := json.Unmarshal(f.call(t, "GET", "proxies/1", "", 200).Body.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	if summary["inbound_count"] != float64(3) || summary["unhealthy"] != float64(1) || summary["pending"] != float64(0) || summary["instances"] != nil {
		t.Fatal("incorrect proxy summary", summary)
	}
	before := state().Targets[0].Version
	f.call(t, "PUT", "proxies/1", `{"name":"renamed","proxy":{"type":"https","host":"proxy.example.org","port":443,"username":"alice","use_saved_password":true}}`, 200)
	if state().Targets[0].Version != before {
		t.Fatal("rename invalidated probe")
	}
	f.call(t, "PUT", "proxies/1", `{"name":"renamed","proxy":{"type":"socks5","host":"other.test","port":1080}}`, 200)
	if state().Targets[0].Version != before+1 {
		t.Fatal("proxy edit did not invalidate probe")
	}
	var reset int64
	if err := f.conn.QueryRow("SELECT count(*) FROM exit_links WHERE proxy_id=1 AND revision=? AND checked_at=0 AND available IS NULL AND policy_down=0", before+1).Scan(&reset); err != nil || reset != 2 {
		t.Fatal("obsolete probe retained", err)
	}
	if _, err := f.conn.Exec(`UPDATE exit_links SET checked_at=unixepoch(),available=1,udp_sample=json_object(
	   'checked_at',unixepoch(),'failures',2,'available',json('false'),'policy_down',json('true'),'down_since',unixepoch()-90) WHERE entry_id=1`); err != nil {
		t.Fatal(err)
	}
	var sampled exitservice.ProxyView
	if err := json.Unmarshal(f.call(t, "GET", "proxies/1", "", 200).Body.Bytes(), &sampled); err != nil ||
		sampled.Unhealthy != 1 || len(sampled.Paths) != 2 || sampled.Paths[0].TCP != exitlink.Available ||
		sampled.Paths[0].UDP != exitlink.Unavailable || sampled.Paths[1].UDP != exitlink.Unknown {
		t.Fatal("expected a partial outage isolated to the reporting entry", sampled, err)
	}
	if got := f.call(t, "GET", "exit-targets?server_id=1", "", 200).Body.String(); !strings.Contains(got, `"status":"partial"`) {
		t.Fatal("missing partial status", got)
	}
	f.call(t, "PUT", "inbounds/1", `{"route_policy":{"default":"office"}}`, 400)
	f.call(t, "PUT", "inbounds/1", `{"route_policy":{"default":""}}`, 400)
	if s := f.call(t, "DELETE", "proxies/1", "", 409).Body.String(); !strings.Contains(s, `"inbounds":[1,2,3]`) || !strings.Contains(s, "proxy_in_use") {
		t.Fatal(s)
	}
	f.call(t, "DELETE", "inbounds/1", "", 204)
	if len(state().Targets) != 1 {
		t.Fatal("live instance removed")
	}
	f.call(t, "PUT", "inbounds/2", `{"route_policy":{"default":"direct"}}`, 200)
	if len(state().Targets) != 0 {
		t.Fatal("unused instance retained")
	}
	f.call(t, "DELETE", "proxies/1", "", 409)
	f.call(t, "DELETE", "inbounds/3", "", 204)
	f.call(t, "DELETE", "proxies/1", "", 204)
}

func TestManagedTargetAvailability(t *testing.T) {
	f := newResources(t, false)
	ctx := t.Context()
	authService, err := auth.New(f.conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	master := agent.NewMaster(f.conn, f.conn, nil)
	master.ExitApplier = f.apply
	f.h = New(authService, Options{DB: f.conn, Applier: f.apply, Agents: master})
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.conn.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE servers SET exit_address='9.9.9.9' WHERE is_local;
 INSERT INTO servers(id,name,public_host,status,protocol,exit_address) VALUES(2,'relay','relay.test','offline',8,'8.8.8.8')`)
	f.call(t, "POST", "inbounds", `{"protocol":"hysteria2","route_policy":{"default":"s:1"}}`, 400)
	const route = `{"protocol":"hysteria2","route_policy":{"default":"s:2","failure":"direct"}}`
	exec("UPDATE servers SET exit_ports=?,exit_ports_at=unixepoch()-121 WHERE id=2", exitlink.EncodePorts(nil))
	if got := f.call(t, "POST", "inbounds", route, 422).Body.String(); !strings.Contains(got, "exit_ports_pending") {
		t.Fatal("expected to wait for a fresh port snapshot on an offline server", got)
	}
	exec("UPDATE servers SET exit_ports=?,exit_ports_at=unixepoch() WHERE id=2", exitlink.EncodePorts([]int{20000}))
	f.call(t, "POST", "inbounds", route, 201)
	// A new inbound can select the offline relay and reuse its existing listener.
	exec("UPDATE servers SET exit_ports_at=unixepoch()-121 WHERE id=2")
	f.call(t, "POST", "inbounds", `{"protocol":"hysteria2","route_policy":{"default":"s:2"}}`, 201)
	f.call(t, "PUT", "inbounds/1", `{"server_id":2}`, 400)
	exec("UPDATE servers SET applied_generation=desired_generation WHERE id=2")
	exec("UPDATE exit_links SET available=1,checked_at=unixepoch()")
	check := func(reason string) exitlink.Instance {
		t.Helper()
		var choices int
		err := f.conn.QueryRow(`SELECT count(*) FROM exit_choices WHERE entry_id=1 AND target='s:2' AND reason=?`, reason).Scan(&choices)
		if err != nil || choices != 1 {
			t.Fatalf("server should have selection reason %q: %v", reason, err)
		}
		down := reason != ""
		c, err := db.ReadLocalExit(ctx, f.conn)
		if err != nil {
			t.Fatal(err)
		}
		s := c.Instance("s:2")
		if s == nil || len(c.Targets) != 1 || s.Unavailable != down || c.Routes[2].Default != "s:2" || c.Routes[2].Failure != "block" || c.Routes[1].Default != "s:2" || c.Routes[1].Failure != "direct" {
			t.Fatal("target state or policy diverged")
		}
		if down && (s.Password != "" || s.Port != 0 || s.Address != "") {
			t.Fatal("unavailable target exposed dial parameters")
		}
		if !down && s.Port != 20001 {
			t.Fatal("reserved port missing")
		}
		return *s
	}
	first := check("")
	reconcile := func() {
		t.Helper()
		if _, err := exitservice.Change(ctx, f.conn, exitservice.ReconcileState, f.apply); err != nil {
			t.Fatal(err)
		}
	}
	events := func(kind string, want int) {
		t.Helper()
		var n int
		if err := f.conn.QueryRow("SELECT count(*) FROM alert_events WHERE kind=?", kind).Scan(&n); err != nil || n != want {
			t.Fatalf("%s events %d want %d: %v", kind, n, want, err)
		}
	}
	for i, tc := range []struct{ change, reason string }{
		{"protocol=7", "upgrade_required"},
		{"exit_address='2606:4700:4700::1111'", "address_required"},
		{"exit_address=''", "address_required"},
	} {
		exec("UPDATE servers SET " + tc.change + " WHERE id=2")
		reconcile()
		reconcile()
		check(tc.reason)
		events("exit_target_unavailable", i+1)
		exec("UPDATE servers SET protocol=8,exit_address='8.8.8.8' WHERE id=2")
		reconcile()
		if got := check(""); got.Password != first.Password || got.Port != first.Port || got.Version <= first.Version {
			t.Fatal("recovery lost credentials or reused revision")
		}
		events("exit_target_recovered", i+1)
	}
	// Retiring the last reference withdraws the listener from the live exit.
	for _, id := range []string{"1", "2"} {
		f.call(t, "PUT", "inbounds/"+id, `{"route_policy":{"default":"direct"}}`, 200)
	}
	tx, err := f.conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	incoming, err := db.ServerExitConfig(ctx, tx, 2)
	tx.Rollback()
	if err != nil || len(incoming.Incoming) != 0 {
		t.Fatal("retired listener retained", err)
	}
	exec("UPDATE servers SET exit_ports_at=unixepoch() WHERE id=2")
	f.call(t, "PUT", "inbounds/1", `{"route_policy":{"default":"s:2","failure":"direct"}}`, 200)
	f.call(t, "PUT", "inbounds/2", `{"route_policy":{"default":"s:2"}}`, 200)
	if next := check(""); next.Password == first.Password || next.Version <= first.Version {
		t.Fatal("new listener reused obsolete credentials or revision")
	}
	f.call(t, "DELETE", "servers/2", "", 204)
	check("removed")
	events("exit_target_unavailable", 4)
	f.call(t, "PUT", "inbounds/2", `{"remark":"keep"}`, 200)
	f.call(t, "POST", "inbounds", `{"protocol":"hysteria2","route_policy":{"default":"s:2"}}`, 400)
	view := f.call(t, "GET", "exit-targets?server_id=1", "", 200).Body.String()
	if !strings.Contains(view, `"reason":"removed"`) || strings.Contains(view, "private-fixture") {
		t.Fatal("unsafe or missing removed choice")
	}
	f.call(t, "PUT", "inbounds/1", `{"route_policy":{"default":"direct"}}`, 200)
	events("exit_target_recovered", 3)
	f.call(t, "PUT", "inbounds/2", `{"route_policy":{"default":"direct"}}`, 200)
	reconcile()
	events("exit_target_recovered", 4)
	c, err := db.ReadLocalExit(ctx, f.conn)
	if err != nil || len(c.Targets) != 0 {
		t.Fatal("retired target retained", err)
	}
}

func TestDraftProxyTestOnPanel(t *testing.T) {
	f := newResources(t, false)
	service, err := auth.New(f.conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	var probes []exitlink.ProxyEndpoint
	f.h = New(service, Options{DB: f.conn, Applier: f.apply, ProbeProxy: func(_ context.Context, p exitlink.ProxyEndpoint) (agent.ProxyTest, error) {
		probes = append(probes, p)
		if p.Password != "fixture-secret" {
			return agent.ProxyTest{}, errors.New("fixture connection failed")
		}
		return agent.ProxyTest{IP: "9.9.9.9", Capabilities: exitlink.Capabilities{TCP: exitlink.Available, UDP: exitlink.Unsupported}}, nil
	}})
	const draft = `{"name":"test","proxy":{"type":"https","host":"proxy.example","port":443,"username":"user","password":"fixture-secret"}}`
	if got := f.call(t, "POST", "proxies/test", draft, 200).Body.String(); !strings.Contains(got, "9.9.9.9") || !strings.Contains(got, `"udp":"unsupported"`) || !strings.Contains(got, `"tcp":"available"`) {
		t.Fatal(got)
	}
	for _, table := range []string{"proxies", "exit_links"} {
		var n int
		if err := f.conn.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != 0 {
			t.Fatal("test wrote to "+table, err)
		}
	}
	f.call(t, "POST", "proxies", draft, 201)
	const saved = `{"id":1,"proxy":{"type":"https","host":"proxy.example","port":443,"username":"user","use_saved_password":true}}`
	f.call(t, "POST", "proxies/test", saved, 200)
	f.call(t, "POST", "proxies/test", strings.Replace(saved, `"id":1`, `"id":1,"server_id":1`, 1), 400)
	f.call(t, "POST", "proxies/test", strings.Replace(saved, "proxy.example", "other.example", 1), 400)
	got := f.call(t, "POST", "proxies/test", strings.Replace(draft, "fixture-secret", "wrong", 1), 422).Body.String()
	if !strings.Contains(got, "proxy_test_failed") || strings.Contains(got, "wrong") || len(probes) != 3 || probes[0] != probes[1] || f.apply.calls != 0 {
		t.Fatal("unexpected probe result or side effects", got)
	}
}

func TestRetiredServerExitEndpoint(t *testing.T) {
	f := newResources(t, false)
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		f.call(t, method, "servers/1/exit", "", 404)
	}
}

func TestProxyUDPIPv4(t *testing.T) {
	f := newResources(t, false)
	ctx := t.Context()
	const draft = `{"name":"edge4","proxy":{"type":"socks5","host":"proxy.example.org","port":1080,"username":"user","password":"fixture-secret"}}`
	const compat = `{"name":"edge4","proxy":{"type":"socks5","host":"proxy.example.org","port":1080,"username":"user","use_saved_password":true,"udp_ipv4":true}}`
	f.call(t, "POST", "proxies", strings.Replace(draft, `"socks5"`, `"https","udp_ipv4":true`, 1), 400)
	f.call(t, "POST", "proxies", draft, 201)
	if _, err := f.conn.Exec(`INSERT INTO servers(id,name,public_host,status,protocol) VALUES(2,'entry','entry.example','offline',14)`); err != nil {
		t.Fatal(err)
	}
	f.call(t, "POST", "inbounds", `{"protocol":"vless_reality","route_policy":{"default":"p:1"}}`, 201)
	f.call(t, "POST", "inbounds", `{"server_id":2,"protocol":"hysteria2","route_policy":{"default":"p:1"}}`, 201)
	f.call(t, "PUT", "proxies/1", compat, 422)
	if body := f.call(t, "GET", "proxies/1", "", 200).Body.String(); strings.Contains(body, "udp_ipv4") {
		t.Fatal("incompatible update was not rolled back")
	}
	if _, err := f.conn.Exec("UPDATE servers SET protocol=? WHERE id=2", agent.UDPIPv4Protocol); err != nil {
		t.Fatal(err)
	}
	if _, err := f.conn.Exec(`UPDATE exit_links SET udp_sample='{"failures":2,"policy_down":true}'`); err != nil {
		t.Fatal(err)
	}
	f.call(t, "PUT", "proxies/1", compat, 200)
	if body := f.call(t, "GET", "proxies/1", "", 200).Body.String(); !strings.Contains(body, `"udp_ipv4":true`) || strings.Contains(body, "fixture-secret") {
		t.Fatal("invalid public compatibility setting")
	}
	tx, err := f.conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, entry := range []int64{1, 2} {
		state, err := db.ServerExitConfig(ctx, tx, entry)
		if err != nil || len(state.Targets) != 1 {
			t.Fatal("missing proxy", err)
		}
		out := state.Targets[0]
		if out.Version != 2 || out.External == nil || !out.External.UDPIPv4 || out.External.Password != "fixture-secret" {
			t.Fatal("incorrect proxy revision or settings")
		}
	}
	var stale int
	if err := tx.QueryRow("SELECT count(*) FROM exit_links WHERE udp_sample IS NOT NULL").Scan(&stale); err != nil || stale != 0 {
		t.Fatal("obsolete UDP samples retained", err)
	}
}
