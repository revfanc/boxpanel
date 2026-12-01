package exitservice

import (
	"context"
	"database/sql"
	"time"

	"github.com/revfanc/boxpanel/internal/exitlink"
)

type instanceView struct {
	Forwarded *exitlink.Totals `json:"forwarded,omitempty"`
	Target    exitlink.Target  `json:"target"`
	Name      string           `json:"name"`
	EntryID   int64            `json:"entry_id"`
	EntryName string           `json:"entry_name"`
	Source    string           `json:"source"`
	Port      int              `json:"port,omitempty"`
	Status    string           `json:"status"`
	CheckedAt int64            `json:"checked_at,omitempty"`
	ExitIP    string           `json:"exit_ip,omitempty"`
}

func instances(ctx context.Context, tx *sql.Tx, filter string, id int64) ([]instanceView, error) {
	rows, err := tx.QueryContext(ctx, `SELECT l.target,coalesce(p.name,t.name),s.id,s.name,s.exit_address,l.port,l.forwarded_up,l.forwarded_down,l.checked_at,l.exit_ip,CASE
 WHEN v.reason<>'' THEN v.reason WHEN l.unavailable<>'' THEN l.unavailable
 WHEN NOT s.is_local AND s.protocol<7 THEN 'upgrade_required'
 WHEN (NOT s.is_local AND s.applied_generation<>s.desired_generation) OR (NOT t.is_local AND t.applied_generation<>t.desired_generation) THEN 'syncing'
 WHEN via.policy_down OR l.available=0 AND l.policy_down THEN 'unavailable'
 WHEN l.available IS NULL THEN 'checking' WHEN l.checked_at<? THEN 'stale' WHEN l.available=l.policy_down THEN 'policy_pending'
 ELSE 'available' END FROM exit_links l JOIN exit_instance_state v ON v.id=l.id JOIN servers s ON s.id=l.entry_id LEFT JOIN proxies p ON p.id=l.proxy_id LEFT JOIN servers t ON t.id=coalesce(l.exit_id,p.via_server_id)
 LEFT JOIN exit_links via ON via.entry_id=l.entry_id AND via.exit_id=p.via_server_id WHERE `+filter+"=? ORDER BY l.target,s.id", time.Now().Add(-exitlink.ProbeExpires).Unix(), id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	vs := []instanceView{}
	for rows.Next() {
		var v instanceView
		var totals exitlink.Totals
		if err := rows.Scan(&v.Target, &v.Name, &v.EntryID, &v.EntryName, &v.Source, &v.Port, &totals.Up, &totals.Down, &v.CheckedAt, &v.ExitIP, &v.Status); err != nil {
			return nil, err
		}
		if filter == "l.exit_id" {
			v.Forwarded = &totals
		}
		vs = append(vs, v)
	}
	return vs, rows.Err()
}
func ProxyView(ctx context.Context, tx *sql.Tx, d exitlink.Proxy) (map[string]any, error) {
	vs, err := instances(ctx, tx, "l.proxy_id", d.ID)
	if err != nil {
		return nil, err
	}
	bad := 0
	for _, v := range vs {
		switch v.Status {
		case "unavailable", "stale", "policy_pending", "upgrade_required", "removed", "offline", "address_required":
			bad++
		}
	}
	view := map[string]any{"id": d.ID, "name": d.Name, "via_server_id": d.ViaServerID, "instances": vs, "unhealthy": bad}
	if d.ViaServerID != 0 {
		var reason string
		if err := tx.QueryRowContext(ctx, "SELECT reason FROM exit_server_state WHERE id=?", d.ViaServerID).Scan(&reason); err != nil {
			return nil, err
		}
		view["via_status"] = reason
	}
	p := d.External
	view["proxy"] = map[string]any{"type": p.Type, "host": p.Host, "port": p.Port, "username": p.Username, "has_password": p.Password != ""}
	return view, nil
}
func ServerView(ctx context.Context, tx *sql.Tx, id int64) (any, error) {
	var supported bool
	var f exitlink.Totals
	if err := tx.QueryRowContext(ctx, "SELECT is_local OR protocol>=?,exit_traffic_up,exit_traffic_down FROM servers WHERE id=? AND status<>'removed'", exitlink.ExitTargetProtocol, id).Scan(&supported, &f.Up, &f.Down); err != nil {
		return nil, err
	}
	entry, err := instances(ctx, tx, "l.entry_id", id)
	if err != nil {
		return nil, err
	}
	incoming, err := instances(ctx, tx, "l.exit_id", id)
	return map[string]any{"server_id": id, "supported": supported, "instances": entry, "incoming": incoming, "forwarded": f}, err
}
func Choices(ctx context.Context, tx *sql.Tx, entry int64) (any, error) {
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM servers WHERE id=? AND status<>'removed')", entry).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, sql.ErrNoRows
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.target,c.name,c.reason,
 p.via_server_id IS NOT NULL AND c.reason NOT IN ('','via_self') AND (e.is_local OR e.protocol>=7),
 CASE WHEN p.id IS NULL THEN '' WHEN l.unavailable<>'' OR l.policy_down OR via.policy_down THEN 'unavailable'
 WHEN l.available IS NULL THEN 'checking' WHEN l.checked_at<? THEN 'stale' WHEN l.available=l.policy_down THEN 'policy_pending' ELSE 'available' END
 FROM exit_choices c JOIN servers e ON e.id=c.entry_id LEFT JOIN proxies p ON c.target='p:'||p.id
 LEFT JOIN exit_links l ON l.proxy_id=p.id AND l.entry_id=c.entry_id LEFT JOIN exit_links via ON via.exit_id=p.via_server_id AND via.entry_id=c.entry_id
 WHERE c.entry_id=? ORDER BY c.name,c.target`, time.Now().Add(-exitlink.ProbeExpires).Unix(), entry)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type choice struct {
		Target         exitlink.Target `json:"target"`
		Name           string          `json:"name"`
		Reason         string          `json:"reason,omitempty"`
		Status         string          `json:"status,omitempty"`
		ViaUnavailable bool            `json:"via_unavailable,omitempty"`
	}
	servers, proxies := []choice{}, []choice{}
	for rows.Next() {
		var c choice
		if err := rows.Scan(&c.Target, &c.Name, &c.Reason, &c.ViaUnavailable, &c.Status); err != nil {
			return nil, err
		}
		if c.Target.Server() {
			servers = append(servers, c)
		} else {
			proxies = append(proxies, c)
		}
	}
	return map[string]any{"direct": exitlink.Direct, "servers": servers, "proxies": proxies}, rows.Err()
}
