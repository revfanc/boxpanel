package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/revfanc/boxpanel/internal/exitlink"
)

func sharedNames(ctx context.Context, tx *sql.Tx, entry int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT name FROM shared_outbounds WHERE exit_id IS NULL OR exit_id<>? ORDER BY name", entry)
	if err != nil {
		return nil, fmt.Errorf("list shared outbounds: %w", err)
	}
	defer rows.Close()
	names := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func (a *api) attachShared(ctx context.Context, tx *sql.Tx, entry int64, name string) error {
	var input exitInput
	var external sql.NullString
	var policy exitlink.Policy
	err := tx.QueryRowContext(ctx, "SELECT coalesce(exit_id,0),external_proxy,failure FROM shared_outbounds WHERE name=?", name).Scan(&input.ExitServerID, &external, &policy.Failure)
	if errors.Is(err, sql.ErrNoRows) {
		return invalid("route_policy", "所选出站不存在，请先添加出站或重新选择。")
	}
	if err != nil {
		return fmt.Errorf("read shared outbound: %w", err)
	}
	if external.Valid {
		input.External = new(proxyInput)
		if err := json.Unmarshal([]byte(external.String), input.External); err != nil {
			return fmt.Errorf("decode shared proxy")
		}
	}
	policy.Mode = exitlink.All
	if err := policy.Normalize(); err != nil {
		return err
	}
	return a.saveOutboundInstance(ctx, tx, entry, name, input, policy, `{"presets":[],"domains":[],"domain_suffixes":[]}`)
}

func (a *api) saveOutboundGroup(ctx context.Context, tx *sql.Tx, entry int64, name string, input exitInput, policy exitlink.Policy, rules string) error {
	var shared bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM shared_outbounds WHERE name=?)", name).Scan(&shared); err != nil {
		return err
	}
	if !shared && !input.Shared {
		return a.saveOutboundInstance(ctx, tx, entry, name, input, policy, rules)
	}
	if !shared {
		var collision bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM exit_links WHERE name=? AND entry_id<>?)", name, entry).Scan(&collision); err != nil {
			return err
		}
		if collision {
			return conflict("outbound_name_taken", "name", "其他服务器已有同名独立出站，请选择唯一名称再共享。")
		}
	}
	if err := a.saveOutboundInstance(ctx, tx, entry, name, input, policy, rules); err != nil {
		return err
	}
	// Resolve password reuse once, from the editing entry. All existing
	// installations must switch together or roll back together.
	_, err := tx.ExecContext(ctx, `INSERT INTO shared_outbounds(name,exit_id,external_proxy,failure)
        SELECT name,exit_id,external_proxy,failure FROM exit_links WHERE entry_id=? AND name=?
        ON CONFLICT(name) DO UPDATE SET exit_id=excluded.exit_id, external_proxy=excluded.external_proxy,failure=excluded.failure`, entry, name)
	if err != nil {
		return fmt.Errorf("save shared outbound: %w", err)
	}
	rows, err := tx.QueryContext(ctx, "SELECT entry_id FROM exit_links WHERE name=? AND entry_id<>? ORDER BY entry_id", name, entry)
	if err != nil {
		return err
	}
	defer rows.Close()
	var entries []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		entries = append(entries, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, id := range entries {
		if err := a.attachShared(ctx, tx, id, name); err != nil {
			return err
		}
	}
	return nil
}

func deleteSharedOutbound(ctx context.Context, tx *sql.Tx, name string) error {
	var used bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM inbounds WHERE json_extract(route_policy,'$.default')=?
        OR EXISTS(SELECT 1 FROM json_each(route_policy,'$.rules') WHERE json_extract(value,'$.outbound')=?))`, name, name).Scan(&used)
	if err != nil {
		return err
	}
	if used {
		return conflict("outbound_in_use", "name", "请先替换所有入站中引用的共享出站，再删除。")
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM exit_links WHERE name=?", name); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM shared_outbounds WHERE name=?", name)
	return err
}
