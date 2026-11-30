package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/revfanc/boxpanel/internal/acme"
	"github.com/revfanc/boxpanel/internal/app"
	"github.com/revfanc/boxpanel/internal/certs"
	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/filelock"
	"github.com/revfanc/boxpanel/internal/firewall"
	"github.com/revfanc/boxpanel/internal/reality"
	"github.com/revfanc/boxpanel/internal/singbox"
)

const testPass = "test-only-passphrase-1234"

type runner struct{}

func (runner) LookPath(s string) (string, error)                      { return s, nil }
func (runner) Run(context.Context, string, ...string) ([]byte, error) { return []byte("active"), nil }

type control struct{}

func (control) Reload(context.Context) error          { return nil }
func (control) Enable(context.Context, string) error  { return nil }
func (control) Start(context.Context, string) error   { return nil }
func (control) Stop(context.Context, string) error    { return nil }
func (control) Restart(context.Context, string) error { return nil }
func (control) State(context.Context, string) (singbox.ServiceState, error) {
	return singbox.ServiceState{Running: true}, nil
}

type firewallStub struct{}

func (firewallStub) Sync(context.Context, firewall.Plan, firewall.Plan) error { return nil }

func fixture(t *testing.T) (string, *sql.DB) {
	t.Helper()
	dir := t.TempDir()
	ctx := context.Background()
	p := app.Paths{DataDir: dir, Database: filepath.Join(dir, "boxpanel.db"), CertFile: filepath.Join(dir, "certs/panel.crt"), KeyFile: filepath.Join(dir, "certs/panel.key")}
	if _, err := app.Initialize(ctx, app.InitOptions{Paths: p, PublicIP: "127.0.0.1", Port: 2053}); err != nil {
		t.Fatal(err)
	}
	conn, err := app.OpenExisting(ctx, p.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	keys, err := reality.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"server_name": "www.example.com", "handshake_server": "www.example.com", "handshake_port": 443, "private_key": keys.PrivateKey, "public_key": keys.PublicKey, "short_ids": []string{"0123456789abcdef"}, "fingerprint": "chrome"})
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO inbounds(id,tag,protocol,port,options,created_at,updated_at) VALUES(1,'reality','vless_reality',443,?,1,1)`, []any{string(raw)}},
		{`INSERT INTO inbounds(id,tag,protocol,port,options,created_at,updated_at) VALUES(2,'hy2','hysteria2',8443,?,1,1)`, []any{`{"sni":"www.bing.com","cert_mode":"self_signed","up_mbps":0,"down_mbps":0,"port_hopping":{"enabled":false,"start":20000,"end":30000}}`}},
		{`INSERT INTO users(name,uuid,password,sub_token,traffic_up,traffic_down,created_at) VALUES('alice','aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa','retained-password','retained-subscription-token',123,456,1)`, nil},
		{`INSERT INTO sessions(id,admin_id,expires_at,created_at) VALUES('revoked-after-restore',1,9999999999,1)`, nil},
		{`INSERT INTO agent_join_tokens (name,token_hash,expires_at) VALUES ('edge',zeroblob(32),9999999999)`, nil},
	} {
		if _, err := conn.ExecContext(ctx, q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	apply(t, conn, dir)
	for _, name := range []string{"sing-box.json.bak", "sing-box.json.pending", "sing-box.json.lock"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("not archived"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, conn
}
func apply(t *testing.T, conn *sql.DB, dir string) []byte {
	t.Helper()
	config := filepath.Join(dir, "sing-box.json")
	m, err := singbox.NewManager(conn, singbox.ApplyOptions{OS: "linux", Config: config, Binary: "/test/sing-box", Runner: runner{}, Controller: control{}, Firewall: firewallStub{}})
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func archive(t *testing.T, conn *sql.DB, dir, pass string) []byte {
	t.Helper()
	b, err := Create(context.Background(), conn, filepath.Join(dir, "certs"), "test-version", pass, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func decoded(t *testing.T, b []byte, pass string) Archive {
	t.Helper()
	a, err := Decode(b, pass, false)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestBackupPreservesPanelFallbackKey(t *testing.T) {
	dir, conn := fixture(t)
	openPanel := func(dir string, conn *sql.DB) string {
		t.Helper()
		certDir := filepath.Join(dir, "certs")
		manager, err := acme.New(t.Context(), conn, acme.Options{
			Dir: certDir, CertFile: filepath.Join(certDir, "panel.crt"), KeyFile: filepath.Join(certDir, "panel.key"),
		})
		if err != nil {
			t.Fatal(err)
		}
		pin, err := manager.FallbackPin()
		if err != nil {
			t.Fatal(err)
		}
		return pin
	}
	pin := openPanel(dir, conn)
	a := decoded(t, archive(t, conn, dir, testPass), testPass)
	name := "certs/" + certs.PanelFallbackKeyFile
	key := a.Files[name]
	if _, got, err := certs.ParsePanelFallbackKey(key); err != nil || got != pin {
		t.Fatal("backup omitted the expected fallback key", err)
	}
	parent := t.TempDir()
	stage, err := Stage(t.Context(), a, parent)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := db.Open(t.Context(), filepath.Join(stage, "boxpanel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	info, err := os.Stat(filepath.Join(stage, name))
	if err != nil || info.Mode().Perm() != 0600 || openPanel(stage, restored) != pin {
		t.Fatal("restore changed the fallback key or permissions", err)
	}
	delete(a.Files, name)
	if _, err := Stage(t.Context(), a, parent); !errors.Is(err, ErrInvalid) {
		t.Fatal("restore accepted missing fallback key", err)
	}
	replacement, err := certs.GenerateTLSKey()
	if err != nil {
		t.Fatal(err)
	}
	a.Files[name], err = certs.EncodeTLSKey(replacement)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Stage(t.Context(), a, parent); !errors.Is(err, ErrInvalid) {
		t.Fatal("restore accepted a different fallback key", err)
	}
}

func TestRoundTripPreservesIdentityAndConfig(t *testing.T) {
	dir, conn := fixture(t)
	before, _ := os.ReadFile(filepath.Join(dir, "sing-box.json"))
	encrypted := archive(t, conn, dir, testPass)
	if bytes.Contains(encrypted, []byte("retained-password")) {
		t.Fatal("unencrypted credential")
	}
	a := decoded(t, encrypted, testPass)
	if len(a.Files) < 5 || a.Manifest.Schema != db.CurrentSchema() {
		t.Fatal("incomplete backup")
	}
	for n := range a.Files {
		if n != "boxpanel.db" && !strings.HasPrefix(n, "certs/") {
			t.Fatalf("unexpected backup file %s", n)
		}
	}
	stage, err := Stage(context.Background(), a, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(stage)
	restored, err := db.Open(context.Background(), filepath.Join(stage, "boxpanel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	for _, table := range []string{"admins", "users", "inbounds", "servers", "settings", "schema_migrations"} {
		dump := func(c *sql.DB) [][]any {
			order := "id"
			if table == "settings" {
				order = "key"
			}
			if table == "schema_migrations" {
				order = "version"
			}
			rows, e := c.Query("SELECT * FROM " + table + " ORDER BY " + order)
			if e != nil {
				t.Fatal(e)
			}
			defer rows.Close()
			cols, _ := rows.Columns()
			var result [][]any
			for rows.Next() {
				values := make([]any, len(cols))
				dest := make([]any, len(cols))
				for i := range values {
					dest[i] = &values[i]
				}
				if e = rows.Scan(dest...); e != nil {
					t.Fatal(e)
				}
				result = append(result, values)
			}
			return result
		}
		if !reflect.DeepEqual(dump(conn), dump(restored)) {
			t.Fatalf("%s changed", table)
		}
	}
	var count int
	if err = restored.QueryRow("SELECT count(*) FROM sessions").Scan(&count); err != nil || count != 0 {
		t.Fatal("sessions survived")
	}
	if err = restored.QueryRow("SELECT count(*) FROM agent_join_tokens").Scan(&count); err != nil || count != 0 {
		t.Fatal("one-time join tokens survived restore")
	}
	for name, want := range a.Files {
		if name == "boxpanel.db" {
			continue
		}
		got, e := os.ReadFile(filepath.Join(stage, name))
		if e != nil || !bytes.Equal(got, want) {
			t.Fatalf("certificate changed: %s", name)
		}
	}
	after := apply(t, restored, stage)
	if !bytes.Equal(before, bytes.ReplaceAll(after, []byte(stage), []byte(dir))) {
		t.Fatal("generated config changed")
	}
}

func TestAuthenticatedArchiveRejectsDamage(t *testing.T) {
	dir, conn := fixture(t)
	b := archive(t, conn, dir, testPass)
	if _, err := Decode(b, "incorrect-passphrase-123", true); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	// Header/salt/nonce/payload/tag and truncated footer are all authenticated.
	for _, i := range []int{0, len(magic) - 1, len(magic), len(magic) + 16, len(b) / 2, len(b) - 1} {
		bad := bytes.Clone(b)
		bad[i] ^= 1
		if _, err := Decode(bad, testPass, true); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted corruption at %d: %v", i, err)
		}
	}
	for _, n := range []int{0, 1, len(magic), len(b) - 1, len(b) / 2} {
		if _, err := Decode(b[:n], testPass, true); err == nil {
			t.Fatalf("accepted truncation %d", n)
		}
	}
	other := archive(t, conn, dir, testPass)
	if bytes.Equal(b, other) {
		t.Fatal("reused nonce/salt")
	}
	if _, err := Decode(archive(t, conn, dir, ""), "", true); err == nil {
		t.Fatal("HTTP accepts plaintext")
	}
}

func rawTar(t *testing.T, headers []*tar.Header, payloads [][]byte) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for i, h := range headers {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if len(payloads) > i {
			if _, err := tw.Write(payloads[i]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
func TestArchiveEntryAndManifestValidation(t *testing.T) {
	for _, name := range []string{"../outside", "/absolute", "certs/../../outside", "certs/../outside", "certs/a/b", "certs/./a", "certs\\a", "C:/file", "sing-box.json"} {
		t.Run(name, func(t *testing.T) {
			b := rawTar(t, []*tar.Header{{Name: name, Mode: 0600, Typeflag: tar.TypeReg}}, nil)
			if _, err := Decode(b, "", false); err == nil {
				t.Fatal("unsafe name accepted")
			}
		})
	}
	for _, kind := range []byte{tar.TypeSymlink, tar.TypeLink, tar.TypeDir, tar.TypeChar, tar.TypeFifo} {
		b := rawTar(t, []*tar.Header{{Name: "certs/link", Typeflag: kind, Linkname: "../outside", Mode: 0600}}, nil)
		if _, err := Decode(b, "", false); err == nil {
			t.Fatal("link/special accepted")
		}
	}
	missing := rawTar(t, []*tar.Header{{Name: "boxpanel.db", Typeflag: tar.TypeReg, Mode: 0600, Size: 1}}, [][]byte{{1}})
	if _, err := Decode(missing, "", false); err == nil {
		t.Fatal("missing manifest accepted")
	}
	duplicate := rawTar(t, []*tar.Header{{Name: "manifest.json", Typeflag: tar.TypeReg}, {Name: "manifest.json", Typeflag: tar.TypeReg}}, nil)
	if _, err := Decode(duplicate, "", false); err == nil {
		t.Fatal("duplicate accepted")
	}
	dir, conn := fixture(t)
	a := decoded(t, archive(t, conn, dir, ""), "")
	a.Files["boxpanel.db"][0] ^= 1
	b, err := pack(a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Decode(b, "", false); err == nil {
		t.Fatal("bad SHA accepted")
	}
	plain := archive(t, conn, dir, "")
	for _, b := range [][]byte{plain[:len(plain)-1], append(bytes.Clone(plain), 1), append(bytes.Clone(plain), plain...)} {
		if _, err := Decode(b, "", false); err == nil {
			t.Fatal("gzip truncation/trailing data accepted")
		}
	}
}

func TestSchemaValidationAndOldMigration(t *testing.T) {
	dir, conn := fixture(t)
	a := decoded(t, archive(t, conn, dir, ""), "")
	a.Manifest.Schema = db.CurrentSchema() + 1
	if _, err := Stage(context.Background(), a, t.TempDir()); !errors.Is(err, ErrNewer) {
		t.Fatal(err)
	}
	a.Manifest.Schema = 1
	if _, err := Stage(context.Background(), a, t.TempDir()); !errors.Is(err, ErrInvalid) {
		t.Fatal("manifest/schema mismatch", err)
	}
	a.Files["boxpanel.db"] = legacySnapshot(t, conn, 1)
	stage, err := Stage(context.Background(), a, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(stage)
	migrated, err := db.Open(context.Background(), filepath.Join(stage, "boxpanel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	var day int
	if err = migrated.QueryRow("SELECT traffic_reset_day FROM users").Scan(&day); err != nil || day != 0 {
		t.Fatal("old migration failed", err)
	}
}

func TestRestoreRollbackAtEachStep(t *testing.T) {
	for _, failure := range []string{"none", "stop", "apply", "start", "recover"} {
		t.Run(failure, func(t *testing.T) {
			parent := t.TempDir()
			target := filepath.Join(parent, "data")
			stage := filepath.Join(parent, "stage")
			for _, dir := range []string{target, stage} {
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			os.WriteFile(filepath.Join(target, "identity"), []byte("old"), 0600)
			os.WriteFile(filepath.Join(stage, "identity"), []byte("new"), 0600)
			stops, recovered := 0, false
			hooks := Hooks{Stop: func(context.Context) error {
				stops++
				if failure == "stop" && stops == 1 {
					return errors.New("stop")
				}
				return nil
			}, Apply: func(context.Context) error {
				b, e := os.ReadFile(filepath.Join(target, "identity"))
				if e != nil || string(b) != "new" {
					t.Fatal("apply before swap")
				}
				if failure == "apply" || failure == "recover" {
					return errors.New("apply")
				}
				return nil
			}, Start: func(context.Context) error {
				if failure == "start" {
					return errors.New("start")
				}
				return nil
			}, Recover: func(ctx context.Context, exists bool) error {
				recovered = true
				if !exists || ctx.Err() != nil {
					t.Fatal("bad recovery context")
				}
				if failure == "recover" {
					return errors.New("recover")
				}
				return nil
			}}
			saved, err := Restore(context.Background(), target, stage, hooks)
			b, e := os.ReadFile(filepath.Join(target, "identity"))
			if e != nil {
				t.Fatal(e)
			}
			if failure == "none" {
				if err != nil || string(b) != "new" || recovered {
					t.Fatal(err)
				}
				old, _ := os.ReadFile(filepath.Join(saved, "identity"))
				if string(old) != "old" {
					t.Fatal("lost original")
				}
			} else {
				if err == nil || string(b) != "old" || !recovered {
					t.Fatal("rollback failed", err)
				}
			}
		})
	}
}

// A restore killed by older versions left an empty lock directory; a running
// restore must still be refused, and a finished one must leave no lock behind.
func TestRestoreLockLegacyDirectoryAndBusy(t *testing.T) {
	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	stage := filepath.Join(parent, "stage")
	for _, dir := range []string{stage, target + ".restore-lock"} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	ok := func(context.Context) error { return nil }
	hooks := Hooks{Stop: ok, Apply: ok, Start: ok, Recover: func(context.Context, bool) error { return nil }}
	if _, err := Restore(context.Background(), target, stage, hooks); err != nil {
		t.Fatalf("legacy lock directory blocked restore: %v", err)
	}
	if _, err := os.Lstat(target + ".restore-lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("restore left its lock behind: %v", err)
	}

	release, err := filelock.TryAcquire(target + ".restore-lock")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	stage2 := filepath.Join(parent, "stage2")
	if err := os.Mkdir(stage2, 0700); err != nil {
		t.Fatal(err)
	}
	stopped := false
	busy := hooks
	busy.Stop = func(context.Context) error { stopped = true; return nil }
	if _, err := Restore(context.Background(), target, stage2, busy); err == nil || stopped {
		t.Fatalf("concurrent restore ran: err=%v stopped=%v", err, stopped)
	}
}

func TestAutomaticRotationAndFailureStatus(t *testing.T) {
	dir, conn := fixture(t)
	s := Service{DB: conn, DataDir: dir, Version: "test"}
	now := time.Now().UTC()
	for i := 0; i < 10; i++ {
		if err := s.Tick(context.Background(), now.AddDate(0, 0, i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Tick(context.Background(), now.AddDate(0, 0, 9)); err != nil {
		t.Fatal(err)
	}
	names, err := filepath.Glob(filepath.Join(dir, "backups/boxpanel-auto-*.tar.gz"))
	if err != nil || len(names) != 7 {
		t.Fatal(len(names), err)
	}
	for _, n := range names {
		info, _ := os.Stat(n)
		if info.Mode().Perm() != 0600 {
			t.Fatal("unsafe file mode")
		}
	}
	info, _ := os.Stat(filepath.Join(dir, "backups"))
	if info.Mode().Perm() != 0700 {
		t.Fatal("unsafe directory mode")
	}
	status, err := s.Status()
	if err != nil || status.Result != "success" || status.LastSuccess != now.AddDate(0, 0, 9).Unix() {
		t.Fatal(status, err)
	}
	conn.Close()
	if err := s.Tick(context.Background(), now.AddDate(0, 0, 10)); err == nil {
		t.Fatal("missing failure")
	}
	failed, err := s.Status()
	if err != nil || failed.Result != "failed" || failed.LastSuccess != status.LastSuccess {
		t.Fatal(failed, err)
	}
	names, _ = filepath.Glob(filepath.Join(dir, "backups/boxpanel-auto-*.tar.gz"))
	if len(names) != 7 {
		t.Fatal("failed attempt pruned backups")
	}
}
func TestBackupRejectsLinksAndOutputOverwrite(t *testing.T) {
	dir, conn := fixture(t)
	outside := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(outside, []byte("outside"), 0600)
	if err := os.Symlink(outside, filepath.Join(dir, "certs/link")); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(context.Background(), conn, filepath.Join(dir, "certs"), "test", "", time.Now()); err == nil {
		t.Fatal("symlink archived")
	}
	output := filepath.Join(t.TempDir(), "out")
	if err := os.Symlink(outside, output); err != nil {
		t.Fatal(err)
	}
	if err := WriteNew(output, []byte("overwrite")); err == nil {
		t.Fatal("followed output symlink")
	}
	b, _ := os.ReadFile(outside)
	if string(b) != "outside" {
		t.Fatal("outside modified")
	}
}
func TestPinnedMaterialMissingOrModified(t *testing.T) {
	dir, conn := fixture(t)
	a := decoded(t, archive(t, conn, dir, ""), "")
	for name := range a.Files {
		if strings.HasPrefix(name, "certs/hy2-") && strings.HasSuffix(name, ".crt") {
			delete(a.Files, name)
			delete(a.Manifest.Files, name)
			if _, err := Stage(context.Background(), a, t.TempDir()); err == nil {
				t.Fatal("missing pinned certificate accepted")
			}
			return
		}
	}
	t.Fatal("no pinned material")
}

func TestSnapshotWaitsForWriterAndCapturesOneCommit(t *testing.T) {
	dir, conn := fixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	writer, err := db.Open(ctx, filepath.Join(dir, "boxpanel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "UPDATE users SET traffic_up=1000,traffic_down=2000"); err != nil {
		t.Fatal(err)
	}
	done := make(chan []byte, 1)
	errs := make(chan error, 1)
	go func() {
		b, e := Create(ctx, conn, filepath.Join(dir, "certs"), "test", "", time.Now())
		done <- b
		errs <- e
	}()
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	b := <-done
	if err = <-errs; err != nil {
		t.Fatal(err)
	}
	a := decoded(t, b, "")
	stage, err := Stage(ctx, a, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(stage)
	restored, err := db.Open(ctx, filepath.Join(stage, "boxpanel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	var up, down int64
	if err = restored.QueryRow("SELECT traffic_up,traffic_down FROM users").Scan(&up, &down); err != nil {
		t.Fatal(err)
	}
	if !(up == 123 && down == 456) && !(up == 1000 && down == 2000) {
		t.Fatal("torn snapshot")
	}
}

func TestRevisionedHysteriaMaterialRoundTrip(t *testing.T) {
	dir, conn := fixture(t)
	revision := strings.Repeat("A", 43)
	pairs, err := filepath.Glob(filepath.Join(dir, "certs", "hy2-*"))
	if err != nil || len(pairs) != 2 {
		t.Fatal(len(pairs), err)
	}
	for _, f := range pairs {
		ext := filepath.Ext(f)
		if err := os.Rename(f, strings.TrimSuffix(f, ext)+"-"+revision+ext); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := conn.Exec("UPDATE inbounds SET agent_cert_id=? WHERE protocol='hysteria2'", revision); err != nil {
		t.Fatal(err)
	}
	a := decoded(t, archive(t, conn, dir, ""), "")
	if _, err := Stage(t.Context(), a, t.TempDir()); err != nil {
		t.Fatal(err)
	}
}

func TestLargeDatabaseBackupRestoreAndMigration(t *testing.T) {
	ctx := t.Context()
	dir, conn := fixture(t)
	// Incompressible rows exercise the old wire limit as well as the SQLite limit.
	if _, err := conn.Exec(`CREATE TABLE sample_payload(id INTEGER PRIMARY KEY,data BLOB);
 WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<66)
 INSERT INTO sample_payload SELECT n,randomblob(1048576) FROM seq;
 INSERT INTO sample_payload VALUES(67,zeroblob(31457280))`); err != nil {
		t.Fatal(err)
	}
	var marker string
	if err := conn.QueryRow("SELECT hex(substr(data,1,32)) FROM sample_payload WHERE id=66").Scan(&marker); err != nil {
		t.Fatal(err)
	}
	temp := t.TempDir()
	file, err := os.Create(filepath.Join(temp, "migration.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteSnapshot(ctx, file, conn, filepath.Join(dir, "certs"), "test", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	info, err := file.Stat()
	if err != nil || info.Size() <= 64<<20 {
		t.Fatal("fixture below legacy transfer limit", err)
	}
	stage, _, err := StageSnapshot(ctx, temp, file)
	file.Close()
	if err != nil {
		t.Fatal(err)
	}
	check := func(path string) {
		t.Helper()
		db, err := app.OpenExisting(ctx, filepath.Join(path, "boxpanel.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var got string
		var size int64
		if err := db.QueryRow("SELECT sum(length(data)),(SELECT hex(substr(data,1,32)) FROM sample_payload WHERE id=66) FROM sample_payload").Scan(&size, &got); err != nil || size != 96<<20 || got != marker {
			t.Fatal(size, err)
		}
	}
	check(stage)
	data, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := Encrypt(data, testPass)
	if err != nil {
		t.Fatal(err)
	}
	restored, _, err := StageEncoded(ctx, temp, encrypted, testPass, true)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(temp, "restored")
	ok := func(context.Context) error { return nil }
	if _, err := Restore(ctx, target, restored, Hooks{Stop: ok, Apply: ok, Start: ok, Recover: func(context.Context, bool) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	check(target)
}
