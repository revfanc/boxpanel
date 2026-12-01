package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/exitlink"
)

var ErrExitRemoved = errors.New("server removed; clear its managed exit links")

type ExitReport struct {
	Probes []exitlink.Probe `json:"probes,omitempty"`
	Usage  *exitlink.Totals `json:"usage,omitempty"`
	Ports  string           `json:"ports,omitempty"`
}

func (r *ExitReport) Valid(protocol int) bool {
	if r == nil {
		return true
	}
	if protocol < GlobalOutboundProtocol || r.Usage != nil && !r.Usage.Valid() {
		return false
	}
	if r.Ports != "" {
		if _, err := exitlink.DecodePorts(r.Ports); err != nil {
			return false
		}
	}
	if len(r.Probes) > exitlink.MaxOutbounds {
		return false
	}
	seen := map[int64]bool{}
	for i := range r.Probes {
		p := &r.Probes[i]
		if seen[p.ID] || !validExitProbe(p) {
			return false
		}
		seen[p.ID] = true
	}
	return true
}
func validExitProbe(p *exitlink.Probe) bool {
	if p != nil && p.ExitIP != "" {
		ip, err := netip.ParseAddr(p.ExitIP)
		if err != nil || !ValidPublicIP(ip) {
			return false
		}
	}
	return p == nil || p.ID > 0 && p.Version > 0 && p.CheckedAt > 0 && p.Available != nil &&
		(p.Failures == 2 && !*p.Available || p.Failures >= 0 && p.Failures < 2 && *p.Available)
}

func (m *Master) recordExitReport(ctx context.Context, tx *sql.Tx, entryID int64, report *ExitReport, now time.Time) error {
	if report == nil {
		return nil
	}
	if report.Ports != "" {
		if _, err := tx.ExecContext(ctx, "UPDATE servers SET exit_ports=?,exit_ports_at=? WHERE id=?", report.Ports, now.Unix(), entryID); err != nil {
			return fmt.Errorf("store node exit port inventory: %w", err)
		}
	}
	if report.Usage != nil {
		var previous exitlink.Totals
		if err := tx.QueryRowContext(ctx, "SELECT exit_traffic_up,exit_traffic_down FROM servers WHERE id=?", entryID).Scan(&previous.Up, &previous.Down); err != nil {
			return fmt.Errorf("read forwarded traffic baseline: %w", err)
		}
		if err := db.RecordForwardedHour(ctx, tx, now, entryID, max(0, report.Usage.Up-previous.Up), max(0, report.Usage.Down-previous.Down)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE servers SET exit_traffic_up=max(exit_traffic_up,?),
			exit_traffic_down=max(exit_traffic_down,?) WHERE id=?`, report.Usage.Up, report.Usage.Down, entryID); err != nil {
			return fmt.Errorf("store node exit totals: %w", err)
		}
	}
	record := func(p *exitlink.Probe) error {
		if p == nil || p.CheckedAt < now.Add(-exitlink.ProbeExpires).Unix() || p.CheckedAt > now.Unix()+maxClockSkew {
			return nil
		}
		return db.RecordExitProbe(ctx, tx, entryID, *p, func(targetIP string, incident int64, recovered bool) error {
			if m.OnExitAvailability == nil {
				return nil
			}
			return m.OnExitAvailability(ctx, tx, entryID, p.ID, targetIP, time.Unix(incident, 0), now, recovered)
		})
	}
	for i := range report.Probes {
		p := &report.Probes[i]
		if err := record(p); err != nil {
			return err
		}
	}
	return nil
}

func replaceExitMirror(ctx context.Context, tx *sql.Tx, cfg *exitlink.Configuration) error {
	var revisions []exitlink.Revision
	if cfg != nil {
		for _, out := range cfg.Outbounds {
			revisions = append(revisions, out.Revision)
		}
	}
	raw, err := json.Marshal(revisions)
	if err != nil {
		return fmt.Errorf("encode outbound revisions: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM outbound_probes WHERE NOT EXISTS (SELECT 1 FROM json_each(?) WHERE json_extract(value,'$.id')=outbound_id AND json_extract(value,'$.revision')=json_extract(sample,'$.revision'))`, string(raw)); err != nil {
		return fmt.Errorf("remove obsolete outbound samples: %w", err)
	}
	if cfg == nil || cfg.Empty() {
		return db.DeleteSetting(ctx, tx, db.AgentExit)
	}
	return db.SetSetting(ctx, tx, db.AgentExit, *cfg)
}

func (n *Node) exitReport(ctx context.Context) *ExitReport {
	report := &ExitReport{}
	if n.ExitPorts != nil {
		read, cancel := context.WithTimeout(ctx, time.Second)
		sockets, err := n.ExitPorts(read)
		cancel()
		if err == nil {
			var ports []int
			for s := range sockets {
				ports = append(ports, s.Port)
			}
			report.Ports = exitlink.EncodePorts(ports)
		}
	}
	cfg, _ := db.GetSetting(ctx, n.Reader, db.AgentExit)
	for _, out := range cfg.Outbounds {
		if p, err := db.ReadProbe(ctx, n.Reader, out.ID); err == nil && p.Revision() == out.Revision && p.Available != nil {
			report.Probes = append(report.Probes, p)
		}
	}
	if s, err := db.GetSetting(ctx, n.Reader, db.ExitUsage); err == nil {
		report.Usage = &s.Total
	}
	if report.Ports == "" && len(report.Probes) == 0 && report.Usage == nil {
		return nil
	}
	return report
}

func (n *Node) clearRemovedExit(ctx context.Context) error {
	if _, err := db.GetSetting(ctx, n.Reader, db.AgentExit); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	return n.Manager.Apply(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := n.verifyIdentity(ctx, tx); err != nil {
			return err
		}
		return replaceExitMirror(ctx, tx, nil)
	})
}
