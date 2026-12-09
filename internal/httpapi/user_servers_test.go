package httpapi

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"
)

func TestUserServerAccessAPI(t *testing.T) {
	f := newResources(t, false)
	type access struct {
		AllServers bool    `json:"all_servers"`
		ServerIDs  []int64 `json:"server_ids"`
	}
	created := decodeResult[access](t, f.call(t, "POST", "users", `{"name":"alice"}`, 201))
	if !created.AllServers || created.ServerIDs == nil || len(created.ServerIDs) != 0 {
		t.Fatalf("new user access = %+v, want every server", created)
	}
	if _, err := f.conn.Exec(`INSERT INTO servers (id,name,public_host,status) VALUES
		(2,'edge','edge.example','online'),(3,'gone','gone.example','removed')`); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"all_servers":false}`,
		`{"all_servers":false,"server_ids":[]}`,
		`{"server_ids":[3]}`,
		`{"server_ids":[99]}`,
		`{"server_ids":[0]}`,
	} {
		f.call(t, "PUT", "users/1", body, 400)
	}
	got := decodeResult[access](t, f.call(t, "PUT", "users/1", `{"server_ids":[2,1,2]}`, 200))
	if got.AllServers || !slices.Equal(got.ServerIDs, []int64{1, 2}) {
		t.Fatalf("selected access = %+v", got)
	}
	// Other fields keep the selection; list and detail agree.
	f.call(t, "PUT", "users/1", `{"remark":"x"}`, 200)
	list := decodeResult[[]access](t, f.call(t, "GET", "users", "", 200))
	detail := decodeResult[access](t, f.call(t, "GET", "users/1", "", 200))
	if len(list) != 1 || list[0].AllServers || !slices.Equal(list[0].ServerIDs, []int64{1, 2}) || !slices.Equal(detail.ServerIDs, []int64{1, 2}) {
		t.Fatalf("list %+v detail %+v", list, detail)
	}
	// Removed servers disappear from the selection.
	if _, err := f.conn.Exec("UPDATE servers SET status='removed' WHERE id=2"); err != nil {
		t.Fatal(err)
	}
	if got := decodeResult[access](t, f.call(t, "GET", "users/1", "", 200)); !slices.Equal(got.ServerIDs, []int64{1}) {
		t.Fatalf("after removal = %+v", got)
	}
	got = decodeResult[access](t, f.call(t, "PUT", "users/1", `{"all_servers":true}`, 200))
	if !got.AllServers || len(got.ServerIDs) != 0 {
		t.Fatalf("all servers = %+v", got)
	}
	var rows int
	if err := f.conn.QueryRow("SELECT count(*) FROM user_servers").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("stale rows %d, %v", rows, err)
	}
	created = decodeResult[access](t, f.call(t, "POST", "users", `{"name":"bob","all_servers":false,"server_ids":[1]}`, 201))
	if created.AllServers || !slices.Equal(created.ServerIDs, []int64{1}) {
		t.Fatalf("created with selection = %+v", created)
	}
	f.call(t, "POST", "users", `{"name":"carol","all_servers":false}`, 400)
}

func TestUserInboundAccessAPI(t *testing.T) {
	f := newResources(t, false)
	for _, port := range []int{8443, 8444} {
		f.call(t, "POST", "inbounds", fmt.Sprintf(`{"protocol":"hysteria2","port":%d}`, port), 201)
	}
	created := decodeResult[userView](t, f.call(t, "POST", "users", `{"name":"alice","inbound_ids":[2,2]}`, 201))
	if created.AllServers || len(created.ServerIDs) != 0 || !slices.Equal(created.InboundIDs, []int64{2}) {
		t.Fatal("unexpected individual selection")
	}
	readCounts := func() []int {
		t.Helper()
		body, err := os.ReadFile(f.config)
		if err != nil {
			t.Fatal(err)
		}
		var cfg struct {
			Inbounds []struct{ Users []json.RawMessage }
		}
		if err := json.Unmarshal(body, &cfg); err != nil {
			t.Fatal(err)
		}
		var counts []int
		for _, in := range cfg.Inbounds {
			counts = append(counts, len(in.Users))
		}
		return counts
	}
	if !slices.Equal(readCounts(), []int{0, 1}) {
		t.Fatal("local kernel did not restrict the user")
	}
	f.call(t, "PUT", "users/1", `{"inbound_ids":[999]}`, 400)
	list := decodeResult[[]userView](t, f.call(t, "GET", "users", "", 200))
	if !slices.Equal(list[0].InboundIDs, created.InboundIDs) {
		t.Fatal("failed update changed the list")
	}
	f.call(t, "POST", "inbounds", `{"protocol":"hysteria2","port":8445}`, 201)
	if !slices.Equal(readCounts(), []int{0, 1, 0}) {
		t.Fatal("new inbound inherited fixed grant")
	}
	f.call(t, "PUT", "users/1", `{"server_ids":[1]}`, 200)
	f.call(t, "POST", "inbounds", `{"protocol":"hysteria2","port":8446}`, 201)
	if !slices.Equal(readCounts(), []int{1, 1, 1, 1}) {
		t.Fatal("whole-server grant missed newly created inbound")
	}
	f.call(t, "PUT", "users/1", `{"inbound_ids":[1]}`, 200)
	f.call(t, "DELETE", "inbounds/1", "", 204)
	detail := decodeResult[userView](t, f.call(t, "GET", "users/1", "", 200))
	if detail.AllServers || len(detail.ServerIDs)+len(detail.InboundIDs) != 0 || !slices.Equal(readCounts(), []int{0, 0, 0}) {
		t.Fatal("deleting the last inbound broadened access")
	}
}
