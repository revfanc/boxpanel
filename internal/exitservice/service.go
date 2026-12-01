// Package exitservice manages external proxies and reconciles the private instances
// required by each entry's inbound routes. Callers supply the Apply transaction.
package exitservice

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
	"time"

	"github.com/revfanc/boxpanel/internal/alerts"
	"github.com/revfanc/boxpanel/internal/exitlink"
)

type Service struct {
	AllocatePort func(context.Context, *sql.Tx, int64, bool, []int) (int, error)
}
type Error struct {
	Status     int
	Code, Hint string
	Inbounds   []int64
}

func (e *Error) Error() string            { return e.Code + ": " + e.Hint }
func invalid(hint string) error           { return &Error{Status: 400, Code: "invalid_argument", Hint: hint} }
func unavailable(code, hint string) error { return &Error{Status: 422, Code: code, Hint: hint} }

type reader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}
type scanner interface{ Scan(...any) error }

const definitionColumns = "id,name,coalesce(via_server_id,0),proxy"

func scan(row scanner) (exitlink.Proxy, error) {
	var d exitlink.Proxy
	var raw string
	if err := row.Scan(&d.ID, &d.Name, &d.ViaServerID, &raw); err != nil {
		return d, err
	}
	err := json.Unmarshal([]byte(raw), &d.External)
	return d, err
}
func Get(ctx context.Context, q reader, id int64) (exitlink.Proxy, error) {
	return scan(q.QueryRowContext(ctx, "SELECT "+definitionColumns+" FROM proxies WHERE id=?", id))
}
func List(ctx context.Context, tx *sql.Tx) ([]exitlink.Proxy, error) {
	rows, err := tx.QueryContext(ctx, "SELECT "+definitionColumns+" FROM proxies ORDER BY name,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []exitlink.Proxy
	for rows.Next() {
		d, err := scan(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, d)
	}
	return result, rows.Err()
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

const referencedBy = "(json_extract(route_policy,'$.default')=? OR EXISTS(SELECT 1 FROM json_each(route_policy,'$.rules') WHERE json_extract(value,'$.target')=?))"

func Validate(ctx context.Context, tx *sql.Tx, d exitlink.Proxy) error {
	if d.External == nil || d.External.Validate() != nil {
		return invalid("请检查代理协议、主机、端口及认证信息。")
	}
	if d.ViaServerID != 0 {
		var ok bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM servers WHERE id=? AND (status<>'removed' OR id=(SELECT via_server_id FROM proxies WHERE id=?)))", d.ViaServerID, d.ID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return invalid("经由服务器已失效，请重新选择服务器。")
		}
	}
	return nil
}
func (s Service) Save(ctx context.Context, tx *sql.Tx, d exitlink.Proxy) (int64, error) {
	var prev exitlink.Proxy
	if d.ID != 0 {
		var err error
		prev, err = Get(ctx, tx, d.ID)
		if err != nil {
			return 0, err
		}
	}
	if !exitlink.ValidProxyName(d.Name) && (d.ID == 0 || prev.Name != d.Name) {
		return 0, invalid("请填写 1–64 字节的唯一代理名称，仅使用字母、数字、空格、下划线或短横线。")
	}
	if err := Validate(ctx, tx, d); err != nil {
		return 0, err
	}
	var count, collision int
	if err := tx.QueryRowContext(ctx, "SELECT count(*),count(*) FILTER(WHERE name=? AND id<>?) FROM proxies", d.Name, d.ID).Scan(&count, &collision); err != nil {
		return 0, err
	}
	if collision != 0 || d.ID == 0 && count >= exitlink.MaxProxies {
		return 0, &Error{Status: 409, Code: "proxy_limit_or_name", Hint: "请更换名称，或删除闲置代理后重试（最多 64 个）。"}
	}
	raw, err := json.Marshal(d.External)
	if err != nil {
		return 0, err
	}
	if d.ID == 0 {
		err = tx.QueryRowContext(ctx, "INSERT INTO proxies(name,proxy,via_server_id) VALUES(?,?,nullif(?,0)) RETURNING id", d.Name, string(raw), d.ViaServerID).Scan(&d.ID)
		return d.ID, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE proxies SET name=?,proxy=?,via_server_id=nullif(?,0) WHERE id=?", d.Name, string(raw), d.ViaServerID, d.ID); err != nil {
		return 0, err
	}
	if *prev.External == *d.External && prev.ViaServerID == d.ViaServerID {
		return d.ID, nil
	}
	_, err = tx.ExecContext(ctx, "UPDATE exit_links SET revision=revision+1,checked_at=0,available=NULL,policy_down=0,incident_at=0,exit_ip='' WHERE proxy_id=? AND unavailable=(SELECT reason FROM exit_instance_state WHERE id=exit_links.id)", d.ID)
	if err != nil {
		return 0, err
	}
	entries, err := ids(ctx, tx, "SELECT entry_id FROM exit_links WHERE proxy_id=?", d.ID)
	if err != nil {
		return 0, err
	}
	for _, entry := range entries {
		if err := s.Reconcile(ctx, tx, entry); err != nil {
			return 0, err
		}
	}
	return d.ID, nil
}
func Delete(ctx context.Context, tx *sql.Tx, id int64) error {
	if _, err := Get(ctx, tx, id); err != nil {
		return err
	}
	t := exitlink.ProxyTarget(id)
	refs, err := ids(ctx, tx, "SELECT id FROM inbounds WHERE "+referencedBy+" ORDER BY id", t, t)
	if err != nil {
		return err
	}
	if len(refs) > 0 {
		return &Error{Status: 409, Code: "proxy_in_use", Hint: "请先修改引用此代理的入站。", Inbounds: refs}
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM proxies WHERE id=?", id)
	return err
}

// ValidateSelection distinguishes a retained reference from a new selection,
// even when another inbound on the same entry already owns the instance.
func ValidateSelection(ctx context.Context, tx *sql.Tx, entry int64, moved bool, oldRaw, newRaw []byte) error {
	read := func(raw []byte) (map[exitlink.Target]bool, error) {
		set := map[exitlink.Target]bool{}
		var p exitlink.RoutePolicy
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			if p.Default.Remote() {
				set[p.Default] = true
			}
			for _, r := range p.Rules {
				if r.Target.Remote() {
					set[r.Target] = true
				}
			}
		}
		return set, nil
	}
	old, err := read(oldRaw)
	if err != nil {
		return err
	}
	next, err := read(newRaw)
	if err != nil {
		return err
	}
	for t := range next {
		if old[t] && !moved {
			continue
		}
		var reason string
		err = tx.QueryRowContext(ctx, "SELECT reason FROM exit_choices WHERE entry_id=? AND target=?", entry, t).Scan(&reason)
		if errors.Is(err, sql.ErrNoRows) || reason == "removed" && !old[t] {
			return invalid("目标已移除，请重新选择出口或经由服务器。")
		}
		if err != nil {
			return err
		}
		switch reason {
		case "self":
			return invalid("该入站所在服务器就是此出口，请选择直连。")
		case "via_self":
			return invalid("经由服务器就是本机，请去掉经由。")
		case "upgrade_required":
			return unavailable("exit_upgrade_required", "请等待出口节点升级。")
		}
		// When moving an inbound, existing targets remain selected. Allocating
		// a new managed listener still requires addresses and a fresh port map.
		if old[t] {
			continue
		}
		switch reason {
		case "offline":
			return unavailable("exit_offline", "请等待出口服务器上线后重试。")
		case "address_required":
			return unavailable("exit_address_required", "请等待两端上报同一地址族的公网 IP 后重试。")
		}
	}
	return nil
}
func (s Service) Reconcile(ctx context.Context, tx *sql.Tx, entry int64) error {
	const wanted = `WITH routes(p) AS(SELECT route_policy FROM inbounds WHERE server_id=?), selected(t) AS
 (SELECT json_extract(p,'$.default') FROM routes UNION SELECT json_extract(value,'$.target') FROM routes,json_each(p,'$.rules')),
 needed(t) AS(SELECT t FROM selected WHERE t IS NOT NULL AND t<>'direct' UNION SELECT 's:'||via_server_id FROM proxies WHERE via_server_id IS NOT NULL AND 'p:'||id IN selected) `
	rows, err := tx.QueryContext(ctx, wanted+"SELECT t FROM needed ORDER BY t", entry)
	if err != nil {
		return err
	}
	var needed []exitlink.Target
	for rows.Next() {
		var t exitlink.Target
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return err
		}
		needed = append(needed, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	// Closing the last reference resolves this entry's open availability incident.
	retired, err := tx.QueryContext(ctx, wanted+"DELETE FROM exit_links WHERE entry_id=? AND target NOT IN needed RETURNING target,state_incident", entry, entry)
	if err != nil {
		return err
	}
	for retired.Next() {
		var t exitlink.Target
		var incident int64
		if err := retired.Scan(&t, &incident); err != nil {
			retired.Close()
			return err
		}
		if incident != 0 {
			if err := alerts.RecordTargetState(ctx, tx, entry, t, incident, true); err != nil {
				retired.Close()
				return err
			}
		}
	}
	if err := retired.Err(); err != nil {
		retired.Close()
		return err
	}
	retired.Close()

	for _, t := range needed {
		if err := s.ensure(ctx, tx, entry, t); err != nil {
			return err
		}
	}
	return ReconcileState(ctx, tx)
}
func (s Service) ensure(ctx context.Context, tx *sql.Tx, entry int64, t exitlink.Target) error {
	var source string
	var supported, exists bool
	if err := tx.QueryRowContext(ctx, "SELECT exit_address,is_local OR protocol>=?,EXISTS(SELECT 1 FROM exit_links WHERE entry_id=? AND target=?) FROM servers WHERE id=?", exitlink.ExitTargetProtocol, entry, t, entry).Scan(&source, &supported, &exists); err != nil {
		return err
	}
	var server, proxy any
	var port int
	var password string
	if t.Server() {
		server = t.ID()
		if entry == t.ID() {
			return invalid("该入站所在服务器就是此出口，请选择直连。")
		}
	} else {
		d, err := Get(ctx, tx, t.ID())
		if errors.Is(err, sql.ErrNoRows) {
			return invalid("代理已删除，请刷新并重新选择。")
		}
		if err != nil {
			return err
		}
		if d.ViaServerID == entry {
			return invalid("经由服务器就是本机，请去掉经由。")
		}
		proxy = t.ID()
	}
	if exists {
		return nil
	}
	if !supported {
		return unavailable("exit_upgrade_required", "等待节点升级。请升级入口并等待下一次心跳。")
	}
	if t.Server() {
		hop, err := s.managedEndpoint(ctx, tx, entry, t.ID(), source)
		if err != nil {
			return err
		}
		port, password = hop.Port, hop.Password
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO exit_links(entry_id,exit_id,proxy_id,port,password,revision)
 VALUES(?,?,?,?,?,1+coalesce((SELECT revision FROM target_revisions WHERE entry_id=? AND target=?),0))`, entry, server, proxy, port, password, entry, t)
	return err
}
func (s Service) managedEndpoint(ctx context.Context, tx *sql.Tx, entry, target int64, source string) (exitlink.Instance, error) {
	endpoint := exitlink.Instance{Revision: exitlink.Revision{Target: exitlink.ServerTarget(target), Version: 1}, Kind: "server"}
	if target == entry {
		return endpoint, invalid("该入站所在服务器就是此出口，请选择直连。")
	}
	var err error
	var local, capable bool
	var sampleAt int64
	var address, bitmap string
	if err := tx.QueryRowContext(ctx, `SELECT is_local,is_local OR protocol>=?,exit_address,coalesce(exit_ports,''),exit_ports_at FROM servers WHERE id=? AND status<>'removed'`, exitlink.ExitTargetProtocol, target).Scan(&local, &capable, &address, &bitmap, &sampleAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return endpoint, unavailable("exit_ports_pending", "目标已移除，无法分配新链路。请先更换出口或经由服务器。")
		}
		return endpoint, err
	}
	if !capable {
		return endpoint, unavailable("exit_upgrade_required", "等待节点升级。请升级托管出口并等待心跳。")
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

func RemoveServer(ctx context.Context, tx *sql.Tx, server int64) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM proxy_tests WHERE entry_id=? OR exit_id=?", server, server); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM exit_links WHERE entry_id=?", server); err != nil {
		return err
	}
	return ReconcileState(ctx, tx)
}

// Keep dial credentials and port reservations through state changes. Update
// the desired generation only on transitions so heartbeats are idempotent.
func ReconcileState(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT l.id,l.entry_id,l.target,l.unavailable,v.reason,l.state_incident
 FROM exit_links l JOIN exit_instance_state v ON v.id=l.id WHERE v.reason<>l.unavailable ORDER BY l.id`)
	if err != nil {
		return err
	}
	type change struct {
		id, entry, incident int64
		t                   exitlink.Target
		before, after       string
	}
	var changes []change
	for rows.Next() {
		var c change
		if err := rows.Scan(&c.id, &c.entry, &c.t, &c.before, &c.after, &c.incident); err != nil {
			rows.Close()
			return err
		}
		changes = append(changes, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, c := range changes {
		if c.before == "" || c.after == "" {
			if c.before == "" {
				c.incident = time.Now().UnixNano()
			}
			if err := alerts.RecordTargetState(ctx, tx, c.entry, c.t, c.incident, c.after == ""); err != nil {
				return err
			}
			if c.after == "" {
				c.incident = 0
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE exit_links SET unavailable=?,state_incident=?,revision=revision+1,available=NULL,policy_down=0,checked_at=0,incident_at=0,exit_ip='' WHERE id=?", c.after, c.incident, c.id); err != nil {
			return err
		}
	}
	return nil
}
func ReusePassword(ctx context.Context, tx *sql.Tx, d *exitlink.Proxy, reuse bool) error {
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
