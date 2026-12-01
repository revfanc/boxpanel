package httpapi

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/revfanc/boxpanel/internal/agent"
	"github.com/revfanc/boxpanel/internal/auth"
	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/exitlink"
	"github.com/revfanc/boxpanel/internal/outbound"
)

func TestGlobalOutboundLifecycle(t *testing.T) {
	f := newResources(t, false)
	const draft = `{"name":"office","kind":"https","external_proxy":{"host":"proxy.example.org","port":443,"username":"alice","password":"private-fixture"}}`
	f.call(t, "POST", "outbounds", draft, 201)
	cfg := func() int {
		c, e := db.ReadLocalExit(t.Context(), f.conn)
		if e != nil {
			t.Fatal(e)
		}
		return len(c.Outbounds)
	}
	if cfg() != 0 {
		t.Fatal("unreferenced definition installed")
	}
	f.call(t, "POST", "inbounds", `{"protocol":"vless_reality","route_policy":{"default":1}}`, 201)
	f.call(t, "POST", "inbounds", `{"protocol":"vless_reality","route_policy":{"rules":[{"match":{"presets":["ai"]},"outbound":1}]}}`, 201)
	if cfg() != 1 {
		t.Fatal("inbounds failed to share one instance")
	}
	if s := f.call(t, "GET", "outbounds/1", "", 200).Body.String(); strings.Contains(s, "private-fixture") || !strings.Contains(s, "has_password") {
		t.Fatal("unsafe proxy view")
	}
	f.call(t, "PUT", "outbounds/1", `{"name":"renamed","kind":"https","external_proxy":{"host":"proxy.example.org","port":443,"username":"alice","use_saved_password":true}}`, 200)
	f.call(t, "PUT", "inbounds/1", `{"route_policy":"inherit"}`, 400)
	if response := f.call(t, "DELETE", "outbounds/1", "", 409); !strings.Contains(response.Body.String(), `"inbounds":[1,2]`) {
		t.Fatal("conflict did not list the referencing inbounds")
	}
	f.call(t, "DELETE", "inbounds/1", "", 204)
	if cfg() != 1 {
		t.Fatal("removed an instance still in use")
	}
	f.call(t, "PUT", "inbounds/2", `{"route_policy":{"default":0,"rules":[]}}`, 200)
	if cfg() != 0 {
		t.Fatal("unreferenced instance retained")
	}
	f.call(t, "DELETE", "outbounds/1", "", 204)
	f.call(t, "PUT", "servers/1/exit", "{}", 410)
	f.call(t, "DELETE", "servers/1/exit", "", 410)
}

func TestGlobalOutboundDependenciesAndRemoval(t *testing.T) {
	f := newResources(t, false)
	service, err := auth.New(f.conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.h = New(service, Options{DB: f.conn, Applier: f.apply, Agents: agent.NewMaster(f.conn, f.conn, nil)})
	_, err = f.conn.Exec(`UPDATE servers SET exit_address='9.9.9.9' WHERE is_local;
 INSERT INTO servers(id,name,status,protocol,public_host,exit_address,last_seen_at) VALUES(2,'relay','online',7,'edge.example.org','8.8.8.8',unixepoch())`)
	if err != nil {
		t.Fatal(err)
	}
	f.call(t, "POST", "outbounds", `{"name":"via","kind":"managed","exit_id":2}`, 201)
	f.call(t, "POST", "outbounds", `{"name":"proxy","kind":"socks5","via_id":1,"external_proxy":{"host":"example.org","port":1080}}`, 201)
	const route = `{"protocol":"hysteria2","route_policy":{"default":2}}`
	f.call(t, "POST", "inbounds", route, 422)
	_, err = f.conn.Exec("UPDATE servers SET exit_ports=?,exit_ports_at=unixepoch() WHERE id=2", exitlink.EncodePorts([]int{20000}))
	if err != nil {
		t.Fatal(err)
	}
	f.call(t, "POST", "inbounds", route, 201)
	cfg, err := db.ReadLocalExit(t.Context(), f.conn)
	if err != nil || len(cfg.Outbounds) != 2 || cfg.Instance(2).Via != 1 || cfg.Instance(1).Port != 20001 {
		t.Fatal("indirect instance not allocated", err)
	}
	f.call(t, "PUT", "inbounds/1", `{"server_id":2}`, 400)
	f.call(t, "PUT", "outbounds/1", `{"name":"via","kind":"http","external_proxy":{"host":"example.org","port":8080}}`, 409)
	f.call(t, "POST", "outbounds", `{"name":"bad","kind":"http","via_id":2,"external_proxy":{"host":"example.org","port":8080}}`, 400)
	f.call(t, "DELETE", "outbounds/1", "", 409)
	f.call(t, "PUT", "outbounds/1", `{"name":"via","kind":"managed","exit_id":2,"failure":"direct"}`, 200)
	changed, err := db.ReadLocalExit(t.Context(), f.conn)
	if err != nil || changed.Instance(1).Version != cfg.Instance(1).Version+1 || changed.Instance(2).Version != cfg.Instance(2).Version+1 || changed.Instance(1).Password != cfg.Instance(1).Password {
		t.Fatal("health revision or credential changed incorrectly", err)
	}
	_, err = f.conn.Exec(`INSERT INTO servers(id,name,status,protocol,public_host,exit_address,exit_ports,exit_ports_at) VALUES(3,'other','online',7,'other.example.org','8.8.4.4',?,unixepoch())`, exitlink.EncodePorts([]int{20000, 20001}))
	if err != nil {
		t.Fatal(err)
	}
	const redirect = `{"name":"via","kind":"managed","exit_id":3,"failure":"direct"}`
	f.call(t, "PUT", "outbounds/1", redirect, 200)
	switched, err := db.ReadLocalExit(t.Context(), f.conn)
	if err != nil || switched.Instance(1).Address != "8.8.4.4" || switched.Instance(1).Port != 20002 || switched.Instance(1).Password == changed.Instance(1).Password || switched.Instance(2).Version != changed.Instance(2).Version+1 {
		t.Fatal("moving the managed target did not rotate the path", err)
	}
	// The former target is now eligible to host the inbound. Retain its route
	// and release both instances on the original entry.
	f.call(t, "PUT", "inbounds/1", `{"server_id":2}`, 200)
	var target int64
	if err := f.conn.QueryRow("SELECT json_extract(route_policy,'$.default') FROM inbounds WHERE id=1 AND server_id=2").Scan(&target); err != nil || target != 2 {
		t.Fatal("inbound move lost its route", err)
	}
	f.call(t, "PUT", "inbounds/1", `{"server_id":1}`, 200)
	f.call(t, "DELETE", "servers/3", "", 204)
	changed, err = db.ReadLocalExit(t.Context(), f.conn)
	if err != nil || len(changed.Outbounds) != 0 || changed.Routes[1].Default != 0 {
		t.Fatal("target removal failed", err)
	}
	var n int
	if err := f.conn.QueryRow("SELECT count(*) FROM alert_events WHERE kind='outbound_removed'").Scan(&n); err != nil || n != 2 {
		t.Fatal("missing removal events", err, n)
	}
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
	svc := outbound.Service{AllocatePort: func(context.Context, *sql.Tx, int64, bool, []int) (int, error) { return 20007, nil }}
	lease, err := svc.TestListener(ctx, tx, 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := db.ServerExitConfig(ctx, tx, 1)
	if err != nil || len(cfg.Outbounds) != 0 || len(cfg.Incoming) != 1 || cfg.Incoming[0].Source != "8.8.8.8" || cfg.Incoming[0].Password != lease.Hop.Password {
		t.Fatal("test listener not source restricted", err)
	}
	if _, err := svc.TestListener(ctx, tx, 2, 1); err == nil {
		t.Fatal("accepted concurrent test")
	}
	if err := outbound.ExpireTests(ctx, tx, time.Now().Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	cfg, err = db.ServerExitConfig(ctx, tx, 1)
	if err != nil || !cfg.Empty() {
		t.Fatal("abandoned test retained a listener", err)
	}
}
