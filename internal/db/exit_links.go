package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/revfanc/boxpanel/internal/exitlink"
)

var (
	ExitAIRules              = SettingKey[exitlink.DestinationRules]{"exit_ai_rules"}
	ExitAILastAttempt        = SettingKey[int64]{"exit_ai_last_attempt"}
	ExitStreamingRules       = SettingKey[exitlink.DestinationRules]{"exit_streaming_rules"}
	ExitStreamingLastAttempt = SettingKey[int64]{"exit_streaming_last_attempt"}
	AgentExit                = SettingKey[exitlink.Configuration]{"agent_exit"}
	ExitUsage                = SettingKey[ExitCheckpoint]{"exit_usage"}
	ExitEver                 = SettingKey[bool]{"exit_ever"}
)

type ExitPresetSettings struct {
	Name        string
	Rules       SettingKey[exitlink.DestinationRules]
	LastAttempt SettingKey[int64]
}

var ExitPresets = [...]ExitPresetSettings{
	{exitlink.AIPreset, ExitAIRules, ExitAILastAttempt},
	{exitlink.StreamingPreset, ExitStreamingRules, ExitStreamingLastAttempt},
}

// ExitCheckpoint keeps the kernel baseline and the cumulative totals together.
// Linux counters persist across process restarts but reset at boot.
type ExitCheckpoint struct {
	BootID string          `json:"boot_id"`
	Raw    exitlink.Totals `json:"raw"`
	Total  exitlink.Totals `json:"total"`
}

func SetExitAddress(ctx context.Context, q SettingsDB, id int64, address string) error {
	if _, err := q.ExecContext(ctx, "UPDATE servers SET exit_address=? WHERE id=?", address, id); err != nil {
		return fmt.Errorf("store exit link address: %w", err)
	}
	return nil
}

func LocalExitConfig(ctx context.Context, q *sql.Tx, local int64) (exitlink.Configuration, error) {
	role, err := GetSetting(ctx, q, NodeRole)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return exitlink.Configuration{}, err
	}
	if role == RoleAgent {
		mirror, err := GetSetting(ctx, q, AgentExit)
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
		return mirror, err
	}
	return ServerExitConfig(ctx, q, local)
}

func ServerExitConfig(ctx context.Context, q *sql.Tx, id int64) (exitlink.Configuration, error) {
	var config exitlink.Configuration
	rows, err := q.QueryContext(ctx, `SELECT l.id,l.target,l.revision,l.entry_id,l.port,l.password,
 coalesce(json_extract(p.proxy,'$.type'),'server'),entry.exit_address,
 coalesce(s.exit_address,''),p.proxy,(l.unavailable<>'' OR state.reason<>'') FROM exit_links l JOIN exit_instance_state state ON state.id=l.id LEFT JOIN proxies p ON p.id=l.proxy_id
 JOIN servers entry ON entry.id=l.entry_id LEFT JOIN servers s ON s.id=l.exit_id
 WHERE l.entry_id=? OR l.exit_id=? ORDER BY l.target,l.id`, id, id)
	if err != nil {
		return config, fmt.Errorf("read exit instances: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var out exitlink.Instance
		var link, entry int64
		var source string
		var proxy sql.NullString
		if err := rows.Scan(&link, &out.Target, &out.Version, &entry, &out.Port, &out.Password, &out.Kind, &source, &out.Address, &proxy, &out.Unavailable); err != nil {
			return config, err
		}
		if entry == id {
			if out.Unavailable {
				out = exitlink.Instance{Revision: out.Revision, Kind: out.Kind, Unavailable: true}
			} else if proxy.Valid {
				if err := json.Unmarshal([]byte(proxy.String), &out.External); err != nil {
					return config, fmt.Errorf("decode proxy: %w", err)
				}
			}
			config.Targets = append(config.Targets, out)
		} else if source != "" {
			config.Incoming = append(config.Incoming, exitlink.Inbound{ID: link, Source: source, Port: out.Port, Password: out.Password})
		}
	}
	if err := rows.Err(); err != nil {
		return config, err
	}
	rows.Close()
	routes, err := q.QueryContext(ctx, "SELECT id,route_policy FROM inbounds WHERE server_id=? AND route_policy IS NOT NULL ORDER BY id", id)
	if err != nil {
		return config, fmt.Errorf("read inbound routing: %w", err)
	}
	defer routes.Close()
	for routes.Next() {
		var inbound int64
		var raw string
		var policy exitlink.RoutePolicy
		if err := routes.Scan(&inbound, &raw); err != nil {
			return config, err
		}
		if err := json.Unmarshal([]byte(raw), &policy); err != nil {
			return config, fmt.Errorf("read inbound route policy: %w", err)
		}
		if config.Routes == nil {
			config.Routes = make(map[int64]exitlink.RoutePolicy)
		}
		config.Routes[inbound] = policy
	}
	return config, routes.Err()
}

func ReadLocalExit(ctx context.Context, q *sql.DB) (exitlink.Configuration, error) {
	tx, err := q.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return exitlink.Configuration{}, fmt.Errorf("read local exit snapshot: %w", err)
	}
	defer tx.Rollback()
	local, err := LocalServerID(ctx, tx)
	if err != nil {
		return exitlink.Configuration{}, err
	}
	return LocalExitConfig(ctx, tx, local)
}

// RecordExitProbe accepts only a fresh result for the link currently owned by
// the reporting entry. Its callback queues an alert in the same transaction.
func RecordExitProbe(ctx context.Context, tx *sql.Tx, entryID int64, probe exitlink.Probe, onTransition func(targetIP string, incident int64, recovered bool) error) error {
	if probe.Available == nil {
		return nil
	}
	var checkedAt, incident, tcpDownSince int64
	var available *bool
	var targetIP string
	err := tx.QueryRowContext(ctx, `SELECT l.checked_at,l.available,l.incident_at,l.tcp_down_since,coalesce(s.exit_address,json_extract(p.proxy,'$.host')) FROM exit_links l LEFT JOIN proxies p ON p.id=l.proxy_id
		LEFT JOIN servers s ON s.id=l.exit_id WHERE l.entry_id=? AND l.target=? AND l.revision=? AND l.unavailable=''`, entryID, probe.Target, probe.Version).
		Scan(&checkedAt, &available, &incident, &tcpDownSince, &targetIP)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read exit link probe state: %w", err)
	}
	if probe.CheckedAt <= checkedAt {
		return nil
	}
	if up := *probe.Available; available == nil || up != *available {
		if !up {
			incident = probe.CheckedAt
		}
		if incident > 0 && onTransition != nil {
			if err := onTransition(targetIP, incident, up); err != nil {
				return err
			}
		}
		if up {
			incident = 0
		}
	}
	if *probe.Available {
		tcpDownSince = 0
	} else if tcpDownSince == 0 || probe.CheckedAt-checkedAt > int64(exitlink.ProbeExpires/time.Second) {
		tcpDownSince = probe.CheckedAt
	}
	var udp any
	if probe.UDP.CheckedAt > 0 {
		raw, err := json.Marshal(probe.UDP)
		if err != nil {
			return err
		}
		udp = string(raw)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE exit_links SET tcp_down_since=?,udp_sample=?,checked_at=?,available=?,policy_down=?,incident_at=?,exit_ip=coalesce(nullif(?,''),exit_ip) WHERE entry_id=? AND target=?`,
		tcpDownSince, udp, probe.CheckedAt, *probe.Available, probe.PolicyDown, incident, probe.ExitIP, entryID, probe.Target); err != nil {
		return fmt.Errorf("record exit link probe: %w", err)
	}
	return nil
}

func ReadProbe(ctx context.Context, q SettingsDB, id exitlink.Target) (exitlink.Probe, error) {
	var raw string
	var p exitlink.Probe
	err := q.QueryRowContext(ctx, "SELECT sample FROM target_probes WHERE target=?", id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return p, fmt.Errorf("read outbound health: %w", err)
	}
	err = json.Unmarshal([]byte(raw), &p)
	return p, err
}

func SaveProbe(ctx context.Context, tx *sql.Tx, p exitlink.Probe) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO target_probes(target,sample) VALUES(?,?) ON CONFLICT(target) DO UPDATE SET sample=excluded.sample", p.Target, string(raw))
	return err
}

func DecodeUDPSample(raw sql.NullString) (exitlink.UDPSample, error) {
	var sample exitlink.UDPSample
	if raw.Valid {
		if err := json.Unmarshal([]byte(raw.String), &sample); err != nil {
			return sample, fmt.Errorf("decode exit UDP probe: %w", err)
		}
	}
	return sample, nil
}
