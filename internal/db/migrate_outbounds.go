package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/revfanc/boxpanel/internal/exitlink"
)

// Legacy names exist only while applying migration 0023.
func migrateOutbounds(ctx context.Context, tx *sql.Tx, script string) error {
	schema, finish, ok := strings.Cut(script, "-- CONVERT DEFINITIONS AND ROUTES")
	if !ok {
		return fmt.Errorf("missing outbound conversion marker")
	}
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT 0,name,'',exit_id,external_proxy,failure,'', '{}' FROM shared_outbounds ORDER BY name`)
	if err != nil {
		return err
	}
	type definition struct {
		entry                int64
		name, server         string
		target               sql.NullInt64
		proxy                sql.NullString
		failure, mode, rules string
	}
	var defs []definition
	read := func(rows *sql.Rows) error {
		defer rows.Close()
		for rows.Next() {
			var d definition
			if err := rows.Scan(&d.entry, &d.name, &d.server, &d.target, &d.proxy, &d.failure, &d.mode, &d.rules); err != nil {
				return err
			}
			defs = append(defs, d)
		}
		return rows.Err()
	}
	if err := read(rows); err != nil {
		return err
	}
	rows, err = tx.QueryContext(ctx, `SELECT l.entry_id,l.name,s.name,l.exit_id,l.external_proxy,l.failure,l.mode,l.rules FROM old_exit_links l JOIN servers s ON s.id=l.entry_id ORDER BY l.id`)
	if err != nil {
		return err
	}
	if err := read(rows); err != nil {
		return err
	}
	type reference struct {
		entry int64
		name  string
	}
	ids := map[reference]int64{}
	defaults := map[int64]definition{}
	names := map[string]bool{}
	same := map[string]int64{}
	for _, d := range defs {
		kind := "managed"
		var proxy any
		if d.proxy.Valid {
			var p exitlink.Proxy
			if err := json.Unmarshal([]byte(d.proxy.String), &p); err != nil {
				return fmt.Errorf("decode old proxy")
			}
			raw, _ := json.Marshal(p)
			proxy = string(raw)
			kind = p.Type
		}
		key, _ := json.Marshal([]any{d.target, proxy, d.failure})
		id := same[string(key)]
		if id == 0 {
			name := d.name
			if name == "" {
				name = d.server + " 默认"
			}
			base := name
			if names[name] {
				name = base + " (" + d.server + ")"
				for n := 2; names[name]; n++ {
					name = fmt.Sprintf("%s (%s %d)", base, d.server, n)
				}
			}
			if err := tx.QueryRowContext(ctx, "INSERT INTO outbounds(name,kind,exit_id,external_proxy,failure) VALUES(?,?,?,?,?) RETURNING id", name, kind, d.target, proxy, d.failure).Scan(&id); err != nil {
				return err
			}
			same[string(key)] = id
			names[name] = true
		}
		ids[reference{d.entry, d.name}] = id
		if d.name == "" {
			defaults[d.entry] = d
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO migration_targets VALUES(?,?,?)", d.entry, d.name, id); err != nil {
			return err
		}
	}
	resolve := func(entry int64, name string) int64 {
		if name == "direct" {
			return 0
		}
		if name == "default" {
			name = ""
		}
		if id := ids[reference{entry, name}]; id != 0 {
			return id
		}
		return ids[reference{0, name}]
	}
	// Retain original event keys and delivery records. Recovery looks up the
	// open incident by its new identity, including for an outage spanning upgrade.
	incidents, err := tx.QueryContext(ctx, "SELECT id,entry_id,name,incident_at FROM old_exit_links WHERE incident_at>0")
	if err != nil {
		return err
	}
	defer incidents.Close()
	for incidents.Next() {
		var link, entry, incident int64
		var name string
		if err := incidents.Scan(&link, &entry, &name, &incident); err != nil {
			return err
		}
		key := fmt.Sprintf("server:%d:exit_down:%d", entry, incident)
		if name != "" {
			key += fmt.Sprintf("/outbound/%d", link)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE alert_events SET outbound_id=?,incident_at=? WHERE event_key=?", ids[reference{entry, name}], incident, fmt.Sprintf("%x", sha256.Sum256([]byte(key)))); err != nil {
			return err
		}
	}
	if err := incidents.Err(); err != nil {
		return err
	}
	incidents.Close()
	rows, err = tx.QueryContext(ctx, "SELECT id,server_id,route_policy FROM inbounds")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, entry int64
		var old sql.NullString
		if err := rows.Scan(&id, &entry, &old); err != nil {
			return err
		}
		route := exitlink.RoutePolicy{Rules: []exitlink.RouteStep{}}
		if old.Valid {
			var p legacyRoute
			if err := json.Unmarshal([]byte(old.String), &p); err != nil {
				return err
			}
			route = p.convert(func(name string) int64 { return resolve(entry, name) })
		} else if d, ok := defaults[entry]; ok {
			var match exitlink.Rules
			if err := json.Unmarshal([]byte(d.rules), &match); err != nil {
				return err
			}
			route = inheritedRoute(resolve(entry, "default"), d.mode, match)
		} else {
			continue
		}
		if err := route.Normalize(); err != nil {
			return err
		}
		raw, _ := json.Marshal(route)
		if _, err := tx.ExecContext(ctx, "UPDATE inbounds SET route_policy=? WHERE id=?", string(raw), id); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if err := migrateExitMirror(ctx, tx); err != nil {
		return err
	}
	if err := migrateMeterSources(ctx, tx); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, finish)
	return err
}
