package agent

import (
	"container/list"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/revfanc/boxpanel/internal/auth"
	"github.com/revfanc/boxpanel/internal/exitlink"
	"github.com/revfanc/boxpanel/internal/exitservice"
	"github.com/revfanc/boxpanel/internal/singbox"
	"github.com/revfanc/boxpanel/internal/sysinfo"
)

var ErrUnauthorized = errors.New("agent authentication failed")
var ErrAgentUpgradeRequired = errors.New("节点版本过旧，请在主控的服务器页复制升级命令")

// reconcileTimeout outlives one apply (12s) plus its rollback budget (12s), so
// the applier decides when to give up instead of an arbitrary caller deadline.
const reconcileTimeout = 30 * time.Second

const (
	reconcileMinRetry = 5 * time.Second
	reconcileMaxRetry = time.Minute
)

type JoinToken struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	ExpiresAt int64  `json:"expires_at"`
	ServerID  *int64 `json:"server_id,omitempty"`
}

type nonceKey struct {
	id    int64
	value string
}

type nonceEntry struct {
	key     nonceKey
	expires time.Time
}

type Master struct {
	Maintenance func(context.Context) (func(), bool)
	// OnStopped records a quota stop for a user with no local configuration
	// to apply. It shares the transaction and deduplication with local stops.
	OnStopped          func(context.Context, *sql.Tx, int64, string, time.Time) error
	OnAvailability     func(ctx context.Context, tx *sql.Tx, id int64, address string, lastSeen, now time.Time, recovered bool) error
	OnCoreSample       func(ctx context.Context, tx *sql.Tx, id int64, address string, now time.Time, running bool) error
	ExitApplier        exitservice.Applier
	OnExitAvailability func(ctx context.Context, tx *sql.Tx, id int64, target exitlink.Target, address string, incident, now time.Time, recovered bool) error
	Logger             *slog.Logger
	writer, reader     *sql.DB
	now                func() time.Time
	mu                 sync.Mutex
	joinWindow         time.Time
	joins              map[string][]time.Time
	nonces             map[nonceKey]struct{}
	nonceOrder         list.List
	realityMu          sync.Mutex
	realityRequests    map[int64]pendingReality
	logMu              sync.Mutex
	logs               map[int64]*logStream
	reconcile          chan struct{}
}

func NewMaster(writer, reader *sql.DB, now func() time.Time) *Master {
	if reader == nil {
		reader = writer
	}
	if now == nil {
		now = time.Now
	}
	return &Master{realityRequests: make(map[int64]pendingReality), writer: writer, reader: reader, now: now, Logger: slog.Default(), joins: make(map[string][]time.Time),
		nonces: make(map[nonceKey]struct{}), logs: make(map[int64]*logStream), reconcile: make(chan struct{}, 1)}
}

func (m *Master) AllowJoin(peer string) (bool, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	cutoff := now.Add(-time.Minute)
	if !now.Before(m.joinWindow) {
		for ip, attempts := range m.joins {
			if !attempts[len(attempts)-1].After(cutoff) {
				delete(m.joins, ip)
			}
		}
		m.joinWindow = now.Add(time.Minute)
	}
	attempts, known := m.joins[peer]
	if !known && len(m.joins) >= 4096 {
		return false, retrySeconds(m.joinWindow.Sub(now))
	}
	first := 0
	for first < len(attempts) && !attempts[first].After(cutoff) {
		first++
	}
	attempts = attempts[:copy(attempts, attempts[first:])]
	if len(attempts) >= 10 {
		return false, retrySeconds(attempts[0].Add(time.Minute).Sub(now))
	}
	m.joins[peer] = append(attempts, now)
	return true, 0
}

func retrySeconds(delay time.Duration) int {
	return max(1, int((delay+time.Second-1)/time.Second))
}

func (m *Master) IssueToken(ctx context.Context, name string) (JoinToken, string, error) {
	row := JoinToken{Name: name, ExpiresAt: m.now().Add(time.Hour).Unix()}
	token, err := auth.RandomToken(32)
	if err != nil {
		return row, "", fmt.Errorf("generate join token: %w", err)
	}
	hash := sha256.Sum256([]byte(token))
	tx, err := m.writer.BeginTx(ctx, nil)
	if err != nil {
		return row, "", fmt.Errorf("begin token issuance: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM agent_join_tokens WHERE expires_at<=?", m.now().Unix()); err != nil {
		return row, "", fmt.Errorf("prune expired join tokens: %w", err)
	}
	if err := tx.QueryRowContext(ctx, "INSERT INTO agent_join_tokens (token_hash,name,expires_at) VALUES (?,?,?) RETURNING id",
		hash[:], name, row.ExpiresAt).Scan(&row.ID); err != nil {
		return row, "", fmt.Errorf("store join token digest: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return row, "", fmt.Errorf("commit token issuance: %w", err)
	}
	return row, token, nil
}

func (m *Master) Tokens(ctx context.Context) ([]JoinToken, error) {
	rows, err := m.reader.QueryContext(ctx, "SELECT id,name,expires_at FROM agent_join_tokens WHERE expires_at>? AND server_id IS NULL ORDER BY id DESC", m.now().Unix())
	if err != nil {
		return nil, fmt.Errorf("list join tokens: %w", err)
	}
	defer rows.Close()
	tokens := []JoinToken{}
	for rows.Next() {
		var token JoinToken
		if err := rows.Scan(&token.ID, &token.Name, &token.ExpiresAt); err != nil {
			return nil, fmt.Errorf("read join token metadata: %w", err)
		}
		tokens = append(tokens, token)
	}
	return tokens, rows.Err()
}

func (m *Master) Token(ctx context.Context, id int64) (JoinToken, error) {
	var token JoinToken
	if err := m.reader.QueryRowContext(ctx, `SELECT id,name,expires_at,server_id FROM agent_join_tokens
		WHERE id=? AND expires_at>? AND (server_id IS NULL OR EXISTS
			(SELECT 1 FROM servers WHERE id=server_id AND status<>'removed'))`, id, m.now().Unix()).
		Scan(&token.ID, &token.Name, &token.ExpiresAt, &token.ServerID); err != nil {
		return token, fmt.Errorf("read join token status: %w", err)
	}
	return token, nil
}

func (m *Master) Revoke(ctx context.Context, id int64) error {
	if _, err := m.writer.ExecContext(ctx, "DELETE FROM agent_join_tokens WHERE id=? AND server_id IS NULL", id); err != nil {
		return fmt.Errorf("revoke join token: %w", err)
	}
	return nil
}

func ValidMetadata(value string, maxBytes int) bool {
	return strings.TrimSpace(value) != "" && len(value) <= maxBytes && !strings.ContainsFunc(value, unicode.IsControl)
}

var ErrRegistration = errors.New("invalid agent registration metadata")
var ErrPublicIP = errors.New("节点需要公网 IP；位于 NAT 后请用 --public-ip 指定")

func ValidPublicIP(ip netip.Addr) bool { return exitlink.ValidPublicIP(ip) }

func (m *Master) Register(ctx context.Context, in Registration, peer string) (Identity, error) {
	if decodeBytes(in.Token, 32) == nil || decodeBytes(in.PublicKey, ed25519.PublicKeySize) == nil {
		return Identity{}, ErrUnauthorized
	}
	hash := sha256.Sum256([]byte(in.Token))
	tx, err := m.writer.BeginTx(ctx, nil)
	if err != nil {
		return Identity{}, fmt.Errorf("begin agent registration: %w", err)
	}
	defer tx.Rollback()
	now := m.now().Unix()
	var tokenID int64
	var name string
	err = tx.QueryRowContext(ctx, `SELECT id,name FROM agent_join_tokens WHERE token_hash=? AND expires_at>? AND server_id IS NULL`,
		hash[:], now).Scan(&tokenID, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return Identity{}, ErrUnauthorized
	}
	if err != nil {
		return Identity{}, fmt.Errorf("find usable join token: %w", err)
	}
	if !ValidMetadata(in.Hostname, 255) || !ValidMetadata(in.Version, 128) || in.Protocol < 0 {
		return Identity{}, ErrRegistration
	}
	address := in.PublicIP
	if address == "" {
		address = peer
	}
	ip, err := netip.ParseAddr(address)
	if err != nil || !ValidPublicIP(ip) {
		return Identity{}, ErrPublicIP
	}
	var result Identity
	if err := tx.QueryRowContext(ctx, `INSERT INTO servers (name, public_host, exit_address, version, agent_public_key, created_at, updated_at, protocol)
		SELECT ?,?,?,?,?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM servers WHERE agent_public_key=?)
		RETURNING id`, name, ip.Unmap().String(), ip.Unmap().String(), in.Version, in.PublicKey, now, now, max(1, in.Protocol), in.PublicKey).Scan(&result.ServerID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Identity{}, ErrUnauthorized
		}
		return Identity{}, fmt.Errorf("create registered server: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE agent_join_tokens SET server_id=? WHERE id=?", result.ServerID, tokenID); err != nil {
		return Identity{}, fmt.Errorf("consume join token: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Identity{}, fmt.Errorf("commit agent registration: %w", err)
	}
	return result, nil
}

type authenticated struct {
	id        int64
	publicKey string
}

func requireNodeProtocol(ctx context.Context, q *sql.Tx, identity authenticated) error {
	var protocol int
	err := q.QueryRowContext(ctx, "SELECT protocol FROM servers WHERE "+agentIdentity, identity.id, identity.publicKey).Scan(&protocol)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrUnauthorized
	}
	if err != nil {
		return fmt.Errorf("read registered node protocol: %w", err)
	}
	if protocol < MinNodeProtocol {
		return ErrAgentUpgradeRequired
	}
	return nil
}

func (m *Master) Authenticate(ctx context.Context, method, path string, header http.Header, body []byte) (authenticated, error) {
	for _, key := range []string{HeaderServer, HeaderTimestamp, HeaderNonce, HeaderSignature} {
		if len(header.Values(key)) != 1 {
			return authenticated{}, ErrUnauthorized
		}
	}
	id, idErr := strconv.ParseInt(header.Get(HeaderServer), 10, 64)
	timestamp := header.Get(HeaderTimestamp)
	sent, timeErr := strconv.ParseInt(timestamp, 10, 64)
	nonce := header.Get(HeaderNonce)
	signature := decodeBytes(header.Get(HeaderSignature), ed25519.SignatureSize)
	now := m.now()
	if idErr != nil || id <= 0 || timeErr != nil || sent < now.Unix()-maxClockSkew || sent > now.Unix()+maxClockSkew ||
		decodeBytes(nonce, 16) == nil || signature == nil {
		return authenticated{}, ErrUnauthorized
	}
	var identity authenticated
	var removed bool
	err := m.reader.QueryRowContext(ctx, `SELECT id,coalesce(agent_public_key,exit_cleanup_key),status='removed'
		FROM servers WHERE id=? AND is_local=0 AND (agent_public_key IS NOT NULL OR exit_cleanup_key IS NOT NULL)`, id).
		Scan(&identity.id, &identity.publicKey, &removed)
	if errors.Is(err, sql.ErrNoRows) {
		return authenticated{}, ErrUnauthorized
	}
	if err != nil {
		return authenticated{}, fmt.Errorf("read agent public key: %w", err)
	}
	key := decodeBytes(identity.publicKey, ed25519.PublicKeySize)
	if key == nil || !ed25519.Verify(key, message(method, path, timestamp, nonce, body), signature) {
		return authenticated{}, ErrUnauthorized
	}
	if !m.acceptNonce(nonceKey{id, nonce}, sent) {
		return authenticated{}, ErrUnauthorized
	}
	if removed {
		return authenticated{}, ErrExitRemoved
	}
	return identity, nil
}

func (m *Master) acceptNonce(key nonceKey, sent int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if sent < now.Unix()-maxClockSkew || sent > now.Unix()+maxClockSkew {
		return false
	}
	for entry := m.nonceOrder.Front(); entry != nil; entry = m.nonceOrder.Front() {
		item := entry.Value.(nonceEntry)
		if now.Before(item.expires) {
			break
		}
		delete(m.nonces, item.key)
		m.nonceOrder.Remove(entry)
	}
	// Keep the full replay window even at capacity. Only authenticated
	// requests can occupy slots, and replay attempts never extend a slot.
	if _, exists := m.nonces[key]; exists || len(m.nonces) >= 65536 {
		return false
	}
	m.nonces[key] = struct{}{}
	m.nonceOrder.PushBack(nonceEntry{key, now.Add(nonceLifetime)})
	return true
}

func ValidInterfaces(names []string) bool {
	if len(names) > MaxInterfaceNames {
		return false
	}
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if !sysinfo.ValidNetworkInterface(name) || seen[name] {
			return false
		}
		seen[name] = true
	}
	return true
}

// ReadHeartbeat authenticates probes and gives frozen nodes their last
// committed generation without advancing expiry or recording contact.
func (m *Master) ReadHeartbeat(ctx context.Context, identity authenticated) (HeartbeatReply, error) {
	reply := HeartbeatReply{Protocol: ProtocolVersion}
	err := m.reader.QueryRowContext(ctx, `SELECT desired_generation,coalesce(json_extract(alert_preferences,'$.interface'),''),
		(SELECT version FROM servers WHERE is_local=1) FROM servers WHERE `+agentIdentity, identity.id, identity.publicKey).
		Scan(&reply.DesiredGeneration, &reply.Interface, &reply.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return reply, ErrUnauthorized
	}
	if err != nil {
		return reply, fmt.Errorf("read agent heartbeat: %w", err)
	}
	return reply, nil
}

func (m *Master) RecordHeartbeat(ctx context.Context, identity authenticated, in Heartbeat) (HeartbeatReply, error) {
	reply := HeartbeatReply{Protocol: ProtocolVersion, ReportPublicIP: true}
	tx, err := m.writer.BeginTx(ctx, nil)
	if err != nil {
		return reply, fmt.Errorf("begin agent heartbeat: %w", err)
	}
	defer tx.Rollback()
	now := m.now()
	var status, address string
	var lastSeen sql.NullInt64
	var lastCoreActive sql.NullBool
	err = tx.QueryRowContext(ctx, `SELECT status,public_host,last_seen_at,singbox_active,coalesce(json_extract(alert_preferences,'$.interface'),''),
		(SELECT version FROM servers WHERE is_local=1),auto_upgrade FROM servers WHERE `+agentIdentity, identity.id, identity.publicKey).
		Scan(&status, &address, &lastSeen, &lastCoreActive, &reply.Interface, &reply.Version, &reply.AutoUpgrade)
	if errors.Is(err, sql.ErrNoRows) {
		return reply, ErrUnauthorized
	}
	if err != nil {
		return reply, fmt.Errorf("read agent heartbeat preferences: %w", err)
	}
	if in.PublicIP != "" {
		ip, err := netip.ParseAddr(in.PublicIP)
		if err != nil || !ValidPublicIP(ip) {
			return reply, ErrPublicIP
		}
		address := ip.Unmap().String()
		if _, err := tx.ExecContext(ctx, "UPDATE servers SET public_ip=? WHERE id=? AND public_ip<>?", address, identity.id, address); err != nil {
			return reply, fmt.Errorf("record node public IP: %w", err)
		}
	}
	reply.DesiredGeneration, err = m.refreshDesired(ctx, tx, identity, now.Unix())
	if err != nil {
		return reply, err
	}
	if m.OnAvailability != nil && lastSeen.Valid && (status == "offline" || status == "online" && lastSeen.Int64 < now.Add(-OfflineAfter).Unix()) {
		seen := time.Unix(lastSeen.Int64, 0)
		if status == "online" {
			if err := m.OnAvailability(ctx, tx, identity.id, address, seen, now, false); err != nil {
				return reply, err
			}
		}
		if err := m.OnAvailability(ctx, tx, identity.id, address, seen, now, true); err != nil {
			return reply, err
		}
	}
	if m.OnCoreSample != nil && (!in.SingboxActive || (lastCoreActive.Valid && !lastCoreActive.Bool)) {
		if err := m.OnCoreSample(ctx, tx, identity.id, address, now, in.SingboxActive); err != nil {
			return reply, err
		}
	}
	var names *string
	if in.Interfaces != nil {
		encoded, err := json.Marshal(in.Interfaces)
		if err != nil {
			return reply, fmt.Errorf("encode node interface names: %w", err)
		}
		names = new(string(encoded))
	}
	var monitoring *string
	if in.Metrics != nil {
		encoded, err := json.Marshal(in.Metrics.monitoring(in.SingboxActive))
		if err != nil {
			return reply, fmt.Errorf("encode node monitoring: %w", err)
		}
		monitoring = new(string(encoded))
	}
	err = tx.QueryRowContext(ctx, `UPDATE servers SET status='online',last_seen_at=?,updated_at=?,version=?,singbox_active=?,uptime=?,
		desired_generation=desired_generation+CASE WHEN (protocol<? AND ? AND exit_used=1) OR ((protocol>=?)<>? AND EXISTS (SELECT 1 FROM user_inbounds a JOIN inbounds i ON i.id=a.inbound_id WHERE i.server_id=servers.id)) THEN 1 ELSE 0 END,
		protocol=?,interfaces=coalesce(?,interfaces),monitoring=?,applied_generation=coalesce(?,applied_generation),sync_error=CASE WHEN ? IS NULL THEN sync_error ELSE ? END
		WHERE id=? RETURNING desired_generation`, now.Unix(), now.Unix(), in.Version, in.SingboxActive, in.Uptime,
		ExitTargetProtocol, in.Protocol >= ExitTargetProtocol, InboundAccessProtocol, in.Protocol >= InboundAccessProtocol, max(1, in.Protocol), names, monitoring,
		in.AppliedGeneration, in.AppliedGeneration, in.SyncError, identity.id).Scan(&reply.DesiredGeneration)
	if err != nil {
		return reply, fmt.Errorf("record agent heartbeat: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE master_migration_nodes SET arrived=1 WHERE server_id=? AND arrived=0", identity.id); err != nil {
		return reply, fmt.Errorf("record node arrival after migration: %w", err)
	}
	if err := recordRestartResult(ctx, tx, identity.id, in.RestartResult); err != nil {
		return reply, err
	}
	if in.Protocol >= CoreUpgradeProtocol {
		if in.CoreUpgrade != nil {
			if err := singbox.RecordCoreReport(ctx, tx, identity.id, *in.CoreUpgrade); err != nil {
				return reply, err
			}
		}
		job, err := singbox.CurrentCoreUpgrade(ctx, tx, identity.id)
		if err != nil {
			return reply, err
		}
		if report := in.CoreUpgrade; report != nil && !report.Active() {
			reply.CoreUpgradeAck = report.ID
		}
		if job != nil && job.State == "queued" {
			reply.CoreUpgrade = job
		}
	}
	if in.Protocol >= ExitTargetProtocol {
		if err := m.recordExitReport(ctx, tx, identity.id, in.Exit, now); err != nil {
			return reply, err
		}
	}
	if monitoring != nil && in.Protocol >= MinNodeProtocol {
		if err := tx.QueryRowContext(ctx, "SELECT restart_status='pending' FROM servers WHERE id=?", identity.id).Scan(&reply.RestartPending); err != nil {
			return reply, fmt.Errorf("read node restart state: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return reply, fmt.Errorf("commit agent heartbeat: %w", err)
	}
	// A heartbeat may change protocol eligibility or leave a pending config
	// change behind, but it must never apply one: the node gives up after 10s
	// while an apply needs up to 12s plus recovery, so applying here cancelled
	// the work every time and turned the heartbeat into a 500.
	m.signalReconcile()
	if in.Protocol >= RealityProbeProtocol {
		reply.RealityRequest = m.realityRequest(identity.id)
	}
	if monitoring != nil && in.Protocol >= MinNodeProtocol {
		reply.LogRequest = m.logRequest(identity.id)
	}
	return reply, nil
}

func (m *Master) Remove(ctx context.Context, id int64, applier exitservice.Applier) error {
	_, err := exitservice.Change(ctx, m.writer, func(ctx context.Context, tx *sql.Tx) error { return m.RemoveServer(ctx, tx, id) }, applier)
	if err == nil {
		m.ForgetRemovedLogs(id)
	}
	return err
}

func (m *Master) RemoveServer(ctx context.Context, q *sql.Tx, id int64) error {
	result, err := q.ExecContext(ctx, `UPDATE servers SET status='removed',
		exit_cleanup_key=CASE WHEN exit_used=1 THEN agent_public_key ELSE NULL END,
		agent_public_key=NULL,updated_at=? WHERE id=? AND is_local=0 AND status<>'removed'`, m.now().Unix(), id)
	if err != nil {
		return fmt.Errorf("remove server identity: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check server removal: %w", err)
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return exitservice.RemoveServer(ctx, q, id)
}

func (m *Master) ForgetRemovedLogs(id int64) {
	m.logMu.Lock()
	delete(m.logs, id)
	m.logMu.Unlock()
}

func (m *Master) MarkOffline(ctx context.Context) error {
	now := m.now()
	tx, err := m.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin agent offline check: %w", err)
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `UPDATE servers SET status='offline',updated_at=?
		WHERE is_local=0 AND status='online' AND last_seen_at<? RETURNING id,public_host,last_seen_at`, now.Unix(), now.Add(-OfflineAfter).Unix())
	if err != nil {
		return fmt.Errorf("mark inactive agents offline: %w", err)
	}
	defer rows.Close()
	type incident struct {
		id, seen int64
		address  string
	}
	var offline []incident
	for rows.Next() {
		var item incident
		if err := rows.Scan(&item.id, &item.address, &item.seen); err != nil {
			return fmt.Errorf("read offline agent: %w", err)
		}
		offline = append(offline, item)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read offline agents: %w", err)
	}
	if m.OnAvailability != nil {
		for _, item := range offline {
			if err := m.OnAvailability(ctx, tx, item.id, item.address, time.Unix(item.seen, 0), now, false); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit offline agents: %w", err)
	}
	return nil
}

// signalReconcile asks the background reconciler to apply pending exit-state
// changes. It never blocks the caller: heartbeats keep their latency budget and
// bursts of reports collapse into one pending signal.
func (m *Master) signalReconcile() {
	select {
	case m.reconcile <- struct{}{}:
	default:
	}
}

func (m *Master) reconcilePending(ctx context.Context) error {
	var pending bool
	if err := m.reader.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM exit_instance_state v JOIN exit_links l ON l.id=v.id WHERE v.reason<>l.unavailable)").Scan(&pending); err != nil || !pending {
		return err
	}
	// An apply spends up to Singbox.ApplyTimeout and then the same budget
	// recovering, so the caller has to outlive both instead of being cancelled
	// part-way through with a half-applied core.
	ctx, cancel := context.WithTimeout(ctx, reconcileTimeout)
	defer cancel()
	if m.Maintenance != nil {
		release, ok := m.Maintenance(ctx)
		if !ok {
			return errors.New("出口状态等待迁移写锁")
		}
		defer release()
	}
	_, err := exitservice.Change(ctx, m.writer, exitservice.ReconcileState, m.ExitApplier)
	return err
}

// runReconcile applies pending exit-state changes off the request path. Failures
// back off instead of retrying on every heartbeat, which is what kept a broken
// apply alive for minutes.
func (m *Master) runReconcile(ctx context.Context, logger *slog.Logger) {
	retry := reconcileMinRetry
	for ctx.Err() == nil {
		// Check on startup as well: a signal may predate a service restart.
		if err := m.reconcilePending(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			logger.Warn("出口状态自动生效失败，将在后台重试", "error", err, "retry_in", retry)
			timer := time.NewTimer(retry)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			// Heartbeats arriving during the wait asked for the retry we are
			// already about to run; drop their signal so the backoff holds.
			select {
			case <-m.reconcile:
			default:
			}
			retry = min(2*retry, reconcileMaxRetry)
			continue
		}
		retry = reconcileMinRetry
		select {
		case <-ctx.Done():
			return
		case <-m.reconcile:
		}
	}
}

func (m *Master) Run(ctx context.Context, logger *slog.Logger) {
	reconciled := make(chan struct{})
	go func() { defer close(reconciled); m.runReconcile(ctx, logger) }()
	tick := time.NewTicker(HeartbeatInterval)
	defer tick.Stop()
	for ctx.Err() == nil {
		m.logMu.Lock()
		m.pruneLogs(m.now())
		m.logMu.Unlock()
		release, allowed := func() {}, true
		if m.Maintenance != nil {
			release, allowed = m.Maintenance(ctx)
		}
		if allowed {
			err := m.MarkOffline(ctx)
			release()
			if err != nil && ctx.Err() == nil {
				logger.Warn("无法更新节点离线状态，请检查主控数据库权限。")
			}
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
	<-reconciled
}
