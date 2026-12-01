package agent

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/revfanc/boxpanel/internal/db"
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

func TestProtocolSevenHoldsOldDesiredState(t *testing.T) {
	ctx := t.Context()
	conn := monitorDB(t)
	if err := db.SetSetting(ctx, conn, db.BlockBittorrent, true); err != nil {
		t.Fatal(err)
	}
	_, err := conn.Exec(`INSERT INTO servers(id,name,public_host,status,protocol,agent_public_key,exit_used) VALUES(2,'old','','online',6,'edge-key',1),(3,'plain','','online',2,'plain-key',0);
 INSERT INTO outbounds(name,kind,external_proxy,failure) VALUES('proxy','https','{"type":"https","host":"proxy.example.org","port":443}','block');
 INSERT INTO exit_links(entry_id,outbound_id) VALUES(2,1)`)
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
	if _, err := conn.Exec("UPDATE servers SET protocol=7 WHERE id=2"); err != nil {
		t.Fatal(err)
	}
	d, err := master.Desired(ctx, edge)
	if err != nil || d.Exit == nil || len(d.Exit.Outbounds) != 1 {
		t.Fatal("upgraded node did not receive its path", err)
	}
}

func TestNumericMeterSourcesMergeRetriedReports(t *testing.T) {
	ctx := t.Context()
	conn := monitorDB(t)
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, err = tx.Exec("INSERT INTO meter_sources VALUES(1,91,7),(1,92,7)")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Hour)
	batch := []RouteUsage{{Bucket: now.Unix(), InboundID: 1, Tag: "entry", Target: "fallback/o91", Up: 12, Down: 3}, {Bucket: now.Unix(), InboundID: 1, Tag: "entry", Target: "fallback/o92", Up: 5, Down: 8}}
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
	if err := tx.QueryRow("SELECT up,down FROM route_hours WHERE target='fallback/o7'").Scan(&up, &down); err != nil || up != 17 || down != 13 {
		t.Fatal(up, down, err)
	}
}
