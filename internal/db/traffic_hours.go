package db

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

const addTrafficHour = `ON CONFLICT(server_id,kind,bucket,user_id,identity) DO UPDATE SET
    up   = min(traffic_hours.up,   9223372036854775807-excluded.up)   + excluded.up,
    down = min(traffic_hours.down, 9223372036854775807-excluded.down) + excluded.down`

// RecordUserHour is called inside the transaction that accepts this increment.
// A recreated user can never inherit the previous account's private history.
func RecordUserHour(ctx context.Context, tx *sql.Tx, at time.Time, serverID, userID, up, down int64) error {
	if up == 0 && down == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO traffic_hours(server_id,kind,bucket,user_id,identity,up,down)
        SELECT ?,'user',?,id,alert_identity,?,? FROM users WHERE id=? `+addTrafficHour,
		serverID, at.UTC().Truncate(time.Hour).Unix(), up, down, userID)
	if err != nil {
		return fmt.Errorf("record hourly user traffic: %w", err)
	}
	return nil
}

// RecordForwardedHour receives accepted counter increments, after boot/reset
// handling locally or high-water comparisons on the master.
func RecordForwardedHour(ctx context.Context, tx *sql.Tx, at time.Time, serverID, up, down int64) error {
	if up == 0 && down == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO traffic_hours(server_id,kind,bucket,up,down)
        VALUES(?,'forwarded',?,?,?) `+addTrafficHour, serverID, at.UTC().Truncate(time.Hour).Unix(), up, down)
	if err != nil {
		return fmt.Errorf("record hourly forwarded traffic: %w", err)
	}
	return nil
}

func PruneTrafficHours(ctx context.Context, tx *sql.Tx, now time.Time) error {
	cutoff := now.UTC().AddDate(0, 0, -62).Truncate(time.Hour)
	if _, err := tx.ExecContext(ctx, "DELETE FROM traffic_hours WHERE bucket<?", cutoff.Unix()); err != nil {
		return fmt.Errorf("prune hourly traffic: %w", err)
	}
	return nil
}
