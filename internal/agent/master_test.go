package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/revfanc/boxpanel/internal/alerts"
	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/exitlink"
	"github.com/revfanc/boxpanel/internal/singbox"
)

func TestConcurrentRegistrationConsumesTokenOnce(t *testing.T) {
	ctx := t.Context()
	conn, err := db.Open(ctx, filepath.Join(t.TempDir(), "master.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	master := NewMaster(conn, nil, nil)
	issued, token, err := master.IssueToken(ctx, "edge")
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 8)
	var workers sync.WaitGroup
	for range cap(results) {
		public, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		workers.Go(func() {
			<-start
			_, err := master.Register(ctx, Registration{
				Token: token, PublicKey: encoding.EncodeToString(public), Hostname: "edge", Version: "test",
			}, "8.8.8.8")
			results <- err
		})
	}
	close(start)
	workers.Wait()
	close(results)
	succeeded := 0
	for err := range results {
		switch err {
		case nil:
			succeeded++
		case ErrUnauthorized:
		default:
			t.Fatal(err)
		}
	}
	if succeeded != 1 {
		t.Fatalf("successful registrations = %d", succeeded)
	}
	var servers int
	var id int64
	if err := conn.QueryRow(`SELECT count(*),min(id) FROM servers WHERE name='edge' AND status='pending'`).Scan(&servers, &id); err != nil || servers != 1 {
		t.Fatal("unexpected registration transaction result", servers, id, err)
	}
	meta, err := master.Token(ctx, issued.ID)
	if err != nil || meta.ServerID == nil || *meta.ServerID != id {
		t.Fatal("consumed token is not linked to the winning server", meta, err)
	}
	if tokens, err := master.Tokens(ctx); err != nil || len(tokens) != 0 {
		t.Fatal("consumed token is still available", tokens, err)
	}
}

func TestExitLivenessOnlyUpdatesMonitoring(t *testing.T) {
	ctx := t.Context()
	conn := monitorDB(t)
	now := time.Unix(1000, 0)
	clock := func() time.Time { return now }
	master := NewMaster(conn, conn, clock)
	alertsService := alerts.New(conn, conn, alerts.Options{Now: clock})
	master.OnAvailability = alertsService.ServerAvailability
	master.OnCoreSample = alertsService.NodeCoreSample
	applier := &exitMonitorApplier{writer: conn}
	master.ExitApplier = applier

	if err := db.SetSetting(ctx, conn, db.BlockBittorrent, true); err != nil {
		t.Fatal(err)
	}
	key, err := exitlink.NewPassword()
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec(`UPDATE servers SET exit_address='9.9.9.9' WHERE is_local;
 INSERT INTO servers(id,name,public_host,exit_address,agent_public_key,protocol,status,last_seen_at,singbox_active) VALUES
 (2,'relay','relay.test','8.8.8.8','relay-key',8,'online',1000,1),(3,'entry','entry.test','1.1.1.1','entry-key',8,'online',NULL,1);
 INSERT INTO proxies(name,proxy) VALUES('proxy','{"type":"https","host":"proxy.test","port":443}');
 INSERT INTO exit_links(entry_id,exit_id,port,password) VALUES(1,2,20000,?),(3,2,20001,?);
 INSERT INTO exit_links(entry_id,proxy_id) VALUES(3,1);
 INSERT INTO inbounds(server_id,tag,protocol,port,options,created_at,updated_at,route_policy) VALUES
 (1,'local','hysteria2',443,'{}',1,1,'{"default":"s:2","failure":"block"}'),
 (3,'remote','hysteria2',443,'{}',1,1,'{"default":"p:1","rules":[{"target":"s:2","match":{"presets":["ai"]}}],"failure":"direct"}');
 UPDATE exit_links SET checked_at=123,available=1,exit_ip='8.8.8.8';
 INSERT INTO target_probes VALUES('s:2','{"target":"s:2","revision":1,"available":true,"checked_at":123,"failures":1}');`, key, key)
	if err != nil {
		t.Fatal(err)
	}
	relay := authenticated{2, "relay-key"}
	entry := authenticated{3, "entry-key"}
	desired := func(id authenticated) Desired {
		t.Helper()
		d, err := master.Desired(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	entryBefore, relayBefore := desired(entry), desired(relay)
	localBefore, err := db.ReadLocalExit(ctx, conn)
	if err != nil || len(localBefore.Targets) != 1 || entryBefore.Exit == nil || len(entryBefore.Exit.Targets) != 2 || relayBefore.Exit == nil || len(relayBefore.Exit.Incoming) != 2 {
		t.Fatal("missing exit paths in initial snapshots", err)
	}
	check := func(status string, active bool, events string) {
		t.Helper()
		local, err := db.ReadLocalExit(ctx, conn)
		if err != nil || !reflect.DeepEqual(local, localBefore) || !reflect.DeepEqual(desired(entry), entryBefore) || !reflect.DeepEqual(desired(relay), relayBefore) || applier.attempts != 0 {
			t.Fatal("liveness changed desired generation, target revision, dial parameters or local Apply count", err)
		}
		var probes int
		if err := conn.QueryRow("SELECT count(*) FROM exit_links WHERE checked_at=123 AND available=1 AND policy_down=0 AND exit_ip='8.8.8.8'").Scan(&probes); err != nil || probes != 3 {
			t.Fatal("entry probes changed", err)
		}
		localProbe, err := db.ReadProbe(ctx, conn, "s:2")
		if err != nil || localProbe.CheckedAt != 123 || localProbe.Failures != 1 {
			t.Fatal("local probe history changed", err)
		}
		var gotStatus, gotEvents string
		var gotActive bool
		if err := conn.QueryRow("SELECT status,singbox_active FROM servers WHERE id=2").Scan(&gotStatus, &gotActive); err != nil || gotStatus != status || gotActive != active {
			t.Fatal("incorrect relay monitoring state", gotStatus, gotActive, err)
		}
		if err := conn.QueryRow("SELECT coalesce(group_concat(server_id||'/'||kind,',' ORDER BY kind),'') FROM alert_events").Scan(&gotEvents); err != nil || gotEvents != events {
			t.Fatalf("events %q, want %q: %v", gotEvents, events, err)
		}
	}
	now = now.Add(OfflineAfter + time.Second)
	for range 2 {
		if err := master.MarkOffline(ctx); err != nil {
			t.Fatal(err)
		}
		check("offline", true, "2/server_offline")
	}
	beat := func(active bool) {
		t.Helper()
		now = now.Add(HeartbeatInterval)
		reply, err := master.RecordHeartbeat(ctx, relay, Heartbeat{Protocol: ExitTargetProtocol, SingboxActive: active, PublicIP: "8.8.8.8"})
		if err != nil || reply.DesiredGeneration != relayBefore.Generation {
			t.Fatal("unexpected heartbeat generation", reply.DesiredGeneration, err)
		}
	}
	const contact = "2/server_offline,2/server_recovered"
	beat(true)
	check("online", true, contact)
	beat(false)
	check("online", false, contact)
	for range 2 {
		beat(false)
		check("online", false, "2/core_down,"+contact)
	}
	beat(true)
	check("online", true, "2/core_down,2/core_recovered,"+contact)
}

func TestExitRequiresProtocolEight(t *testing.T) {
	ctx := t.Context()
	conn := monitorDB(t)
	if err := db.SetSetting(ctx, conn, db.BlockBittorrent, true); err != nil {
		t.Fatal(err)
	}
	_, err := conn.Exec(`INSERT INTO servers(id,name,public_host,status,protocol,agent_public_key,exit_used) VALUES(2,'old','','online',7,'edge-key',1),(3,'plain','','online',2,'plain-key',0);
 INSERT INTO proxies(name,proxy) VALUES('proxy','{"type":"https","host":"proxy.example.org","port":443}');
 INSERT INTO exit_links(entry_id,proxy_id) VALUES(2,1)`)
	if err != nil {
		t.Fatal(err)
	}
	master := NewMaster(conn, conn, nil)
	edge := authenticated{2, "edge-key"}
	if _, err := master.Desired(ctx, edge); !errors.Is(err, ErrAgentUpgradeRequired) {
		t.Fatal("old node received an actionable desired state", err)
	}
	if d, err := master.Desired(ctx, authenticated{3, "plain-key"}); err != nil || d.Exit != nil {
		t.Fatal("ordinary protocol 2 synchronization failed", err)
	}
	if _, err := conn.Exec("UPDATE servers SET protocol=8 WHERE id=2"); err != nil {
		t.Fatal(err)
	}
	d, err := master.Desired(ctx, edge)
	if err != nil || d.Exit == nil || len(d.Exit.Targets) != 1 {
		t.Fatal("upgraded node did not receive its path", err)
	}
}

func TestRouteUsageDeduplicatesAbsoluteReports(t *testing.T) {
	ctx := t.Context()
	conn := monitorDB(t)
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	now := time.Now().Truncate(time.Hour)
	batch := []RouteUsage{{Bucket: now.Unix(), InboundID: 1, Tag: "entry", Target: "fallback/p:91", Up: 12, Down: 3}, {Bucket: now.Unix(), InboundID: 1, Tag: "entry", Target: "fallback/p:92", Up: 5, Down: 8}}
	for range 2 {
		if err := storeRouteReport(ctx, tx, 1, now, batch); err != nil {
			t.Fatal(err)
		}
	}
	batch[0].Down += 2
	if err := storeRouteReport(ctx, tx, 1, now, batch); err != nil {
		t.Fatal(err)
	}
	var up, down int64
	if err := tx.QueryRow("SELECT up,down FROM route_hours WHERE target='fallback/p:91'").Scan(&up, &down); err != nil || up != 12 || down != 5 {
		t.Fatal(up, down, err)
	}
}

// countingApplier applies exit mutations like the real manager but only counts
// attempts, so the test can prove where the work ran.
type countingApplier struct {
	writer   *sql.DB
	attempts atomic.Int64
	err      error
}

func (a *countingApplier) Apply(ctx context.Context, mutation singbox.Mutation) error {
	a.attempts.Add(1)
	if a.err != nil {
		return a.err
	}
	return ExitMonitor{Writer: a.writer}.update(ctx, mutation)
}

// pendingExitDB leaves one link whose configuration reason has not reached the
// applied state yet, which is exactly what a heartbeat used to reconcile inline.
func pendingExitDB(t *testing.T) *sql.DB {
	t.Helper()
	conn := monitorDB(t)
	password, err := exitlink.NewPassword()
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec(`INSERT INTO servers(id,name,public_host,agent_public_key,protocol,status,singbox_active) VALUES
 (2,'exit','','exit-key',8,'online',1),(3,'agent','agent.test','agent-key',8,'online',1);
 INSERT INTO exit_links(entry_id,exit_id,port,password) VALUES(1,2,20000,?)`, password)
	if err != nil {
		t.Fatal(err)
	}
	var pending bool
	if err := conn.QueryRow("SELECT EXISTS(SELECT 1 FROM exit_instance_state v JOIN exit_links l ON l.id=v.id WHERE v.reason<>l.unavailable)").Scan(&pending); err != nil || !pending {
		t.Fatal("test fixture has no pending exit state", err)
	}
	return conn
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestHeartbeatDefersPendingExitApply(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn := pendingExitDB(t)
	master := NewMaster(conn, conn, nil)
	applier := &countingApplier{writer: conn}
	master.ExitApplier = applier
	logger := slog.New(slog.DiscardHandler)

	// No worker is running yet: a heartbeat that applied inline would show up
	// here and would also hand its own 10s deadline to the apply.
	reply, err := master.RecordHeartbeat(ctx, authenticated{3, "agent-key"}, Heartbeat{Protocol: ExitTargetProtocol, SingboxActive: true})
	if err != nil {
		t.Fatal("heartbeat failed on pending exit state", err)
	}
	if reply.DesiredGeneration == 0 {
		t.Fatal("heartbeat reply lost its generation")
	}
	if n := applier.attempts.Load(); n != 0 {
		t.Fatalf("heartbeat applied the exit change inline %d times", n)
	}

	done := make(chan struct{})
	go func() { defer close(done); master.Run(ctx, logger) }()
	waitFor(t, "background exit apply", func() bool {
		var unavailable string
		if err := conn.QueryRow("SELECT unavailable FROM exit_links").Scan(&unavailable); err != nil {
			return false
		}
		return unavailable == "address_required"
	})
	if n := applier.attempts.Load(); n != 1 {
		t.Fatalf("background reconciler applied %d times", n)
	}
	cancel()
	<-done
}

func TestFailedExitApplyBacksOffInsteadOfRetryingPerHeartbeat(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn := pendingExitDB(t)
	master := NewMaster(conn, conn, nil)
	applier := &countingApplier{writer: conn, err: errors.New("apply failed")}
	master.ExitApplier = applier
	done := make(chan struct{})
	go func() { defer close(done); master.Run(ctx, slog.New(slog.DiscardHandler)) }()

	if _, err := master.RecordHeartbeat(ctx, authenticated{3, "agent-key"}, Heartbeat{Protocol: ExitTargetProtocol, SingboxActive: true}); err != nil {
		t.Fatal("a failing apply must not fail the heartbeat", err)
	}
	waitFor(t, "first failed apply", func() bool { return applier.attempts.Load() == 1 })
	// Heartbeats keep arriving while the master is between retries; they must
	// not turn into extra applies.
	for range 3 {
		master.signalReconcile()
	}
	time.Sleep(300 * time.Millisecond)
	if n := applier.attempts.Load(); n != 1 {
		t.Fatalf("failed apply ran %d times instead of backing off", n)
	}
	waitFor(t, "retry without another heartbeat", func() bool { return applier.attempts.Load() >= 2 })
	cancel()
	<-done
}

func TestReconcileRespectsMigrationGate(t *testing.T) {
	conn := pendingExitDB(t)
	m := NewMaster(conn, conn, nil)
	a := &countingApplier{writer: conn}
	m.ExitApplier = a
	m.Maintenance = func(context.Context) (func(), bool) { return nil, false }
	if err := m.reconcilePending(t.Context()); err == nil || a.attempts.Load() != 0 {
		t.Fatalf("frozen apply: %v, %d", err, a.attempts.Load())
	}
	released := false
	m.Maintenance = func(context.Context) (func(), bool) { return func() { released = true }, true }
	if err := m.reconcilePending(t.Context()); err != nil || !released || a.attempts.Load() != 1 {
		t.Fatalf("unfrozen apply: %v, %d", err, a.attempts.Load())
	}
}
