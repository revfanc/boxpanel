package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/revfanc/boxpanel/internal/db"
)

type PortOpener interface {
	Open(context.Context, int, string) error
}

// OpenPanelFirewall records intent before touching the host, so even a partial
// firewall failure can be cleaned up by uninstall. Replay only manages instances
// enrolled by the installer; ordinary development/CLI instances are unchanged.
func OpenPanelFirewall(ctx context.Context, conn *sql.DB, port int, enroll bool, opener PortOpener) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("open panel firewall: invalid port; choose 1–65535")
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record panel firewall: %w", err)
	}
	defer tx.Rollback()
	ports, err := db.GetSetting(ctx, tx, db.PanelFirewallPorts)
	if errors.Is(err, sql.ErrNoRows) {
		if !enroll {
			return nil
		}
		ports, err = []int{}, nil
	}
	if err != nil {
		return err
	}
	for _, p := range ports {
		if p < 1 || p > 65535 {
			return fmt.Errorf("invalid recorded panel port; restore panel_firewall_ports before retrying")
		}
	}
	if !slices.Contains(ports, port) {
		ports = append(ports, port)
	}
	if err := db.SetSetting(ctx, tx, db.PanelFirewallPorts, ports); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record panel firewall: %w", err)
	}
	if err := opener.Open(ctx, port, "tcp"); err != nil {
		return fmt.Errorf("open panel firewall (check firewall permissions and retry): %w", err)
	}
	return nil
}

// RetirePanelPorts removes only installer-owned TCP rules after the last enrolled
// node has reached the current mount. Service ports and ACME remain protected.
func RetirePanelPorts(ctx context.Context, conn *sql.DB, active int, fw interface {
	Close(context.Context, int, string) error
}) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT port FROM panel_retired_ports r WHERE port<>? AND NOT EXISTS(SELECT 1 FROM panel_handoffs WHERE port=r.port)`, active)
	if err != nil {
		return err
	}
	var ports []int
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return err
		}
		ports = append(ports, n)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(ports) == 0 {
		return err
	}
	recorded, err := db.GetSetting(ctx, tx, db.PanelFirewallPorts)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for _, port := range ports {
		var shared bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM inbounds WHERE server_id=(SELECT id FROM servers WHERE is_local=1) AND enabled=1 AND port=?)
 OR EXISTS(SELECT 1 FROM managed_ports WHERE exit_id=(SELECT id FROM servers WHERE is_local=1) AND port=?)`, port, port).Scan(&shared); err != nil {
			return err
		}
		if index := slices.Index(recorded, port); index >= 0 && !shared && port != 80 {
			if err := fw.Close(ctx, port, "tcp"); err != nil {
				return fmt.Errorf("retire panel firewall: %w", err)
			}
			recorded = slices.Delete(recorded, index, index+1)
			if err := db.SetSetting(ctx, tx, db.PanelFirewallPorts, recorded); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM panel_retired_ports WHERE port=?", port); err != nil {
			return err
		}
	}
	return tx.Commit()
}
