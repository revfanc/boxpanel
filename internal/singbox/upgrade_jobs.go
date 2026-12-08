package singbox

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/revfanc/boxpanel/internal/db"
)

type CoreUpgrade struct {
	ID       string `json:"id"`
	Target   string `json:"target"`
	State    string `json:"state"`
	Previous string `json:"previous,omitempty"`
	Error    string `json:"error,omitempty"`
}

func (j CoreUpgrade) Valid() bool {
	if len(j.ID) != base64.RawURLEncoding.EncodedLen(32) {
		return false
	}
	id, err := base64.RawURLEncoding.Strict().DecodeString(j.ID)
	if err != nil || len(id) != 32 || !validUpgradeVersion(j.Target) || (j.Previous != "" && !validUpgradeVersion(j.Previous)) {
		return false
	}
	switch j.State {
	case "queued", "downloading", "checking", "switching", "succeeded":
		return j.Error == ""
	case "failed":
		switch j.Error {
		case "download", "not_newer", "config", "check", "install", "interrupted":
			return true
		}
	case "rolled_back", "recovery_failed":
		return j.Error == "start" || j.Error == "interrupted" || j.Error == "install"
	}
	return false
}

func validUpgradeVersion(v string) bool {
	version, err := NormalizeVersion(v)
	return err == nil && version == v
}

func (j CoreUpgrade) Active() bool {
	switch j.State {
	case "queued", "downloading", "checking", "switching", "recovery_failed":
		return true
	}
	return false
}

func CurrentCoreUpgrade(ctx context.Context, q db.SettingsDB, owner int64) (*CoreUpgrade, error) {
	var j CoreUpgrade
	err := q.QueryRowContext(ctx, `SELECT id,target,state,previous,error FROM core_upgrades WHERE server_id=? ORDER BY rowid DESC LIMIT 1`, owner).Scan(&j.ID, &j.Target, &j.State, &j.Previous, &j.Error)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read core upgrade: %w", err)
	}
	return &j, nil
}

// QueueCoreUpgrade coalesces active tasks and retains completed IDs so a
// retransmitted agent command can never execute twice.
func QueueCoreUpgrade(ctx context.Context, q db.SettingsDB, owner int64, target, id string) (*CoreUpgrade, error) {
	var err error
	if id == "" {
		id, err = randomID()
		if err != nil {
			return nil, err
		}
	}
	j := CoreUpgrade{ID: id, Target: target, State: "queued"}
	if !j.Valid() {
		return nil, errors.New("invalid core upgrade command")
	}
	if _, err = q.ExecContext(ctx, `INSERT INTO core_upgrades(id,server_id,target,state) VALUES(?,?,?,'queued') ON CONFLICT DO NOTHING`, id, owner, target); err != nil {
		return nil, fmt.Errorf("queue core upgrade: %w", err)
	}
	return CurrentCoreUpgrade(ctx, q, owner)
}

// A report is scoped to the signing server and the exact command. Terminal
// outcomes and newer progress cannot be overwritten by delayed heartbeats.
func RecordCoreReport(ctx context.Context, q db.SettingsDB, owner int64, j CoreUpgrade) error {
	_, err := updateCoreJob(ctx, q, owner, j)
	return err
}

// Local persistence must succeed before the worker may touch the active binary.
func saveCoreJob(ctx context.Context, q db.SettingsDB, owner int64, j CoreUpgrade) error {
	result, err := updateCoreJob(ctx, q, owner, j)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("core upgrade is no longer current")
	}
	return nil
}

func updateCoreJob(ctx context.Context, q db.SettingsDB, owner int64, j CoreUpgrade) (sql.Result, error) {
	if !j.Valid() {
		return nil, errors.New("invalid core upgrade report")
	}
	return q.ExecContext(ctx, `UPDATE core_upgrades SET state=?,previous=?,error=?
        WHERE server_id=? AND id=? AND target=? AND state IN ('queued','downloading','checking','switching','recovery_failed')
        AND (CASE state WHEN 'queued' THEN 0 WHEN 'downloading' THEN 1 WHEN 'checking' THEN 2 WHEN 'switching' THEN 3 ELSE 4 END)
        <= (CASE ? WHEN 'queued' THEN 0 WHEN 'downloading' THEN 1 WHEN 'checking' THEN 2 WHEN 'switching' THEN 3 ELSE 4 END)`, j.State, j.Previous, j.Error, owner, j.ID, j.Target, j.State)
}
