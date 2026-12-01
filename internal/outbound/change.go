package outbound

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"

	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/singbox"
)

type Applier interface {
	Apply(context.Context, singbox.Mutation) error
}

// Change commits remote-only changes directly. When local listeners or routes
// change, it rolls the preview back and reruns the entire mutation under Apply.
func Change(ctx context.Context, conn *sql.DB, mutate singbox.Mutation, applier Applier) (bool, error) {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin outbound change: %w", err)
	}
	defer tx.Rollback()
	local, err := db.LocalServerID(ctx, tx)
	if err != nil {
		return false, err
	}
	before, err := db.ServerExitConfig(ctx, tx, local)
	if err != nil {
		return false, err
	}
	if err := mutate(ctx, tx); err != nil {
		return false, err
	}
	after, err := db.ServerExitConfig(ctx, tx, local)
	if err != nil {
		return false, err
	}
	if reflect.DeepEqual(before, after) {
		if err := tx.Commit(); err != nil {
			return false, fmt.Errorf("commit outbound change: %w", err)
		}
		return false, nil
	}
	if err := tx.Rollback(); err != nil {
		return false, fmt.Errorf("rollback outbound preview: %w", err)
	}
	if applier == nil {
		return false, singbox.ErrUnsupported
	}
	return true, applier.Apply(ctx, mutate)
}
