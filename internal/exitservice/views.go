package exitservice

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/revfanc/boxpanel/internal/exitlink"
)

// A probe describes one entry's path. Several inbounds can share that path.
const healthQuery = `WITH health AS (
 SELECT l.entry_id,l.target,l.proxy_id,CASE
 WHEN l.unavailable<>'' THEN l.unavailable
 WHEN l.available=0 AND l.policy_down THEN 'unavailable'
 WHEN l.available IS NOT NULL AND l.checked_at<? THEN 'stale'
 WHEN l.available=l.policy_down THEN 'policy_pending'
 WHEN (NOT e.is_local AND e.applied_generation<>e.desired_generation)
   OR (NOT s.is_local AND s.applied_generation<>s.desired_generation) THEN 'syncing'
 WHEN l.available IS NULL THEN 'checking'
 ELSE 'available' END status
 FROM exit_links l JOIN servers e ON e.id=l.entry_id LEFT JOIN servers s ON s.id=l.exit_id
), summary AS (
 SELECT proxy_id,count(*) FILTER(WHERE status IN ('unavailable','policy_pending','stale','removed','upgrade_required','address_required')) unhealthy,
 count(*) FILTER(WHERE status IN ('checking','syncing')) pending
 FROM health WHERE proxy_id IS NOT NULL GROUP BY proxy_id
), refs AS (
 SELECT target,count(*) inbound_count FROM inbound_exit_targets GROUP BY target
) `

type publicEndpoint struct {
	Type        string `json:"type"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Username    string `json:"username"`
	HasPassword bool   `json:"has_password"`
}

type ProxyView struct {
	ID           int64          `json:"id"`
	Name         string         `json:"name"`
	Proxy        publicEndpoint `json:"proxy"`
	InboundCount int            `json:"inbound_count"`
	Unhealthy    int            `json:"unhealthy"`
	Pending      int            `json:"pending"`
}

func Proxies(ctx context.Context, tx *sql.Tx, id int64) ([]ProxyView, error) {
	rows, err := tx.QueryContext(ctx, healthQuery+`
 SELECT p.id,p.name,json_extract(p.proxy,'$.type'),json_extract(p.proxy,'$.host'),json_extract(p.proxy,'$.port'),
 coalesce(json_extract(p.proxy,'$.username'),''),coalesce(json_extract(p.proxy,'$.password'),'')<>'',
 coalesce(r.inbound_count,0),coalesce(s.unhealthy,0),coalesce(s.pending,0)
 FROM proxies p LEFT JOIN refs r ON r.target='p:'||p.id LEFT JOIN summary s ON s.proxy_id=p.id
 WHERE ?=0 OR p.id=? ORDER BY p.name,p.id`, time.Now().Add(-exitlink.ProbeExpires).Unix(), id, id)
	if err != nil {
		return nil, fmt.Errorf("list external proxies: %w", err)
	}
	defer rows.Close()
	result := []ProxyView{}
	for rows.Next() {
		var v ProxyView
		p := &v.Proxy
		if err := rows.Scan(&v.ID, &v.Name, &p.Type, &p.Host, &p.Port, &p.Username, &p.HasPassword, &v.InboundCount, &v.Unhealthy, &v.Pending); err != nil {
			return nil, fmt.Errorf("read external proxy: %w", err)
		}
		result = append(result, v)
	}
	return result, rows.Err()
}

func Choices(ctx context.Context, tx *sql.Tx, entry int64) (any, error) {
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM servers WHERE id=? AND status<>'removed')", entry).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, sql.ErrNoRows
	}
	rows, err := tx.QueryContext(ctx, healthQuery+`SELECT c.target,c.name,c.reason,coalesce(h.status,''),
 CASE WHEN p.id IS NOT NULL THEN coalesce(r.inbound_count,0) END,
 CASE WHEN p.id IS NOT NULL THEN coalesce(s.unhealthy,0) END,
 CASE WHEN p.id IS NOT NULL THEN coalesce(s.pending,0) END
 FROM exit_choices c LEFT JOIN health h ON h.entry_id=c.entry_id AND h.target=c.target
 LEFT JOIN proxies p ON c.target='p:'||p.id LEFT JOIN summary s ON s.proxy_id=p.id LEFT JOIN refs r ON r.target=c.target
 WHERE c.entry_id=? ORDER BY c.name,c.target`, time.Now().Add(-exitlink.ProbeExpires).Unix(), entry)
	if err != nil {
		return nil, fmt.Errorf("list exit targets: %w", err)
	}
	defer rows.Close()
	type choice struct {
		Target       exitlink.Target `json:"target"`
		Name         string          `json:"name"`
		Reason       string          `json:"reason,omitempty"`
		Status       string          `json:"status,omitempty"`
		InboundCount *int            `json:"inbound_count,omitempty"`
		Unhealthy    *int            `json:"unhealthy,omitempty"`
		Pending      *int            `json:"pending,omitempty"`
	}
	servers, proxies := []choice{}, []choice{}
	for rows.Next() {
		var c choice
		if err := rows.Scan(&c.Target, &c.Name, &c.Reason, &c.Status, &c.InboundCount, &c.Unhealthy, &c.Pending); err != nil {
			return nil, fmt.Errorf("read exit target: %w", err)
		}
		if c.Target.Server() {
			servers = append(servers, c)
		} else {
			proxies = append(proxies, c)
		}
	}
	return map[string]any{"direct": exitlink.Direct, "servers": servers, "proxies": proxies}, rows.Err()
}
