package httpapi

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/revfanc/boxpanel/internal/agent"
	"github.com/revfanc/boxpanel/internal/reality"
	"github.com/revfanc/boxpanel/internal/sysinfo"
)

func (a *api) realityRecommend(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		a.resourceError(w, invalid("query", "请重新选择服务器和候选域名。"))
		return
	}
	var id *int64
	if ids, ok := query["server_id"]; ok {
		n, err := strconv.ParseInt(ids[0], 10, 64)
		if len(ids) != 1 || err != nil || n <= 0 {
			a.resourceError(w, invalid("server_id", "请选择有效的服务器。"))
			return
		}
		id = &n
	}
	survey := reality.Survey{Facility: query["facility"], AllCandidates: query.Get("unused") == "1"}
	if !survey.Valid() {
		a.resourceError(w, invalid("facility", "最多可填写 12 个同机房网站域名，请去掉 IP、端口和 URL 路径。"))
		return
	}
	targets, err := a.probeServer(r.Context(), id, survey)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"targets": targets})
}
func (a *api) realityCheck(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ServerID *int64 `json:"server_id"`
		Server   string `json:"server"`
		Port     *int   `json:"port"`
	}
	if !decodeResource(w, r, &input) {
		return
	}
	port := 443
	if input.Port != nil {
		port = *input.Port
	}
	if !reality.ValidServer(input.Server) || port < 1 || port > 65535 {
		a.resourceError(w, invalid("server/port", "请填写公网域名或公网 IP，以及 1–65535 之间的端口（默认 443）；不要填写 URL。"))
		return
	}
	targets, err := a.probeServer(r.Context(), input.ServerID, reality.Survey{Server: input.Server, Port: port})
	if err != nil {
		a.resourceError(w, err)
		return
	}
	writeJSON(w, 200, targets[0])
}
func (a *api) probeServer(ctx context.Context, id *int64, survey reality.Survey) ([]reality.Target, error) {
	conn, err := a.readDB()
	if err != nil {
		return nil, err
	}
	server, err := lookupInboundServer(ctx, conn, id)
	if err != nil {
		return nil, err
	}
	targets, err := a.runSurvey(ctx, conn, server, survey)
	if err != nil || !survey.AllCandidates {
		return targets, err
	}
	reservations, err := a.inboundReservations(ctx, conn, nil, server)
	if err != nil {
		return nil, err
	}
	return reservations.unusedTargets(targets), nil
}

// A capable node returns all verified candidates before the master excludes
// assignments, including pending changes that the node has not synced yet.
func (a *api) runSurvey(ctx context.Context, conn *sql.DB, server inboundServer, survey reality.Survey) ([]reality.Target, error) {
	if err := checkInboundServer(server); err != nil {
		return nil, err
	}
	if server.local {
		return survey.Run(ctx, conn, a.opts.RealityProbe)
	}
	if server.status != "online" {
		return nil, conflict("reality_probe_unavailable", "server_id", "服务器离线，请等待它恢复在线后重试，或手动填写目标。")
	}
	if server.protocol < agent.RealityProbeProtocol || a.opts.Agents == nil {
		return nil, conflict("reality_probe_unavailable", "server_id", "请升级节点，等它再次上线后检测，或手动填写目标。")
	}
	survey.AllCandidates = survey.AllCandidates && server.protocol >= agent.RealityCandidatesProtocol
	targets, err := a.opts.Agents.ProbeReality(ctx, server.id, survey)
	if errors.Is(err, agent.ErrRealityBusy) {
		return nil, conflict("reality_probe_unavailable", "server_id", "这台服务器正在检测目标，请稍后重试。")
	}
	if errors.Is(err, agent.ErrRealityUnavailable) {
		return nil, conflict("reality_probe_unavailable", "server_id", "未收到这台服务器的检测结果，请检查心跳后重试，或手动填写目标。")
	}
	return targets, err
}

func (p portReservations) unusedTargets(targets []reality.Target) []reality.Target {
	used := map[string]bool{}
	for _, in := range p.inbounds {
		if in.Protocol != "vless_reality" {
			continue
		}
		var options struct {
			ServerName string `json:"server_name"`
		}
		if json.Unmarshal(in.Options, &options) == nil {
			used[strings.ToLower(options.ServerName)] = true
		}
	}
	free := make([]reality.Target, 0, len(targets))
	for _, target := range targets {
		name := strings.ToLower(target.Server)
		if !target.OK || !target.TLS13 || !target.H2 || !reality.ValidServerName(name) || used[name] {
			continue
		}
		free = append(free, target)
		used[name] = true
	}
	slices.SortStableFunc(free, func(a, b reality.Target) int {
		if (a.Locality == "prefix") != (b.Locality == "prefix") {
			if a.Locality == "prefix" {
				return -1
			}
			return 1
		}
		if d := cmp.Compare(a.LatencyMS, b.LatencyMS); d != 0 {
			return d
		}
		return strings.Compare(a.Server, b.Server)
	})
	return free[:min(3, len(free))]
}

func noUnusedRealityTarget(server inboundServer) *resourceError {
	hint := "这台服务器没有检测到尚未使用的合格 SNI。请补充候选域名重新检测，或手动填写其他目标。"
	if !server.local && server.protocol < agent.RealityCandidatesProtocol {
		hint = "旧节点仅返回前三个候选。请升级节点后重新检测，或手动填写其他目标。"
	}
	return &resourceError{409, "reality_target_unavailable", "options.server_name", hint}
}

func (a *api) inboundSuggest(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Protocol       string `json:"protocol"`
		ServerID       *int64 `json:"server_id"`
		IncludeTargets bool   `json:"include_targets"`
	}
	if !decodeResource(w, r, &input) {
		return
	}
	conn, err := a.readDB()
	if err != nil {
		a.resourceError(w, err)
		return
	}
	server, err := lookupInboundServer(r.Context(), conn, input.ServerID)
	if err == nil {
		err = checkInboundServer(server)
	}
	if err != nil {
		a.resourceError(w, err)
		return
	}
	var targets []reality.Target
	name, hint := "", ""
	if input.Protocol == "vless_reality" {
		targets, err = a.runSurvey(r.Context(), conn, server, reality.Survey{AllCandidates: true})
		var probeErr *resourceError
		switch {
		case errors.As(err, &probeErr) && probeErr.code == "reality_probe_unavailable":
			hint = probeErr.hint
		case err != nil:
			a.resourceError(w, err)
			return
		}
	}
	var sockets map[sysinfo.Socket]bool
	if server.local {
		sockets, err = a.opts.ListeningPorts(r.Context())
		if err != nil {
			a.portInspectionError(w)
			return
		}
	}
	reservations, err := a.inboundReservations(r.Context(), conn, sockets, server)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	if input.Protocol == "vless_reality" && hint == "" {
		targets = reservations.unusedTargets(targets)
		if len(targets) > 0 {
			name = targets[0].Server
		} else {
			hint = noUnusedRealityTarget(server).hint
		}
	}
	options, err := defaultInboundOptions(input.Protocol, name, server.local)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	portOptions := options
	if name == "" {
		portOptions = nil
	}
	port, err := reservations.suggest(input.Protocol, portOptions)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	in, err := publicInbound(inboundRecord{Protocol: input.Protocol, Options: options})
	if err != nil {
		a.resourceError(w, err)
		return
	}
	// Suggest has no server-side state. Do not expose a private key or a public
	// key that would be mismatched when creation generates fresh credentials.
	fields := optionFields(in.Options)
	delete(fields, "public_key")
	result := map[string]any{"protocol": input.Protocol, "port": port, "options": fields}
	if input.IncludeTargets && input.Protocol == "vless_reality" {
		if targets == nil {
			targets = []reality.Target{}
		}
		result["targets"] = targets
	}
	if hint != "" {
		result["hint"] = hint
	}
	writeJSON(w, 200, result)
}
