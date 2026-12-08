package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/revfanc/boxpanel/internal/agent"
	"github.com/revfanc/boxpanel/internal/confgen"
	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/exitlink"
	"github.com/revfanc/boxpanel/internal/reality"
	"github.com/revfanc/boxpanel/internal/sysinfo"
)

type inboundQuery interface {
	rowReader
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

type portReservations struct {
	inbounds      []inboundRecord
	reserved      map[int]bool
	sharedReality bool
	controlPort   int // Clash API is TCP; Hysteria2 UDP may share its number.
	sockets       map[sysinfo.Socket]bool
	exitPorts     []int
}

func (a *api) inboundReservations(ctx context.Context, q inboundQuery, sockets map[sysinfo.Socket]bool, server inboundServer) (portReservations, error) {
	p := portReservations{sharedReality: server.local || server.protocol >= agent.SharedRealityProtocol, reserved: map[int]bool{}, sockets: sockets}
	if server.local {
		p.reserved[a.opts.PanelPort] = true
		for _, key := range []db.SettingKey[int]{db.WebPort, db.ClashAPIPort} {
			value, err := db.GetSetting(ctx, q, key)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return p, err
			}
			if key == db.ClashAPIPort {
				p.controlPort = value
			} else {
				p.reserved[value] = true
			}
		}
	}
	rows, err := q.QueryContext(ctx, "SELECT "+inboundColumns+" FROM inbounds WHERE server_id=? ORDER BY id", server.id)
	if err != nil {
		return p, fmt.Errorf("read port reservations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		in, err := scanInbound(rows)
		if err != nil {
			return p, err
		}
		p.inbounds = append(p.inbounds, in)
	}
	if err := rows.Err(); err != nil {
		return p, fmt.Errorf("read port reservations: %w", err)
	}
	exits, err := q.QueryContext(ctx, "SELECT port FROM exit_links WHERE exit_id=? ORDER BY port", server.id)
	if err != nil {
		return p, fmt.Errorf("read exit port reservations: %w", err)
	}
	defer exits.Close()
	for exits.Next() {
		var port int
		if err := exits.Scan(&port); err != nil {
			return p, fmt.Errorf("scan exit port reservation: %w", err)
		}
		p.exitPorts = append(p.exitPorts, port)
	}
	if err := exits.Err(); err != nil {
		return p, fmt.Errorf("read exit port reservations: %w", err)
	}
	return p, nil
}
func hopping(in inboundRecord) confgen.PortHopping {
	var options confgen.Hysteria2Options
	if in.Protocol == "hysteria2" && in.Enabled {
		_ = json.Unmarshal(in.Options, &options)
	}
	return options.PortHopping
}
func containsPort(h confgen.PortHopping, port int) bool {
	return h.Enabled && port >= h.Start && port <= h.End
}
func (p portReservations) check(in inboundRecord) error {
	return p.checkPort(in, false)
}

func (p portReservations) checkPort(in inboundRecord, awaitingSNI bool) error {
	portErr := func() error {
		return conflict("port_in_use", "port", "请更换服务端口或跳跃范围，避开面板、控制接口、已有入站及其他程序占用的端口。")
	}
	internal := in.Protocol == "shadowsocks"
	if p.reserved[in.Port] || in.Protocol != "hysteria2" && in.Port == p.controlPort {
		return portErr()
	}
	proto := "tcp"
	if in.Protocol == "hysteria2" {
		proto = "udp"
	}
	owned := false
	oldUDPPort := 0
	h := hopping(in)
	for _, port := range p.exitPorts {
		if port == in.Port || containsPort(h, port) {
			return portErr()
		}
	}
	for _, old := range p.inbounds {
		if old.ID == in.ID {
			owned = owned || old.Enabled && old.Port == in.Port && old.Protocol == in.Protocol
			if old.Enabled && old.Protocol == "hysteria2" {
				oldUDPPort = old.Port
			}
			continue
		}
		if old.Tag == in.Tag {
			return conflict("tag_exists", "tag", "请换一个尚未使用的入站标识。")
		}
		if old.Port == in.Port {
			if in.Protocol != "vless_reality" || old.Protocol != "vless_reality" || (len(in.Options) == 0 && !awaitingSNI) {
				return portErr()
			}
			if !p.sharedReality {
				return conflict("shared_reality_upgrade_required", "server_id", "请先升级这台节点上的 boxpanel 并等待一次心跳，或为入站选择其他端口。")
			}
			var current, previous confgen.RealityOptions
			if json.Unmarshal(old.Options, &previous) != nil || !reality.ValidServerName(previous.ServerName) ||
				!awaitingSNI && (json.Unmarshal(in.Options, &current) != nil || !reality.ValidServerName(current.ServerName) || strings.EqualFold(current.ServerName, previous.ServerName)) {
				return conflict("shared_reality_sni_conflict", "options.server_name", "共享端口上的每个 Reality 入站都需要不同的 SNI 域名。请更换伪装目标或监听端口。")
			}
			owned = owned || old.Enabled
		}
		if internal && containsPort(hopping(old), in.Port) {
			return portErr()
		}
		if !in.Enabled || in.Protocol != "hysteria2" || !old.Enabled || old.Protocol != "hysteria2" {
			continue
		}
		other := hopping(old)
		if containsPort(h, old.Port) || containsPort(other, in.Port) || h.Enabled && other.Enabled && h.Start <= other.End && other.Start <= h.End {
			return portErr()
		}
	}
	if in.Enabled && !owned && p.sockets[sysinfo.Socket{Port: in.Port, Proto: proto}] {
		return portErr()
	}
	if internal && p.sockets[sysinfo.Socket{Port: in.Port, Proto: "udp"}] {
		return portErr()
	}
	if h.Enabled {
		for socket := range p.sockets {
			if socket.Proto == "udp" && socket.Port != in.Port && socket.Port != oldUDPPort && containsPort(h, socket.Port) {
				return portErr()
			}
		}
	}
	return nil
}

// Keep the original default tag for the first listener and assign a stable
// unused suffix to another inbound created on that same public port.
func (p portReservations) defaultTag(protocol string, port int) string {
	base := fmt.Sprintf("%s-%d", strings.ReplaceAll(protocol, "_", "-"), port)
	used := make(map[string]bool, len(p.inbounds))
	for _, in := range p.inbounds {
		used[in.Tag] = true
	}
	tag := base
	for n := 2; used[tag]; n++ {
		tag = fmt.Sprintf("%s-%d", base, n)
	}
	return tag
}

func (p portReservations) suggestExit() (int, error) {
	in := inboundRecord{Protocol: "shadowsocks", Enabled: true}
	for port := exitlink.PortFirst; port <= exitlink.PortLast; port++ {
		in.Port = port
		if p.check(in) == nil {
			return port, nil
		}
	}
	return 0, conflict("port_in_use", "port", "出口机没有可用的内部端口，请释放 20000–29999 范围内的端口或缩小端口跳跃范围后重试。")
}
func (p portReservations) suggest(protocol string, options json.RawMessage) (int, error) {
	preferred := 443
	if protocol == "hysteria2" {
		preferred = 8443
	}
	in := inboundRecord{Protocol: protocol, Enabled: true, Port: preferred, Options: options}
	if p.checkPort(in, protocol == "vless_reality" && len(options) == 0) == nil {
		return preferred, nil
	}
	// Only the preferred Reality port is shared automatically.
	in.Options = nil
	for port := 10000; port <= 60000; port++ {
		in.Port = port
		if p.check(in) == nil {
			return port, nil
		}
	}
	return 0, conflict("port_in_use", "port", "没有可推荐的端口，请释放 10000–60000 范围内的端口后重试。")
}
