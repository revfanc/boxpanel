// Package outbound owns global definitions and reconciles the private instances
// required by each entry's inbound routes. Callers supply the Apply transaction.
package outbound

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/revfanc/boxpanel/internal/alerts"
	"github.com/revfanc/boxpanel/internal/exitlink"
)

type Service struct {
	AllocatePort func(context.Context, *sql.Tx, int64, bool, []int) (int, error)
}
type Error struct {
	Status              int
	Code, Hint          string
	Inbounds, Outbounds []int64
}

func (e *Error) Error() string            { return e.Code + ": " + e.Hint }
func invalid(hint string) error           { return &Error{Status: 400, Code: "invalid_argument", Hint: hint} }
func unavailable(code, hint string) error { return &Error{Status: 422, Code: code, Hint: hint} }

type reader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}
type scanner interface{ Scan(...any) error }

const definitionColumns = "id,name,kind,coalesce(exit_id,0),coalesce(via_id,0),external_proxy,failure"

func scan(row scanner) (exitlink.Outbound, error) {
	var d exitlink.Outbound
	var raw sql.NullString
	err := row.Scan(&d.ID, &d.Name, &d.Kind, &d.ExitID, &d.ViaID, &raw, &d.Failure)
	if err == nil && raw.Valid {
		err = json.Unmarshal([]byte(raw.String), &d.External)
	}
	return d, err
}
func Get(ctx context.Context, q reader, id int64) (exitlink.Outbound, error) {
	return scan(q.QueryRowContext(ctx, "SELECT "+definitionColumns+" FROM outbounds WHERE id=?", id))
}
func List(ctx context.Context, tx *sql.Tx) ([]exitlink.Outbound, error) {
	rows, err := tx.QueryContext(ctx, "SELECT "+definitionColumns+" FROM outbounds ORDER BY name,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ds := []exitlink.Outbound{}
	for rows.Next() {
		d, err := scan(rows)
		if err != nil {
			return nil, err
		}
		ds = append(ds, d)
	}
	return ds, rows.Err()
}
func ids(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	vs := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		vs = append(vs, id)
	}
	return vs, rows.Err()
}

const referencedBy = "(json_extract(route_policy,'$.default')=? OR EXISTS(SELECT 1 FROM json_each(route_policy,'$.rules') WHERE json_extract(value,'$.outbound')=?))"

func references(ctx context.Context, tx *sql.Tx, id int64) (*Error, error) {
	e := &Error{Status: 409, Code: "outbound_in_use", Hint: "请先修改引用此出站的入站和经由设置。"}
	var err error
	e.Inbounds, err = ids(ctx, tx, "SELECT id FROM inbounds WHERE "+referencedBy+" ORDER BY id", id, id)
	if err != nil {
		return nil, err
	}
	e.Outbounds, err = ids(ctx, tx, "SELECT id FROM outbounds WHERE via_id=? ORDER BY id", id)
	return e, err
}
func Validate(ctx context.Context, tx *sql.Tx, d exitlink.Outbound) error {
	if d.Failure != exitlink.Block && d.Failure != exitlink.Fallback {
		return invalid("请选择阻断或回退直连。")
	}
	if d.Kind == "managed" {
		if d.ExitID <= 0 || d.External != nil || d.ViaID != 0 {
			return invalid("请选择一台托管服务器。")
		}
		var found bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM servers WHERE id=? AND status<>'removed')", d.ExitID).Scan(&found); err != nil {
			return err
		}
		if !found {
			return invalid("请重新选择可用的托管服务器。")
		}
	} else {
		if d.ExitID != 0 || d.External == nil || d.External.Type != d.Kind || d.External.Validate() != nil {
			return invalid("请检查代理协议、主机、端口及认证信息。")
		}
		if d.ViaID != 0 {
			via, err := Get(ctx, tx, d.ViaID)
			if errors.Is(err, sql.ErrNoRows) || err == nil && (via.Kind != "managed" || via.ID == d.ID) {
				return invalid("经由仅可选择另一个托管出站。")
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}
func (s Service) Save(ctx context.Context, tx *sql.Tx, d exitlink.Outbound) (int64, error) {
	var old exitlink.Outbound
	var err error
	if d.ID != 0 {
		old, err = Get(ctx, tx, d.ID)
		if err != nil {
			return 0, err
		}
	}
	if !exitlink.ValidOutboundName(d.Name) && (d.ID == 0 || old.Name != d.Name) {
		return 0, invalid("请填写 1–64 字节的唯一出站名称，仅使用字母、数字、空格、下划线或短横线。")
	}
	if err := Validate(ctx, tx, d); err != nil {
		return 0, err
	}
	var count, collision int
	if err := tx.QueryRowContext(ctx, "SELECT count(*),count(*) FILTER(WHERE name=? AND id<>?) FROM outbounds", d.Name, d.ID).Scan(&count, &collision); err != nil {
		return 0, err
	}
	if collision != 0 || d.ID == 0 && count >= exitlink.MaxOutbounds {
		return 0, &Error{Status: 409, Code: "outbound_limit_or_name", Hint: "请更换名称，或删除闲置出站后重试（最多 64 个）。"}
	}
	var proxy any
	if d.External != nil {
		raw, err := json.Marshal(d.External)
		if err != nil {
			return 0, err
		}
		proxy = string(raw)
	}
	if d.ID == 0 {
		err = tx.QueryRowContext(ctx, "INSERT INTO outbounds(name,kind,exit_id,via_id,external_proxy,failure) VALUES(?,?,nullif(?,0),nullif(?,0),?,?) RETURNING id", d.Name, d.Kind, d.ExitID, d.ViaID, proxy, d.Failure).Scan(&d.ID)
		return d.ID, err
	}
	if old.Kind == "managed" && d.Kind != "managed" {
		refs, err := references(ctx, tx, d.ID)
		if err != nil {
			return 0, err
		}
		if len(refs.Outbounds) > 0 {
			return 0, refs
		}
	}
	_, err = tx.ExecContext(ctx, "UPDATE outbounds SET name=?,kind=?,exit_id=nullif(?,0),via_id=nullif(?,0),external_proxy=?,failure=? WHERE id=?", d.Name, d.Kind, d.ExitID, d.ViaID, proxy, d.Failure, d.ID)
	if err != nil {
		return 0, err
	}
	sameProxy := old.External == nil && d.External == nil || old.External != nil && d.External != nil && *old.External == *d.External
	if old.Kind == d.Kind && old.ExitID == d.ExitID && old.ViaID == d.ViaID && old.Failure == d.Failure && sameProxy {
		return d.ID, nil
	}
	entries, err := ids(ctx, tx, "SELECT DISTINCT entry_id FROM exit_links WHERE outbound_id=? OR outbound_id IN (SELECT id FROM outbounds WHERE via_id=?) ORDER BY entry_id", d.ID, d.ID)
	if err != nil {
		return 0, err
	}
	for _, entry := range entries {
		if err := s.Reconcile(ctx, tx, entry); err != nil {
			return 0, err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE exit_links SET revision=revision+1,checked_at=0,available=NULL,policy_down=0,incident_at=0,exit_ip=''
 WHERE outbound_id=? OR outbound_id IN (SELECT id FROM outbounds WHERE via_id=?)`, d.ID, d.ID)
	return d.ID, err
}
func Delete(ctx context.Context, tx *sql.Tx, id int64) error {
	if _, err := Get(ctx, tx, id); err != nil {
		return err
	}
	refs, err := references(ctx, tx, id)
	if err != nil {
		return err
	}
	if len(refs.Inbounds)+len(refs.Outbounds) > 0 {
		return refs
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM exit_links WHERE outbound_id=?", id); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM outbounds WHERE id=?", id)
	return err
}

// Transitive closure is bounded to one managed hop by Validate.
func (s Service) Reconcile(ctx context.Context, tx *sql.Tx, entry int64) error {
	needed, err := ids(ctx, tx, `WITH routes(p) AS(SELECT route_policy FROM inbounds WHERE server_id=? AND route_policy IS NOT NULL),
 targets(id) AS(SELECT json_extract(p,'$.default') FROM routes UNION SELECT json_extract(value,'$.outbound') FROM routes,json_each(p,'$.rules'))
 SELECT id FROM targets WHERE id>0 UNION SELECT via_id FROM outbounds WHERE via_id IS NOT NULL AND id IN targets ORDER BY 1`, entry)
	if err != nil {
		return err
	}
	existing, err := ids(ctx, tx, "SELECT outbound_id FROM exit_links WHERE entry_id=?", entry)
	if err != nil {
		return err
	}
	for _, id := range existing {
		if !slices.Contains(needed, id) {
			if _, err := tx.ExecContext(ctx, "DELETE FROM exit_links WHERE entry_id=? AND outbound_id=?", entry, id); err != nil {
				return err
			}
		}
	}
	for _, id := range needed {
		d, err := Get(ctx, tx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return invalid("出站已删除，请刷新并重新选择。")
		}
		if err != nil {
			return err
		}
		if err := s.ensure(ctx, tx, entry, d); err != nil {
			return err
		}
	}
	return nil
}
func (s Service) ensure(ctx context.Context, tx *sql.Tx, entry int64, d exitlink.Outbound) error {
	var oldTarget int64
	err := tx.QueryRowContext(ctx, "SELECT coalesce(exit_id,0) FROM exit_links WHERE entry_id=? AND outbound_id=?", entry, d.ID).Scan(&oldTarget)
	exists := err == nil
	if !exists && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var supported bool
	var source string
	if err := tx.QueryRowContext(ctx, "SELECT is_local OR protocol>=?,exit_address FROM servers WHERE id=? AND status<>'removed'", exitlink.GlobalOutboundProtocol, entry).Scan(&supported, &source); err != nil {
		return err
	}
	if !supported {
		return unavailable("exit_upgrade_required", "等待节点升级。请升级入口并等待下一次心跳。")
	}
	port := 0
	key := ""
	if d.Kind == "managed" {
		endpoint, err := s.managedEndpoint(ctx, tx, entry, d.ExitID, source, exists && oldTarget == d.ExitID)
		if err != nil {
			return err
		}
		if exists && oldTarget == d.ExitID {
			return nil
		}
		port, key = endpoint.Port, endpoint.Password
	} else if exists && oldTarget == 0 {
		return nil
	}
	if exists {
		_, err = tx.ExecContext(ctx, "UPDATE exit_links SET exit_id=nullif(?,0),port=?,password=? WHERE entry_id=? AND outbound_id=?", d.ExitID, port, key, entry, d.ID)
		if err == nil && oldTarget != 0 {
			_, err = tx.ExecContext(ctx, "UPDATE servers SET desired_generation=desired_generation+1 WHERE id=? AND is_local=0", oldTarget)
		}
		if err == nil && d.ExitID != 0 {
			_, err = tx.ExecContext(ctx, "UPDATE servers SET exit_used=1,exit_served=1 WHERE id=?", d.ExitID)
		}
	} else {
		_, err = tx.ExecContext(ctx, "INSERT INTO exit_links(entry_id,outbound_id,exit_id,port,password,revision) VALUES(?,?,nullif(?,0),?,?,1+coalesce((SELECT revision FROM outbound_revisions WHERE entry_id=? AND outbound_id=?),0))", entry, d.ID, d.ExitID, port, key, entry, d.ID)
	}
	return err
}
func (s Service) managedEndpoint(ctx context.Context, tx *sql.Tx, entry, target int64, source string, existing bool) (exitlink.Instance, error) {
	endpoint := exitlink.Instance{Revision: exitlink.Revision{ID: 1, Version: 1}, Kind: "managed", Failure: "block"}
	if target == entry {
		return endpoint, invalid("该入站所在服务器就是此出口，请选择直连。")
	}
	var err error
	var local, capable bool
	var sampleAt int64
	var address, bitmap string
	if err := tx.QueryRowContext(ctx, `SELECT is_local,is_local OR protocol>=?,exit_address,coalesce(exit_ports,''),exit_ports_at FROM servers WHERE id=? AND status<>'removed'`, exitlink.GlobalOutboundProtocol, target).Scan(&local, &capable, &address, &bitmap, &sampleAt); err != nil {
		return endpoint, err
	}
	if !capable {
		return endpoint, unavailable("exit_upgrade_required", "等待节点升级。请升级托管出口并等待心跳。")
	}
	if existing {
		return endpoint, nil
	}
	src, e1 := netip.ParseAddr(source)
	dst, e2 := netip.ParseAddr(address)
	if e1 != nil || e2 != nil || src.Is4() != dst.Is4() || !exitlink.ValidPublicIP(src) || !exitlink.ValidPublicIP(dst) {
		return endpoint, unavailable("exit_address_required", "请等待两端上报同一地址族的公网 IP 后重试。")
	}
	var ports []int
	if !local {
		if bitmap == "" || sampleAt < time.Now().Add(-2*time.Minute).Unix() {
			return endpoint, unavailable("exit_ports_pending", "请等待出口节点上报端口快照后重试。")
		}
		ports, err = exitlink.DecodePorts(bitmap)
		if err != nil {
			return endpoint, err
		}
	}
	endpoint.Port, err = s.AllocatePort(ctx, tx, target, local, ports)
	if err != nil {
		return endpoint, err
	}
	endpoint.Password, err = exitlink.NewPassword()
	if err != nil {
		return endpoint, err
	}
	endpoint.Address = address
	return endpoint, nil
}

// Removing a managed hop also removes dependent proxy definitions. Silently
// bypassing that hop would contact an external provider from the wrong IP.
func RemoveServer(ctx context.Context, tx *sql.Tx, server int64) error {
	if _, err := tx.ExecContext(ctx, "UPDATE inbounds SET route_policy=NULL WHERE server_id=?", server); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM outbound_tests WHERE entry_id=? OR exit_id=?", server, server); err != nil {
		return err
	}
	removed, err := ids(ctx, tx, `SELECT id FROM outbounds WHERE exit_id=? OR via_id IN(SELECT id FROM outbounds WHERE exit_id=?) ORDER BY via_id DESC`, server, server)
	if err != nil {
		return err
	}
	for _, id := range removed {
		inboundIDs, err := ids(ctx, tx, "SELECT id FROM inbounds WHERE "+referencedBy, id, id)
		if err != nil {
			return err
		}
		for _, in := range inboundIDs {
			var raw string
			var entry int64
			if err := tx.QueryRowContext(ctx, "SELECT route_policy,server_id FROM inbounds WHERE id=?", in).Scan(&raw, &entry); err != nil {
				return err
			}
			var p exitlink.RoutePolicy
			if err := json.Unmarshal([]byte(raw), &p); err != nil {
				return err
			}
			if p.Default == id {
				p.Default = 0
			}
			for i := range p.Rules {
				if p.Rules[i].Outbound == id {
					p.Rules[i].Outbound = 0
				}
			}
			b, _ := json.Marshal(p)
			if _, err := tx.ExecContext(ctx, "UPDATE inbounds SET route_policy=? WHERE id=?", string(b), in); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE servers SET desired_generation=desired_generation+1 WHERE id=? AND is_local=0", entry); err != nil {
				return err
			}
		}
		var name string
		if err := tx.QueryRowContext(ctx, "SELECT name FROM outbounds WHERE id=?", id).Scan(&name); err != nil {
			return err
		}
		if err := alerts.RecordOutboundRemoval(ctx, tx, server, id, name); err != nil {
			return err
		}
		if err := Delete(ctx, tx, id); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM exit_links WHERE entry_id=?", server)
	return err
}
func ReusePassword(ctx context.Context, tx *sql.Tx, d *exitlink.Outbound, reuse bool) error {
	if d.External == nil {
		if reuse {
			return invalid("请先选择已保存的外部代理。")
		}
		return nil
	}
	p := d.External
	p.Host = strings.ToLower(strings.TrimSpace(p.Host))
	if !reuse {
		return nil
	}
	old, err := Get(ctx, tx, d.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return invalid("请先填写密码，或选择已保存的代理。")
	}
	if err != nil {
		return err
	}
	o := old.External
	if o == nil || o.Password == "" || p.Password != "" || p.Type != o.Type || p.Host != o.Host || p.Port != o.Port || p.Username != o.Username {
		return invalid("代理地址、协议或账号已变更，请重新输入密码。")
	}
	p.Password = o.Password
	return nil
}
