package db

import (
	"context"
	"database/sql"
	"fmt"
)

const (
	RoleMaster = "master"
	RoleAgent  = "agent"
)

// UserServerAccess is a boolean SQL expression over a row of users that is
// true when that user may use the server bound to its single parameter.
const UserServerAccess = "(users.all_servers=1 OR EXISTS (SELECT 1 FROM user_servers WHERE user_servers.user_id=users.id AND user_servers.server_id=?))"

// LocalServerID identifies the server that owns this process's kernel and firewall.
func LocalServerID(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (int64, error) {
	var id int64
	if err := q.QueryRowContext(ctx, "SELECT id FROM servers WHERE is_local=1").Scan(&id); err != nil {
		return 0, fmt.Errorf("read local server: %w", err)
	}
	return id, nil
}

// InboundAccessProtocol is the first node protocol with per-user inbound grants.
const InboundAccessProtocol = 14

// UserInboundAccess joins users u, inbounds i, and servers s. Bind the
// minimum inbound-access protocol to exclude partial grants on older nodes.
const UserInboundAccess = `(u.all_servers OR EXISTS (SELECT 1 FROM user_servers a WHERE a.user_id=u.id AND a.server_id=i.server_id)
 OR ((s.is_local OR s.protocol>=?) AND EXISTS (SELECT 1 FROM user_inbounds a WHERE a.user_id=u.id AND a.inbound_id=i.id)))`

// ServerInboundGrants returns the individually selected inbound IDs on this
// server. Callers also check UserServerAccess for dynamic whole-server grants.
func ServerInboundGrants(ctx context.Context, tx *sql.Tx, serverID int64) (map[int64][]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT a.user_id,a.inbound_id FROM user_inbounds a
 JOIN inbounds i ON i.id=a.inbound_id WHERE i.server_id=? ORDER BY a.user_id,a.inbound_id`, serverID)
	if err != nil {
		return nil, fmt.Errorf("read inbound grants: %w", err)
	}
	defer rows.Close()
	grants := map[int64][]int64{}
	for rows.Next() {
		var uid, iid int64
		if err := rows.Scan(&uid, &iid); err != nil {
			return nil, fmt.Errorf("scan inbound grant: %w", err)
		}
		grants[uid] = append(grants[uid], iid)
	}
	return grants, rows.Err()
}
