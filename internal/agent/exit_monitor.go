package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/exitlink"
	"github.com/revfanc/boxpanel/internal/firewall"
	"github.com/revfanc/boxpanel/internal/singbox"
	"github.com/revfanc/boxpanel/internal/sysinfo"
	"github.com/revfanc/boxpanel/internal/traffic"
)

type ExitMonitor struct {
	SingboxBinary  string
	Writer, Reader *sql.DB
	Manager        interface {
		Apply(context.Context, singbox.Mutation) error
		ApplyExitProbe(context.Context, exitlink.Instance, singbox.Mutation) error
		CloseStaleExitConnections(context.Context, int, string, exitlink.Configuration) error
	}
	DetectIP        sysinfo.IPProbe
	ManageAddresses bool
	nextIPProbe     time.Time
	nextUDPPath     int
	nextRuleRefresh map[string]time.Time
	fetchRules      func(context.Context, string) (exitlink.DestinationRules, error)
	BootID          string
	Logger          *slog.Logger
	Maintenance     func(context.Context) (func(), bool)
	OnTransition    func(context.Context, *sql.Tx, int64, exitlink.Target, string, time.Time, time.Time, bool) error

	// Test seams for the loopback controller and kernel.
	probe    func(context.Context, int, string, exitlink.Revision) (bool, error)
	probeUDP func(context.Context, string, exitlink.Instance) (bool, error)
	counters func(context.Context) (firewall.ExitCounters, bool, error)
	now      func() time.Time
}

func (m ExitMonitor) Run(ctx context.Context) {
	ticker := time.NewTicker(exitlink.ProbeEvery)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		m.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *ExitMonitor) tick(ctx context.Context) {
	if m.Maintenance != nil {
		release, ok := m.Maintenance(ctx)
		if !ok {
			return
		}
		defer release()
	}
	if now := m.currentTime(); m.DetectIP != nil && !now.Before(m.nextIPProbe) {
		m.nextIPProbe = now.Add(5 * time.Minute)
		if err := m.samplePublicIP(ctx); err != nil && ctx.Err() == nil && m.Logger != nil {
			m.Logger.Warn("公网 IP 探测未完成，请检查服务器出站 HTTPS 和 DNS。系统将在五分钟后重试。")
		}
	}
	if m.ManageAddresses {
		if err := m.ReconcilePublicIPs(ctx); err != nil && ctx.Err() == nil && m.Logger != nil {
			m.Logger.Warn("公网 IP 变更尚未生效，请检查 sing-box 和防火墙。系统将在下一轮重试。")
		}
	}
	if err := m.sampleUsage(ctx); err != nil && ctx.Err() == nil && m.Logger != nil {
		m.Logger.Warn("出口流量采集未完成。请检查 nftables、内核计数器和数据目录权限。")
	}
	if err := m.checkLink(ctx); err != nil && ctx.Err() == nil && m.Logger != nil {
		m.Logger.Warn("未能应用出口探测结果。请检查入口服务器的同步和 sing-box 状态。")
	}
	if err := m.refreshExitRules(ctx); err != nil && ctx.Err() == nil && m.Logger != nil {
		m.Logger.Warn("部分出口规则更新失败，受影响的预设继续使用已有规则。请检查规则源连接和 sing-box 状态。", "error", err)
	}
}

func (m ExitMonitor) currentTime() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

func (m *ExitMonitor) checkLink(ctx context.Context) error {
	config, err := db.ReadLocalExit(ctx, m.Reader)
	if err != nil || len(config.Targets) == 0 {
		return err
	}
	port, err := db.GetSetting(ctx, m.Reader, db.ClashAPIPort)
	if err != nil {
		return err
	}
	secret, err := db.GetSetting(ctx, m.Reader, db.ClashAPISecret)
	if err != nil {
		return err
	}
	outbounds := config.Targets
	// Probe independent paths together so one timeout does not delay every path.
	results := make([]error, len(outbounds))
	// Rotate the bounded UDP batch. Slow UDP targets must not queue the next
	// TCP health round behind every other target on a busy entry.
	udpBatch := make(map[int]bool)
	for range outbounds {
		i := m.nextUDPPath % len(outbounds)
		m.nextUDPPath = (i + 1) % len(outbounds)
		if !outbounds[i].Unavailable && exitlink.SupportsUDP(outbounds[i].Kind) {
			udpBatch[i] = true
			if len(udpBatch) == 8 {
				break
			}
		}
	}
	var wg sync.WaitGroup
	for i, out := range outbounds {
		if out.Unavailable {
			continue
		}
		wg.Go(func() { results[i] = m.checkOutbound(ctx, port, secret, out, udpBatch[i]) })
	}
	wg.Wait()
	// Include late connections and retry any failed per-connection closes
	// even when this round does not change the committed routing decision.
	if m.Manager != nil {
		results = append(results, m.Manager.CloseStaleExitConnections(ctx, port, secret, config))
	}
	return errors.Join(results...)
}

func (m ExitMonitor) checkOutbound(ctx context.Context, port int, secret string, out exitlink.Instance, sampleUDP bool) error {
	revision := out.Revision
	readProbe := func(q db.SettingsDB) (exitlink.Probe, error) {
		return db.ReadProbe(ctx, q, out.Target)
	}
	before, err := readProbe(m.Reader)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	probe := m.probe
	if probe == nil {
		probe = probeExit
	}
	success, err := probe(ctx, port, secret, revision)
	if err != nil {
		return err
	}
	now := m.currentTime()
	result := before.WithResult(revision, now, success)
	if sampleUDP && (result.UDP.CheckedAt == 0 || now.Sub(time.Unix(result.UDP.CheckedAt, 0)) >= exitlink.UDPProbeEvery) {
		probeUDPFunc := m.probeUDP
		if probeUDPFunc == nil {
			probeUDPFunc = probeUDP
		}
		run, cancel := context.WithTimeout(ctx, 15*time.Second)
		ok, udpErr := probeUDPFunc(run, m.SingboxBinary, out)
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		now = m.currentTime()
		result.CheckedAt = now.Unix()
		if udpErr == nil {
			result.UDP = result.UDP.Observe(now, ok)
		} else if m.Logger != nil {
			m.Logger.Warn("出口 UDP 探测未完成，请检查入口的内核与 DNS。", "target", out.Target)
		}
	}
	if success && m.probe == nil && (result.IPCheckedAt == 0 || now.Unix()-result.IPCheckedAt >= 300) {
		result.IPCheckedAt = now.Unix()
		if ip, err := probeOutboundIP(ctx, m.SingboxBinary, out); err == nil {
			result.ExitIP = ip.String()
		}
	}

	update := func(result exitlink.Probe) singbox.Mutation {
		return func(ctx context.Context, tx *sql.Tx) error {
			local, err := db.LocalServerID(ctx, tx)
			if err != nil {
				return err
			}
			current, err := db.LocalExitConfig(ctx, tx, local)
			if err != nil {
				return err
			}
			active := current.Instance(out.Target)
			if active == nil || active.Unavailable || active.Revision != revision {
				return errObsoleteExitProbe
			}
			prior, err := readProbe(tx)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if prior.Revision() == revision && prior.CheckedAt >= result.CheckedAt {
				return errObsoleteExitProbe
			}
			err = db.SaveProbe(ctx, tx, result)
			if err != nil {
				return err
			}
			return db.RecordExitProbe(ctx, tx, local, result, func(ip string, incident int64, recovered bool) error {
				if m.OnTransition == nil {
					return nil
				}
				return m.OnTransition(ctx, tx, local, out.Target, ip, time.Unix(incident, 0), now, recovered)
			})
		}
	}
	tcpChanged := result.Available != nil && result.PolicyDown != !*result.Available
	udp := result.Capabilities(out.Kind, now).UDP
	udpChanged := udp == exitlink.Unavailable && !result.UDP.PolicyDown || udp == exitlink.Available && result.UDP.PolicyDown
	if tcpChanged || udpChanged {
		applied := result
		if tcpChanged {
			applied.PolicyDown = !*result.Available
		}
		if udpChanged {
			applied.UDP.PolicyDown = udp == exitlink.Unavailable
		}
		err = m.Manager.ApplyExitProbe(ctx, out, update(applied))
		if err != nil && !errors.Is(err, errObsoleteExitProbe) {
			// Report the observed outage even when the core rejects the route
			// change. Leave the previous policy effective and retry next tick.
			err = errors.Join(err, m.update(ctx, update(result)))
		}
	} else {
		err = m.update(ctx, update(result))
	}
	if errors.Is(err, errObsoleteExitProbe) {
		return nil
	}
	return err
}

var errObsoleteExitProbe = errors.New("exit probe superseded by a newer configuration or sample")

func probeExit(ctx context.Context, port int, secret string, revision exitlink.Revision) (bool, error) {
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	for _, target := range []string{"https://cp.cloudflare.com/generate_204", "https://www.gstatic.com/generate_204"} {
		u := url.URL{Scheme: "http", Host: "127.0.0.1:" + strconv.Itoa(port), Path: "/proxies/" + revision.ProbeTag() + "/delay"}
		u.RawQuery = url.Values{"url": {target}, "timeout": {"4000"}}.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return false, fmt.Errorf("create local exit probe: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+secret)
		resp, err := client.Do(req)
		if err != nil {
			return false, fmt.Errorf("request local exit probe: %w", err)
		}
		var result struct {
			Delay int `json:"delay"`
		}
		decoded := json.NewDecoder(io.LimitReader(resp.Body, 2048)).Decode(&result)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK && decoded == nil && result.Delay > 0 {
			return true, nil
		}
		if resp.StatusCode != http.StatusServiceUnavailable && resp.StatusCode != http.StatusGatewayTimeout {
			return false, fmt.Errorf("invalid local exit probe response: HTTP %d", resp.StatusCode)
		}
	}
	return false, nil
}

func (m ExitMonitor) sampleUsage(ctx context.Context) error {
	ever, err := db.GetSetting(ctx, m.Reader, db.ExitEver)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || !ever {
		return err
	}
	fetch := m.counters
	if fetch == nil {
		fetch = func(ctx context.Context) (firewall.ExitCounters, bool, error) {
			return firewall.ReadExitCounters(ctx, nil)
		}
	}
	sampleCtx, stop := context.WithTimeout(ctx, 2*time.Second)
	observed, found, err := fetch(sampleCtx)
	stop()
	if err != nil || !found {
		return err
	}
	raw := observed.Total
	if !raw.Valid() {
		return fmt.Errorf("read exit accounting: negative counter")
	}
	return m.update(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := storeForwardSamples(ctx, tx, m.BootID, observed.Links); err != nil {
			return err
		}
		checkpoint, err := db.GetSetting(ctx, tx, db.ExitUsage)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if checkpoint.BootID == m.BootID && checkpoint.Raw == raw && err == nil {
			return nil
		}
		delta, total := forwardDelta(checkpoint, m.BootID, raw)
		if err := db.SetSetting(ctx, tx, db.ExitUsage, db.ExitCheckpoint{BootID: m.BootID, Raw: raw, Total: total}); err != nil {
			return err
		}
		if delta.Up != 0 || delta.Down != 0 {
			local, err := db.LocalServerID(ctx, tx)
			if err != nil {
				return err
			}
			if err := db.RecordForwardedHour(ctx, tx, m.currentTime(), local, delta.Up, delta.Down); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE servers SET exit_traffic_up=?,exit_traffic_down=? WHERE is_local=1", total.Up, total.Down); err != nil {
			return fmt.Errorf("record local exit counters: %w", err)
		}
		return nil
	})
}

func (m ExitMonitor) update(ctx context.Context, update singbox.Mutation) error {
	tx, err := m.Writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin exit monitor transaction: %w", err)
	}
	defer tx.Rollback()
	if err := update(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit exit monitor transaction: %w", err)
	}
	return nil
}

func forwardDelta(checkpoint db.ExitCheckpoint, boot string, raw exitlink.Totals) (exitlink.Totals, exitlink.Totals) {
	delta := raw
	if checkpoint.BootID == boot {
		if raw.Up >= checkpoint.Raw.Up {
			delta.Up -= checkpoint.Raw.Up
		}
		if raw.Down >= checkpoint.Raw.Down {
			delta.Down -= checkpoint.Raw.Down
		}
	}
	total := exitlink.Totals{Up: traffic.AddBytes(checkpoint.Total.Up, delta.Up), Down: traffic.AddBytes(checkpoint.Total.Down, delta.Down)}
	return delta, total
}

func storeForwardSamples(ctx context.Context, tx *sql.Tx, boot string, samples map[int64]exitlink.Totals) error {
	for id, raw := range samples {
		var old db.ExitCheckpoint
		err := tx.QueryRowContext(ctx, "SELECT boot,raw_up,raw_down,up,down FROM forward_samples WHERE link_id=?", id).Scan(&old.BootID, &old.Raw.Up, &old.Raw.Down, &old.Total.Up, &old.Total.Down)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read forwarding checkpoint: %w", err)
		}
		if err == nil && old.BootID == boot && old.Raw == raw {
			continue
		}
		_, total := forwardDelta(old, boot, raw)
		if _, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO forward_samples(link_id,boot,raw_up,raw_down,up,down) VALUES(?,?,?,?,?,?)", id, boot, raw.Up, raw.Down, total.Up, total.Down); err != nil {
			return fmt.Errorf("checkpoint forwarded link traffic: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE exit_links SET forwarded_up=?,forwarded_down=? WHERE id=? AND exit_id=(SELECT id FROM servers WHERE is_local)", total.Up, total.Down, id); err != nil {
			return fmt.Errorf("record local link traffic: %w", err)
		}
	}
	return nil
}
