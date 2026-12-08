package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/revfanc/boxpanel/internal/agent"
	"github.com/revfanc/boxpanel/internal/app"
	"github.com/revfanc/boxpanel/internal/db"
)

// AgentHandoff serves only the authenticated heartbeat at an old mount.
func AgentHandoff(opts Options) http.Handler {
	base := ""
	if opts.WebPath != "" {
		base = "/" + opts.WebPath
	}
	opts.handoff = true
	a := &api{opts: opts, cookiePath: base + "/"}
	endpoint := http.StripPrefix(base, a.agentEndpoints())
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != base+agent.Prefix+"/heartbeat" {
			http.NotFound(w, r)
			return
		}
		endpoint.ServeHTTP(w, r)
	})
}

func (a *api) agentEndpoints() http.Handler {
	routes := map[string]string{
		agent.Prefix + "/join": http.MethodPost, agent.Prefix + "/heartbeat": http.MethodPost,
		agent.Prefix + "/desired": http.MethodGet, agent.Prefix + "/inbound-keys": http.MethodPost,
		agent.TrafficPath: http.MethodPost, agent.InterfaceSamplesPath: http.MethodPost,
		agent.LogsPath: http.MethodPost, agent.RealityPath: http.MethodPost,
	}
	return middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, ok := routes[r.URL.Path]
		if !ok {
			notFound(w, r)
			return
		}
		r.Pattern = r.URL.Path
		if r.URL.Path != agent.Prefix+"/join" {
			w.Header().Set("Cache-Control", "no-store")
		}
		if r.Method != method {
			w.Header().Set("Allow", method)
			writeError(w, 405, "method_not_allowed", "请求方法不支持", "请使用接口文档指定的请求方法。")
			return
		}
		if r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.RawPath != "" || r.TLS == nil {
			a.rejectAgent(w, r.URL.Path == agent.Prefix+"/join")
			return
		}
		if r.URL.Path == agent.Prefix+"/join" {
			a.migrationWrite(http.HandlerFunc(a.agentJoin)).ServeHTTP(w, r)
		} else {
			a.agentAuthenticated(w, r)
		}
	}), a.opts.Logger, routes)
}

func (a *api) rejectAgent(w http.ResponseWriter, join bool) {
	if join {
		writeError(w, 401, "invalid_join_token", "加入令牌无效或已过期，请在主控重新生成", "复制新的加入命令并在节点上执行。")
		return
	}
	writeError(w, 401, "agent_unauthorized", "节点认证失败", "请检查节点时钟和主控中的服务器记录，再重试。")
}

func (a *api) agentJoin(w http.ResponseWriter, r *http.Request) {
	peer := peerIP(r.RemoteAddr)
	if allowed, retry := a.opts.Agents.AllowJoin(peer); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeError(w, 429, "rate_limited", "加入请求过多", "请等待 Retry-After 指定的秒数后重试。")
		return
	}
	var in agent.Registration
	if !decodeResource(w, r, &in) {
		return
	}
	id, err := a.opts.Agents.Register(r.Context(), in, peer)
	switch err {
	case nil:
		writeJSON(w, 201, id)
	case agent.ErrUnauthorized:
		a.rejectAgent(w, true)
	case agent.ErrRegistration:
		writeError(w, 400, "invalid_argument", "节点信息无效", "请检查主机名、IP 地址和 boxpanel 版本后重试。")
	case agent.ErrPublicIP:
		writeError(w, 422, "agent_public_ip_required", agent.ErrPublicIP.Error(), "请在加入命令末尾加上 --public-ip <公网 IP> 后重试。")
	default:
		a.resourceError(w, err)
	}
}

func (a *api) agentAuthenticated(w http.ResponseWriter, r *http.Request) {
	limit := int64(8 * 1024)
	switch r.URL.Path {
	case agent.Prefix + "/heartbeat":
		limit = agent.MaxHeartbeatBody
	case agent.RealityPath:
		limit = 32 << 10 // up to 35 results, including full-length DNS names
	case agent.TrafficPath:
		limit = agent.MaxTrafficBody
	case agent.InterfaceSamplesPath:
		limit = agent.MaxInterfaceSamplesBody
	case agent.LogsPath:
		limit = agent.MaxLogBody
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		if _, tooLarge := err.(*http.MaxBytesError); limit > 8*1024 && tooLarge {
			writeError(w, 413, "invalid_argument", "节点上报超过大小限制", fmt.Sprintf("请将每批上报拆分至 %d KiB 以内后重试。", limit/1024))
			return
		}
		a.rejectAgent(w, false)
		return
	}
	path := strings.TrimSuffix(a.cookiePath, "/") + r.URL.EscapedPath()
	identity, err := a.opts.Agents.Authenticate(r.Context(), r.Method, path, r.Header, body)
	if err == agent.ErrUnauthorized {
		a.rejectAgent(w, false)
		return
	}
	if err == agent.ErrExitRemoved {
		if r.URL.Path == agent.Prefix+"/heartbeat" {
			writeError(w, http.StatusGone, "exit_server_removed", "服务器已移除", "节点会清除旧链路。要重新加入，请先执行 boxpanel leave，再在主控生成加入命令。")
		} else {
			a.rejectAgent(w, false)
		}
		return
	}
	if err != nil {
		a.resourceError(w, err)
		return
	}
	readOnly := false
	heartbeat := r.URL.Path == agent.Prefix+"/heartbeat"
	if a.opts.Migration != nil {
		release, err := a.opts.Migration.BeginWrite(r.Context())
		if errors.Is(err, db.ErrMigrationReadOnly) {
			readOnly = true
			if !heartbeat {
				w.Header().Set("Retry-After", "30")
				writeError(w, 503, "migration_read_only", db.ErrMigrationReadOnly.Error(), "节点会保留本地计数和配置，稍后自动补报。")
				return
			}
		} else if err != nil {
			a.migrationError(w, err)
			return
		} else {
			defer release()
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	switch r.URL.Path {
	case agent.RealityPath:
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		var report agent.RealityReport
		if err != nil || media != "application/json" || strictObject(body, &report) != nil || !a.opts.Agents.AcceptReality(identity, report) {
			writeError(w, 400, "invalid_argument", "节点的 Reality 检测结果无效", "请升级节点后重新检测。")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case agent.LogsPath:
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		var report agent.LogReport
		if err != nil || media != "application/json" || strictObject(body, &report) != nil {
			a.agentOperationError(w, agent.ErrInvalidLogs)
			return
		}
		if err := a.opts.Agents.RecordLogs(r.Context(), identity, report); err != nil {
			a.agentOperationError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case agent.InterfaceSamplesPath:
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		var report agent.InterfaceSamples
		if err != nil || media != "application/json" || strictObject(body, &report) != nil {
			a.agentOperationError(w, agent.ErrInvalidInterfaceSamples)
			return
		}
		if err := a.opts.Agents.RecordInterfaceSamples(r.Context(), identity, report); err != nil {
			a.agentOperationError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case agent.TrafficPath:
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		var report agent.TrafficReport
		if err != nil || media != "application/json" || strictObject(body, &report) != nil {
			a.agentOperationError(w, agent.ErrInvalidTraffic)
			return
		}
		if err := a.opts.Agents.RecordTraffic(r.Context(), identity, report); err != nil {
			a.agentOperationError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case agent.Prefix + "/desired":
		if len(body) != 0 {
			a.rejectAgent(w, false)
			return
		}
		out, err := a.opts.Agents.Desired(r.Context(), identity)
		if err == nil {
			writeJSON(w, http.StatusOK, out)
			return
		}
		a.agentOperationError(w, err)
	case agent.Prefix + "/inbound-keys":
		var in agent.InboundKeys
		if !decodeResource(w, r, &in) {
			return
		}
		if err := a.opts.Agents.PublishKeys(r.Context(), identity, in); err != nil {
			a.agentOperationError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case agent.Prefix + "/heartbeat":
		var envelope struct {
			agent.Heartbeat
			ExitPayload json.RawMessage `json:"exit"`
		}
		media, _, mediaErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if mediaErr != nil || media != "application/json" || strictObject(body, &envelope) != nil {
			writeError(w, 400, "invalid_argument", "节点心跳内容无效", "请升级节点并重新上报。")
			return
		}
		in := envelope.Heartbeat
		if in.Protocol >= agent.ExitTargetProtocol && envelope.ExitPayload != nil {
			in.Exit = new(agent.ExitReport)
			if strictObject(envelope.ExitPayload, in.Exit) != nil {
				writeError(w, 400, "invalid_argument", "出口探测内容无效", "请升级节点并重新上报。")
				return
			}
		}
		if !agent.ValidMetadata(in.Version, 128) || in.Uptime < 0 || in.Protocol < 0 || !agent.ValidInterfaces(in.Interfaces) || !agent.ValidSyncError(in.SyncError) ||
			in.CoreUpgrade != nil && (in.Protocol < agent.CoreUpgradeProtocol || !in.CoreUpgrade.Valid()) ||
			!in.Metrics.Valid() || !in.RestartResult.Valid() || !in.Exit.Valid(in.Protocol) ||
			in.AppliedGeneration != nil && *in.AppliedGeneration < 0 || in.AppliedGeneration == nil && in.SyncError != "" {
			writeError(w, 400, "invalid_argument", "节点心跳内容无效", "请检查节点 boxpanel 版本后重试。")
			return
		}
		var reply agent.HeartbeatReply
		if a.opts.handoff || readOnly || r.Header.Get(agent.HeaderMasterProbe) == "1" {
			reply, err = a.opts.Agents.ReadHeartbeat(r.Context(), identity)
		} else {
			reply, err = a.opts.Agents.RecordHeartbeat(r.Context(), identity, in)
		}
		if err != nil {
			a.agentOperationError(w, err)
			return
		}
		if in.AppliedGeneration == nil && in.Protocol == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if a.opts.handoff && !readOnly {
			// Use the enrolled identity and persisted host; an HTTP Host header must
			// never select the destination of a signed address announcement.
			var allowed bool
			err = a.opts.ReadDB.QueryRowContext(r.Context(), "SELECT EXISTS(SELECT 1 FROM panel_handoffs WHERE port=? AND path=? AND server_id=?)", a.opts.PanelPort, a.opts.WebPath, r.Header.Get(agent.HeaderServer)).Scan(&allowed)
			if err != nil {
				a.resourceError(w, err)
				return
			}
			if !allowed {
				notFound(w, r)
				return
			}
			settings, e := readSettings(r.Context(), a.opts.ReadDB)
			if e != nil {
				a.resourceError(w, e)
				return
			}
			if a.opts.AgentSigner == nil {
				a.rejectAgent(w, false)
				return
			}
			reply.ReadOnly = true
			if err = agent.SignMasterURLs(&reply, []string{settings.URL()}, r.Header.Get(agent.HeaderNonce), a.opts.AgentSigner); err != nil {
				a.migrationError(w, err)
				return
			}
		} else if !readOnly && r.Header.Get(agent.HeaderMasterProbe) != "1" && a.opts.PanelPort != 0 {
			_, err = a.opts.DB.ExecContext(r.Context(), `DELETE FROM panel_handoffs WHERE server_id=? AND
 (SELECT json_extract(value,'$') FROM settings WHERE key='web_port')=? AND
 (SELECT json_extract(value,'$') FROM settings WHERE key='web_path')=?`, r.Header.Get(agent.HeaderServer), a.opts.PanelPort, a.opts.WebPath)
			if err != nil {
				a.resourceError(w, err)
				return
			}
		}
		if readOnly {
			reply.ReadOnly = true
			out, err := db.LoadMasterMigration(r.Context(), a.opts.Migration.ReadDB, db.MigrationOutgoing)
			if err == nil && out.Phase == db.MigrationRetired {
				err = agent.SignMasterURLs(&reply, []string{out.TargetURL, out.SourceURL}, r.Header.Get(agent.HeaderNonce), a.opts.Migration.Signer)
			}
			if err != nil {
				a.migrationError(w, err)
				return
			}
		}
		writeJSON(w, http.StatusOK, reply)
	}
}

func (a *api) agentOperationError(w http.ResponseWriter, err error) {
	switch err {
	case agent.ErrUnauthorized:
		a.rejectAgent(w, false)
	case agent.ErrPublicIP:
		writeError(w, 422, "agent_public_ip_required", "节点上报的公网 IP 无效", "请检查节点的出站 HTTPS 和 DNS，等待下一次公网 IP 探测。")
	case agent.ErrStaleKeys:
		writeError(w, 409, "stale_inbound_keys", "入站密钥版本已变更", "请等待节点重新拉取配置后自动重试。")
	case agent.ErrInvalidKeys:
		writeError(w, 400, "invalid_inbound_keys", "入站公开材料无效", "请检查节点时间和证书，或更新节点版本后重试。")
	case agent.ErrInvalidTraffic:
		writeError(w, 400, "invalid_argument", "节点流量上报内容无效", "请检查节点版本；每批最多上报 10000 个用户，每个用户只能出现一次。")
	case agent.ErrInvalidInterfaceSamples:
		writeError(w, 400, "invalid_argument", "节点网卡采样无效", "请检查节点时钟、网卡名称和流量值；每批最多上报 1000 条。")
	case agent.ErrInvalidLogs:
		writeError(w, 400, "invalid_argument", "节点日志批次无效", "请确认主控和节点的 boxpanel 版本后重试。")
	case agent.ErrLogInactive:
		writeError(w, 409, "log_request_expired", "日志请求已结束", "如需继续查看，请重新打开服务器的日志标签。")
	case agent.ErrAgentUpgradeRequired:
		writeError(w, http.StatusUpgradeRequired, "agent_upgrade_required", "节点版本过旧，需升级", "请在主控的服务器卡片复制升级命令并在节点执行。")
	default:
		a.resourceError(w, err)
	}
}

func (a *api) joinTokenList(w http.ResponseWriter, r *http.Request) {
	tokens, err := a.opts.Agents.Tokens(r.Context())
	if err != nil {
		a.resourceError(w, err)
		return
	}
	writeJSON(w, 200, tokens)
}

func (a *api) joinTokenGet(w http.ResponseWriter, r *http.Request) {
	id, err := resourceID(r)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	token, err := a.opts.Agents.Token(r.Context(), id)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, token)
}

func (a *api) joinTokenCreate(w http.ResponseWriter, r *http.Request) {
	if r.TLS == nil || a.opts.AgentPin == nil {
		writeError(w, 409, "agent_requires_https", "加入节点需要 HTTPS", "请在启用 HTTPS 的主控面板生成加入命令。")
		return
	}
	name, ok := a.readServerName(w, r)
	if !ok {
		return
	}
	reader, err := a.readDB()
	if err != nil {
		a.resourceError(w, err)
		return
	}
	ctx := r.Context()
	host, err := db.GetSetting(ctx, reader, db.PublicHost)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	port := a.opts.PanelPort
	if port == 0 {
		port, err = db.GetSetting(ctx, reader, db.WebPort)
		if err != nil {
			a.resourceError(w, err)
			return
		}
	}
	address := (app.Config{PublicHost: host, WebPort: port, WebPath: a.opts.WebPath, TLSMode: "acme"}).URL()
	pin, err := a.opts.AgentPin()
	if err != nil || pin == "" {
		if err == nil {
			err = fmt.Errorf("empty panel fallback pin")
		}
		a.resourceError(w, fmt.Errorf("read join certificate pin: %w", err))
		return
	}
	token, plaintext, err := a.opts.Agents.IssueToken(ctx, name)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	writeJSON(w, 201, struct {
		agent.JoinToken
		Token     string `json:"token"`
		MasterURL string `json:"master_url"`
		MasterPin string `json:"master_pin"`
	}{token, plaintext, address, pin})
}

func (a *api) joinTokenRevoke(w http.ResponseWriter, r *http.Request) {
	id, err := resourceID(r)
	if err == nil {
		err = a.opts.Agents.Revoke(r.Context(), id)
	}
	if err != nil {
		a.resourceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *api) serverRemove(w http.ResponseWriter, r *http.Request) {
	id, err := resourceID(r)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	conn, err := a.readDB()
	if err != nil {
		a.resourceError(w, err)
		return
	}
	var remote int64
	if err := conn.QueryRowContext(r.Context(), "SELECT id FROM servers WHERE id=? AND is_local=0 AND status<>'removed'", id).Scan(&remote); err != nil {
		a.resourceError(w, fmt.Errorf("read remote server for removal: %w", err))
		return
	}
	if !a.writeInbound(w, r, false, func(ctx context.Context, tx *sql.Tx) error {
		return a.opts.Agents.RemoveServer(ctx, tx, id)
	}) {
		return
	}
	a.opts.Agents.ForgetRemovedLogs(id)
	w.WriteHeader(http.StatusNoContent)
}
