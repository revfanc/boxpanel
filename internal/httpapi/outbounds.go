package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"time"

	"github.com/revfanc/boxpanel/internal/agent"
	"github.com/revfanc/boxpanel/internal/exitlink"
	"github.com/revfanc/boxpanel/internal/outbound"
	"github.com/revfanc/boxpanel/internal/sysinfo"
)

func (a *api) outboundService() outbound.Service {
	return outbound.Service{AllocatePort: func(ctx context.Context, tx *sql.Tx, id int64, local bool, ports []int) (int, error) {
		sockets := map[sysinfo.Socket]bool{}
		var err error
		if local {
			sockets, err = a.opts.ListeningPorts(ctx)
			if err != nil {
				return 0, fmt.Errorf("inspect listener ports: %w", err)
			}
		} else {
			for _, p := range ports {
				sockets[sysinfo.Socket{Proto: "tcp", Port: p}] = true
			}
		}
		res, err := a.inboundReservations(ctx, tx, sockets, inboundServer{id: id, local: local})
		if err != nil {
			return 0, err
		}
		return res.suggestExit()
	}}
}

type proxyInput struct {
	exitlink.Proxy
	UseSavedPassword bool `json:"use_saved_password,omitempty"`
}
type outboundInput struct {
	Name     string      `json:"name"`
	Kind     string      `json:"kind"`
	Failure  string      `json:"failure"`
	ExitID   int64       `json:"exit_id"`
	ViaID    int64       `json:"via_id"`
	External *proxyInput `json:"external_proxy"`
}

func (in outboundInput) definition(ctx context.Context, tx *sql.Tx, id int64) (exitlink.Outbound, error) {
	d := exitlink.Outbound{ID: id, Name: in.Name, Kind: in.Kind, ExitID: in.ExitID, ViaID: in.ViaID, Failure: in.Failure}
	if d.Failure == "" {
		d.Failure = exitlink.Block
	}
	if in.External != nil {
		p := in.External.Proxy
		d.External = &p
		if p.Type == "" {
			d.External.Type = d.Kind
		}
		if err := outbound.ReusePassword(ctx, tx, &d, in.External.UseSavedPassword); err != nil {
			return d, err
		}
	}
	return d, nil
}
func (a *api) saveOutbound(w http.ResponseWriter, r *http.Request) {
	var input outboundInput
	if !decodeResource(w, r, &input) {
		return
	}
	var id int64
	var err error
	if r.Method == "PUT" {
		id, err = resourceID(r)
		if err != nil {
			a.resourceError(w, err)
			return
		}
	}
	var saved int64
	if !a.writeInbound(w, r, false, func(ctx context.Context, tx *sql.Tx) error {
		d, err := input.definition(ctx, tx, id)
		if err != nil {
			return err
		}
		saved, err = a.outboundService().Save(ctx, tx, d)
		return err
	}) {
		return
	}
	status := 200
	if r.Method == "POST" {
		status = 201
	}
	writeJSON(w, status, map[string]int64{"id": saved})
}
func (a *api) deleteOutbound(w http.ResponseWriter, r *http.Request) {
	id, err := resourceID(r)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	if a.writeInbound(w, r, false, func(ctx context.Context, tx *sql.Tx) error { return outbound.Delete(ctx, tx, id) }) {
		w.WriteHeader(204)
	}
}
func goneServerExit(w http.ResponseWriter, _ *http.Request) {
	writeError(w, 410, "exit_resource_moved", "出口设置已迁移", "请前往「出站」管理全局出站，并在入站编辑器中选择。")
}

type instanceView struct {
	OutboundID int64  `json:"outbound_id"`
	Name       string `json:"name"`
	EntryID    int64  `json:"entry_id"`
	EntryName  string `json:"entry_name"`
	Source     string `json:"source"`
	Port       int    `json:"port,omitempty"`
	Status     string `json:"status"`
	CheckedAt  int64  `json:"checked_at,omitempty"`
	ExitIP     string `json:"exit_ip,omitempty"`
}

func instances(ctx context.Context, tx *sql.Tx, filter string, id int64) ([]instanceView, error) {
	rows, err := tx.QueryContext(ctx, `SELECT o.id,o.name,s.id,s.name,s.exit_address,l.port,l.checked_at,l.exit_ip, CASE
 WHEN NOT(s.is_local OR s.protocol>=? ) OR (t.id IS NOT NULL AND NOT(t.is_local OR t.protocol>=?)) THEN 'upgrade_required'
 WHEN (NOT s.is_local AND s.applied_generation<>s.desired_generation) OR (t.id IS NOT NULL AND NOT t.is_local AND t.applied_generation<>t.desired_generation) THEN 'syncing'
 WHEN via.policy_down=1 THEN CASE WHEN o.failure='direct' THEN 'fallback' ELSE 'unavailable' END
 WHEN l.available IS NULL THEN 'checking' WHEN l.checked_at<? THEN 'stale' WHEN l.available=l.policy_down THEN 'policy_pending'
 WHEN l.available=1 THEN 'available' WHEN o.failure='block' THEN 'unavailable' ELSE 'fallback' END
 FROM exit_links l JOIN outbounds o ON o.id=l.outbound_id JOIN servers s ON s.id=l.entry_id LEFT JOIN exit_links via ON via.outbound_id=o.via_id AND via.entry_id=l.entry_id LEFT JOIN servers t ON t.id=coalesce(l.exit_id,via.exit_id) WHERE `+filter+"=? ORDER BY o.id,s.id", agent.GlobalOutboundProtocol, agent.GlobalOutboundProtocol, time.Now().Add(-exitlink.ProbeExpires).Unix(), id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	vs := []instanceView{}
	for rows.Next() {
		var v instanceView
		if err := rows.Scan(&v.OutboundID, &v.Name, &v.EntryID, &v.EntryName, &v.Source, &v.Port, &v.CheckedAt, &v.ExitIP, &v.Status); err != nil {
			return nil, err
		}
		vs = append(vs, v)
	}
	return vs, rows.Err()
}
func (a *api) readExit(w http.ResponseWriter, r *http.Request, read func(context.Context, *sql.Tx) (any, error)) {
	q, err := a.readDB()
	if err != nil {
		a.resourceError(w, err)
		return
	}
	ctx := r.Context()
	tx, err := q.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		a.resourceError(w, err)
		return
	}
	defer tx.Rollback()
	result, err := read(ctx, tx)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, result)
}
func outboundView(ctx context.Context, tx *sql.Tx, d exitlink.Outbound) (map[string]any, error) {
	vs, err := instances(ctx, tx, "o.id", d.ID)
	if err != nil {
		return nil, err
	}
	bad := 0
	for _, v := range vs {
		switch v.Status {
		case "unavailable", "fallback", "stale", "policy_pending", "upgrade_required":
			bad++
		}
	}
	view := map[string]any{"id": d.ID, "name": d.Name, "kind": d.Kind, "failure": d.Failure, "exit_id": d.ExitID, "via_id": d.ViaID, "instances": vs, "unhealthy": bad}
	if p := d.External; p != nil {
		view["external_proxy"] = map[string]any{"type": p.Type, "host": p.Host, "port": p.Port, "username": p.Username, "has_password": p.Password != ""}
	}
	return view, nil
}
func (a *api) listOutbounds(w http.ResponseWriter, r *http.Request) {
	a.readExit(w, r, func(ctx context.Context, tx *sql.Tx) (any, error) {
		defs, err := outbound.List(ctx, tx)
		if err != nil {
			return nil, err
		}
		vs := make([]map[string]any, 0, len(defs))
		for _, d := range defs {
			v, err := outboundView(ctx, tx, d)
			if err != nil {
				return nil, err
			}
			vs = append(vs, v)
		}
		return vs, nil
	})
}
func (a *api) getOutbound(w http.ResponseWriter, r *http.Request) {
	a.readExit(w, r, func(ctx context.Context, tx *sql.Tx) (any, error) {
		id, err := resourceID(r)
		if err != nil {
			return nil, err
		}
		d, err := outbound.Get(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		return outboundView(ctx, tx, d)
	})
}
func (a *api) serverExit(w http.ResponseWriter, r *http.Request) {
	a.readExit(w, r, func(ctx context.Context, tx *sql.Tx) (any, error) {
		id, err := resourceID(r)
		if err != nil {
			return nil, err
		}
		var supported bool
		var f exitlink.Totals
		if err := tx.QueryRowContext(ctx, "SELECT is_local OR protocol>=?,exit_traffic_up,exit_traffic_down FROM servers WHERE id=? AND status<>'removed'", agent.GlobalOutboundProtocol, id).Scan(&supported, &f.Up, &f.Down); err != nil {
			return nil, err
		}
		entry, err := instances(ctx, tx, "l.entry_id", id)
		if err != nil {
			return nil, err
		}
		incoming, err := instances(ctx, tx, "l.exit_id", id)
		return map[string]any{"server_id": id, "supported": supported, "instances": entry, "incoming": incoming, "forwarded": f}, err
	})
}

func (a *api) testOutbound(w http.ResponseWriter, r *http.Request) {
	var in struct {
		outboundInput
		ID       int64 `json:"id"`
		ServerID int64 `json:"server_id"`
	}
	if !decodeResource(w, r, &in) {
		return
	}
	ctx := r.Context()
	q, err := a.readDB()
	if err != nil {
		a.resourceError(w, err)
		return
	}
	tx, err := q.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		a.resourceError(w, err)
		return
	}
	defer tx.Rollback()
	d, err := in.definition(ctx, tx, in.ID)
	if err == nil {
		err = outbound.Validate(ctx, tx, d)
	}
	if err != nil {
		a.resourceError(w, err)
		return
	}
	var local, capable bool
	if err := tx.QueryRowContext(ctx, "SELECT is_local,is_local OR protocol>=? FROM servers WHERE id=? AND status<>'removed'", agent.GlobalOutboundProtocol, in.ServerID).Scan(&local, &capable); err != nil {
		a.resourceError(w, err)
		return
	}
	if !capable {
		writeError(w, 422, "exit_upgrade_required", "等待节点升级", "请升级入口并等待下一次心跳。")
		return
	}
	target := d.ExitID
	if d.ViaID != 0 {
		via, e := outbound.Get(ctx, tx, d.ViaID)
		if e != nil {
			a.resourceError(w, e)
			return
		}
		target = via.ExitID
	}
	tx.Rollback()
	var path *exitlink.Instance
	var ip netip.Addr
	ctx, cancel := context.WithTimeout(ctx, 110*time.Second)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Minute))
	if target != 0 {
		var lease outbound.Lease
		_, err = a.changeOutbounds(ctx, func(ctx context.Context, tx *sql.Tx) error {
			var e error
			lease, e = a.outboundService().TestListener(ctx, tx, in.ServerID, target)
			return e
		})
		if err != nil {
			a.resourceError(w, err)
			return
		}
		defer func() {
			cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer stop()
			_, _ = a.changeOutbounds(cleanup, func(ctx context.Context, tx *sql.Tx) error { return outbound.ReleaseTest(ctx, tx, lease.ID) })
		}()
		if lease.Generation != 0 {
			ticker := time.NewTicker(400 * time.Millisecond)
			defer ticker.Stop()
			for {
				var ready bool
				err = q.QueryRowContext(ctx, "SELECT applied_generation>=? FROM servers WHERE id=? AND status<>'removed'", lease.Generation, target).Scan(&ready)
				if err != nil || ready {
					break
				}
				select {
				case <-ctx.Done():
					err = ctx.Err()
				case <-ticker.C:
				}
				if err != nil {
					break
				}
			}
			if err != nil {
				writeError(w, 422, "proxy_test_failed", "托管服务器尚未就绪", "请检查节点心跳及同步状态，然后重试。")
				return
			}
		}
		path = &lease.Hop
	}
	if local {
		ip, err = agent.TestOutbound(ctx, a.opts.SingboxBinary, d.External, path)
	} else if a.opts.Agents != nil {
		ip, err = a.opts.Agents.TestNodeOutbound(ctx, in.ServerID, d.External, path)
	} else {
		err = agent.ErrProxyTest
	}
	if errors.Is(err, agent.ErrProxyBusy) {
		writeError(w, 409, "proxy_test_busy", "此入口正在测试连接", "请等待本次测试结束后重试。")
		return
	}
	if err != nil {
		writeError(w, 422, "proxy_test_failed", "未能通过此出站取得公网 IP", "请检查入口、经由服务器、代理认证与云安全组，再重试。")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]string{"ip": ip.String()})
}
