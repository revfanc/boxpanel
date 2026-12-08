package singbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/filelock"
)

type installCore func(context.Context, string, string) error

// RunCoreUpgrades executes only commands addressed to the kernel on this host.
func (m *Manager) RunCoreUpgrades(ctx context.Context, maintenance func(context.Context) (func(), bool), logger *slog.Logger) {
	if m.unsupported {
		return
	}
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	for {
		if err := m.runCoreUpgrade(ctx, maintenance, (Installer{Runner: m.runner}).Install); err != nil && ctx.Err() == nil {
			logger.Warn("内核升级任务未完成，请检查数据库、磁盘空间与内核服务。")
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (m *Manager) runCoreUpgrade(ctx context.Context, maintenance func(context.Context) (func(), bool), install installCore) error {
	owner, err := db.LocalServerID(ctx, m.readDB)
	if err != nil {
		return err
	}
	job, err := CurrentCoreUpgrade(ctx, m.readDB, owner)
	if err != nil || job == nil || !job.Active() || job.State == "recovery_failed" {
		return err
	}
	if maintenance != nil {
		release, ok := maintenance(ctx)
		if !ok {
			return nil
		}
		defer release()
	}
	unlock, err := filelock.TryAcquire(filepath.Join(filepath.Dir(m.binary), ".boxpanel-singbox-install.lock"))
	if errors.Is(err, filelock.ErrBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unlock()
	current, err := CurrentCoreUpgrade(ctx, m.db, owner)
	if err != nil || current == nil || current.ID != job.ID || !current.Active() {
		return err
	}
	job = current
	if !job.Valid() {
		return errors.New("invalid persisted core upgrade")
	}
	if job.State == "switching" || job.State == "recovery_failed" {
		return m.withCoreLock(ctx, func() error { return m.recoverCoreUpgrade(ctx) })
	}

	stage := m.coreStage(job.ID)
	candidate := filepath.Join(stage, "candidate")
	save := func(state, reason string) error {
		job.State, job.Error = state, reason
		return saveCoreJob(ctx, m.db, owner, *job)
	}
	// Any prior interruption before 'switching' left the live binary intact.
	if err := os.RemoveAll(stage); err != nil {
		return save("failed", "install")
	}
	if err := os.Mkdir(stage, 0700); err != nil {
		return save("failed", "install")
	}
	preserve := false
	defer func() {
		if !preserve {
			_ = os.RemoveAll(stage)
		}
	}()
	if job.State == "queued" {
		if err := save("downloading", ""); err != nil {
			return err
		}
	}
	if err := install(ctx, candidate, job.Target); err != nil {
		return save("failed", "download")
	}
	return m.withCoreLock(ctx, func() error {
		active, err := CurrentCoreUpgrade(ctx, m.db, owner)
		if err != nil || active == nil || active.ID != job.ID || !active.Active() {
			return err
		}
		if _, err := os.Stat(m.config + ".pending"); !errors.Is(err, os.ErrNotExist) {
			return save("failed", "config")
		}
		if info, err := os.Stat(m.config); err != nil || !info.Mode().IsRegular() {
			return save("failed", "config")
		}
		if info, err := os.Lstat(m.binary); err != nil || !info.Mode().IsRegular() {
			return save("failed", "install")
		}
		job.Previous, err = BinaryVersion(ctx, m.runner, m.binary)
		if err != nil {
			return save("failed", "install")
		}
		if compareStable(job.Previous, job.Target) >= 0 {
			return save("failed", "not_newer")
		}
		if err := save("checking", ""); err != nil {
			return err
		}
		check, cancel := context.WithTimeout(ctx, m.applyTimeout)
		_, err = m.runner.Run(check, candidate, "check", "-c", m.config)
		cancel()
		if err != nil {
			return save("failed", "check")
		}
		backup := filepath.Join(stage, "previous")
		if os.Link(m.binary, backup) != nil || syncDirectory(backup) != nil || syncDirectory(stage) != nil {
			return save("failed", "install")
		}
		// Persist both the old inode and its identity before the atomic rename.
		preserve = true
		if err := save("switching", ""); err != nil {
			return err
		}
		reason := "install"
		if err := (nativeApplyFiles{}).Rename(candidate, m.binary); err == nil {
			reason = "start"
			work, cancel := context.WithTimeout(ctx, m.applyTimeout)
			err = m.startCore(work)
			cancel()
			if err == nil {
				// If persistence fails, keep the backup. Recovery will consult the
				// actual committed job state before deciding whether to restore it.
				err = m.finishCoreUpgrade(ctx, owner, *job, "succeeded", "", job.Target)
				preserve = err != nil
				return err
			}
		}
		recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.recoveryTimeout)
		defer cancel()
		return m.rollbackCore(recovery, owner, *job, reason)
	})
}

func (m *Manager) coreStage(id string) string {
	return filepath.Join(filepath.Dir(m.binary), ".boxpanel-core-"+id)
}

func (m *Manager) withCoreLock(ctx context.Context, fn func() error) error {
	if err := m.lock(ctx); err != nil {
		return err
	}
	defer m.mu.Unlock()
	unlock, err := lockApply(ctx, m.config+".lock")
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}

// Wait through a short observation window after systemd first reports active.
func (m *Manager) startCore(ctx context.Context) error {
	if err := m.restartHealthy(ctx); err != nil {
		return err
	}
	end := time.NewTimer(min(m.healthTimeout, 2*time.Second))
	defer end.Stop()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-end.C:
			if m.CoreActive(ctx) {
				return nil
			}
			return errors.New("core exited after startup")
		case <-tick.C:
			if !m.CoreActive(ctx) {
				return errors.New("core exited after startup")
			}
		}
	}
}

func (m *Manager) finishCoreUpgrade(ctx context.Context, owner int64, job CoreUpgrade, state, reason, version string) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	job.State, job.Error = state, reason
	if err = saveCoreJob(ctx, tx, owner, job); err != nil {
		return err
	}
	if err = db.SetSetting(ctx, tx, db.SingboxVersion, version); err != nil {
		return err
	}
	return tx.Commit()
}

// Called under the configuration lock, before any new config mutation.
func (m *Manager) recoverCoreUpgrade(ctx context.Context) error {
	owner, err := db.LocalServerID(ctx, m.readDB)
	if err != nil {
		return err
	}
	job, err := CurrentCoreUpgrade(ctx, m.readDB, owner)
	if err != nil || job == nil || (job.State != "switching" && job.State != "recovery_failed") {
		return err
	}
	if !job.Valid() || job.Previous == "" {
		return errors.New("invalid interrupted core upgrade")
	}
	return m.rollbackCore(ctx, owner, *job, "interrupted")
}

func (m *Manager) rollbackCore(ctx context.Context, owner int64, job CoreUpgrade, reason string) error {
	stage := m.coreStage(job.ID)
	backup, restore := filepath.Join(stage, "previous"), filepath.Join(stage, "restore")
	// Keep the verified old inode available for another recovery attempt.
	old, err := BinaryVersion(ctx, m.runner, backup)
	if err == nil && old == job.Previous {
		_ = os.Remove(restore)
		if err = os.Link(backup, restore); err == nil {
			err = (nativeApplyFiles{}).Rename(restore, m.binary)
		}
	} else {
		// The administrator may have already restored the original binary.
		// Confirm its version before starting it or clearing the journal.
		live, versionErr := BinaryVersion(ctx, m.runner, m.binary)
		if versionErr == nil && live == job.Previous {
			err = nil
		} else {
			err = errors.New("old core backup unavailable")
		}
	}
	if err == nil {
		err = m.startCore(ctx)
	}
	if err != nil {
		job.State, job.Error = "recovery_failed", reason
		record, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		return errors.Join(fmt.Errorf("restore previous sing-box; inspect the unit and retry boxpanel apply: %w", err), saveCoreJob(record, m.db, owner, job))
	}
	if err := m.finishCoreUpgrade(ctx, owner, job, "rolled_back", reason, job.Previous); err != nil {
		return err
	}
	return os.RemoveAll(stage)
}
