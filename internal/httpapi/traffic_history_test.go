package httpapi

import (
	"github.com/revfanc/boxpanel/internal/db"
	"testing"
	"time"
)

func TestTrafficHistoryWindowsAndScopes(t *testing.T) {
	f := newResources(t, false)
	ctx := t.Context()
	f.call(t, "POST", "users", `{"name":"alice"}`, 201)
	now := time.Now().UTC()
	hour := now.Truncate(time.Hour)
	tx, err := f.conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec("INSERT INTO servers(id,name,public_host,status) VALUES (2,'other','','online')"); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		server, up int64
		ago        time.Duration
	}{{1, 5, 0}, {1, 8, time.Hour}, {2, 11, time.Hour}, {1, 20, 24 * time.Hour}} {
		if err := db.RecordUserHour(ctx, tx, hour.Add(-row.ago), row.server, 1, row.up, 2*row.up); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.RecordForwardedHour(ctx, tx, hour, 1, 2, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO server_traffic_samples VALUES(1,?,'eth0',5,7),(1,?,'eth0',5,7),(1,?,'eth0',0,0)`,
		hour.Add(-time.Minute).UnixNano(), hour.Add(-time.Minute).UnixNano(), hour.UnixNano()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	get := func(path string) trafficSeries {
		return decodeResult[trafficSeries](t, f.call(t, "GET", path, "", 200))
	}
	const server = "servers/1/traffic/history"
	const user = "users/1/traffic/history"
	check := func(points []trafficPoint, i int, want cycleBytes) {
		t.Helper()
		if points[i].Usage == nil || *points[i].Usage != want {
			t.Fatal(i, points[i], want)
		}
	}
	series := get(server)
	if len(series.Points) != 24 || series.Step != 3600 || series.Points[0].Usage != nil {
		t.Fatal("invalid empty period or bucket size", series)
	}
	check(series.Points, 22, cycleBytes{8, 16})
	check(series.Points, 23, cycleBytes{5, 10})
	check(get(user).Points, 22, cycleBytes{19, 38})
	check(get(server+"?metric=forwarded").Points, 23, cycleBytes{2, 1})
	nic := get(server + "?metric=interface")
	check(nic.Points, 22, cycleBytes{7, 5})
	check(nic.Points, 23, cycleBytes{})
	series = get(user + "?range=7d")
	var total cycleBytes
	for _, p := range series.Points {
		if p.Usage != nil {
			total.add(*p.Usage)
		}
	}
	if len(series.Points) != 7 || series.Step != 86400 || total != (cycleBytes{44, 88}) {
		t.Fatal("daily aggregation", series, total)
	}
	if len(get(server+"?range=30d").Points) != 30 {
		t.Fatal("month range")
	}
	f.call(t, "POST", "users/1/reset-traffic", "", 200)
	check(get(user).Points, 23, cycleBytes{5, 10})
	f.call(t, "GET", user+"?metric=interface", "", 400)
	f.call(t, "GET", server+"?range=1y", "", 400)
	f.call(t, "GET", "servers/999/traffic/history", "", 404)
}
