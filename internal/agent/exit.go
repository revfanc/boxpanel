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
	Forwarded map[int64]exitlink.Totals `json:"forwarded,omitempty"`
	Probes    []exitlink.Probe          `json:"probes,omitempty"`
	Usage     *exitlink.Totals          `json:"usage,omitempty"`
	Ports     string                    `json:"ports,omitempty"`
}

func (r *ExitReport) Valid(protocol int) bool {
	if r == nil {
		return true
	}
	if protocol < ExitTargetProtocol || r.Usage != nil && !r.Usage.Valid() {
		return false
	}
	for id, total := range r.Forwarded {
		if id <= 0 || !total.Valid() {
			return false
		}
	}
	if r.Ports != "" {
		if _, err := exitlink.DecodePorts(r.Ports); err != nil {
			return false
		}
	}

	seen := map[exitlink.Target]bool{}
	for i := range r.Probes {
		p := &r.Probes[i]
		if seen[p.Target] || !validExitProbe(p) || protocol < UDPProbeProtocol && p.UDP.CheckedAt != 0 {
			return false
		}
		seen[p.Target] = true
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
	return p == nil || p.Target.Remote() && p.Version > 0 && p.UDP.Valid(p.CheckedAt) && p.CheckedAt > 0 && p.Available != nil &&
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
	for link, total := range report.Forwarded {
		if _, err := tx.ExecContext(ctx, "UPDATE exit_links SET forwarded_up=max(forwarded_up,?),forwarded_down=max(forwarded_down,?) WHERE id=? AND exit_id=?", total.Up, total.Down, link, entryID); err != nil {
			return err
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
			return m.OnExitAvailability(ctx, tx, entryID, p.Target, targetIP, time.Unix(incident, 0), now, recovered)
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
		for _, out := range cfg.Targets {
			revisions = append(revisions, out.Revision)
		}
	}
	raw, err := json.Marshal(revisions)
	if err != nil {
		return fmt.Errorf("encode outbound revisions: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM target_probes WHERE NOT EXISTS (SELECT 1 FROM json_each(?) WHERE json_extract(value,'$.target')=target AND json_extract(value,'$.revision')=json_extract(sample,'$.revision'))`, string(raw)); err != nil {
		return fmt.Errorf("remove obsolete outbound samples: %w", err)
	}
	var incoming []int64
	if cfg != nil {
		for _, in := range cfg.Incoming {
			incoming = append(incoming, in.ID)
		}
	}
	kept, err := json.Marshal(incoming)
	if err != nil {
		return err
	}
	// A temporarily withdrawn listener may return with the same ID. Its next
	// nft counter starts at zero, while its accumulated total must survive.
	if _, err := tx.ExecContext(ctx, "UPDATE forward_samples SET boot='',raw_up=0,raw_down=0 WHERE link_id NOT IN (SELECT value FROM json_each(?))", string(kept)); err != nil {
		return err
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
	for _, in := range cfg.Incoming {
		var total exitlink.Totals
		if err := n.Reader.QueryRowContext(ctx, "SELECT up,down FROM forward_samples WHERE link_id=?", in.ID).Scan(&total.Up, &total.Down); err == nil {
			if report.Forwarded == nil {
				report.Forwarded = map[int64]exitlink.Totals{}
			}
			report.Forwarded[in.ID] = total
		}
	}
	for _, out := range cfg.Targets {
		if p, err := db.ReadProbe(ctx, n.Reader, out.Target); err == nil && p.Revision() == out.Revision && p.Available != nil {
			if n.masterProtocol < UDPProbeProtocol || p.UDP.CheckedAt == 0 {
				p.UDP = exitlink.UDPSample{}
			}
			report.Probes = append(report.Probes, p)
		}
	}
	if s, err := db.GetSetting(ctx, n.Reader, db.ExitUsage); err == nil {
		report.Usage = &s.Total
	}
	if report.Ports == "" && len(report.Probes) == 0 && len(report.Forwarded) == 0 && report.Usage == nil {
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
