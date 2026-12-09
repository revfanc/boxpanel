package singbox

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"

	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/exitlink"
)

func TestExitHealthSwitchPreservesConfigAndRollsBack(t *testing.T) {
	f := newApplyFixture(t)
	ctx := t.Context()
	if _, err := f.conn.Exec(`INSERT INTO proxies(id,name,proxy) VALUES(1,'test','{"type":"socks5","host":"proxy.example.org","port":443}');
INSERT INTO exit_links(entry_id,proxy_id) VALUES(1,1);
INSERT INTO inbounds(tag,port,protocol,options,route_policy,created_at,updated_at) VALUES('hy',8443,'hysteria2','{"sni":"www.bing.com","cert_mode":"self_signed"}','{"default":"p:1","failure":"direct","rules":[]}',0,0)`); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Startup(ctx); err != nil {
		t.Fatal(err)
	}
	cfg, err := db.ReadLocalExit(ctx, f.conn)
	if err != nil || len(cfg.Targets) != 1 {
		t.Fatal("fixture target", err)
	}
	out := cfg.Targets[0]
	path := f.m.exitHealthPath(out)
	orig := readFile(t, f.path)
	healthy := readFile(t, path)
	apply := func(tcp, udp, failCommit bool) error {
		return f.m.ApplyExitProbe(ctx, out, func(ctx context.Context, tx *sql.Tx) error {
			p := exitlink.Probe{Target: out.Target, Version: out.Version, CheckedAt: 100, PolicyDown: tcp, UDP: exitlink.UDPSample{PolicyDown: udp}}
			if err := db.SaveProbe(ctx, tx, p); err != nil {
				return err
			}
			if failCommit {
				_, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys=ON; INSERT INTO user_servers(user_id,server_id) VALUES(900,901)`)
				return err
			}
			return nil
		})
	}
	f.r.commands = nil
	originalRestarts, originalSyncs := f.r.restarts, len(f.fw.calls)
	f.r.checkFail = true
	if err := apply(true, false, false); err == nil || !bytes.Equal(healthy, readFile(t, path)) {
		t.Fatal("unchecked rules became active", err)
	}
	f.r.checkFail = false
	if err := apply(false, true, true); err == nil || !bytes.Equal(healthy, readFile(t, path)) {
		t.Fatal("failed commit changed UDP policy", err)
	}
	if p, err := db.ReadProbe(ctx, f.conn, out.Target); err != nil || p.CheckedAt != 0 {
		t.Fatal("failed probe persisted", err)
	}
	for _, state := range []struct {
		tcp, udp bool
		expected string
	}{{false, true, `["udp"]`}, {true, true, `["tcp","udp"]`}, {true, false, `["tcp"]`}, {false, false, `"rules":[]`}} {
		if err := apply(state.tcp, state.udp, false); err != nil || !strings.Contains(string(readFile(t, path)), state.expected) {
			t.Fatal("wrong live policy", state, err)
		}
	}
	if !bytes.Equal(orig, readFile(t, f.path)) || f.r.restarts != originalRestarts || len(f.fw.calls) != originalSyncs {
		t.Fatal("probe changed shared core or firewall")
	}
	for _, cmd := range f.r.commands {
		if len(cmd) < 2 || cmd[1] != "rule-set" {
			t.Fatal("probe invoked full apply", cmd[0])
		}
	}
	if err := apply(true, false, false); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Startup(ctx); err != nil || !strings.Contains(string(readFile(t, path)), `["tcp"]`) {
		t.Fatal("startup did not restore committed policy", err)
	}
}
