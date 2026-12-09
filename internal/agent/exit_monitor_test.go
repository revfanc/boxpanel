package agent

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/exitlink"
	"github.com/revfanc/boxpanel/internal/firewall"
	"github.com/revfanc/boxpanel/internal/singbox"
)

type exitMonitorApplier struct {
	writer   *sql.DB
	attempts int
	err      error
}

func (a *exitMonitorApplier) Apply(ctx context.Context, mutation singbox.Mutation) error {
	a.attempts++
	if a.err != nil {
		return a.err
	}
	return (ExitMonitor{Writer: a.writer}).update(ctx, mutation)
}

func (a *exitMonitorApplier) ApplyExitProbe(ctx context.Context, _ exitlink.Instance, mutation singbox.Mutation) error {
	return a.Apply(ctx, mutation)
}

func (a *exitMonitorApplier) CloseStaleExitConnections(context.Context, int, string, exitlink.Configuration) error {
	return nil
}

func monitorDB(t *testing.T) *sql.DB {
	t.Helper()
	conn, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "exit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func TestMonitorRetainsPublicIPAcrossFailuresAndRefreshes(t *testing.T) {
	ctx := t.Context()
	conn := monitorDB(t)
	now := time.Unix(1000, 0)
	address := netip.MustParseAddr("8.8.8.8")
	var probeErr error
	var calls int
	m := ExitMonitor{Reader: conn, Writer: conn, now: func() time.Time { return now }, DetectIP: func(context.Context) (netip.Addr, error) {
		calls++
		return address, probeErr
	}}
	check := func(want string, attempts int) {
		t.Helper()
		m.tick(ctx)
		var ip, effective string
		if err := conn.QueryRow("SELECT public_ip,exit_address FROM servers WHERE is_local=1").Scan(&ip, &effective); err != nil || ip != want || effective != "" || attempts != calls {
			t.Fatalf("node observation %q, effective address %q, calls %d: %v", ip, effective, calls, err)
		}
	}
	check("8.8.8.8", 1)
	address = netip.MustParseAddr("8.8.4.4")
	now = now.Add(4 * time.Minute)
	check("8.8.8.8", 1)
	now = now.Add(time.Minute)
	probeErr = context.DeadlineExceeded
	check("8.8.8.8", 2)
	now = now.Add(5 * time.Minute)
	probeErr, address = nil, netip.MustParseAddr("10.0.0.1")
	check("8.8.8.8", 3)
	now = now.Add(5 * time.Minute)
	address = netip.MustParseAddr("::ffff:8.8.4.4")
	check("8.8.4.4", 4)
	m.ManageAddresses = true
	m.tick(ctx)
	var effective string
	if err := conn.QueryRow("SELECT exit_address FROM servers WHERE is_local=1").Scan(&effective); err != nil || effective != "8.8.4.4" {
		t.Fatal("master did not reconcile its saved address", effective, err)
	}
}

func TestPublicIPReconciliationIgnoresLocalCoreLiveness(t *testing.T) {
	ctx := t.Context()
	conn := monitorDB(t)
	key, err := exitlink.NewPassword()
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec(`UPDATE servers SET exit_address='9.9.9.9' WHERE is_local;
 INSERT INTO servers(id,name,public_host,exit_address,protocol,status) VALUES(2,'entry','','8.8.8.8',8,'online');
 INSERT INTO exit_links(entry_id,exit_id,port,password,checked_at,available) VALUES(2,1,20000,?,123,1)`, key)
	if err != nil {
		t.Fatal(err)
	}
	m := ExitMonitor{Writer: conn}
	for _, active := range []bool{false, false, true} {
		if _, err := conn.Exec("UPDATE servers SET singbox_active=? WHERE is_local", active); err != nil {
			t.Fatal(err)
		}
		if err := m.ReconcilePublicIPs(ctx); err != nil {
			t.Fatal(err)
		}
		var intact bool
		if err := conn.QueryRow(`SELECT unavailable='' AND password=? AND revision=1 AND checked_at=123 AND available=1
			FROM exit_links WHERE entry_id=2`, key).Scan(&intact); err != nil || !intact {
			t.Fatalf("local core sample %t changed remote entry state: %v", active, err)
		}
	}
}

func TestLinkFamilySwitchWaitsForAllConnectedPeers(t *testing.T) {
	ctx := t.Context()
	conn := monitorDB(t)
	key, err := exitlink.NewPassword()
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec(`UPDATE servers SET exit_address='9.9.9.9',public_ip='2606:4700::1' WHERE id=1;
		INSERT INTO servers(id,name,public_host,exit_address,public_ip,protocol,status) VALUES(2,'exit','','8.8.8.8','2606:4700::2',8,'online'),(3,'peer','','8.8.4.4','',8,'online'),(4,'independent','','1.1.1.1','1.0.0.1',8,'online');
		INSERT INTO exit_links(entry_id,exit_id,port,password)
		VALUES (1,2,20000,?),(3,2,20001,?)`, key, key)
	if err != nil {
		t.Fatal(err)
	}
	applier := &exitMonitorApplier{writer: conn}
	m := ExitMonitor{Writer: conn, Reader: conn, Manager: applier}
	check := func(want string, applies int) {
		t.Helper()
		if err := m.ReconcilePublicIPs(ctx); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := conn.QueryRow("SELECT group_concat(exit_address,',' ORDER BY id) FROM servers").Scan(&got); err != nil || got != want || applier.attempts != applies {
			t.Fatalf("addresses %s, apply count %d: %v", got, applier.attempts, err)
		}
	}
	check("9.9.9.9,8.8.8.8,8.8.4.4,1.0.0.1", 0)
	if _, err := conn.Exec("UPDATE servers SET public_ip='2606:4700::3' WHERE id=3"); err != nil {
		t.Fatal(err)
	}
	check("2606:4700::1,2606:4700::2,2606:4700::3,1.0.0.1", 1)
}

func TestExitMonitorDebouncesAndRetriesPolicy(t *testing.T) {
	ctx := t.Context()
	conn := monitorDB(t)
	key, err := exitlink.NewPassword()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO servers(id,name,public_host,exit_address,protocol,status) VALUES(2,'exit','8.8.8.8','8.8.8.8',8,'online');
		UPDATE servers SET exit_address='9.9.9.9' WHERE id=1;
		INSERT INTO exit_links(id,entry_id,exit_id,port,password) VALUES (1,1,2,20000,?)`, key); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(ctx, conn, db.ClashAPIPort, 2053); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(ctx, conn, db.ClashAPISecret, "test-secret"); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	var success, switchAddress bool
	var transitions []bool
	applier := &exitMonitorApplier{writer: conn}
	monitor := ExitMonitor{Writer: conn, Reader: conn, Manager: applier, probeUDP: func(context.Context, string, exitlink.Instance) (bool, error) {
		return false, errors.New("not sampled")
	}, now: func() time.Time { return now },
		probe: func(_ context.Context, port int, secret string, revision exitlink.Revision) (bool, error) {
			if port != 2053 || secret != "test-secret" || revision != (exitlink.Revision{Target: "s:2", Version: 1}) {
				t.Fatal("incorrect local probe target")
			}
			if switchAddress {
				if err := db.SetExitAddress(ctx, conn, 2, "8.8.4.4"); err != nil {
					t.Fatal(err)
				}
			}
			return success, nil
		},
		OnTransition: func(_ context.Context, _ *sql.Tx, entry int64, _ exitlink.Target, address string, incident, _ time.Time, recovered bool) error {
			if entry != 1 || address != "8.8.8.8" || incident.Unix() != 1030 {
				t.Fatal("wrong exit incident")
			}
			transitions = append(transitions, recovered)
			return nil
		}}
	run := func(want error) {
		t.Helper()
		if err := monitor.checkLink(ctx); !errors.Is(err, want) {
			t.Fatal(err)
		}
		now = now.Add(exitlink.ProbeEvery)
	}
	run(nil)
	if applier.attempts != 0 {
		t.Fatal("a single failure changed the routing policy")
	}
	applier.err = errors.New("apply failed")
	run(applier.err)
	if p, err := db.ReadProbe(ctx, conn, "s:2"); err != nil || p.Available == nil || *p.Available || p.PolicyDown {
		t.Fatal("failed apply should report the outage without recording fallback", err)
	}
	applier.err = nil
	run(nil)
	run(nil)
	success = true
	run(nil)
	if applier.attempts != 3 || !slices.Equal(transitions, []bool{false, true}) {
		t.Fatalf("policy was not applied once per confirmed change: applies %d, alerts %v", applier.attempts, transitions)
	}
	switchAddress = true
	run(nil)
	if p, err := db.ReadProbe(ctx, conn, "s:2"); err != nil || p.CheckedAt != 1120 {
		t.Fatal("probe against a superseded address was committed", err)
	}
}

func TestExitCountersResumeAndHandleNewBoot(t *testing.T) {
	ctx := t.Context()
	conn := monitorDB(t)
	if err := db.SetSetting(ctx, conn, db.ExitEver, true); err != nil {
		t.Fatal(err)
	}
	raw := exitlink.Totals{Up: 12, Down: 8}
	monitor := ExitMonitor{Writer: conn, Reader: conn, BootID: "first",
		counters: func(context.Context) (firewall.ExitCounters, bool, error) {
			return firewall.ExitCounters{Total: raw}, true, nil
		}}
	expect := func(want exitlink.Totals) {
		t.Helper()
		if err := monitor.sampleUsage(ctx); err != nil {
			t.Fatal(err)
		}
		checkpoint, err := db.GetSetting(ctx, conn, db.ExitUsage)
		if err != nil || checkpoint.Total != want {
			t.Fatalf("usage %+v, want %+v, error %v", checkpoint.Total, want, err)
		}
	}
	expect(raw)
	expect(raw)
	raw.Down = 32
	expect(exitlink.Totals{Up: 12, Down: 32})
	monitor.BootID, raw = "second", exitlink.Totals{Up: 512, Down: 5}
	expect(exitlink.Totals{Up: 524, Down: 37})
	raw = exitlink.Totals{Up: 5, Down: 5}
	expect(exitlink.Totals{Up: 529, Down: 37})
}

func TestExitProbeUsesThePrivateControllerAndAnAlternateTarget(t *testing.T) {
	revision := exitlink.Revision{Target: "p:3", Version: 9}
	var requests atomic.Int32
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt := requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer test-secret" || r.URL.Path != "/proxies/"+revision.ProbeTag()+"/delay" ||
			r.URL.Query().Get("timeout") != "4000" || r.URL.Query().Get("url") == "" {
			t.Error("bad probe request")
		}
		if attempt == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"delay":1}`)
	}))
	defer controller.Close()
	port := controller.Listener.Addr().(*net.TCPAddr).Port
	if up, err := probeExit(t.Context(), port, "test-secret", revision); err != nil || !up || requests.Load() != 2 {
		t.Fatalf("probe failed after trying alternate target: up=%v err=%v attempts=%d", up, err, requests.Load())
	}
}

func TestInstanceProbesAreIndependent(t *testing.T) {
	ctx := t.Context()
	conn := monitorDB(t)
	_, err := conn.Exec(`INSERT INTO proxies(id,name,proxy) VALUES
 (41,'office','{"type":"http","host":"office.example.org","port":443}'),
 (42,'media','{"type":"http","host":"media.example.org","port":443}');
 INSERT INTO exit_links(entry_id,proxy_id) VALUES(1,41),(1,42)`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(ctx, conn, db.ClashAPIPort, 2053); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(ctx, conn, db.ClashAPISecret, "fixture"); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	monitor := ExitMonitor{Writer: conn, Reader: conn, Manager: &exitMonitorApplier{writer: conn}, now: func() time.Time { return now },
		probe: func(_ context.Context, _ int, _ string, r exitlink.Revision) (bool, error) {
			return r.Target == "p:41", nil
		}}
	for range 2 {
		if err := monitor.checkLink(ctx); err != nil {
			t.Fatal(err)
		}
		now = now.Add(exitlink.ProbeEvery)
	}
	for _, id := range []int64{41, 42} {
		p, err := db.ReadProbe(ctx, conn, exitlink.ProxyTarget(id))
		if err != nil || p.Available == nil || *p.Available != (id == 41) || p.PolicyDown != (id == 42) {
			t.Fatal(id, p, err)
		}
	}
}

func TestForwardedTrafficPerListener(t *testing.T) {
	ctx := t.Context()
	conn := monitorDB(t)
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO servers(id,name,public_host) VALUES(2,'a',''),(3,'b','');
 INSERT INTO exit_links(id,entry_id,exit_id,port,password) VALUES(10,2,1,20000,printf('%044d',0)),(20,3,1,20001,printf('%044d',0)),(30,1,2,20002,printf('%044d',0))`)
	if err != nil {
		t.Fatal(err)
	}
	sample := map[int64]exitlink.Totals{10: {Up: 12, Down: 17}, 20: {Up: 30, Down: 40}}
	for _, boot := range []string{"one", "one", "two"} {
		if err := storeForwardSamples(ctx, tx, boot, sample); err != nil {
			t.Fatal(err)
		}
	}
	report := &ExitReport{Forwarded: map[int64]exitlink.Totals{10: {Up: 999}, 30: {Up: 101, Down: 50}}}
	for range 2 {
		if err := new(Master).recordExitReport(ctx, tx, 2, report, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[int64]exitlink.Totals{10: {Up: 24, Down: 34}, 20: {Up: 60, Down: 80}, 30: {Up: 101, Down: 50}} {
		var got exitlink.Totals
		if err := tx.QueryRow("SELECT forwarded_up,forwarded_down FROM exit_links WHERE id=?", id).Scan(&got.Up, &got.Down); err != nil || got != want {
			t.Fatalf("link %d forwarded %+v want %+v: %v", id, got, want, err)
		}
	}
}

func TestExitMonitorRotatesUDPBatch(t *testing.T) {
	ctx := t.Context()
	conn := monitorDB(t)
	for id := 1; id <= 9; id++ {
		if _, err := conn.Exec(`INSERT INTO proxies(id,name,proxy) VALUES(?,?, '{"type":"socks5","host":"proxy.example","port":1080}');
			INSERT INTO exit_links(entry_id,proxy_id) VALUES(1,?)`, id, fmt.Sprint(id), id); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.SetSetting(ctx, conn, db.ClashAPIPort, 2053); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(ctx, conn, db.ClashAPISecret, "fixture"); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	m := ExitMonitor{Writer: conn, Reader: conn, now: func() time.Time { return now },
		probe:    func(context.Context, int, string, exitlink.Revision) (bool, error) { return true, nil },
		probeUDP: func(context.Context, string, exitlink.Instance) (bool, error) { return true, nil }}
	for _, want := range []int{8, 9} {
		if err := m.checkLink(ctx); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := conn.QueryRow("SELECT count(*) FROM exit_links WHERE udp_sample IS NOT NULL").Scan(&count); err != nil || count != want {
			t.Fatalf("sampled %d paths, want %d (%v)", count, want, err)
		}
		now = now.Add(exitlink.ProbeEvery)
	}
}

func TestExitMonitorIndependentNetworks(t *testing.T) {
	ctx := t.Context()
	conn := monitorDB(t)
	if _, err := conn.Exec(`INSERT INTO proxies(id,name,proxy) VALUES(17,'test','{"type":"socks5","host":"proxy.example","port":1080}');
		INSERT INTO exit_links(entry_id,proxy_id) VALUES(1,17)`); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(ctx, conn, db.ClashAPIPort, 2053); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(ctx, conn, db.ClashAPISecret, "fixture"); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	tcp, udp := true, false
	applier := &exitMonitorApplier{writer: conn}
	count := 0
	m := ExitMonitor{Writer: conn, Reader: conn, Manager: applier, now: func() time.Time { return now },
		probe:    func(context.Context, int, string, exitlink.Revision) (bool, error) { return tcp, nil },
		probeUDP: func(context.Context, string, exitlink.Instance) (bool, error) { count++; return udp, nil }}
	check := func(advance time.Duration, tcpDown, udpDown bool, wantErr error) {
		t.Helper()
		now = now.Add(advance)
		if err := m.checkLink(ctx); !errors.Is(err, wantErr) {
			t.Fatal(err)
		}
		p, err := db.ReadProbe(ctx, conn, "p:17")
		if err != nil || p.PolicyDown != tcpDown || p.UDP.PolicyDown != udpDown {
			t.Fatalf("wrong applied local policy %+v: %v", p, err)
		}
		var raw sql.NullString
		if err := conn.QueryRow("SELECT udp_sample FROM exit_links WHERE target='p:17'").Scan(&raw); err != nil {
			t.Fatal(err)
		}
		stored, err := db.DecodeUDPSample(raw)
		if err != nil || stored.CheckedAt != p.UDP.CheckedAt || stored.PolicyDown != udpDown {
			t.Fatal("master sample and entry policy differ", err)
		}
	}
	check(0, false, false, nil)
	applier.err = errors.New("apply failed")
	check(exitlink.UDPProbeEvery, false, false, applier.err)
	applier.err = nil
	check(exitlink.ProbeEvery, false, true, nil)
	if count != 2 {
		t.Fatal("retry should use saved observation")
	}
	udp = true
	check(exitlink.UDPProbeEvery, false, false, nil)
	tcp = false
	check(exitlink.ProbeEvery, false, false, nil)
	check(exitlink.ProbeEvery, true, false, nil)
	tcp = true
	check(exitlink.ProbeEvery, false, false, nil)
	if applier.attempts != 5 {
		t.Fatal("extra or missing config transactions", applier.attempts)
	}
	// A gap in sampling restarts the subscription hold without raising a
	// second alert for the same unresolved TCP outage.
	tcp = false
	check(exitlink.ProbeEvery, false, false, nil)
	check(exitlink.ProbeEvery, true, false, nil)
	incident := now.Unix()
	check(exitlink.ProbeExpires+time.Second, true, false, nil)
	var since, alert int64
	if err := conn.QueryRow("SELECT tcp_down_since,incident_at FROM exit_links WHERE target='p:17'").Scan(&since, &alert); err != nil || since != now.Unix() || alert != incident {
		t.Fatal("TCP observation gap affected alert or subscription timing", since, alert, err)
	}

	udp = false
	check(exitlink.UDPProbeEvery, true, false, nil)
	applier.err = errors.New("cannot apply")
	check(exitlink.UDPProbeEvery, true, false, applier.err)
	applier.err = nil
	m.probeUDP = func(context.Context, string, exitlink.Instance) (bool, error) {
		return false, errors.New("probe unavailable")
	}
	check(exitlink.UDPProbeExpires+time.Second, true, false, nil)

}

func TestExitReportNegotiatesUDP(t *testing.T) {
	conn := monitorDB(t)
	ctx := t.Context()
	target := exitlink.Instance{Revision: exitlink.Revision{Target: "p:5", Version: 13}}
	if err := db.SetSetting(ctx, conn, db.AgentExit, exitlink.Configuration{Targets: []exitlink.Instance{target}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	p := exitlink.Probe{}.WithResult(target.Revision, now, true)
	p.UDP = p.UDP.Observe(now, true)
	if err := (ExitMonitor{Writer: conn}).update(ctx, func(ctx context.Context, tx *sql.Tx) error { return db.SaveProbe(ctx, tx, p) }); err != nil {
		t.Fatal(err)
	}
	n := Node{Reader: conn, masterProtocol: UDPProbeProtocol}
	report := n.exitReport(ctx)
	if report == nil || !report.Valid(UDPProbeProtocol) || report.Valid(ExitTargetProtocol) || len(report.Probes) != 1 || report.Probes[0].UDP.CheckedAt == 0 {
		t.Fatal("new node did not report validated UDP state")
	}
	n.masterProtocol = ExitTargetProtocol
	legacy := n.exitReport(ctx)
	if legacy == nil || !legacy.Valid(ExitTargetProtocol) || len(legacy.Probes) != 1 {
		t.Fatal("lost legacy TCP report")
	}
	raw, err := json.Marshal(legacy)
	if err != nil || bytes.Contains(raw, []byte(`"udp"`)) {
		t.Fatal("sent UDP extension to an old master")
	}
}
