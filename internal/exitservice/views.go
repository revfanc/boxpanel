package exitservice

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/exitlink"
)

// A probe describes one entry's path. Several inbounds can share that path.
const healthQuery = `WITH samples AS (
 SELECT l.*,CASE WHEN json_extract(udp_sample,'$.checked_at')>=? AND coalesce(json_extract(udp_sample,'$.failures'),0)<>1
   THEN json_extract(udp_sample,'$.available') END udp_up,
   coalesce(json_extract(udp_sample,'$.policy_down'),0) udp_down FROM exit_links l
), health AS (
 SELECT l.entry_id,l.target,l.proxy_id,l.available,l.checked_at,l.udp_sample,CASE
 WHEN l.unavailable<>'' THEN l.unavailable
 WHEN l.udp_up=l.udp_down THEN 'policy_pending'
 WHEN l.available=0 AND l.policy_down AND l.udp_up=1 THEN 'partial'
 WHEN l.available=0 AND l.policy_down THEN 'unavailable'
 WHEN l.available IS NOT NULL AND l.checked_at<? THEN 'stale'
 WHEN l.available=l.policy_down THEN 'policy_pending'
 WHEN (NOT e.is_local AND e.applied_generation<>e.desired_generation)
   OR (NOT s.is_local AND s.applied_generation<>s.desired_generation) THEN 'syncing'
 WHEN l.available IS NULL OR (l.udp_sample IS NOT NULL AND l.udp_up IS NULL) THEN 'checking'
 WHEN l.udp_up=0 THEN 'partial'
 ELSE 'available' END status
 FROM samples l JOIN servers e ON e.id=l.entry_id LEFT JOIN servers s ON s.id=l.exit_id
), summary AS (
 SELECT proxy_id,count(*) FILTER(WHERE status IN ('unavailable','partial','policy_pending','stale','removed','upgrade_required','address_required')) unhealthy,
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
	UDPIPv4     bool   `json:"udp_ipv4,omitempty"`
	HasPassword bool   `json:"has_password"`
}

type entryPath struct {
	EntryID int64  `json:"entry_id"`
	Entry   string `json:"entry"`
	exitlink.Capabilities
}

type ProxyView struct {
	Paths        []entryPath    `json:"paths,omitempty"`
	ID           int64          `json:"id"`
	Name         string         `json:"name"`
	Proxy        publicEndpoint `json:"proxy"`
	InboundCount int            `json:"inbound_count"`
	Unhealthy    int            `json:"unhealthy"`
	Pending      int            `json:"pending"`
}

func Proxies(ctx context.Context, tx *sql.Tx, id int64) ([]ProxyView, error) {
	now := time.Now()
	rows, err := tx.QueryContext(ctx, healthQuery+`
 SELECT p.id,p.name,json_extract(p.proxy,'$.type'),json_extract(p.proxy,'$.host'),json_extract(p.proxy,'$.port'),
 coalesce(json_extract(p.proxy,'$.username'),''),coalesce(json_extract(p.proxy,'$.password'),'')<>'',
 coalesce(json_extract(p.proxy,'$.udp_ipv4'),0),coalesce(r.inbound_count,0),coalesce(s.unhealthy,0),coalesce(s.pending,0)
 FROM proxies p LEFT JOIN refs r ON r.target='p:'||p.id LEFT JOIN summary s ON s.proxy_id=p.id
 WHERE ?=0 OR p.id=? ORDER BY p.name,p.id`, now.Add(-exitlink.UDPProbeExpires).Unix(), now.Add(-exitlink.ProbeExpires).Unix(), id, id)
	if err != nil {
		return nil, fmt.Errorf("list external proxies: %w", err)
	}
	defer rows.Close()
	result := []ProxyView{}
	for rows.Next() {
		var v ProxyView
		p := &v.Proxy
		if err := rows.Scan(&v.ID, &v.Name, &p.Type, &p.Host, &p.Port, &p.Username, &p.HasPassword, &p.UDPIPv4, &v.InboundCount, &v.Unhealthy, &v.Pending); err != nil {
			return nil, fmt.Errorf("read external proxy: %w", err)
		}
		result = append(result, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	paths, err := tx.QueryContext(ctx, `SELECT l.proxy_id,e.id,e.name,l.available,l.checked_at,l.udp_sample FROM exit_links l JOIN servers e ON e.id=l.entry_id
	WHERE l.proxy_id IS NOT NULL AND (?=0 OR l.proxy_id=?) AND l.unavailable='' ORDER BY l.proxy_id,e.id`, id, id)
	if err != nil {
		return nil, err
	}
	defer paths.Close()
	byID := map[int64]*ProxyView{}
	for i := range result {
		byID[result[i].ID] = &result[i]
	}
	for paths.Next() {
		var id int64
		var path entryPath
		var sample exitlink.Probe
		var raw sql.NullString
		if err := paths.Scan(&id, &path.EntryID, &path.Entry, &sample.Available, &sample.CheckedAt, &raw); err != nil {
			return nil, err
		}
		sample.UDP, err = db.DecodeUDPSample(raw)
		if err != nil {
			return nil, err
		}
		v := byID[id]
		path.Capabilities = sample.Capabilities(v.Proxy.Type, now)
		v.Paths = append(v.Paths, path)
	}
	return result, paths.Err()
}

func Choices(ctx context.Context, tx *sql.Tx, entry int64) (any, error) {
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM servers WHERE id=? AND status<>'removed')", entry).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, sql.ErrNoRows
	}
	now := time.Now()
	rows, err := tx.QueryContext(ctx, healthQuery+`SELECT c.target,c.name,c.reason,coalesce(h.status,''),coalesce(json_extract(p.proxy,'$.type'),'server'),h.available,coalesce(h.checked_at,0),h.udp_sample,
 CASE WHEN p.id IS NOT NULL THEN coalesce(r.inbound_count,0) END,
 CASE WHEN p.id IS NOT NULL THEN coalesce(s.unhealthy,0) END,
 CASE WHEN p.id IS NOT NULL THEN coalesce(s.pending,0) END
 FROM exit_choices c LEFT JOIN health h ON h.entry_id=c.entry_id AND h.target=c.target
 LEFT JOIN proxies p ON c.target='p:'||p.id LEFT JOIN summary s ON s.proxy_id=p.id LEFT JOIN refs r ON r.target=c.target
 WHERE c.entry_id=? ORDER BY c.name,c.target`, now.Add(-exitlink.UDPProbeExpires).Unix(), now.Add(-exitlink.ProbeExpires).Unix(), entry)
	if err != nil {
		return nil, fmt.Errorf("list exit targets: %w", err)
	}
	defer rows.Close()
	type choice struct {
		exitlink.Capabilities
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
		var sample exitlink.Probe
		var raw sql.NullString
		var kind string
		if err := rows.Scan(&c.Target, &c.Name, &c.Reason, &c.Status, &kind, &sample.Available, &sample.CheckedAt, &raw, &c.InboundCount, &c.Unhealthy, &c.Pending); err != nil {
			return nil, fmt.Errorf("read exit target: %w", err)
		}
		sample.UDP, err = db.DecodeUDPSample(raw)
		if err != nil {
			return nil, err
		}
		c.Capabilities = sample.Capabilities(kind, now)
		if c.Target.Server() {
			servers = append(servers, c)
		} else {
			proxies = append(proxies, c)
		}
	}
	return map[string]any{"direct": exitlink.Direct, "servers": servers, "proxies": proxies}, rows.Err()
}
