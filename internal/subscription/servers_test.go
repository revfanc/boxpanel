package subscription

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/revfanc/boxpanel/internal/exitlink"
)

func TestVLESSSubscriptionExitUDP(t *testing.T) {
	_, store := publicFixture(t)
	for _, statement := range []string{
		`INSERT INTO proxies(id,name,proxy) VALUES (1,'http','{"type":"http"}'),(2,'https','{"type":"https"}'),(3,'socks','{"type":"socks5"}')`,
		`INSERT INTO servers(id,name,public_host,status) VALUES(2,'Edge','edge.example','online')`,
		`INSERT INTO inbounds(id,server_id,tag,protocol,port,options,created_at,updated_at,agent_keys_ready)
			SELECT 2,2,tag,protocol,port,json_remove(options,'$.private_key'),0,0,1 FROM inbounds WHERE id=1`,
	} {
		if _, err := store.DB.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		name    string
		policy  string
		tcpOnly bool
	}{
		{"http", `{"default":"p:1","failure":"block","rules":[]}`, true},
		{"https", `{"default":"p:2","failure":"block","rules":[]}`, true},
		{"socks", `{"default":"p:3","failure":"block","rules":[]}`, false},
		{"server", `{"default":"s:1","failure":"block","rules":[]}`, false},
		{"fallback", `{"default":"p:1","failure":"direct","rules":[]}`, false},
		{"split", `{"default":"direct","failure":"block","rules":[{"target":"p:1","match":{"presets":["ai"]}}]}`, false},
		{"direct exception", `{"default":"p:1","failure":"block","rules":[{"target":"direct","match":{"domains":["direct.example"]}}]}`, false},
		{"direct", `{"default":"direct","failure":"block","rules":[]}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := store.DB.Exec("UPDATE inbounds SET route_policy=? WHERE id=2", test.policy); err != nil {
				t.Fatal(err)
			}
			d, err := store.Load(t.Context(), 1, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(d.Nodes) != 2 || d.Nodes[0].TCPOnly || d.Nodes[1].TCPOnly != test.tcpOnly {
				t.Fatalf("wrong UDP capabilities for local or remote inbound (remote TCP-only want %t)", test.tcpOnly)
			}
		})
	}
	_, err := store.DB.Exec(`UPDATE servers SET protocol=8 WHERE id=2;
		UPDATE inbounds SET route_policy='{"default":"p:3","failure":"block","rules":[]}' WHERE id=2;
		INSERT INTO exit_links(entry_id,proxy_id,available,policy_down,checked_at,tcp_down_since) VALUES(2,3,0,1,?,?)`,
		store.now().Unix(), store.now().Add(-exitlink.SubscriptionHold).Unix())
	if err != nil {
		t.Fatal(err)
	}
	data, err := store.Load(t.Context(), 1, nil)
	if err != nil || len(data.Nodes) != 1 || data.Nodes[0].ID != 1 {
		t.Fatal("legacy whole-path block advertised the remote node", err)
	}

	if _, err := store.DB.Exec(`UPDATE servers SET protocol=9,applied_generation=desired_generation WHERE id=2;
		UPDATE exit_links SET unavailable='address_required',available=NULL,checked_at=0,policy_down=0 WHERE entry_id=2`); err != nil {
		t.Fatal(err)
	}
	data, err = store.Load(t.Context(), 1, nil)
	if err != nil || len(data.Nodes) != 1 {
		t.Fatal("a withdrawn target advertised an unreachable node", err)
	}

}

func TestMultiServerSubscription(t *testing.T) {
	_, store := publicFixture(t)
	original, err := store.Load(context.Background(), 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	legacy := fixture(t)
	hy := legacy.Nodes[1]
	remoteOptions, err := json.Marshal(struct {
		SNI         string `json:"sni"`
		Fingerprint string `json:"fingerprint"`
		Certificate string `json:"certificate"`
	}{hy.Hysteria2.SNI, hy.Fingerprint, hy.Certificate})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{"UPDATE servers SET name='Edge' WHERE is_local=1", nil},
		{"INSERT INTO servers(id,name,public_host,status) VALUES(2,'Edge','edge.example','offline')", nil},
		{`INSERT INTO inbounds(server_id,tag,protocol,port,options,created_at,updated_at,agent_keys_ready)
			SELECT 2,tag,protocol,port,json_remove(options,'$.private_key'),0,0,1 FROM inbounds WHERE id=1`, nil},
		{`INSERT INTO inbounds(server_id,tag,protocol,port,remark,options,created_at,updated_at,agent_keys_ready)
			SELECT 2,'custom',protocol,9443,' Custom ',json_remove(options,'$.private_key'),0,0,1 FROM inbounds WHERE id=1`, nil},
		{`INSERT INTO inbounds(server_id,tag,protocol,port,remark,options,created_at,updated_at,agent_keys_ready)
			VALUES(2,'hy2','hysteria2',8443,'Custom',?,0,0,1)`, []any{string(remoteOptions)}},
		{`INSERT INTO inbounds(server_id,tag,protocol,port,enabled,options,created_at,updated_at)
			VALUES(2,'disabled','hysteria2',14443,0,'{}',0,0)`, nil},
	} {
		if _, err := store.DB.Exec(q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	store.Certificate = func(int64, string) ([]byte, error) {
		t.Fatal("remote certificate read from local filesystem")
		return nil, nil
	}
	data, err := store.Load(context.Background(), 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ name, host string }{
		{"Edge · Reality · 443", "2001:db8::8"},
		{"Edge · Reality · 443 (2)", "edge.example"},
		{"Custom", "edge.example"},
		{"Custom (2)", "edge.example"},
	}
	if len(data.Nodes) != len(want) {
		t.Fatalf("got %d nodes", len(data.Nodes))
	}
	for i, n := range data.Nodes {
		if n.Name != want[i].name || n.Host != want[i].host {
			t.Errorf("node %d: got %q at %s, want %q at %s", i, n.Name, n.Host, want[i].name, want[i].host)
		}
	}
	if data.Nodes[3].Fingerprint != hy.Fingerprint || data.Nodes[3].Certificate != hy.Certificate {
		t.Fatal("remote certificate changed")
	}
	for _, format := range []Format{Singbox, Clash, Base64} {
		got, err := Render(data.Snapshot, format)
		if err != nil {
			t.Fatal(err)
		}
		if format == Base64 {
			got, err = base64.StdEncoding.DecodeString(strings.TrimSpace(string(got)))
			if err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Contains(got, []byte("edge.example")) || !bytes.Contains(got, []byte("2001:db8::8")) || bytes.Contains(got, []byte("NEVER-IN-CLIENT")) {
			t.Fatalf("%s has missing hosts or leaked the Reality private key", format)
		}
	}
	if _, err := store.DB.Exec("UPDATE inbounds SET options=json_set(options,'$.fingerprint','incorrect') WHERE id=4"); err != nil {
		t.Fatal(err)
	}
	partial, err := store.Load(t.Context(), 1, nil)
	if err != nil || len(partial.Nodes) != len(data.Nodes)-1 {
		t.Fatal("invalid remote inbound disrupted other nodes", err)
	}
	for _, n := range partial.Nodes {
		if n.ID == 4 {
			t.Fatal("exported invalid certificate")
		}
	}
	if _, err := store.DB.Exec("UPDATE servers SET status='removed' WHERE id=2"); err != nil {
		t.Fatal(err)
	}
	filtered, err := store.Load(context.Background(), 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, format := range []Format{Singbox, Clash, Base64} {
		before, err := Render(original.Snapshot, format)
		if err != nil {
			t.Fatal(err)
		}
		after, err := Render(filtered.Snapshot, format)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("removed server affected %s subscription: %v", format, err)
		}
	}

}

func TestSubscriptionFollowsUserServerAccess(t *testing.T) {
	_, store := publicFixture(t)
	run := func(query string, args ...any) {
		t.Helper()
		if _, err := store.DB.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	run("INSERT INTO servers(id,name,public_host,status) VALUES(2,'Edge','edge.example','online'),(3,'West','west.example','online')")
	run(`INSERT INTO inbounds(id,server_id,tag,protocol,port,options,created_at,updated_at,agent_keys_ready)
		SELECT ?,?,?,protocol,port,json_remove(options,'$.private_key'),0,0,1 FROM inbounds WHERE id=1`, 2, 2, "edge")
	run(`INSERT INTO inbounds(id,server_id,tag,protocol,port,options,created_at,updated_at,agent_keys_ready)
		SELECT ?,?,?,protocol,port,json_remove(options,'$.private_key'),0,0,1 FROM inbounds WHERE id=1`, 3, 3, "west")
	hosts := func() []string {
		t.Helper()
		d, err := store.Load(t.Context(), 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, n := range d.Nodes {
			got = append(got, n.Host)
		}
		return got
	}
	all := hosts()
	if len(all) != 3 {
		t.Fatalf("every-server user sees %v", all)
	}
	run("UPDATE users SET all_servers=0 WHERE id=1")
	run("INSERT INTO user_servers(user_id,server_id) VALUES(1,3)")
	if got := hosts(); !slices.Equal(got, []string{"west.example"}) {
		t.Fatalf("west-only user sees %v", got)
	}
	run("INSERT INTO user_servers(user_id,server_id) VALUES(1,1)")
	if got := hosts(); !slices.Equal(got, []string{all[0], "west.example"}) {
		t.Fatalf("local+west user sees %v", got)
	}
}

func TestSubscriptionServerOrderAndStableNames(t *testing.T) {
	_, store := publicFixture(t)
	run := func(query string, args ...any) {
		t.Helper()
		if _, err := store.DB.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	run("UPDATE servers SET name='Primary' WHERE is_local=1")
	run("INSERT INTO servers(id,name,public_host,status) VALUES(2,'Edge <east>','east.example','offline'),(3,'West','west.example','online')")
	const insert = `INSERT INTO inbounds(id,server_id,tag,protocol,port,remark,options,created_at,updated_at,agent_keys_ready)
		SELECT ?,?,?,protocol,?,?,json_remove(options,'$.private_key'),0,0,? FROM inbounds WHERE id=1`
	run(insert, 2, 3, "west", 443, "Shared", 1)
	run(insert, 3, 2, "east-custom", 443, "Shared", 1)
	run(insert, 4, 1, "primary-custom", 8443, "Shared", 0)
	run(insert, 5, 2, "east-default", 9443, "", 1)
	run(insert, 6, 3, "west-waiting", 8443, "Waiting", 0)

	load := func() Data {
		t.Helper()
		d, err := store.Load(t.Context(), 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	data := load()
	names := []string{"Primary · Reality · 443", "Shared", "Shared (2)", "Edge <east> · Reality · 9443", "Shared (3)"}
	assertRenderedNames(t, data.Snapshot, names)
	links, err := MakeLinks(data)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for i, node := range links.Nodes {
		ids = append(ids, node.InboundID)
		if node.Remark != names[i] {
			t.Fatalf("link %d: %q, want %q", node.InboundID, node.Remark, names[i])
		}
	}
	if !slices.Equal(ids, []int64{1, 4, 3, 5, 2}) {
		t.Fatalf("links are out of server order: %v", ids)
	}
	assertPageGolden(t, data, store.now(), "page_multiserver.golden")

	// Earlier server groups can gain and lose unrelated nodes without
	// changing either default names or remarks in the existing subscription.
	run(insert, 7, 1, "primary-other", 14443, "", 0)
	assertExistingNames := func() {
		t.Helper()
		byID := map[int64]string{}
		for _, n := range load().Nodes {
			byID[n.ID] = n.Name
		}
		for i, id := range ids {
			if byID[id] != names[i] {
				t.Fatalf("node %d name changed to %q", id, byID[id])
			}
		}
	}
	assertExistingNames()
	run("DELETE FROM inbounds WHERE id=7")
	assertExistingNames()
	run("UPDATE servers SET name='East' WHERE id=2")
	names[3] = "East · Reality · 9443"
	assertExistingNames()
}

func TestUnavailableLocalCertificateIsIsolated(t *testing.T) {
	_, s := publicFixture(t)
	_, err := s.DB.Exec(`INSERT INTO inbounds(id,server_id,tag,protocol,port,options,created_at,updated_at,agent_cert_id)
 VALUES(10,1,'hy','hysteria2',8443,'{"sni":"test.example","cert_mode":"self_signed"}',0,0,'revision')`)
	if err != nil {
		t.Fatal(err)
	}
	s.RevisionCertificate = func(id int64, sni, revision string) ([]byte, error) {
		if revision != "revision" || id != 10 {
			t.Fatal("wrong snapshot revision", id, revision)
		}
		return nil, nil
	}
	d, err := s.Load(t.Context(), 1, nil)
	if err != nil || len(d.Nodes) != 1 || d.Nodes[0].Hysteria2 != nil {
		t.Fatal("healthy inbound was lost", err)
	}
	if _, err := s.DB.Exec("UPDATE inbounds SET enabled=0 WHERE protocol!='hysteria2'"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(t.Context(), 1, nil); err != ErrUnavailable {
		t.Fatal("missing unavailable response", err)
	}
}

func TestSubscriptionsFollowAppliedEntryCapabilities(t *testing.T) {
	_, store := publicFixture(t)
	ctx := t.Context()
	now := store.now()
	execSQL := func(query string, args ...any) {
		t.Helper()
		if _, err := store.DB.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	execSQL(`INSERT INTO proxies(id,name,proxy) VALUES(3,'sample','{"type":"socks5"}');
		UPDATE inbounds SET route_policy='{"default":"p:3","failure":"block","rules":[]}' WHERE id=1;
		INSERT INTO exit_links(entry_id,proxy_id) VALUES(1,3)`)
	check := func(want string) {
		t.Helper()
		data, err := store.Load(ctx, 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := "none"
		if len(data.Nodes) == 1 {
			switch n := data.Nodes[0]; {
			case n.TCPOnly:
				got = "tcp"
			case n.UDPOnly:
				got = "udp"
			default:
				got = "both"
			}
		}
		if got != want {
			t.Fatalf("advertised %s, want %s", got, want)
		}
	}
	start := now.Add(-exitlink.SubscriptionHold)
	u := exitlink.UDPSample{}
	setSample := func(at time.Time, ok bool, applied bool) {
		t.Helper()
		u = u.Observe(at, ok)
		u.PolicyDown = applied
		raw, err := json.Marshal(u)
		if err != nil {
			t.Fatal(err)
		}
		execSQL("UPDATE exit_links SET udp_sample=? WHERE proxy_id=3", string(raw))
	}
	check("both")
	for at := start; !at.After(now); at = at.Add(time.Minute) {
		setSample(at, false, true)
	}
	check("tcp")
	execSQL("UPDATE exit_links SET available=0,policy_down=1,checked_at=?,tcp_down_since=?", now.Unix(), start.Unix())
	check("none")
	setSample(now, true, false)
	check("udp")
	execSQL(`UPDATE inbounds SET route_policy='{"default":"p:3","failure":"direct","rules":[]}'`)
	check("both")
	execSQL(`UPDATE inbounds SET route_policy='{"default":"p:3","failure":"block","rules":[{"target":"direct","match":{"domains":["exception.example"]}}]}'`)
	check("both")
	execSQL(`UPDATE inbounds SET route_policy='{"default":"p:3","failure":"block","rules":[]}'`)
	store.Now = func() time.Time { return now.Add(exitlink.UDPProbeExpires + time.Second) }
	check("both")
	store.Now = func() time.Time { return now }
	u = exitlink.UDPSample{}
	setSample(start, false, true)
	for at := start.Add(time.Minute); !at.After(now); at = at.Add(time.Minute) {
		setSample(at, false, true)
	}
	execSQL("UPDATE exit_links SET available=1,policy_down=0,tcp_down_since=0")
	check("tcp")
	execSQL("UPDATE exit_links SET revision=revision+1 WHERE proxy_id=3")
	check("both")
}
