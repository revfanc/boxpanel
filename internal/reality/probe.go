package reality

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// CandidateDomains is immutable. These are candidates, never presumed healthy:
// every recommendation requires a fresh verified TLS handshake from the server.
// Multi-tenant CDN front doors (Cloudflare, CloudFront) are excluded: Reality
// relays unauthenticated traffic to its target, so such a target turns the
// server into a free relay for other tenants.
const CandidateDomains = "www.microsoft.com,www.apple.com,www.bing.com"
const ProbeTimeout = 3 * time.Second
const ProbeHint = "请检查服务器网络和目标证书，确认支持 TLS 1.3 与 HTTP/2 后重试或更换目标。"

type Target struct {
	IP        string `json:"ip,omitempty"`
	Locality  string `json:"locality,omitempty"`
	Server    string `json:"server"`
	TLS13     bool   `json:"tls13"`
	H2        bool   `json:"h2"`
	LatencyMS int64  `json:"latency_ms"`
	OK        bool   `json:"ok"`
	Hint      string `json:"hint,omitempty"`
}

type Probe func(context.Context, string, int) Target

// ProbeOptions isolates DNS and the TLS exchange so tests need no network.
// Handshake must verify the certificate chain and ServerName before returning.
type ProbeOptions struct {
	SourceIPs []netip.Addr
	Lookup    func(context.Context, string) ([]netip.Addr, error)
	Handshake func(context.Context, string, string) (tls.ConnectionState, error)
	Now       func() time.Time
}

func NewProbe(opts ProbeOptions) Probe {
	if opts.Lookup == nil {
		opts.Lookup = func(ctx context.Context, name string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", name)
		}
	}
	if opts.Handshake == nil {
		opts.Handshake = func(ctx context.Context, address, server string) (tls.ConnectionState, error) {
			dialer := tls.Dialer{Config: &tls.Config{ServerName: server, MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1"}}}
			conn, err := dialer.DialContext(ctx, "tcp", address)
			if err != nil {
				return tls.ConnectionState{}, fmt.Errorf("probe TLS: %w", err)
			}
			defer conn.Close()
			return conn.(*tls.Conn).ConnectionState(), nil
		}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return func(ctx context.Context, server string, port int) Target {
		result := Target{Server: server, Hint: ProbeHint}
		if !ValidServer(server) || port < 1 || port > 65535 {
			return result
		}
		ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
		defer cancel()
		ips, err := opts.Lookup(ctx, server)
		if err != nil || len(ips) == 0 {
			return result
		}
		// Reject the entire answer if it contains internal addresses. Dial the
		// validated IP directly, preserving SNI, to prevent DNS rebinding.
		for _, ip := range ips {
			if !PublicIP(ip) || slices.Contains(opts.SourceIPs, ip.Unmap()) {
				return result
			}
			if Cloudflare(ip) {
				result.Hint = CloudflareHint
				return result
			}
		}
		ips = slices.Clone(ips)
		sort.SliceStable(ips, func(i, j int) bool { return samePrefix(opts.SourceIPs, ips[i]) && !samePrefix(opts.SourceIPs, ips[j]) })
		for _, ip := range ips {
			start := opts.Now()
			state, err := opts.Handshake(ctx, net.JoinHostPort(ip.String(), strconv.Itoa(port)), server)
			if err != nil || ctx.Err() != nil {
				continue
			}
			result.LatencyMS = max(0, opts.Now().Sub(start).Milliseconds())
			result.TLS13 = state.Version == tls.VersionTLS13
			result.H2 = state.NegotiatedProtocol == "h2"
			result.OK = result.TLS13 && result.H2 && len(state.VerifiedChains) > 0
			if result.OK {
				result.Hint = ""
				result.IP = ip.Unmap().String()
				if samePrefix(opts.SourceIPs, ip) {
					result.Locality = "prefix"
				}
				return result
			}
		}
		return result
	}
}

func recommend(ctx context.Context, probe Probe, facility, known []string) []Target {
	ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	var names []string
	for _, group := range [][]string{facility, known, strings.Split(CandidateDomains, ",")} {
		for _, name := range group {
			// Exclude shared front doors even when supplied by a package repository.
			if name == "www.amazon.com" || name == "www.cloudflare.com" || name == "cloudfront.net" || strings.HasSuffix(name, ".cloudfront.net") {
				continue
			}
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	results := make([]Target, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string) { defer wg.Done(); results[i] = probe(ctx, name, 443) }(i, name)
	}
	wg.Wait()
	good := []Target{}
	for _, result := range results {
		if result.OK && result.TLS13 && result.H2 {
			if result.Locality == "" && slices.Contains(facility, result.Server) {
				result.Locality = "facility"
			}
			good = append(good, result)
		}
	}
	sort.SliceStable(good, func(i, j int) bool {
		nearI, nearJ := good[i].Locality != "", good[j].Locality != ""
		if nearI != nearJ {
			return nearI
		}
		return good[i].LatencyMS < good[j].LatencyMS
	})
	return good
}

func PublicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsValid() && ip.Zone() == "" && ip.IsGlobalUnicast() && !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() &&
		!netip.MustParsePrefix("100.64.0.0/10").Contains(ip) && !netip.MustParsePrefix("198.18.0.0/15").Contains(ip)
}

// ValidServer accepts an ASCII DNS name or a public IP, never URLs/host:port.
func ValidServer(server string) bool {
	if ip, err := netip.ParseAddr(server); err == nil {
		return PublicIP(ip)
	}
	if len(server) == 0 || len(server) > 253 || !strings.Contains(server, ".") {
		return false
	}
	for _, label := range strings.Split(server, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// ValidServerName accepts the DNS names that can be sent as TLS SNI.
func ValidServerName(name string) bool {
	_, err := netip.ParseAddr(name)
	return err != nil && ValidServer(name)
}
