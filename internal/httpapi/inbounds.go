package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/revfanc/boxpanel/internal/auth"
	"github.com/revfanc/boxpanel/internal/confgen"
	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/exitlink"
	"github.com/revfanc/boxpanel/internal/exitservice"
	"github.com/revfanc/boxpanel/internal/reality"
	"github.com/revfanc/boxpanel/internal/singbox"
	"github.com/revfanc/boxpanel/internal/sysinfo"
)

type inboundRecord struct {
	RoutePolicy json.RawMessage `json:"route_policy,omitempty"`
	ID          int64           `json:"id"`
	ServerID    int64           `json:"server_id"`
	Tag         string          `json:"tag"`
	Protocol    string          `json:"protocol"`
	Port        int             `json:"port"`
	Enabled     bool            `json:"enabled"`
	Remark      string          `json:"remark"`
	Options     json.RawMessage `json:"options"`
	CreatedAt   int64           `json:"created_at"`
	UpdatedAt   int64           `json:"updated_at"`
	KeyStatus   string          `json:"key_status,omitempty"`
	Warning     string          `json:"warning,omitempty"`
	keyID       string
	keysReady   bool
}

const inboundColumns = "id,tag,protocol,port,enabled,remark,options,created_at,updated_at,server_id,agent_key_id,agent_keys_ready,route_policy"

func scanInbound(row rowScanner) (inboundRecord, error) {
	var in inboundRecord
	var raw string
	var route sql.NullString
	if err := row.Scan(&in.ID, &in.Tag, &in.Protocol, &in.Port, &in.Enabled, &in.Remark, &raw, &in.CreatedAt, &in.UpdatedAt, &in.ServerID, &in.keyID, &in.keysReady, &route); err != nil {
		return in, fmt.Errorf("read inbound: %w", err)
	}
	if route.Valid {
		in.RoutePolicy = json.RawMessage(route.String)
	}
	in.Options = json.RawMessage(raw)
	return in, nil
}
func readInbound(ctx context.Context, q rowReader, id int64) (inboundRecord, error) {
	return scanInbound(q.QueryRowContext(ctx, "SELECT "+inboundColumns+" FROM inbounds WHERE id=?", id))
}
func (a *api) inboundList(w http.ResponseWriter, r *http.Request) {
	conn, err := a.readDB()
	if err != nil {
		a.resourceError(w, err)
		return
	}
	rows, err := conn.QueryContext(r.Context(), "SELECT "+inboundColumns+" FROM inbounds ORDER BY id")
	if err != nil {
		a.resourceError(w, fmt.Errorf("list inbounds: %w", err))
		return
	}
	defer rows.Close()
	result := []inboundRecord{}
	for rows.Next() {
		in, err := scanInbound(rows)
		if err == nil {
			in, err = publicInbound(in)
		}
		if err != nil {
			a.resourceError(w, err)
			return
		}
		result = append(result, in)
	}
	if err := rows.Err(); err != nil {
		a.resourceError(w, fmt.Errorf("list inbounds: %w", err))
		return
	}
	a.warnCloudflareTargets(r.Context(), result)
	writeJSON(w, 200, result)
}
func (a *api) inboundGet(w http.ResponseWriter, r *http.Request) {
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
	in, err := readInbound(r.Context(), conn, id)
	if err == nil {
		in, err = publicInbound(in)
	}
	if err != nil {
		a.resourceError(w, err)
		return
	}
	writeJSON(w, 200, in)
}

type inboundInput struct {
	RoutePolicy json.RawMessage `json:"route_policy"`
	ServerID    *int64          `json:"server_id"`
	Protocol    *string         `json:"protocol"`
	Port        *int            `json:"port"`
	Tag         *string         `json:"tag"`
	Remark      *string         `json:"remark"`
	Enabled     *bool           `json:"enabled"`
	Options     json.RawMessage `json:"options"`
}

func setRoute(input inboundInput, in *inboundRecord) error {
	if input.RoutePolicy == nil {
		return nil
	}
	var policy exitlink.RoutePolicy
	if strictObject(input.RoutePolicy, &policy) != nil || policy.Normalize() != nil {
		return invalid("route_policy", "请选择有效的出口目标和故障策略，每条规则须填写域名或选择预设，最多 32 条。")
	}
	if policy.Default == exitlink.Direct && policy.Failure == exitlink.Block && len(policy.Rules) == 0 {
		in.RoutePolicy = nil
		return nil
	}
	raw, err := json.Marshal(policy)
	if err != nil {
		return fmt.Errorf("encode inbound routing: %w", err)
	}
	in.RoutePolicy = raw
	return nil
}

func (input inboundInput) patch(in *inboundRecord) error {
	if input.Protocol != nil && *input.Protocol != in.Protocol {
		return invalid("protocol", "修改时不能切换协议，请新建另一种协议的入站。")
	}
	if input.Port != nil {
		in.Port = *input.Port
	}
	if input.Tag != nil {
		in.Tag = *input.Tag
	}
	if input.Remark != nil {
		in.Remark = *input.Remark
	}
	if input.Enabled != nil {
		in.Enabled = *input.Enabled
	}
	var err error
	in.Options, err = mergeInboundOptions(in.Protocol, in.Options, input.Options)
	return err
}
func prepareInbound(protocol string, patch json.RawMessage, server inboundServer, target string) (json.RawMessage, error) {
	if protocol == "vless_reality" {
		fields := optionFields(patch)
		if raw, exists := fields["server_name"]; exists {
			if json.Unmarshal(raw, &target) != nil || !reality.ValidServer(target) {
				return nil, invalid("options.server_name", "请填写公网域名或 IP，不要包含 URL 路径或端口。")
			}
		} else if target == "" {
			return nil, noUnusedRealityTarget(server)
		}
	}
	defaults, err := defaultInboundOptions(protocol, target, server.local)
	if err != nil {
		return nil, err
	}
	return mergeInboundOptions(protocol, defaults, patch)
}

type inboundServer struct {
	protocol int
	id       int64
	local    bool
	status   string
}

func lookupInboundServer(ctx context.Context, q rowReader, id *int64) (inboundServer, error) {
	var s inboundServer
	var err error
	const query = "SELECT id,is_local,status,protocol FROM servers WHERE "
	if id == nil {
		err = q.QueryRowContext(ctx, query+"is_local=1").Scan(&s.id, &s.local, &s.status, &s.protocol)
	} else {
		err = q.QueryRowContext(ctx, query+"id=?", *id).Scan(&s.id, &s.local, &s.status, &s.protocol)
	}
	if id != nil && errors.Is(err, sql.ErrNoRows) {
		return s, unavailableServer()
	}
	if err != nil {
		return s, fmt.Errorf("read inbound server: %w", err)
	}
	return s, nil
}

func unavailableServer() error {
	return &resourceError{422, "server_unavailable", "server_id", "请选择本机，或已完成首次心跳且未被移除的服务器。"}
}

func checkInboundServer(s inboundServer) error {
	if !s.local && s.status != "online" && s.status != "offline" {
		return unavailableServer()
	}
	return nil
}

func (a *api) writeInbound(w http.ResponseWriter, r *http.Request, local bool, mutate singbox.Mutation) bool {
	if local {
		return a.applyResource(w, r, mutate)
	}
	mode, err := a.changeExits(r.Context(), mutate)
	if err != nil {
		a.resourceError(w, err)
		return false
	}
	w.Header().Set("X-Boxpanel-Apply", mode)
	return true
}
func (a *api) changeExits(ctx context.Context, mutate singbox.Mutation) (string, error) {
	conn, err := a.writeDB()
	if err != nil {
		return "", err
	}
	applied, err := exitservice.Change(ctx, conn, mutate, a.opts.Applier)
	if !applied {
		return "queued", err
	}
	if a.opts.Dev {
		return "dev-db-only", err
	}
	return "applied", err
}

func transactInbound(ctx context.Context, conn *sql.DB, mutate singbox.Mutation) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin remote inbound change: %w", err)
	}
	defer tx.Rollback()
	if err := mutate(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit remote inbound change: %w", err)
	}
	return nil
}

func bumpInboundGeneration(ctx context.Context, tx *sql.Tx, first, second int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE servers SET desired_generation=desired_generation+1
		WHERE id IN (?,?) AND is_local=0 AND status<>'removed'`, first, second)
	if err != nil {
		return fmt.Errorf("advance inbound desired generation: %w", err)
	}
	return nil
}

func (a *api) inboundCreate(w http.ResponseWriter, r *http.Request) {
	var input inboundInput
	if !decodeResource(w, r, &input) {
		return
	}
	if input.Protocol == nil {
		a.resourceError(w, invalid("protocol", "请选择 vless_reality 或 hysteria2。"))
		return
	}
	ctx := r.Context()
	reader, err := a.readDB()
	if err != nil {
		a.resourceError(w, err)
		return
	}
	server, err := lookupInboundServer(ctx, reader, input.ServerID)
	if err == nil {
		err = checkInboundServer(server)
	}
	if err != nil {
		a.resourceError(w, err)
		return
	}
	if !server.local {
		if err := rejectRemoteKeyOptions(input.Options); err != nil {
			a.resourceError(w, err)
			return
		}
	}
	if err := a.rejectCloudflareTarget(ctx, input.Options); err != nil {
		a.resourceError(w, err)
		return
	}
	_, hasName := optionFields(input.Options)["server_name"]
	autoTarget := *input.Protocol == "vless_reality" && !hasName
	var candidates []reality.Target
	if autoTarget {
		candidates, err = a.runSurvey(ctx, reader, server, reality.Survey{AllCandidates: true})
		if err != nil {
			a.resourceError(w, err)
			return
		}
	}
	var sockets map[sysinfo.Socket]bool
	if server.local {
		sockets, err = a.opts.ListeningPorts(ctx)
		if err != nil {
			a.portInspectionError(w)
			return
		}
	}
	var result inboundRecord
	if !a.writeInbound(w, r, server.local, func(ctx context.Context, tx *sql.Tx) error {
		server, err := lookupInboundServer(ctx, tx, &server.id)
		if err != nil {
			return err
		}
		if err := checkInboundServer(server); err != nil {
			return err
		}
		reservations, err := a.inboundReservations(ctx, tx, sockets, server)
		if err != nil {
			return err
		}
		target := ""
		if autoTarget {
			// Re-evaluate occupancy inside the write transaction, including changes
			// committed by another request while the VPS was probing.
			if free := reservations.unusedTargets(candidates); len(free) != 0 {
				target = free[0].Server
			}
		}
		options, err := prepareInbound(*input.Protocol, input.Options, server, target)
		if err != nil {
			return err
		}
		in := inboundRecord{ServerID: server.id, Protocol: *input.Protocol, Enabled: true, Options: options, CreatedAt: time.Now().Unix()}
		in.UpdatedAt = in.CreatedAt
		if input.Port != nil {
			in.Port = *input.Port
		} else {
			in.Port, err = reservations.suggest(in.Protocol, options)
			if err != nil {
				return err
			}
		}
		in.Tag = reservations.defaultTag(in.Protocol, in.Port)
		// Options have already been prepared outside the transaction.
		patch := input
		patch.Options = nil
		if err := patch.patch(&in); err != nil {
			return err
		}
		if err := setRoute(input, &in); err != nil {
			return err
		}
		if err := exitservice.ValidateSelection(ctx, tx, server.id, false, nil, in.RoutePolicy); err != nil {
			return err
		}
		if err := validateInbound(in, server.local); err != nil {
			return err
		}
		if err := reservations.check(in); err != nil {
			return err
		}
		if !server.local {
			in.keyID, err = auth.RandomToken(16)
			if err != nil {
				return err
			}
		}
		in, err = scanInbound(tx.QueryRowContext(ctx, `INSERT INTO inbounds
			(server_id,tag,protocol,port,enabled,remark,options,created_at,updated_at,agent_key_id,route_policy)
			VALUES (?,?,?,?,?,?,?,?,?,?,nullif(?,'')) RETURNING `+inboundColumns, in.ServerID, in.Tag, in.Protocol, in.Port,
			in.Enabled, in.Remark, string(in.Options), in.CreatedAt, in.UpdatedAt, in.keyID, string(in.RoutePolicy)))
		if err != nil {
			return fmt.Errorf("create inbound: %w", err)
		}
		if !server.local {
			if err := bumpInboundGeneration(ctx, tx, server.id, server.id); err != nil {
				return err
			}
		}
		if err := a.exitService().Reconcile(ctx, tx, server.id); err != nil {
			return err
		}
		result, err = publicInbound(in)
		return err
	}) {
		return
	}
	writeJSON(w, 201, result)
}

func (a *api) portInspectionError(w http.ResponseWriter) {
	writeError(w, 500, "internal_error", "无法检查端口占用", "请安装 iproute2 并确认可以运行 ss，再重试。")
}

func (a *api) mutateInbound(w http.ResponseWriter, r *http.Request, deleted bool, input inboundInput) {
	id, err := resourceID(r)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	ctx := r.Context()
	reader, err := a.readDB()
	if err != nil {
		a.resourceError(w, err)
		return
	}
	record, err := readInbound(ctx, reader, id)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	source, err := lookupInboundServer(ctx, reader, &record.ServerID)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	targetID := &source.id
	if input.ServerID != nil {
		targetID = input.ServerID
	}
	target, err := lookupInboundServer(ctx, reader, targetID)
	if err == nil && !deleted {
		err = checkInboundServer(target)
	}
	if err != nil {
		a.resourceError(w, err)
		return
	}
	if !deleted {
		if err := a.rejectCloudflareTarget(ctx, input.Options); err != nil {
			a.resourceError(w, err)
			return
		}
	}
	var sockets map[sysinfo.Socket]bool
	if !deleted && target.local {
		sockets, err = a.opts.ListeningPorts(ctx)
		if err != nil {
			a.portInspectionError(w)
			return
		}
	}
	var result inboundRecord
	if !a.writeInbound(w, r, source.local || target.local, func(ctx context.Context, tx *sql.Tx) error {
		in, err := readInbound(ctx, tx, id)
		if err != nil {
			return err
		}
		if in.ServerID != source.id {
			return conflict("inbound_server_changed", "server_id", "入站所属服务器已变更，请刷新后重试。")
		}
		if deleted {
			if _, err := tx.ExecContext(ctx, "DELETE FROM inbounds WHERE id=?", id); err != nil {
				return fmt.Errorf("delete inbound: %w", err)
			}
			if err := a.exitService().Reconcile(ctx, tx, source.id); err != nil {
				return err
			}
			if !source.local {
				return bumpInboundGeneration(ctx, tx, source.id, source.id)
			}
			return nil
		}
		target, err := lookupInboundServer(ctx, tx, targetID)
		if err != nil {
			return err
		}
		if err := checkInboundServer(target); err != nil {
			return err
		}
		if target.id != source.id && !target.local && target.protocol < db.InboundAccessProtocol {
			var restricted bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM user_inbounds WHERE inbound_id=?)", id).Scan(&restricted); err != nil {
				return fmt.Errorf("check inbound grants before move: %w", err)
			}
			if restricted {
				return invalid("server_id", "该节点有单独的用户授权，请先升级目标服务器的 boxpanel 并等待心跳，再移动节点。")
			}
		}
		previous := in
		if err := patchInbound(&in, input, target); err != nil {
			return err
		}
		if err := setRoute(input, &in); err != nil {
			return err
		}
		if err := exitservice.ValidateSelection(ctx, tx, target.id, target.id != source.id, previous.RoutePolicy, in.RoutePolicy); err != nil {
			return err
		}
		if err := validateInbound(in, target.local); err != nil {
			return err
		}
		reservations, err := a.inboundReservations(ctx, tx, sockets, target)
		if err != nil {
			return err
		}
		if err := reservations.check(in); err != nil {
			return err
		}
		if (!source.local || !target.local) && (in.ServerID != previous.ServerID || in.Tag != previous.Tag ||
			in.Port != previous.Port || in.Enabled != previous.Enabled || in.Remark != previous.Remark ||
			!bytes.Equal(in.RoutePolicy, previous.RoutePolicy) || in.keyID != previous.keyID || !bytes.Equal(in.Options, previous.Options)) {
			if err := bumpInboundGeneration(ctx, tx, source.id, target.id); err != nil {
				return err
			}
		}
		in, err = scanInbound(tx.QueryRowContext(ctx, `UPDATE inbounds SET server_id=?,tag=?,port=?,enabled=?,
			remark=?,options=?,updated_at=?,agent_key_id=?,agent_keys_ready=?,route_policy=nullif(?,'') WHERE id=? RETURNING `+inboundColumns,
			in.ServerID, in.Tag, in.Port, in.Enabled, in.Remark, string(in.Options), time.Now().Unix(), in.keyID, in.keysReady, string(in.RoutePolicy), id))
		if err != nil {
			return fmt.Errorf("update inbound: %w", err)
		}
		if target.id != source.id {
			if err := a.exitService().Reconcile(ctx, tx, source.id); err != nil {
				return err
			}
		}
		if err := a.exitService().Reconcile(ctx, tx, target.id); err != nil {
			return err
		}
		result, err = publicInbound(in)
		return err
	}) {
		return
	}
	if deleted {
		w.WriteHeader(204)
	} else {
		writeJSON(w, 200, result)
	}
}

func patchInbound(in *inboundRecord, input inboundInput, target inboundServer) error {
	oldOptions := in.Options
	moved := target.id != in.ServerID
	in.ServerID = target.id
	if !target.local {
		if err := rejectRemoteKeyOptions(input.Options); err != nil {
			return err
		}
	}
	if moved && in.Protocol == "vless_reality" {
		var options confgen.RealityOptions
		if json.Unmarshal(in.Options, &options) != nil {
			return fmt.Errorf("decode transferred Reality options")
		}
		options.PrivateKey, options.PublicKey, options.ShortIDs = "", "", nil
		if target.local {
			if err := generateLocalReality(&options); err != nil {
				return err
			}
		}
		var err error
		in.Options, err = json.Marshal(options)
		if err != nil {
			return fmt.Errorf("encode transferred Reality options: %w", err)
		}
	}
	if err := input.patch(in); err != nil {
		return err
	}
	rotate := moved
	if in.Protocol == "hysteria2" && (moved || !target.local && len(input.Options) != 0) {
		old, current := optionFields(oldOptions), optionFields(in.Options)
		rotate = rotate || !bytes.Equal(old["sni"], current["sni"])
		if rotate {
			delete(current, "fingerprint")
			delete(current, "certificate")
		} else if in.keysReady {
			current["fingerprint"], current["certificate"] = old["fingerprint"], old["certificate"]
		}
		var err error
		in.Options, err = json.Marshal(current)
		if err != nil {
			return fmt.Errorf("encode transferred Hysteria2 options: %w", err)
		}
	}
	if rotate {
		in.keyID, in.keysReady = "", false
		if !target.local {
			id, err := auth.RandomToken(16)
			if err != nil {
				return err
			}
			in.keyID = id
		}
	}
	return nil
}

func (a *api) inboundUpdate(w http.ResponseWriter, r *http.Request) {
	var input inboundInput
	if decodeResource(w, r, &input) {
		a.mutateInbound(w, r, false, input)
	}
}
func (a *api) inboundToggle(w http.ResponseWriter, r *http.Request) {
	enabled, ok := decodeToggle(w, r)
	if ok {
		a.mutateInbound(w, r, false, inboundInput{Enabled: enabled})
	}
}
func (a *api) inboundDelete(w http.ResponseWriter, r *http.Request) {
	if noBody(w, r) {
		a.mutateInbound(w, r, true, inboundInput{})
	}
}

type cdnResult struct {
	hosted  bool
	checked time.Time
}

const cdnCacheTTL = 10 * time.Minute

// warnCloudflareTargets flags existing Reality inbounds whose target is on
// Cloudflare (created before the check existed or since moved by DNS). Hosts
// are resolved concurrently, at most once per cache period, and a lookup that
// fails or times out simply leaves the inbound unflagged.
func (a *api) warnCloudflareTargets(ctx context.Context, inbounds []inboundRecord) {
	if a.opts.RealityLookup == nil {
		return
	}
	hosts := map[string][]int{}
	for i, in := range inbounds {
		if in.Protocol != "vless_reality" {
			continue
		}
		var options confgen.RealityOptions
		if json.Unmarshal(in.Options, &options) == nil && reality.ValidServer(options.HandshakeServer) {
			hosts[options.HandshakeServer] = append(hosts[options.HandshakeServer], i)
		}
	}
	now := time.Now()
	results := make(map[string]bool, len(hosts))
	var mu sync.Mutex
	var wg sync.WaitGroup
	lookup, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for host := range hosts {
		a.cdnMu.Lock()
		cached, ok := a.cdnCache[host]
		a.cdnMu.Unlock()
		if ok && now.Sub(cached.checked) < cdnCacheTTL {
			results[host] = cached.hosted
			continue
		}
		wg.Go(func() {
			hosted, err := reality.HostedOnCloudflare(lookup, a.opts.RealityLookup, host)
			if err != nil {
				return
			}
			a.cdnMu.Lock()
			if a.cdnCache == nil || len(a.cdnCache) > 1024 {
				a.cdnCache = map[string]cdnResult{}
			}
			a.cdnCache[host] = cdnResult{hosted: hosted, checked: now}
			a.cdnMu.Unlock()
			mu.Lock()
			results[host] = hosted
			mu.Unlock()
		})
	}
	wg.Wait()
	for host, indexes := range hosts {
		if results[host] {
			for _, i := range indexes {
				inbounds[i].Warning = reality.CloudflareHint
			}
		}
	}
}
