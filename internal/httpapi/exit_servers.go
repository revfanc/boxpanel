package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/revfanc/boxpanel/internal/agent"
	"github.com/revfanc/boxpanel/internal/exitlink"
	"github.com/revfanc/boxpanel/internal/singbox"
	"github.com/revfanc/boxpanel/internal/sysinfo"
)

type exitServer struct {
	inboundServer
	name, address, ports string
	protocol             int
	portSampleAt         int64
	syncPending          bool
	usage                exitlink.Totals
}

const exitServersSelect = `SELECT id,is_local,status,name,exit_address,protocol,
	coalesce(exit_ports,''),exit_ports_at,desired_generation<>applied_generation,exit_traffic_up,exit_traffic_down
	FROM servers WHERE status<>'removed'`

func scanExitServer(row rowScanner) (exitServer, error) {
	var s exitServer
	err := row.Scan(&s.id, &s.local, &s.status, &s.name, &s.address, &s.protocol,
		&s.ports, &s.portSampleAt, &s.syncPending, &s.usage.Up, &s.usage.Down)
	ip := exitIP(s.address)
	s.address = ""
	if ip.IsValid() {
		s.address = ip.String()
	}
	return s, err
}

func exitIP(value string) netip.Addr {
	ip, err := netip.ParseAddr(strings.TrimSpace(value))
	if err != nil || !agent.ValidPublicIP(ip) {
		return netip.Addr{}
	}
	return ip.Unmap()
}

func (s exitServer) supported() bool { return s.local || s.protocol >= agent.ExitProtocol }

func (s exitServer) externalSupported() bool {
	return s.local || s.protocol >= agent.ExternalProxyProtocol
}

func (s exitServer) candidateReason(entry exitServer, alreadyLinked bool, now int64) string {
	switch {
	case !s.supported():
		return "upgrade_required"
	case checkInboundServer(s.inboundServer) != nil:
		return "pending"
	case s.address == "":
		return "address_required"
	case entry.address != "" && exitIP(entry.address).Is4() != exitIP(s.address).Is4():
		return "address_family"
	case !alreadyLinked && !s.local && (s.ports == "" || s.portSampleAt < now-int64(exitlink.ProbeExpires/time.Second)):
		return "ports_pending"
	default:
		return ""
	}
}

type exitLinkView struct {
	External     *proxyView `json:"external_proxy,omitempty"`
	ExitServerID int64      `json:"exit_server_id"`
	Port         int        `json:"port"`
	exitlink.Policy
	Status    string `json:"status"`
	CheckedAt *int64 `json:"checked_at"`
}

type exitServerChoice struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address"`
	Reason  string `json:"unavailable_reason,omitempty"`
}

type exitServerView struct {
	Shared            []string           `json:"shared_outbounds"`
	RoutingSupported  bool               `json:"routing_supported"`
	Outbounds         []string           `json:"outbounds"`
	HasDefault        bool               `json:"has_default"`
	ExternalSupported bool               `json:"external_supported"`
	ServerID          int64              `json:"server_id"`
	Address           string             `json:"address"`
	Supported         bool               `json:"supported"`
	Link              *exitLinkView      `json:"link"`
	Candidates        []exitServerChoice `json:"candidates"`
	Forwarded         exitlink.Totals    `json:"forwarded"`
}

func requestedOutbound(r *http.Request) (string, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", invalid("name", "请刷新出站列表并重新选择出站。")
	}
	values, ok := query["name"]
	if !ok {
		return "", nil
	}
	if len(values) != 1 || !exitlink.ValidOutboundName(values[0]) {
		return "", invalid("name", "请使用最多 64 字节的字母、数字、空格、短横线或下划线命名出站，并避开 direct 和 default。")
	}
	return values[0], nil
}

func validateOutboundSlot(ctx context.Context, tx *sql.Tx, id int64, name string) error {
	if name == "" {
		return nil
	}
	var supported, full bool
	err := tx.QueryRowContext(ctx, `SELECT is_local OR protocol>=?, (SELECT count(*) FROM exit_links WHERE entry_id=s.id AND name<>'' AND name<>?)>=? FROM servers s WHERE id=? AND status<>'removed'`, agent.InboundRoutingProtocol, name, exitlink.MaxNamedOutbounds, id).Scan(&supported, &full)
	if err != nil {
		return fmt.Errorf("check outbound capacity: %w", err)
	}
	if !supported {
		return exitUnavailable("exit_upgrade_required", "请升级此入站所在的节点并等待心跳后再配置命名出站。")
	}
	if full {
		return invalid("name", "每台服务器最多保存 16 个命名出站，请先移除未使用的出站。")
	}
	return nil
}

func (a *api) serverExit(w http.ResponseWriter, r *http.Request) {
	id, err := resourceID(r)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	name, err := requestedOutbound(r)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	out, err := a.readExitServer(r.Context(), id, name)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

func (a *api) readExitServer(ctx context.Context, id int64, name string) (exitServerView, error) {
	out := exitServerView{ServerID: id, Candidates: []exitServerChoice{}}
	conn, err := a.readDB()
	if err != nil {
		return out, err
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, fmt.Errorf("begin read of exit settings: %w", err)
	}
	defer tx.Rollback()
	entry, err := scanExitServer(tx.QueryRowContext(ctx, exitServersSelect+" AND id=?", id))
	if err != nil {
		return out, fmt.Errorf("read entry server: %w", err)
	}
	out.Address, out.Supported, out.Forwarded = entry.address, entry.supported(), entry.usage
	out.ExternalSupported = entry.externalSupported()
	out.RoutingSupported = entry.local || entry.protocol >= agent.InboundRoutingProtocol
	out.Outbounds = []string{}
	names, err := tx.QueryContext(ctx, "SELECT name FROM exit_links WHERE entry_id=? ORDER BY name", id)
	if err != nil {
		return out, fmt.Errorf("list available outbounds: %w", err)
	}
	defer names.Close()
	for names.Next() {
		var n string
		if err := names.Scan(&n); err != nil {
			return out, err
		}
		if n == "" {
			out.HasDefault = true
		} else {
			out.Outbounds = append(out.Outbounds, n)
		}
	}
	if err := names.Err(); err != nil {
		return out, err
	}
	names.Close()
	out.Shared, err = sharedNames(ctx, tx, id)
	if err != nil {
		return out, err
	}
	var external sql.NullString
	var link exitLinkView
	var target *exitServer
	var rules string
	var checked int64
	var available *bool
	var policyDown bool
	err = tx.QueryRowContext(ctx, "SELECT coalesce(exit_id,0),port,mode,failure,rules,checked_at,available,policy_down,external_proxy FROM exit_links WHERE entry_id=? AND name=?", id, name).
		Scan(&link.ExitServerID, &link.Port, &link.Mode, &link.Failure, &rules, &checked, &available, &policyDown, &external)
	detached := false
	if name != "" && errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, "SELECT coalesce(exit_id,0),external_proxy,failure FROM shared_outbounds WHERE name=? AND (exit_id IS NULL OR exit_id<>?)", name, id).Scan(&link.ExitServerID, &external, &link.Failure)
		detached = err == nil
		if detached {
			link.Mode = exitlink.All
			rules = `{"presets":[],"domains":[],"domain_suffixes":[]}`
		}
	}
	if err == nil {
		if err := json.Unmarshal([]byte(rules), &link.Rules); err != nil {
			return out, fmt.Errorf("read saved exit rules; restore or reenter the rules")
		}
		if external.Valid {
			var proxy exitlink.Proxy
			if err := json.Unmarshal([]byte(external.String), &proxy); err != nil {
				return out, fmt.Errorf("decode stored proxy endpoint")
			}
			link.External = &proxyView{proxy.Type, proxy.Host, proxy.Port, proxy.Username, proxy.Password != ""}
		}
		out.Link = &link
	} else if !errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("read entry's exit settings: %w", err)
	}
	rows, err := tx.QueryContext(ctx, exitServersSelect+" AND id<>? ORDER BY is_local DESC,id", id)
	if err != nil {
		return out, fmt.Errorf("list exit candidates: %w", err)
	}
	defer rows.Close()
	now := time.Now().Unix()
	for rows.Next() {
		candidate, err := scanExitServer(rows)
		if err != nil {
			return out, fmt.Errorf("read exit candidate: %w", err)
		}
		selected := candidate.id == link.ExitServerID
		reason := candidate.candidateReason(entry, selected && !detached, now)
		out.Candidates = append(out.Candidates, exitServerChoice{candidate.id, candidate.name, candidate.address, reason})
		if selected {
			target = &candidate
		}
	}
	if out.Link != nil {
		link.Status = exitStatus(entry, target, available, policyDown, checked, now, link.Failure)
		if detached {
			link.Status = "detached"
		}
		if checked > 0 {
			link.CheckedAt = &checked
		}
	}
	return out, rows.Err()
}

func exitStatus(entry exitServer, target *exitServer, available *bool, policyDown bool, checked, now int64, failure string) string {
	switch {
	case !entry.supported() || target != nil && !target.supported():
		return "upgrade_required"
	case target == nil && !entry.externalSupported():
		return "upgrade_required"
	case !entry.local && entry.syncPending:
		// A saved policy can differ from the entry's running policy until
		// the node acknowledges this generation, even if the probe is fresh.
		return "syncing"
	case available == nil:
		if target != nil && !target.local && target.syncPending {
			return "syncing"
		}
		return "checking"
	case checked < now-int64(exitlink.ProbeExpires/time.Second):
		return "stale"
	case policyDown == *available:
		return "policy_pending"
	case *available:
		return "available"
	case failure == exitlink.Fallback:
		return "fallback"
	default:
		return "unavailable"
	}
}

type exitInput struct {
	Shared       bool            `json:"shared"`
	External     *proxyInput     `json:"external_proxy"`
	ExitServerID int64           `json:"exit_server_id"`
	Mode         string          `json:"mode"`
	Failure      string          `json:"failure"`
	Rules        *exitlink.Rules `json:"rules"`
}

func (a *api) saveServerExit(w http.ResponseWriter, r *http.Request) {
	id, err := resourceID(r)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	name, err := requestedOutbound(r)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	var input exitInput
	if !decodeResource(w, r, &input) {
		return
	}
	if input.External != nil && input.ExitServerID != 0 || input.External == nil && (input.ExitServerID <= 0 || input.ExitServerID == id) {
		a.resourceError(w, invalid("exit_server_id", "请选择一个出口：其他已管理服务器或外部代理。"))
		return
	}
	policy := exitlink.Policy{Mode: input.Mode, Failure: input.Failure}
	if input.Rules != nil {
		policy.Rules = *input.Rules
	} else if input.Mode == "" && input.Failure == "" {
		policy.Rules.Presets = []string{"ai", "streaming"}
	}
	if name != "" {
		if input.Mode != "" && input.Mode != exitlink.All || input.Rules != nil && len(input.Rules.Domains)+len(input.Rules.DomainSuffixes)+len(input.Rules.Presets) > 0 {
			a.resourceError(w, invalid("rules", "请在入站路由策略中配置匹配条件。"))
			return
		}
		policy.Mode = exitlink.All
		policy.Rules = exitlink.Rules{}
	}
	if err := policy.Normalize(); err != nil {
		a.resourceError(w, invalid("rules", "请检查分流方式、故障策略和预设。每类自定义规则最多 128 条，请输入不含通配符、端口或网址的域名。"))
		return
	}
	rules, err := json.Marshal(policy.Rules)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	if input.Shared && name == "" {
		a.resourceError(w, invalid("name", "请先为共享出站命名。"))
		return
	}
	if a.writeExitChange(w, r, id, input.ExitServerID, name, false, func(ctx context.Context, tx *sql.Tx) error {
		return a.saveOutboundGroup(ctx, tx, id, name, input, policy, string(rules))
	}) {
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a *api) saveOutboundInstance(ctx context.Context, tx *sql.Tx, id int64, name string, input exitInput, policy exitlink.Policy, rules string) error {
	if err := validateOutboundSlot(ctx, tx, id, name); err != nil {
		return err
	}
	if input.External != nil {
		return saveExternalExit(ctx, tx, id, name, *input.External, policy, rules)
	}
	if input.ExitServerID == id {
		return invalid("exit_server_id", "托管出站与入站不能在同一台服务器。请选择其他目标。")
	}
	var sockets map[sysinfo.Socket]bool
	var socketsErr error
	entry, err := scanExitServer(tx.QueryRowContext(ctx, exitServersSelect+" AND id=?", id))
	if err != nil {
		return fmt.Errorf("read entry server for exit settings: %w", err)
	}
	target, err := scanExitServer(tx.QueryRowContext(ctx, exitServersSelect+" AND id=?", input.ExitServerID))
	if errors.Is(err, sql.ErrNoRows) {
		return unavailableServer()
	}
	if err != nil {
		return fmt.Errorf("read selected exit server: %w", err)
	}
	var previous int64
	err = tx.QueryRowContext(ctx, "SELECT coalesce(exit_id,0) FROM exit_links WHERE entry_id=? AND name=?", id, name).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read previous exit server: %w", err)
	}
	same := previous == target.id
	if !entry.supported() || !target.supported() {
		return exitUnavailable("exit_upgrade_required", "请先升级入口或出口节点的 boxpanel，并等节点重新上报心跳。")
	}
	if err := checkInboundServer(entry.inboundServer); err != nil {
		return err
	}
	if entry.address == "" {
		return exitUnavailable("exit_address_required", "请检查入口服务器的出站 HTTPS 和 DNS，等待公网 IP 自动探测后重试。")
	}
	switch target.candidateReason(entry, same, time.Now().Unix()) {
	case "pending":
		return unavailableServer()
	case "address_required":
		return exitUnavailable("exit_address_required", "请检查出口节点的版本、出站 HTTPS 和 DNS，等待其上报公网 IP 后重试。")
	case "address_family":
		return exitUnavailable("exit_address_family", "请让入口和出口的链路公网 IP 同为 IPv4 或同为 IPv6。")
	case "ports_pending":
		return exitUnavailable("exit_ports_pending", "请让出口节点上线并等待下一次端口上报，再保存出口设置。")
	}
	if same {
		if _, err := tx.ExecContext(ctx, "UPDATE exit_links SET mode=?,failure=?,rules=? WHERE entry_id=? AND name=?", policy.Mode, policy.Failure, rules, id, name); err != nil {
			return fmt.Errorf("update exit policy: %w", err)
		}
		return nil
	}
	localSockets := sockets
	if target.local {
		localSockets, socketsErr = a.opts.ListeningPorts(ctx)
		if socketsErr != nil {
			return exitUnavailable("exit_ports_pending", "未能检查主控端口，请检查 ss 命令权限后重试。")
		}
	} else {
		ports, err := exitlink.DecodePorts(target.ports)
		if err != nil {
			return fmt.Errorf("decode exit server port inventory: %w", err)
		}
		localSockets = make(map[sysinfo.Socket]bool, len(ports))
		for _, port := range ports {
			localSockets[sysinfo.Socket{Port: port, Proto: "tcp"}] = true
		}
	}
	reservations, err := a.inboundReservations(ctx, tx, localSockets, target.inboundServer)
	if err != nil {
		return err
	}
	port, err := reservations.suggestExit()
	if err != nil {
		return err
	}
	key, err := exitlink.NewPassword()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM exit_links WHERE entry_id=? AND name=?", id, name); err != nil {
		return fmt.Errorf("replace former exit link: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO exit_links (entry_id,name,exit_id,port,password,mode,failure,rules)
			VALUES (?,?,?,?,?,?,?,?)`, id, name, target.id, port, key, policy.Mode, policy.Failure, rules); err != nil {
		return fmt.Errorf("save private exit link: %w", err)
	}
	return nil
}

func exitUnavailable(code, hint string) error {
	return &resourceError{http.StatusUnprocessableEntity, code, "exit_server_id", hint}
}

func (a *api) deleteServerExit(w http.ResponseWriter, r *http.Request) {
	if !noBody(w, r) {
		return
	}
	id, err := resourceID(r)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	name, err := requestedOutbound(r)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	if !a.writeExitChange(w, r, id, 0, name, false, func(ctx context.Context, tx *sql.Tx) error {
		var exists int64
		if err := tx.QueryRowContext(ctx, "SELECT id FROM servers WHERE id=? AND status<>'removed'", id).Scan(&exists); err != nil {
			return fmt.Errorf("read entry server for exit removal: %w", err)
		}
		ref := name
		if ref == "" {
			ref = exitlink.DefaultTarget
		}
		var used bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM inbounds WHERE server_id=? AND (json_extract(route_policy,'$.default')=? OR EXISTS (SELECT 1 FROM json_each(route_policy,'$.rules') WHERE json_extract(value,'$.outbound')=?)))`, id, ref, ref).Scan(&used)
		if err != nil {
			return fmt.Errorf("check inbound route references: %w", err)
		}
		var shared bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM shared_outbounds WHERE name=?)", name).Scan(&shared); err != nil {
			return err
		}
		if shared {
			return deleteSharedOutbound(ctx, tx, name)
		}
		if used {
			return conflict("outbound_in_use", "name", "请先修改引用此出站的入站路由策略，再移除出站。")
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM exit_links WHERE entry_id=? AND name=?", id, name); err != nil {
			return fmt.Errorf("disable exit link: %w", err)
		}
		return nil
	}) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

var errApplyLocalExit = errors.New("exit change needs local apply")

// Decide inside the writer transaction. A concurrent move involving the local
// server must not commit a DB-only change that leaves the local core stale.
func (a *api) writeExitChange(w http.ResponseWriter, r *http.Request, id, target int64, name string, includeIncoming bool, mutate singbox.Mutation) bool {
	conn, err := a.writeDB()
	if err == nil {
		err = transactInbound(r.Context(), conn, func(ctx context.Context, tx *sql.Tx) error {
			var local bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM servers s WHERE s.is_local=1 AND (
		s.id IN (?,?) OR EXISTS(SELECT 1 FROM exit_links l WHERE
		(l.entry_id=? AND (? OR l.name=?) AND l.exit_id=s.id) OR (? AND l.exit_id=? AND l.entry_id=s.id) OR (l.name=? AND EXISTS(SELECT 1 FROM shared_outbounds WHERE name=l.name) AND s.id IN (l.exit_id,l.entry_id)))))`,
				id, target, id, includeIncoming, name, includeIncoming, id, name).Scan(&local)
			if err != nil {
				return fmt.Errorf("determine local impact of exit change: %w", err)
			}
			if local {
				return errApplyLocalExit
			}
			return mutate(ctx, tx)
		})
	}
	if errors.Is(err, errApplyLocalExit) {
		return a.applyResource(w, r, mutate)
	}
	if err != nil {
		a.resourceError(w, err)
		return false
	}
	w.Header().Set("X-Boxpanel-Apply", "queued")
	return true
}
