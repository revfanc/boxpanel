package httpapi

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strconv"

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
	Name  string     `json:"name"`
	Proxy proxyInput `json:"proxy"`
}

func (in proxyDraft) definition(ctx context.Context, tx *sql.Tx, id int64) (exitlink.Proxy, error) {
	d := exitlink.Proxy{Name: in.Name, ID: id, External: in.Proxy.ProxyEndpoint}
	err := exitservice.ReusePassword(ctx, tx, &d, in.Proxy.UseSavedPassword)
	return d, err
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
		saved, err = exitservice.Save(ctx, tx, d)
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
		return exitservice.Proxies(ctx, tx, 0)
	})
}
func (a *api) getProxy(w http.ResponseWriter, r *http.Request) {
	a.readExit(w, r, func(ctx context.Context, tx *sql.Tx) (any, error) {
		id, err := resourceID(r)
		if err != nil {
			return nil, err
		}
		proxies, err := exitservice.Proxies(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		if len(proxies) == 0 {
			return nil, sql.ErrNoRows
		}
		return proxies[0], nil
	})
}
func (a *api) testProxy(w http.ResponseWriter, r *http.Request) {
	var in struct {
		proxyDraft
		ID int64 `json:"id"`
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
		err = exitservice.Validate(d)
	}
	if err != nil {
		a.resourceError(w, err)
		return
	}
	tx.Rollback()
	ip, err := a.opts.ProbeProxy(ctx, d.External)
	if err != nil {
		writeError(w, 422, "proxy_test_failed", "未能通过此代理取得公网 IP", "请检查代理地址、认证信息，以及主控到代理的网络连接后重试。")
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
