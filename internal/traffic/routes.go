package traffic

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/firewall"
	"os"
	"strings"
	"time"
)

func (c *Collector) sampleRoutes(ctx context.Context) error {
	var exists bool
	if err := c.reader.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM route_meters)").Scan(&exists); err != nil || !exists {
		return err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return fmt.Errorf("read kernel identity: %w", err)
	}
	// Serialize the kernel snapshot with apply so a rolled-back meter allocation
	// cannot be attributed to another committed route.
	tx, err := c.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	values, err := firewall.ReadRouteCounters(ctx, nil)
	if err != nil {
		return err
	}
	if err = recordRoutes(ctx, tx, strings.TrimSpace(string(boot)), time.Now(), values, c.node); err != nil {
		return err
	}
	return tx.Commit()
}

func recordRoutes(ctx context.Context, tx *sql.Tx, boot string, now time.Time, values []firewall.Counter, node bool) error {
	server, err := db.LocalServerID(ctx, tx)
	if err != nil {
		return err
	}
	bucket := now.UTC().Truncate(time.Hour).Unix()
	for _, v := range values {
		var in, up, down int64
		var label, target, prior string
		err := tx.QueryRowContext(ctx, "SELECT inbound_id,inbound_tag,target,up,down,boot FROM route_meters WHERE id=?", v.UserID).Scan(&in, &label, &target, &up, &down, &prior)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		du, dd := v.Upload, v.Download
		if prior == boot {
			if du >= up {
				du -= up
			}
			if dd >= down {
				dd -= down
			}
		}
		if du == 0 && dd == 0 && prior == boot {
			continue
		}
		if _, err = tx.ExecContext(ctx, "UPDATE route_meters SET up=?,down=?,boot=? WHERE id=?", v.Upload, v.Download, boot, v.UserID); err != nil {
			return err
		}
		if du == 0 && dd == 0 {
			continue
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO route_hours(server_id,bucket,inbound_id,inbound_tag,target,up,down,pending) VALUES(?,?,?,?,?,?,?,?)
 ON CONFLICT(server_id,bucket,inbound_id,inbound_tag,target) DO UPDATE SET up=min(up,9223372036854775807-excluded.up)+excluded.up,down=min(down,9223372036854775807-excluded.down)+excluded.down,pending=excluded.pending`, server, bucket, in, label, target, du, dd, node)
		if err != nil {
			return fmt.Errorf("record routed traffic: %w", err)
		}
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM route_hours WHERE bucket<?", bucket-62*86400)
	return err
}
