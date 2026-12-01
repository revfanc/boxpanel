package outbound

import (
	"context"
	"database/sql"
	"time"

	"github.com/revfanc/boxpanel/internal/exitlink"
)

// Lease owns a temporary, source-restricted listener exclusively for one test.
type Lease struct {
	ID, Target, Generation int64
	Hop                    exitlink.Instance
}

func (s Service) TestListener(ctx context.Context, tx *sql.Tx, entry, target int64) (Lease, error) {
	var lease Lease
	var source string
	var capable, busy bool
	err := tx.QueryRowContext(ctx, "SELECT exit_address,is_local OR protocol>=?,EXISTS(SELECT 1 FROM outbound_tests WHERE entry_id=s.id) FROM servers s WHERE id=? AND status<>'removed'", exitlink.GlobalOutboundProtocol, entry).Scan(&source, &capable, &busy)
	if err != nil {
		return lease, err
	}
	if !capable {
		return lease, unavailable("exit_upgrade_required", "请升级入口并等待节点心跳。")
	}
	if busy {
		return lease, &Error{Status: 409, Code: "proxy_test_busy", Hint: "请等待此入口已有的测试结束。"}
	}
	hop, err := s.managedEndpoint(ctx, tx, entry, target, source, false)
	if err != nil {
		return lease, err
	}
	lease.Hop, lease.Target = hop, target
	if err := tx.QueryRowContext(ctx, "INSERT INTO outbound_tests(entry_id,exit_id,port,password,expires_at) VALUES(?,?,?,?,?) RETURNING id", entry, target, hop.Port, hop.Password, time.Now().Add(3*time.Minute).Unix()).Scan(&lease.ID); err != nil {
		return lease, err
	}
	err = tx.QueryRowContext(ctx, "SELECT iif(is_local,0,desired_generation) FROM servers WHERE id=?", target).Scan(&lease.Generation)
	return lease, err
}
func ReleaseTest(ctx context.Context, tx *sql.Tx, id int64) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM outbound_tests WHERE id=?", id)
	return err
}
func ExpireTests(ctx context.Context, tx *sql.Tx, now time.Time) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM outbound_tests WHERE expires_at<=?", now.Unix())
	return err
}
