package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/revfanc/boxpanel/internal/agent"
	"github.com/revfanc/boxpanel/internal/exitlink"
	"github.com/revfanc/boxpanel/internal/exitservice"
	"github.com/revfanc/boxpanel/internal/sysinfo"
)

func (a *api) exitService() exitservice.Service {
	return exitservice.Service{AllocatePort: func(ctx context.Context, tx *sql.Tx, id int64, local bool, ports []int) (int, error) {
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
	exitlink.ProxyEndpoint
	UseSavedPassword bool `json:"use_saved_password,omitempty"`
}
type proxyDraft struct {
	Name        string      `json:"name"`
	ViaServerID int64       `json:"via_server_id"`
	Proxy       *proxyInput `json:"proxy"`
}

func (in proxyDraft) definition(ctx context.Context, tx *sql.Tx, id int64) (exitlink.Proxy, error) {
	d := exitlink.Proxy{Name: in.Name, ID: id, ViaServerID: in.ViaServerID}
	if in.Proxy != nil {
		p := in.Proxy.ProxyEndpoint
		d.External = &p
		if err := exitservice.ReusePassword(ctx, tx, &d, in.Proxy.UseSavedPassword); err != nil {
			return d, err
		}
	}
	return d, nil
}
func (a *api) saveProxy(w http.ResponseWriter, r *http.Request) {
	var input proxyDraft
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
		saved, err = a.exitService().Save(ctx, tx, d)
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
func (a *api) deleteProxy(w http.ResponseWriter, r *http.Request) {
	id, err := resourceID(r)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	if a.writeInbound(w, r, false, func(ctx context.Context, tx *sql.Tx) error { return exitservice.Delete(ctx, tx, id) }) {
		w.WriteHeader(204)
	}
}
func goneServerExit(w http.ResponseWriter, _ *http.Request) {
	writeError(w, 410, "exit_resource_moved", "出口设置已迁移", "请在入站编辑器选择服务器或代理。")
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
func (a *api) listProxies(w http.ResponseWriter, r *http.Request) {
	a.readExit(w, r, func(ctx context.Context, tx *sql.Tx) (any, error) {
		defs, err := exitservice.List(ctx, tx)
		if err != nil {
			return nil, err
		}
		vs := make([]map[string]any, 0, len(defs))
		for _, d := range defs {
			v, err := exitservice.ProxyView(ctx, tx, d)
			if err != nil {
				return nil, err
			}
			vs = append(vs, v)
		}
		return vs, nil
	})
}
func (a *api) getProxy(w http.ResponseWriter, r *http.Request) {
	a.readExit(w, r, func(ctx context.Context, tx *sql.Tx) (any, error) {
		id, err := resourceID(r)
		if err != nil {
			return nil, err
		}
		d, err := exitservice.Get(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		return exitservice.ProxyView(ctx, tx, d)
	})
}
func (a *api) serverExit(w http.ResponseWriter, r *http.Request) {
	a.readExit(w, r, func(ctx context.Context, tx *sql.Tx) (any, error) {
		id, err := resourceID(r)
		if err != nil {
			return nil, err
		}
		return exitservice.ServerView(ctx, tx, id)
	})
}

func (a *api) testProxy(w http.ResponseWriter, r *http.Request) {
	var in struct {
		proxyDraft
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
		err = exitservice.Validate(ctx, tx, d)
	}
	if err != nil {
		a.resourceError(w, err)
		return
	}
	var local, capable bool
	if err := tx.QueryRowContext(ctx, "SELECT is_local,is_local OR protocol>=? FROM servers WHERE id=? AND status<>'removed'", agent.ExitTargetProtocol, in.ServerID).Scan(&local, &capable); err != nil {
		a.resourceError(w, err)
		return
	}
	if !capable {
		writeError(w, 422, "exit_upgrade_required", "等待节点升级", "请升级入口并等待下一次心跳。")
		return
	}
	target := d.ViaServerID
	tx.Rollback()
	var path *exitlink.Instance
	var ip netip.Addr
	ctx, cancel := context.WithTimeout(ctx, 110*time.Second)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Minute))
	if target != 0 {
		var lease exitservice.Lease
		_, err = a.changeExits(ctx, func(ctx context.Context, tx *sql.Tx) error {
			var e error
			lease, e = a.exitService().TestListener(ctx, tx, in.ServerID, target)
			return e
		})
		if err != nil {
			a.resourceError(w, err)
			return
		}
		defer func() {
			cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer stop()
			_, _ = a.changeExits(cleanup, func(ctx context.Context, tx *sql.Tx) error { return exitservice.ReleaseTest(ctx, tx, lease.ID) })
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
		writeError(w, 422, "proxy_test_failed", "未能通过此代理取得公网 IP", "请检查入口、经由服务器、代理认证与云安全组，再重试。")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]string{"ip": ip.String()})
}

func (a *api) exitTargets(w http.ResponseWriter, r *http.Request) {
	a.readExit(w, r, func(ctx context.Context, tx *sql.Tx) (any, error) {
		entry, err := strconv.ParseInt(r.URL.Query().Get("server_id"), 10, 64)
		if err != nil || entry <= 0 {
			return nil, invalid("server_id", "请先选择入口服务器。")
		}
		return exitservice.Choices(ctx, tx, entry)
	})
}
