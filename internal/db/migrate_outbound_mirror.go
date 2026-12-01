package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/revfanc/boxpanel/internal/exitlink"
)

// Offline agents have no copy of other entries' definitions. Give each old
// counter a server-scoped numeric source ID. Both ends of the upgrade derive
// it from the public name alone. No credential enters an identifier.
func migrationSource(name string) int64 {
	sum := sha256.Sum256([]byte(name))
	return (1 << 52) | int64(binary.BigEndian.Uint64(sum[:])&((1<<52)-1))
}

type legacyRoute struct {
	Default string
	Rules   []struct {
		Match    exitlink.Rules
		Outbound string
	}
}

func (p legacyRoute) convert(id func(string) int64) exitlink.RoutePolicy {
	out := exitlink.RoutePolicy{Default: id(p.Default), Rules: []exitlink.RouteStep{}}
	for _, r := range p.Rules {
		out.Rules = append(out.Rules, exitlink.RouteStep{Match: r.Match, Outbound: id(r.Outbound)})
	}
	return out
}
func inheritedRoute(id int64, mode string, match exitlink.Rules) exitlink.RoutePolicy {
	p := exitlink.RoutePolicy{Rules: []exitlink.RouteStep{}}
	if mode == "all" {
		p.Default = id
	} else if len(match.Domains)+len(match.DomainSuffixes)+len(match.Presets) > 0 {
		p.Rules = append(p.Rules, exitlink.RouteStep{Match: match, Outbound: id})
	}
	return p
}
func migrateExitMirror(ctx context.Context, tx *sql.Tx) error {
	type dial struct {
		exitlink.Revision
		Name, Address, Password, Failure, Mode string
		Port                                   int
		External                               *exitlink.Proxy `json:"external_proxy"`
		Rules                                  exitlink.Rules
	}
	var old struct {
		Outgoing *dial
		Named    []dial
		Incoming []exitlink.Inbound
		Routes   map[int64]legacyRoute
	}
	var raw string
	err := tx.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='agent_exit'").Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(raw), &old); err != nil {
		return fmt.Errorf("decode stored agent exit mirror: %w", err)
	}
	out := exitlink.Configuration{Incoming: old.Incoming, Routes: map[int64]exitlink.RoutePolicy{}}
	local, err := LocalServerID(ctx, tx)
	if err != nil {
		return err
	}
	resolve := func(name string) int64 {
		if name == "direct" {
			return 0
		}
		if name == "default" {
			name = ""
		}
		return migrationSource(name)
	}
	paths := old.Named
	if old.Outgoing != nil {
		paths = append(paths, *old.Outgoing)
	}
	for _, d := range paths {
		id := migrationSource(d.Name)
		kind := "managed"
		if d.External != nil {
			kind = d.External.Type
			d.Port = 0
		}
		out.Outbounds = append(out.Outbounds, exitlink.Instance{Revision: exitlink.Revision{ID: id, Version: d.Version}, Kind: kind, Address: d.Address, Password: d.Password, Port: d.Port, External: d.External, Failure: d.Failure})
		if _, err := tx.ExecContext(ctx, "INSERT INTO migration_targets VALUES(?,?,?)", local, d.Name, id); err != nil {
			return err
		}
		var sample string
		if d.Name == "" {
			err = tx.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='exit_probe'").Scan(&sample)
		} else {
			err = tx.QueryRowContext(ctx, "SELECT sample FROM old_outbound_probes WHERE link_id=?", d.ID).Scan(&sample)
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO outbound_probes(outbound_id,sample) VALUES(?,json_set(json_remove(?,'$.id'),'$.outbound_id',?))`, id, sample, id)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	rows, err := tx.QueryContext(ctx, "SELECT id FROM inbounds WHERE server_id=?", local)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var in int64
		if err := rows.Scan(&in); err != nil {
			return err
		}
		if p, ok := old.Routes[in]; ok {
			out.Routes[in] = p.convert(resolve)
		} else if d := old.Outgoing; d != nil {
			out.Routes[in] = inheritedRoute(migrationSource(""), d.Mode, d.Rules)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	return SetSetting(ctx, tx, AgentExit, out)
}

// Include retired targets that still have counters. Never reuse a current
// outbound's identity for an unrelated historical name.
func migrateMeterSources(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT server_id,target FROM route_hours UNION SELECT (SELECT id FROM servers WHERE is_local),target FROM route_meters`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var server int64
		var target string
		if err := rows.Scan(&server, &target); err != nil {
			return err
		}
		name, _ := strings.CutPrefix(target, "fallback/")
		if name == "direct" {
			continue
		}
		if name == "default" {
			name = ""
		}
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO migration_targets VALUES(?,?,?)", server, name, migrationSource(name)); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	rows, err = tx.QueryContext(ctx, "SELECT entry,name,id FROM migration_targets WHERE entry>0")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var entry, id int64
		var name string
		if err := rows.Scan(&entry, &name, &id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO migration_source_names VALUES(?,?,?)", entry, name, migrationSource(name)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO meter_sources(server_id,source_id,outbound_id) VALUES(?,?,?)", entry, migrationSource(name), id); err != nil {
			return err
		}
	}
	return rows.Err()
}
