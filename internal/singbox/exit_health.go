package singbox

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/revfanc/boxpanel/internal/confgen"
	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/exitlink"
)

// The main config and firewall plan contain both route outcomes. Only this
// local rule set changes when a probe confirms a failure or recovery.
func failedExitNetworks(out exitlink.Instance, probe exitlink.Probe) (tcp, udp bool) {
	if probe.Revision() != out.Revision {
		probe = exitlink.Probe{}
	}
	tcp = probe.PolicyDown
	udp = probe.UDP.PolicyDown
	if !exitlink.SupportsUDP(out.Kind) {
		// HTTP cannot forward UDP. When TCP is healthy its ordinary UDP
		// reject remains in force; a confirmed outage can permit fallback.
		udp = tcp
	}
	return tcp, udp
}

func exitHealthRules(out exitlink.Instance, probe exitlink.Probe) []byte {
	tcp, udp := failedExitNetworks(out, probe)
	switch {
	case tcp && udp:
		return []byte(`{"version":3,"rules":[{"network":["tcp","udp"]}]}`)
	case tcp:
		return []byte(`{"version":3,"rules":[{"network":["tcp"]}]}`)
	case udp:
		return []byte(`{"version":3,"rules":[{"network":["udp"]}]}`)
	default:
		return []byte(`{"version":3,"rules":[]}`)
	}
}

func (m *Manager) exitHealthPath(out exitlink.Instance) string {
	return filepath.Join(m.config+".exit-health", confgen.ExitHealthTag(out.Revision)+".json")
}

// Check the candidate with the installed core before its file watcher can see
// it. The rename also makes the decision available on independent core boots.
func (m *Manager) publishExitHealth(ctx context.Context, path string, data []byte) error {
	stage := path + ".tmp"
	if err := m.files.WriteFile(stage, data, 0600); err != nil {
		return fmt.Errorf("stage exit health rules: %w", err)
	}
	defer m.files.Remove(stage)
	if _, err := m.runner.Run(ctx, m.binary, "rule-set", "compile", "--output", os.DevNull, stage); err != nil {
		return fmt.Errorf("check exit health rules: %w", err)
	}
	return m.files.Rename(stage, path)
}

// Called under the apply lock, after validating the target identities. Rebuild
// from the SQLite snapshot on startup, including after an interrupted switch.
func (m *Manager) prepareExitHealth(ctx context.Context, s confgen.Snapshot) error {
	for _, out := range s.Exit.Targets {
		if out.Unavailable {
			continue
		}
		if err := out.Validate(); err != nil {
			return fmt.Errorf("validate exit health target: %w", err)
		}
		path := m.exitHealthPath(out)
		data := exitHealthRules(out, s.Probes[out.Target])
		old, err := m.files.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("read exit health rules: %w", err)
		}
		if bytes.Equal(old, data) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return fmt.Errorf("create exit health directory: %w", err)
		}
		if err := m.publishExitHealth(ctx, path, data); err != nil {
			return err
		}
	}
	return nil
}

// ApplyExitProbe serializes the revision check, watched file and DB commit
// with regular applies, but cannot restart the core or touch the firewall.
func (m *Manager) ApplyExitProbe(ctx context.Context, out exitlink.Instance, mutate Mutation) error {
	if mutate == nil || out.Unavailable || out.Validate() != nil {
		return fmt.Errorf("apply exit probe: invalid target or mutation")
	}
	return m.apply(ctx, mutate, &out)
}

func (m *Manager) switchExitHealth(ctx, recovery context.Context, conn *sql.Conn, tx *sql.Tx, out exitlink.Instance, mutate Mutation) error {
	if err := mutate(ctx, tx); err != nil {
		return err
	}
	probe, err := db.ReadProbe(ctx, tx, out.Target)
	if err != nil {
		return err
	}
	if probe.Revision() != out.Revision {
		return fmt.Errorf("apply exit probe: stale target revision")
	}
	path := m.exitHealthPath(out)
	old, err := m.files.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read active exit health rules: %w", err)
	}
	next := exitHealthRules(out, probe)
	changed := !bytes.Equal(old, next)
	if changed {
		if err := m.publishExitHealth(ctx, path, next); err != nil {
			// A directory fsync can fail after a successful rename.
			if live, readErr := m.files.ReadFile(path); readErr == nil && bytes.Equal(live, old) {
				return err
			}
			return errors.Join(err, m.publishExitHealth(recovery, path, old))
		}
	}
	if err := tx.Commit(); err != nil {
		discardConnection(conn)
		committed, readErr := db.ReadProbe(recovery, m.db, out.Target)
		if readErr != nil {
			return errors.Join(err, readErr)
		}
		if committed.Revision() == out.Revision && committed.CheckedAt == probe.CheckedAt && committed.PolicyDown == probe.PolicyDown && committed.UDP.PolicyDown == probe.UDP.PolicyDown {
			return nil
		}
		if changed {
			return errors.Join(err, m.publishExitHealth(recovery, path, exitHealthRules(out, committed)))
		}
		return err
	}
	return nil
}

// Retain rule sets used by the current config and the rollback copy. An
// interrupted full apply may also have left files for uncommitted revisions.
func (m *Manager) pruneExitHealth(previous []byte, current exitlink.Configuration) {
	dir := m.config + ".exit-health"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var backup struct {
		Route struct {
			RuleSet []struct{ Path string } `json:"rule_set"`
		}
	}
	if len(previous) > 0 && json.Unmarshal(previous, &backup) != nil {
		return
	}
	keep := map[string]bool{}
	for _, rs := range backup.Route.RuleSet {
		keep[rs.Path] = true
	}
	for _, out := range current.Targets {
		keep[m.exitHealthPath(out)] = true
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() && strings.HasPrefix(name, "bp-down-") && strings.HasSuffix(name, ".json") && !keep[filepath.Join(dir, name)] {
			_ = m.files.Remove(filepath.Join(dir, name))
		}
	}
}
