package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func TestServerDetailsMigrationPreservesTrafficAndUnusedTokens(t *testing.T) {
	ctx := t.Context()
	conn, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "v7.db")+"?_pragma=foreign_keys(1)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	legacy := fstest.MapFS{}
	for _, name := range names[:7] {
		data, err := migrations.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		legacy[name] = &fstest.MapFile{Data: data}
	}
	if err := migrate(ctx, conn, legacy); err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn, `INSERT INTO servers (id,name,public_host,status,alert_preferences)
		VALUES (2,'edge','edge.example','online','{"quota_gb":2,"billing_day":4,"interface":"","billing_mode":"out","events":{"server_quota_90":true,"server_quota_80":false}}');
		INSERT INTO users (id,name,uuid,password,sub_token,created_at,traffic_up,traffic_down,traffic_epoch)
		VALUES (1,'legacy','id','secret','token',1,123,456,42);
		INSERT INTO server_user_traffic VALUES (2,1,10,30,40,100,200,123);
		INSERT INTO agent_join_tokens (id,token_hash,name,expires_at) VALUES (5,zeroblob(32),'open',2000000000);`)
	if err := Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	var values [8]int64
	if err := conn.QueryRow(`SELECT epoch,up,down,total_up,total_down,user_epoch,cycle_up,cycle_down FROM server_user_traffic`).
		Scan(&values[0], &values[1], &values[2], &values[3], &values[4], &values[5], &values[6], &values[7]); err != nil || values != [8]int64{10, 30, 40, 100, 200, 42, 0, 0} {
		t.Fatalf("unexpected migrated accounting values: %v, %v", values, err)
	}
	var unused, unknownUptime, unknownMetrics, quota90 bool
	var quota, day int
	if err := conn.QueryRow(`SELECT (SELECT server_id IS NULL FROM agent_join_tokens WHERE id=5),
		uptime IS NULL,monitoring IS NULL,json_extract(alert_preferences,'$.events.server_quota_90'),
		json_extract(alert_preferences,'$.quota_gb'),json_extract(alert_preferences,'$.billing_day') FROM servers WHERE id=2`).
		Scan(&unused, &unknownUptime, &unknownMetrics, &quota90, &quota, &day); err != nil ||
		!unused || !unknownUptime || !unknownMetrics || quota90 || quota != 2 || day != 4 {
		t.Fatalf("invalid migrated availability or preferences: %v %v %v %v %d %d: %v", unused, unknownUptime, unknownMetrics, quota90, quota, day, err)
	}
}

func TestMigrationsIdempotent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "panel.db")
	conn := openTestPath(t, path)
	mustExec(t, conn, `INSERT INTO admins (username, password_hash, created_at) VALUES ('admin', 'hash', 1)`)
	if err := SetSetting(ctx, conn, WebPort, 2053); err != nil {
		t.Fatal(err)
	}
	var appliedAt int64
	if err := conn.QueryRow("SELECT applied_at FROM schema_migrations WHERE version = 1").Scan(&appliedAt); err != nil || appliedAt <= 0 {
		t.Fatalf("migration timestamp = %d, err=%v", appliedAt, err)
	}
	for range 2 {
		if err := Migrate(ctx, conn); err != nil {
			t.Fatal(err)
		}
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	conn = openTestPath(t, path)
	var count int
	var timestamp int64
	if err := conn.QueryRow("SELECT count(*), min(applied_at) FROM schema_migrations").Scan(&count, &timestamp); err != nil || count != CurrentSchema() || timestamp != appliedAt {
		t.Fatalf("migration history changed: count=%d timestamp=%d err=%v", count, timestamp, err)
	}
	if err := conn.QueryRow("SELECT count(*) FROM admins WHERE username = 'admin'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("admin lost on reopen: count=%d err=%v", count, err)
	}
	if got, err := GetSetting(ctx, conn, WebPort); err != nil || got != 2053 {
		t.Fatalf("setting lost on reopen: %d, %v", got, err)
	}
}

func TestMigrationOrderRollbackAndRetry(t *testing.T) {
	ctx := context.Background()
	conn := openTestDB(t)
	mustExec(t, conn, `INSERT INTO settings VALUES ('keep', 'true')`)
	source := fstest.MapFS{}
	for i := 1; i <= CurrentSchema(); i++ {
		source[fmt.Sprintf("migrations/%04d_done.sql", i)] = &fstest.MapFile{Data: []byte("SELECT 1;")}
	}
	source[fmt.Sprintf("migrations/%04d_next.sql", CurrentSchema()+1)] = &fstest.MapFile{
		Data: []byte("CREATE TABLE upgrade_probe (value TEXT); INSERT INTO upgrade_probe VALUES ('before');"),
	}
	last := fmt.Sprintf("migrations/%04d_next.sql", CurrentSchema()+2)
	source[last] = &fstest.MapFile{Data: []byte("UPDATE upgrade_probe SET value = 'after'; INSERT INTO missing_table VALUES (1);")}
	if err := migrate(ctx, conn, source); err == nil || !strings.Contains(err.Error(), last) {
		t.Fatalf("expected contextual migration failure, got %v", err)
	}
	var count int
	if err := conn.QueryRow("SELECT count(*) FROM sqlite_master WHERE name = 'upgrade_probe'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("DDL not rolled back: count=%d err=%v", count, err)
	}
	if err := conn.QueryRow("SELECT count(*) FROM schema_migrations").Scan(&count); err != nil || count != CurrentSchema() {
		t.Fatalf("version not rolled back: count=%d err=%v", count, err)
	}
	source[last].Data = []byte("UPDATE upgrade_probe SET value = 'after';")
	for range 2 {
		if err := migrate(ctx, conn, source); err != nil {
			t.Fatal(err)
		}
	}
	var value string
	if err := conn.QueryRow("SELECT value FROM upgrade_probe").Scan(&value); err != nil || value != "after" {
		t.Fatalf("migration order: value=%q err=%v", value, err)
	}
	if err := conn.QueryRow("SELECT count(*) FROM schema_migrations").Scan(&count); err != nil || count != CurrentSchema()+2 {
		t.Fatalf("versions after retry: count=%d err=%v", count, err)
	}
	if err := conn.QueryRow("SELECT value FROM settings WHERE key = 'keep'").Scan(&value); err != nil || value != "true" {
		t.Fatalf("existing data lost: value=%q err=%v", value, err)
	}
}

func TestMigrationRejectsInvalidSequence(t *testing.T) {
	for name, source := range map[string]fstest.MapFS{
		"no files":  {},
		"gap":       {"migrations/0003_next.sql": {Data: []byte("SELECT 1;")}},
		"bad name":  {"migrations/initial.sql": {Data: []byte("SELECT 1;")}},
		"empty SQL": {"migrations/0001_initial.sql": {Data: []byte(" \n")}},
		"duplicate version": {
			"migrations/0001_first.sql":  {Data: []byte("SELECT 1;")},
			"migrations/0001_second.sql": {Data: []byte("SELECT 1;")},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := migrate(context.Background(), openTestDB(t), source); err == nil {
				t.Fatal("expected invalid migration sequence error")
			}
		})
	}
}

func TestOpenRejectsUnsupportedHistory(t *testing.T) {
	for _, version := range []int{0, CurrentSchema(), CurrentSchema() + 1, 99} {
		path := filepath.Join(t.TempDir(), "panel.db")
		conn := openTestPath(t, path)
		mustExec(t, conn, "DELETE FROM schema_migrations")
		mustExec(t, conn, "INSERT INTO schema_migrations (version,applied_at) VALUES (?,1)", version)
		conn.Close()
		opened, err := Open(context.Background(), path)
		if err == nil {
			opened.Close()
			t.Fatalf("accepted unsupported migration history version %d", version)
		}
	}
}

func TestConcurrentOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "panel.db")
	start := make(chan struct{})
	results := make(chan error, 4)
	for range 4 {
		go func() {
			<-start
			conn, err := Open(context.Background(), path)
			if err == nil {
				err = conn.Close()
			}
			results <- err
		}()
	}
	close(start)
	for range 4 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	conn := openTestPath(t, path)
	var count int
	if err := conn.QueryRow("SELECT count(*) FROM schema_migrations").Scan(&count); err != nil || count != CurrentSchema() {
		t.Fatalf("concurrent migrations: count=%d err=%v", count, err)
	}
}

func TestTrafficMigrationPreservesExistingUser(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")
	conn, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	initial, err := migrations.ReadFile("migrations/0001_initial.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, conn, fstest.MapFS{"migrations/0001_initial.sql": {Data: initial}}); err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn, `INSERT INTO users(name,uuid,password,sub_token,traffic_up,traffic_down,created_at) VALUES('legacy','uuid','password','token',123,456,1)`)
	if err := Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	var up, down, day, at, epoch int64
	if err := conn.QueryRow("SELECT traffic_up,traffic_down,traffic_reset_day,traffic_reset_at,traffic_epoch FROM users").Scan(&up, &down, &day, &at, &epoch); err != nil {
		t.Fatal(err)
	}
	if up != 123 || down != 456 || day != 0 || at != 0 || epoch != 0 {
		t.Fatal(up, down, day, at, epoch)
	}
	for _, day := range []int{-1, 29} {
		if _, err := conn.Exec("UPDATE users SET traffic_reset_day=?", day); err == nil {
			t.Fatal("invalid reset day accepted", day)
		}
	}
	if err := Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
}

func TestAlertsMigrationPreservesUserTrafficAndIdentity(t *testing.T) {
	ctx := context.Background()
	conn, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "v2.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	legacy := fstest.MapFS{}
	for _, filename := range []string{"migrations/0001_initial.sql", "migrations/0002_user_traffic.sql"} {
		data, err := migrations.ReadFile(filename)
		if err != nil {
			t.Fatal(err)
		}
		legacy[filename] = &fstest.MapFile{Data: data}
	}
	if err := migrate(ctx, conn, legacy); err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn, `INSERT INTO users(name,uuid,password,sub_token,created_at,traffic_up,traffic_epoch) VALUES ('legacy','id','secret','token',1,123,42)`)
	if err := Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	var up, epoch, identity int
	if err := conn.QueryRow("SELECT traffic_up,traffic_epoch,alert_identity FROM users").Scan(&up, &epoch, &identity); err != nil || up != 123 || epoch != 42 || identity != 42 {
		t.Fatalf("legacy user changed: %d %d %d, %v", up, epoch, identity, err)
	}
	for _, table := range []string{"server_traffic_samples", "alert_events", "alert_outbox", "alert_attempts"} {
		var count int
		if err := conn.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s not empty after migrating: %d, %v", table, count, err)
		}
	}
}

func TestExitAddressMigrationPreservesDistinctOrigins(t *testing.T) {
	ctx := t.Context()
	conn := legacyServersDB(t)
	migrateToVersion(t, conn, 14)
	mustExec(t, conn, `INSERT INTO servers (id,name,public_host,exit_address) VALUES
		(2,'standard','8.8.8.8','8.8.8.8'),(3,'domain','cdn.example','8.8.4.4'),
		(4,'custom','1.1.1.1','1.0.0.1'),(5,'empty','example.org',''),
		(6,'legacy-v4','1.0.0.2',''),(7,'legacy-v6','2606:4700::1','')`)
	if err := Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int]string{2: "8.8.8.8", 3: "8.8.4.4", 4: "1.0.0.1", 5: "", 6: "1.0.0.2", 7: "2606:4700::1"} {
		var address, detected string
		if err := conn.QueryRow("SELECT exit_address,public_ip FROM servers WHERE id=?", id).Scan(&address, &detected); err != nil || address != want || detected != "" {
			t.Fatalf("server %d address=%s detected=%s err=%v", id, address, detected, err)
		}
	}
}

func migrateToVersion(t *testing.T, conn *sql.DB, version int) {
	t.Helper()
	files, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	old := fstest.MapFS{}
	for _, path := range files[:version] {
		data, err := migrations.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		old[path] = &fstest.MapFile{Data: data}
	}
	if err := migrate(t.Context(), conn, old); err != nil {
		t.Fatal(err)
	}
}

func TestExternalExitMigrationPreservesExistingLinks(t *testing.T) {
	conn := legacyServersDB(t)
	migrateToVersion(t, conn, 16)
	mustExec(t, conn, `INSERT INTO servers(id,name,public_host) VALUES(2,'edge','edge.example.org'),(3,'other','other.example.org');
        INSERT INTO exit_links(id,entry_id,exit_id,revision,port,password,mode,failure,rules,checked_at,available,policy_down,incident_at)
        VALUES(17,1,2,4,20301,printf('%044d',1),'split','direct','{"presets":["ai"]}',123,0,1,117),
        (42,3,2,1,20302,printf('%044d',2),'all','block','{}',0,NULL,0,0);
        DELETE FROM exit_links WHERE id=42;`)
	migrateToVersion(t, conn, 17)
	var preserved bool
	if err := conn.QueryRow(`SELECT id=17 AND exit_id=2 AND revision=4 AND port=20301 AND password=printf('%044d',1)
        AND mode='split' AND failure='direct' AND rules='{"presets":["ai"]}' AND checked_at=123 AND available=0
        AND policy_down=1 AND incident_at=117 AND external_proxy IS NULL FROM exit_links WHERE entry_id=1`).Scan(&preserved); err != nil || !preserved {
		t.Fatal("migration changed a managed link or its health history", err)
	}
	mustExec(t, conn, `INSERT INTO exit_links(entry_id,external_proxy,port,password,mode,failure,rules)
        VALUES(3,'{"type":"http","host":"proxy.example.org","port":443}',443,'','all','block','{}')`)
	var id int64
	if err := conn.QueryRow("SELECT id FROM exit_links WHERE entry_id=3").Scan(&id); err != nil || id <= 42 {
		t.Fatal("migration reused a retired link identity", err)
	}
}

func TestInboundRoutingMigratesExistingLink(t *testing.T) {
	conn, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "v17.db")+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	legacy := fstest.MapFS{}
	for _, name := range names[:17] {
		data, err := migrations.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		legacy[name] = &fstest.MapFile{Data: data}
	}
	if err := migrate(t.Context(), conn, legacy); err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn, `INSERT INTO exit_links(id,entry_id,revision,port,password,external_proxy,mode,failure,rules,checked_at,available,incident_at)
      VALUES(17,1,4,443,'','{"host":"example.org"}','all','block','{}',53,0,21);
      UPDATE sqlite_sequence SET seq=42 WHERE name='exit_links';
      INSERT INTO inbounds(tag,protocol,port,options,created_at,updated_at) VALUES('in','vless_reality',443,'{}',1,1);`)
	migrateToVersion(t, conn, 18)
	var ok bool
	if err := conn.QueryRow(`SELECT name='' AND revision=4 AND checked_at=53 AND incident_at=21 AND available=0 AND json_extract(external_proxy,'$.host')='example.org'
      AND (SELECT route_policy IS NULL FROM inbounds) AND (SELECT seq=42 FROM sqlite_sequence WHERE name='exit_links') FROM exit_links WHERE id=17`).Scan(&ok); err != nil || !ok {
		t.Fatal("existing policy, probe or link identity lost", err)
	}
}

func TestExitTargetMigration(t *testing.T) {
	conn := legacyServersDB(t)
	migrateToVersion(t, conn, 22)
	mustExec(t, conn, `DELETE FROM inbounds; UPDATE servers SET name='home' WHERE id=1;
 INSERT INTO servers(id,name,public_host) VALUES(2,'edge','edge.example.org'),(3,'relay','relay.example.org');
 INSERT INTO shared_outbounds(name,exit_id,failure) VALUES('relay',3,'block');
 INSERT INTO exit_links(id,entry_id,name,exit_id,port,password,mode,failure,rules,revision,checked_at,available) VALUES
 (10,1,'',3,20003,printf('%044d',1),'split','block','{"presets":["ai"]}',8,88,1),
 (11,1,'relay',3,20004,printf('%044d',2),'all','block','{}',1,0,NULL),
 (12,2,'relay',3,20005,printf('%044d',3),'all','direct','{}',3,0,NULL),
 (13,2,'',1,20006,printf('%044d',4),'all','block','{}',5,0,NULL);
 INSERT INTO inbounds(id,server_id,tag,protocol,port,options,created_at,updated_at,route_policy) VALUES
 (1,1,'home','hysteria2',443,'{}',1,1,NULL),(2,2,'edge','hysteria2',443,'{}',1,1,NULL),
 (3,2,'custom','hysteria2',444,'{}',1,1,'{"default":"default","rules":[{"match":{"domains":["movie.example.org"]},"outbound":"relay"},{"match":{"presets":["ai"]},"outbound":"direct"}]}');
 INSERT INTO route_hours VALUES(1,3600,1,'home','default',12,11,0),(1,3600,1,'home','relay',4,5,0),
 (2,3600,2,'edge','fallback/relay',15,16,0),(2,3600,2,'edge','direct',8,4,0);
 INSERT INTO route_meters(inbound_id,inbound_tag,user_id,target) VALUES(1,'home',1,'default');
 INSERT INTO settings VALUES('exit_probe','{"id":10,"revision":8,"checked_at":88,"available":true}');`)
	mustExec(t, conn, `UPDATE exit_links SET incident_at=77 WHERE id=12;
 INSERT INTO shared_outbounds(name,external_proxy,failure) VALUES('office','{"type":"http","host":"one.example","port":80}','direct');
 INSERT INTO exit_links(entry_id,name,external_proxy,port,password,mode,failure,rules) VALUES
 (2,'office','{"port":80,"type":"http","host":"two.example"}',80,'','all','direct','{}'),
 (1,'duplicate','{"host":"one.example","port":80,"type":"http"}',80,'','all','block','{}'),
 (3,'','{"type":"https","host":"default.example","port":443}',443,'','all','direct','{}');
 INSERT INTO inbounds(id,server_id,tag,protocol,port,options,created_at,updated_at,route_policy)
 VALUES(4,2,'direct-failure','hysteria2',445,'{}',1,1,'{"default":"office","rules":[]}'),
 (5,3,'old-default','hysteria2',446,'{}',1,1,NULL);`)
	key := fmt.Sprintf("%x", sha256.Sum256([]byte("server:2:exit_down:77/outbound/12")))
	if _, err := conn.Exec("INSERT INTO alert_events(event_key,server_id,kind,address,username,used,limit_bytes,threshold,deadline,created_at) VALUES(?,2,'exit_down','','',0,0,0,0,88)", key); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"SELECT incident_at=77 AND target='s:3' FROM alert_events WHERE kind='exit_down'",
		"SELECT group_concat(name,',' ORDER BY id)='office,office (edge),relay 默认' FROM proxies",
		"SELECT count(*)=0 FROM sqlite_schema WHERE name='shared_outbounds'",
		"SELECT count(*)=5 FROM exit_links",
		"SELECT json_extract(route_policy,'$.failure')='direct' AND json_extract(route_policy,'$.default')='p:3' FROM inbounds WHERE id=5",
		"SELECT target='s:3' AND revision=8 AND checked_at=88 AND available AND port=20003 AND password=printf('%044d',1) FROM exit_links WHERE id=10",
		"SELECT json_extract(route_policy,'$.default')='direct' AND json_extract(route_policy,'$.rules[0].target')='s:3' AND json_extract(route_policy,'$.rules[0].match.presets[0]')='ai' FROM inbounds WHERE id=1",
		"SELECT json_extract(route_policy,'$.default')='s:1' FROM inbounds WHERE id=2",
		"SELECT json_extract(route_policy,'$.failure')='block' AND json_extract(route_policy,'$.rules[0].target')='s:3' AND json_extract(route_policy,'$.rules[1].target')='direct' FROM inbounds WHERE id=3",
		"SELECT json_extract(route_policy,'$.failure')='direct' AND json_extract(route_policy,'$.default')='p:2' FROM inbounds WHERE id=4",
		"SELECT target='s:3' AND up=16 AND down=16 FROM route_hours WHERE server_id=1",
		"SELECT target='fallback/s:3' FROM route_hours WHERE server_id=2 AND up=15",
		"SELECT target='s:3' FROM route_meters WHERE inbound_id=1",
		"SELECT json_extract(sample,'$.target')=target AND json_extract(sample,'$.revision')=8 FROM target_probes",
	} {
		var ok bool
		if err := conn.QueryRow(q).Scan(&ok); err != nil || !ok {
			t.Fatalf("%s: %v %v", q, ok, err)
		}
	}
}

func TestAgentMigrationRetainsOfflineExitAndPendingTraffic(t *testing.T) {
	conn := legacyServersDB(t)
	migrateToVersion(t, conn, 22)
	mustExec(t, conn, `DELETE FROM inbounds; INSERT OR REPLACE INTO settings VALUES('node_role','"agent"'),('agent_exit','{"outgoing":{"id":45,"revision":3,"mode":"all","failure":"direct","external_proxy":{"type":"https","host":"proxy.example.org","port":443}}}');
 INSERT INTO inbounds(id,tag,protocol,port,options,created_at,updated_at) VALUES(5,'in','hysteria2',443,'{}',1,1);
 INSERT INTO route_hours VALUES(1,3600,5,'in','fallback/default',10,20,1)`)
	if err := Migrate(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	cfg, err := GetSetting(t.Context(), conn, AgentExit)
	if err != nil || len(cfg.Targets) != 1 || cfg.Targets[0].External.Host != "proxy.example.org" || cfg.Routes[5].Failure != "direct" || cfg.Routes[5].Default != cfg.Targets[0].Target {
		t.Fatal("lost offline entry", err)
	}
	var target string
	if err := conn.QueryRow("SELECT target FROM route_hours WHERE pending=1 AND up=10 AND down=20").Scan(&target); err != nil || target != "fallback/"+string(cfg.Targets[0].Target) {
		t.Fatal(target, err)
	}
}
