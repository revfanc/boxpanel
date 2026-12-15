// Package exitservice manages external proxies and reconciles the private instances
// required by each entry's inbound routes. Callers supply the Apply transaction.
package exitservice

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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

func getProxy(ctx context.Context, tx *sql.Tx, id int64) (exitlink.Proxy, error) {
	var d exitlink.Proxy
	var raw string
	if err := tx.QueryRowContext(ctx, "SELECT id,name,proxy FROM proxies WHERE id=?", id).Scan(&d.ID, &d.Name, &raw); err != nil {
		return d, err
	}
	if err := json.Unmarshal([]byte(raw), &d.External); err != nil {
		return d, fmt.Errorf("decode saved proxy: %w", err)
	}
	return d, nil
}
func referencingInbounds(ctx context.Context, tx *sql.Tx, target exitlink.Target) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, "SELECT inbound_id FROM inbound_exit_targets WHERE target=? ORDER BY inbound_id", target)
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

func Validate(d exitlink.Proxy) error {
	if d.External.UDPIPv4 && d.External.Type != "socks5" {
		return invalid("UDP IPv4 兼容模式仅支持 SOCKS5，请更换协议或关闭兼容模式。")
	}
	if d.External.Validate() != nil {
		return invalid("请检查代理协议、主机、端口及认证信息。")
	}
	return nil
}
func Save(ctx context.Context, tx *sql.Tx, d exitlink.Proxy) (int64, error) {
	var prev exitlink.Proxy
	if d.ID != 0 {
		var err error
		prev, err = getProxy(ctx, tx, d.ID)
		if err != nil {
			return 0, err
		}
	}
	if !exitlink.ValidProxyName(d.Name) {
		return 0, invalid("请填写 1–64 字节的唯一代理名称，仅使用字母、数字、空格、下划线或短横线。")
	}
	if err := Validate(d); err != nil {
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
		err = tx.QueryRowContext(ctx, "INSERT INTO proxies(name,proxy) VALUES(?,?) RETURNING id", d.Name, string(raw)).Scan(&d.ID)
		return d.ID, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE proxies SET name=?,proxy=? WHERE id=?", d.Name, string(raw), d.ID); err != nil {
		return 0, err
	}
	if d.External.UDPIPv4 && !prev.External.UDPIPv4 {
		var outdated bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM exit_links l JOIN exit_instance_state s ON s.id=l.id
            WHERE l.proxy_id=? AND s.reason='upgrade_required')`, d.ID).Scan(&outdated); err != nil {
			return 0, fmt.Errorf("check UDP IPv4 entry support: %w", err)
		}
		if outdated {
			return 0, unavailable("exit_upgrade_required", "请先升级使用此代理的入口节点上的 boxpanel，等待心跳后再开启 UDP IPv4 兼容模式。")
		}
	}
	if prev.External == d.External {
		return d.ID, nil
	}
	_, err = tx.ExecContext(ctx, "UPDATE exit_links SET revision=revision+1,checked_at=0,available=NULL,policy_down=0,incident_at=0,exit_ip='' WHERE proxy_id=?", d.ID)
	return d.ID, err
}

func Delete(ctx context.Context, tx *sql.Tx, id int64) error {
	if _, err := getProxy(ctx, tx, id); err != nil {
		return err
	}
	t := exitlink.ProxyTarget(id)
	refs, err := referencingInbounds(ctx, tx, t)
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
			return invalid("目标已移除，请重新选择出口。")
		}
		if err != nil {
			return err
		}
		switch reason {
		case "self":
			return invalid("该入站所在服务器就是此出口，请选择直连。")
		case "upgrade_required":
			return unavailable("exit_upgrade_required", "请等待出口节点升级。")
		}
		// When moving an inbound, existing targets remain selected. Allocating
		// a new managed listener still requires addresses and a fresh port map.
		if !old[t] && reason == "address_required" {
			return unavailable("exit_address_required", "请等待两端上报同一地址族的公网 IP 后重试。")
		}
	}
	return nil
}
func (s Service) Reconcile(ctx context.Context, tx *sql.Tx, entry int64) error {
	const wanted = `WITH needed(t) AS (SELECT DISTINCT target FROM inbound_exit_targets WHERE server_id=? AND target<>'direct') `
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
	if exists {
		return nil
	}
	if !supported {
		return unavailable("exit_upgrade_required", "等待节点升级。请升级入口并等待下一次心跳。")
	}
	var server, proxy any
	var port int
	var password string
	if t.Server() {
		server = t.ID()
		if t.ID() == entry {
			return invalid("该入站所在服务器就是此出口，请选择直连。")
		}
		var err error
		port, err = s.managedPort(ctx, tx, t.ID(), source)
		if err != nil {
			return err
		}
		password, err = exitlink.NewPassword()
		if err != nil {
			return err
		}
	} else {
		proxy = t.ID()
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO exit_links(entry_id,exit_id,proxy_id,port,password,revision)
 VALUES(?,?,?,?,?,1+coalesce((SELECT revision FROM target_revisions WHERE entry_id=? AND target=?),0))`, entry, server, proxy, port, password, entry, t)
	return err
}
func (s Service) managedPort(ctx context.Context, tx *sql.Tx, target int64, source string) (int, error) {
	var err error
	var local, capable bool
	var sampleAt int64
	var address, bitmap string
	if err := tx.QueryRowContext(ctx, `SELECT is_local,is_local OR protocol>=?,exit_address,coalesce(exit_ports,''),exit_ports_at FROM servers WHERE id=? AND status<>'removed'`, exitlink.ExitTargetProtocol, target).Scan(&local, &capable, &address, &bitmap, &sampleAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, unavailable("exit_ports_pending", "目标已移除，无法分配新链路。请先更换出口。")
		}
		return 0, err
	}
	if !capable {
		return 0, unavailable("exit_upgrade_required", "等待节点升级。请升级托管出口并等待心跳。")
	}

	src, e1 := netip.ParseAddr(source)
	dst, e2 := netip.ParseAddr(address)
	if e1 != nil || e2 != nil || src.Is4() != dst.Is4() || !exitlink.ValidPublicIP(src) || !exitlink.ValidPublicIP(dst) {
		return 0, unavailable("exit_address_required", "请等待两端上报同一地址族的公网 IP 后重试。")
	}
	var ports []int
	if !local {
		if bitmap == "" || sampleAt < time.Now().Add(-2*time.Minute).Unix() {
			return 0, unavailable("exit_ports_pending", "请等待出口节点上报端口快照后重试。")
		}
		ports, err = exitlink.DecodePorts(bitmap)
		if err != nil {
			return 0, err
		}
	}
	return s.AllocatePort(ctx, tx, target, local, ports)
}

func RemoveServer(ctx context.Context, tx *sql.Tx, server int64) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM exit_links WHERE entry_id=?", server); err != nil {
		return err
	}
	return ReconcileState(ctx, tx)
}

// ReconcileState updates revisions and alerts for changes in configuration
// availability. Runtime failures are handled by the entry's probes.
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
	p := &d.External
	p.Host = strings.ToLower(strings.TrimSpace(p.Host))
	if !reuse {
		return nil
	}
	old, err := getProxy(ctx, tx, d.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return invalid("请先填写密码，或选择已保存的代理。")
	}
	if err != nil {
		return err
	}
	o := old.External
	if o.Password == "" || p.Password != "" || p.Type != o.Type || p.Host != o.Host || p.Port != o.Port || p.Username != o.Username {
		return invalid("代理地址、协议或账号已变更，请重新输入密码。")
	}
	p.Password = o.Password
	return nil
}
