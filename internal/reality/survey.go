package reality

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
)

const MaxFacilityNames = 12

// Includes facility names, recent local inbounds, package mirrors and built-ins.
const MaxSurveyTargets = MaxFacilityNames + 12 + 8 + 3

// A single explicit target uses Server and Port. Recommendations use named
// facility candidates supplied by the operator, known SNIs and built-in names.
type Survey struct {
	Server        string   `json:"server,omitempty"`
	Port          int      `json:"port,omitempty"`
	Facility      []string `json:"facility,omitempty"`
	AllCandidates bool     `json:"all_candidates,omitempty"`
}

func (s Survey) Valid() bool {
	if s.Server != "" {
		return ValidServer(s.Server) && s.Port >= 1 && s.Port <= 65535 && len(s.Facility) == 0 && !s.AllCandidates
	}
	if s.Port != 0 || len(s.Facility) > MaxFacilityNames {
		return false
	}
	for _, name := range s.Facility {
		if !ValidServerName(name) {
			return false
		}
	}
	return true
}

func samePrefix(sources []netip.Addr, peer netip.Addr) bool {
	peer = peer.Unmap()
	bits := 64
	if peer.Is4() {
		bits = 24
	}
	prefix := netip.PrefixFrom(peer, bits)
	for _, ip := range sources {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

func sourceIPs(publicIP string) []netip.Addr {
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(publicIP); err == nil && PublicIP(ip) {
		ips = append(ips, ip.Unmap())
	}
	addrs, _ := net.InterfaceAddrs()
	for _, addr := range addrs {
		p, err := netip.ParsePrefix(addr.String())
		if err == nil && PublicIP(p.Addr()) && !slices.Contains(ips, p.Addr().Unmap()) {
			ips = append(ips, p.Addr().Unmap())
		}
	}
	return ips
}

// Run on the selected VPS. Both master and node databases use is_local for
// the machine's own inbounds (including the node's applied mirror).
func (s Survey) Run(ctx context.Context, db *sql.DB, probe Probe) ([]Target, error) {
	if !s.Valid() {
		return nil, fmt.Errorf("invalid Reality target selection")
	}
	if probe == nil {
		var ip string
		if err := db.QueryRowContext(ctx, "SELECT coalesce(nullif(public_ip,''),public_host) FROM servers WHERE is_local=1").Scan(&ip); err != nil {
			return nil, fmt.Errorf("read local public IP: %w", err)
		}
		probe = NewProbe(ProbeOptions{SourceIPs: sourceIPs(ip)})
	}
	if s.Server != "" {
		return []Target{probe(ctx, s.Server, s.Port)}, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT lower(json_extract(i.options,'$.server_name')) AS name
		FROM inbounds i JOIN servers s ON s.id=i.server_id
		WHERE s.is_local=1 AND i.protocol='vless_reality' AND json_type(i.options,'$.server_name')='text'
		GROUP BY name ORDER BY max(i.updated_at) DESC,name LIMIT 12`)
	if err != nil {
		return nil, fmt.Errorf("read local Reality candidates: %w", err)
	}
	var known []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read Reality candidate: %w", err)
		}
		if ValidServerName(name) {
			known = append(known, name)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list Reality candidates: %w", err)
	}
	facility := make([]string, len(s.Facility))
	for i, name := range s.Facility {
		facility[i] = strings.ToLower(name)
	}
	known = append(known, mirrorNames(os.DirFS("/etc"))...)
	targets := recommend(ctx, probe, facility, known)
	if !s.AllCandidates {
		targets = targets[:min(3, len(targets))]
	}
	return targets, nil
}
