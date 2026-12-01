package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/revfanc/boxpanel/internal/agent"
	"github.com/revfanc/boxpanel/internal/auth"
	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/exitlink"
	"github.com/revfanc/boxpanel/internal/exitservice"
)

func TestProxyLifecycle(t *testing.T) {
	f := newResources(t, false)
	const draft = `{"name":"office","proxy":{"type":"https","host":"proxy.example.org","port":443,"username":"alice","password":"private-fixture"}}`
	f.call(t, "POST", "proxies", draft, 201)
	f.call(t, "POST", "inbounds", `{"protocol":"vless_reality","route_policy":{"default":"p:1","failure":"direct"}}`, 201)
	f.call(t, "POST", "inbounds", `{"protocol":"vless_reality","route_policy":{"rules":[{"match":{"presets":["ai"]},"target":"p:1"}]}}`, 201)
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
	f.call(t, "PUT", "proxies/1", `{"name":"renamed","proxy":{"type":"https","host":"proxy.example.org","port":443,"username":"alice","use_saved_password":true}}`, 200)
	f.call(t, "PUT", "inbounds/1", `{"route_policy":"inherit"}`, 400)
	f.call(t, "PUT", "inbounds/1", `{"route_policy":{"default":"office"}}`, 400)
	f.call(t, "PUT", "inbounds/1", `{"route_policy":{"default":""}}`, 400)
	if s := f.call(t, "DELETE", "proxies/1", "", 409).Body.String(); !strings.Contains(s, `"inbounds":[1,2]`) || !strings.Contains(s, "proxy_in_use") {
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
	f.call(t, "DELETE", "proxies/1", "", 204)
	f.call(t, "PUT", "servers/1/exit", "{}", 410)
	f.call(t, "DELETE", "servers/1/exit", "", 410)
}

func TestServerAndDetourAvailability(t *testing.T) {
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
 INSERT INTO servers(id,name,public_host,status,protocol,exit_address) VALUES(2,'relay','relay.test','offline',7,'8.8.8.8')`)
	f.call(t, "POST", "proxies", `{"name":"media","via_server_id":2,"proxy":{"type":"socks5","host":"proxy.test","port":1080,"username":"u","password":"private-fixture"}}`, 201)
	f.call(t, "POST", "inbounds", `{"protocol":"hysteria2","route_policy":{"default":"s:1"}}`, 400)
	const route = `{"protocol":"hysteria2","route_policy":{"default":"p:1","failure":"direct"}}`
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
	var proxyView struct {
		Instances []struct{ Status string }
		Unhealthy int
		ViaStatus string `json:"via_status"`
	}
	if err := json.Unmarshal(f.call(t, "GET", "proxies/1", "", 200).Body.Bytes(), &proxyView); err != nil {
		t.Fatal(err)
	}
	if len(proxyView.Instances) != 1 || proxyView.Instances[0].Status != "available" || proxyView.Unhealthy != 0 || proxyView.ViaStatus != "" {
		t.Fatal("offline relay overrode the entry's healthy probe in the proxy view", proxyView)
	}
	check := func(reason string) exitlink.Instance {
		t.Helper()
		var choices int
		err := f.conn.QueryRow(`SELECT count(*) FROM exit_choices WHERE entry_id=1 AND target IN ('s:2','p:1') AND reason=?`, reason).Scan(&choices)
		if err != nil || choices != 2 {
			t.Fatalf("relay and detoured proxy should have selection reason %q: %v", reason, err)
		}
		down := reason != ""
		c, err := db.ReadLocalExit(ctx, f.conn)
		if err != nil {
			t.Fatal(err)
		}
		s, p := c.Instance("s:2"), c.Instance("p:1")
		if s == nil || p == nil || s.Unavailable != down || p.Unavailable != down || c.Routes[2].Default != "s:2" || c.Routes[2].Failure != "block" || c.Routes[1].Default != "p:1" || c.Routes[1].Failure != "direct" {
			t.Fatal("target state or policy diverged")
		}
		if down && (s.Password != "" || s.Port != 0 || s.Address != "" || p.External != nil || p.Via != "") {
			t.Fatal("unavailable target exposed dial parameters")
		}
		if !down && (p.Via != "s:2" || s.Port != 20001) {
			t.Fatal("detour or reserved port missing")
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
		{"protocol=6", "upgrade_required"},
		{"exit_address='2606:4700:4700::1111'", "address_required"},
		{"exit_address=''", "address_required"},
	} {
		exec("UPDATE servers SET " + tc.change + " WHERE id=2")
		reconcile()
		reconcile()
		check(tc.reason)
		events("exit_target_unavailable", 2*(i+1))
		exec("UPDATE servers SET protocol=7,exit_address='8.8.8.8' WHERE id=2")
		reconcile()
		if got := check(""); got.Password != first.Password || got.Port != first.Port || got.Version <= first.Version {
			t.Fatal("recovery lost credentials or reused revision")
		}
		events("exit_target_recovered", 2*(i+1))
	}
	f.call(t, "DELETE", "servers/2", "", 204)
	check("removed")
	events("exit_target_unavailable", 8)
	f.call(t, "PUT", "inbounds/2", `{"remark":"keep"}`, 200)
	f.call(t, "POST", "inbounds", `{"protocol":"hysteria2","route_policy":{"default":"s:2"}}`, 400)
	view := f.call(t, "GET", "exit-targets?server_id=1", "", 200).Body.String()
	if !strings.Contains(view, `"reason":"removed"`) || strings.Contains(view, "private-fixture") {
		t.Fatal("unsafe or missing removed choice")
	}
	f.call(t, "PUT", "proxies/1", `{"name":"media","proxy":{"type":"socks5","host":"proxy.test","port":1080,"username":"u","use_saved_password":true}}`, 200)
	c, err := db.ReadLocalExit(ctx, f.conn)
	if err != nil || c.Instance("p:1").Unavailable || !c.Instance("s:2").Unavailable {
		t.Fatal("changing detour failed to restore proxy", err)
	}
	events("exit_target_recovered", 7)
	f.call(t, "PUT", "inbounds/2", `{"route_policy":{"default":"direct"}}`, 200)
	events("exit_target_recovered", 8)
	reconcile()
	events("exit_target_recovered", 8)
}

func TestDraftManagedListenerExpiresWithoutAnInbound(t *testing.T) {
	f := newResources(t, false)
	ctx := t.Context()
	tx, err := f.conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, err = tx.Exec(`UPDATE servers SET exit_address='9.9.9.9' WHERE is_local;
 INSERT INTO servers(id,name,public_host,exit_address,is_local,status,protocol) VALUES(2,'edge','','8.8.8.8',0,'online',7)`)
	if err != nil {
		t.Fatal(err)
	}
	svc := exitservice.Service{AllocatePort: func(context.Context, *sql.Tx, int64, bool, []int) (int, error) { return 20007, nil }}
	lease, err := svc.TestListener(ctx, tx, 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := db.ServerExitConfig(ctx, tx, 1)
	if err != nil || len(cfg.Targets) != 0 || len(cfg.Incoming) != 1 || cfg.Incoming[0].Source != "8.8.8.8" || cfg.Incoming[0].Password != lease.Hop.Password {
		t.Fatal("test listener not source restricted", err)
	}
	if _, err := svc.TestListener(ctx, tx, 2, 1); err == nil {
		t.Fatal("accepted concurrent test")
	}
	if err := exitservice.ExpireTests(ctx, tx, time.Now().Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	cfg, err = db.ServerExitConfig(ctx, tx, 1)
	if err != nil || !cfg.Empty() {
		t.Fatal("abandoned test retained a listener", err)
	}
}
