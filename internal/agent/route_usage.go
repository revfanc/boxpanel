package agent

import (
	"context"
	"database/sql"
	"github.com/revfanc/boxpanel/internal/exitlink"
	"strings"
	"time"
)

const routeBatch = 256

func storeRouteReport(ctx context.Context, tx *sql.Tx, server int64, now time.Time, usage []RouteUsage) error {
	if len(usage) > routeBatch {
		return ErrInvalidInterfaceSamples
	}
	cutoff := now.UTC().Truncate(time.Hour).Add(-62 * 24 * time.Hour).Unix()
	for _, u := range usage {
		name, _ := strings.CutPrefix(u.Target, "fallback/")
		if u.Bucket <= 0 || u.Bucket%3600 != 0 || u.Bucket > now.Add(maxClockSkew*time.Second).Unix() || u.InboundID <= 0 || len(u.Tag) == 0 || len(u.Tag) > 64 || u.Up < 0 || u.Down < 0 ||
			(name != exitlink.DirectTarget && name != exitlink.DefaultTarget && !exitlink.ValidOutboundName(name)) {
			return ErrInvalidInterfaceSamples
		}
		if u.Bucket < cutoff {
			continue
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO route_hours(server_id,bucket,inbound_id,inbound_tag,target,up,down) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(server_id,bucket,inbound_id,inbound_tag,target) DO UPDATE SET up=max(up,excluded.up),down=max(down,excluded.down)`, server, u.Bucket, u.InboundID, u.Tag, u.Target, u.Up, u.Down)
		if err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM route_hours WHERE server_id=? AND bucket<?", server, cutoff)
	return err
}
func (n *Node) reportRoutes(ctx context.Context) error {
	tx, err := n.Reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = n.verifyIdentity(ctx, tx); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT bucket,inbound_id,inbound_tag,target,up,down FROM route_hours WHERE pending=1 AND server_id=(SELECT id FROM servers WHERE is_local=1) ORDER BY bucket,inbound_id,inbound_tag,target LIMIT ?`, routeBatch)
	if err != nil {
		return err
	}
	defer rows.Close()
	var batch []RouteUsage
	for rows.Next() {
		var u RouteUsage
		if err = rows.Scan(&u.Bucket, &u.InboundID, &u.Tag, &u.Target, &u.Up, &u.Down); err != nil {
			return err
		}
		batch = append(batch, u)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil || len(batch) == 0 {
		return err
	}
	if err = n.Client.ReportInterfaceSamples(ctx, n.Master.ServerID, n.Key, InterfaceSamples{Samples: []InterfaceSample{}, Routes: batch}); err != nil {
		return err
	}
	tx, err = n.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = n.verifyIdentity(ctx, tx); err != nil {
		return err
	}
	for _, u := range batch {
		_, err = tx.ExecContext(ctx, `UPDATE route_hours SET pending=0 WHERE server_id=(SELECT id FROM servers WHERE is_local=1) AND bucket=? AND inbound_id=? AND inbound_tag=? AND target=? AND up=? AND down=?`, u.Bucket, u.InboundID, u.Tag, u.Target, u.Up, u.Down)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}
