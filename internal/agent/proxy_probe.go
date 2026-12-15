package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/revfanc/boxpanel/internal/confgen"
	"github.com/revfanc/boxpanel/internal/exitlink"
	"github.com/revfanc/boxpanel/internal/singbox"
)

var ErrProxyTest = errors.New("external proxy test failed")

// Only fixed HTTPS echo services are queried. Do not propagate transport
// errors: they can include the proxy URL and its credentials.
func TestProxy(ctx context.Context, p exitlink.ProxyEndpoint) (netip.Addr, error) {
	return probeProxy(ctx, p, &http.Transport{DialContext: dialPublicProxy}, []string{"https://api.ipify.org", "https://icanhazip.com"})
}

func probeProxy(ctx context.Context, p exitlink.ProxyEndpoint, tr *http.Transport, targets []string) (netip.Addr, error) {
	if err := p.Validate(); err != nil {
		return netip.Addr{}, ErrProxyTest
	}
	u := url.URL{Scheme: p.Type, Host: net.JoinHostPort(p.Host, strconv.Itoa(p.Port))}
	if p.Username != "" {
		u.User = url.UserPassword(p.Username, p.Password)
	}
	tr.Proxy = http.ProxyURL(&u)
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, target := range targets {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return netip.Addr{}, ErrProxyTest
		}
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 65))
		resp.Body.Close()
		ip, parseErr := netip.ParseAddr(strings.TrimSpace(string(body)))
		if err == nil && parseErr == nil && len(body) <= 64 && resp.StatusCode == http.StatusOK && ValidPublicIP(ip) {
			return ip.Unmap(), nil
		}
	}
	return netip.Addr{}, ErrProxyTest
}

// Dial the checked address directly so a second DNS lookup cannot redirect
// the connection (and its proxy credentials) to a local service.
func dialPublicProxy(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, ErrProxyTest
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, ErrProxyTest
	}
	d := net.Dialer{Timeout: 3 * time.Second}
	for _, ip := range ips {
		if !ValidPublicIP(ip) {
			continue
		}
		conn, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
	}
	return nil, ErrProxyTest
}

// Read the public IP from the entry using the target's live dial parameters.
func probeOutboundIP(ctx context.Context, binary string, target exitlink.Instance) (netip.Addr, error) {
	if target.External != nil {
		return TestProxy(ctx, *target.External)
	}
	raw, err := confgen.ProbeConfig(target)
	if err != nil {
		return netip.Addr{}, ErrProxyTest
	}
	binary, err = probeBinary(binary)
	if err != nil {
		return netip.Addr{}, ErrProxyTest
	}

	for _, url := range []string{"https://api.ipify.org", "https://icanhazip.com"} {
		run, cancel := context.WithTimeout(ctx, 5*time.Second)
		cmd := exec.CommandContext(run, binary, "-c", "stdin", "tools", "fetch", "-o", "test", url)
		cmd.Stdin = bytes.NewReader(raw)
		pipe, err := cmd.StdoutPipe()
		if err == nil {
			err = cmd.Start()
		}
		if err != nil {
			cancel()
			return netip.Addr{}, ErrProxyTest
		}
		data, readErr := io.ReadAll(io.LimitReader(pipe, 65))
		pipe.Close()
		err = cmd.Wait()
		cancel()
		ip, parseErr := netip.ParseAddr(strings.TrimSpace(string(data)))
		if err == nil && readErr == nil && len(data) <= 64 && parseErr == nil && ValidPublicIP(ip) {
			return ip.Unmap(), nil
		}
	}
	return netip.Addr{}, ErrProxyTest
}

func probeBinary(binary string) (string, error) {
	if binary == "" {
		binary = singbox.DefaultBinary
		if _, err := os.Stat(binary); errors.Is(err, os.ErrNotExist) {
			return exec.LookPath("sing-box")
		}
	}
	return binary, nil
}

var stunTargets = []string{"stun.cloudflare.com:3478", "stun.l.google.com:19302"}

// Probe through the explicit outbound, independently of the live fallback
// policy. The pinned tool validates the STUN binding transaction and mapped
// address. Secrets travel only on stdin; child diagnostics are not returned.
func probeUDP(ctx context.Context, binary string, out exitlink.Instance) (bool, error) {
	if p := out.External; p != nil {
		addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", p.Host)
		if err != nil {
			return false, err
		}
		ip := netip.Addr{}
		for _, a := range addrs {
			if ValidPublicIP(a) {
				ip = a.Unmap()
				break
			}
		}
		if !ip.IsValid() {
			return false, ErrProxyTest
		}
		pinned := *p
		pinned.Host = ip.String()
		out.External = &pinned
	}
	raw, err := confgen.ProbeConfig(out)
	if err != nil {
		return false, err
	}
	targets := stunTargets
	if out.External != nil && out.External.UDPIPv4 {
		targets = ipv4STUNTargets(ctx, stunTargets, net.DefaultResolver.LookupNetIP)
		if len(targets) == 0 {
			return false, ErrProxyTest
		}
	}
	return stunThrough(ctx, binary, raw, targets)
}

// Pin each STUN destination to one public IPv4 address. Keep the existing
// per-provider attempt budget and leave time for both binding requests.
func ipv4STUNTargets(ctx context.Context, targets []string, lookup func(context.Context, string, string) ([]netip.Addr, error)) []string {
	var result []string
	for _, target := range targets {
		host, port, err := net.SplitHostPort(target)
		if err != nil {
			continue
		}
		run, cancel := context.WithTimeout(ctx, time.Second)
		ips, err := lookup(run, "ip4", host)
		cancel()
		if err != nil {
			continue
		}
		for _, ip := range ips {
			if ip = ip.Unmap(); ip.Is4() && ValidPublicIP(ip) {
				result = append(result, net.JoinHostPort(ip.String(), port))
				break
			}
		}
	}
	return result
}

func stunThrough(ctx context.Context, binary string, raw []byte, targets []string) (bool, error) {
	binary, err := probeBinary(binary)
	if err != nil {
		return false, err
	}
	for _, target := range targets {
		run, cancel := context.WithTimeout(ctx, 6*time.Second)
		cmd := exec.CommandContext(run, binary, "-c", "stdin", "tools", "stun", "-o", "test", "-s", target)
		cmd.Stdin = bytes.NewReader(raw)
		var progress bytes.Buffer
		cmd.Stderr = &progress
		err = cmd.Run()
		cancel()
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		// The binding can succeed before optional NAT characterization times out.
		_, line, found := strings.Cut(progress.String(), "\rExternal Address: ")
		address, _, _ := strings.Cut(line, " ")
		_, parseErr := netip.ParseAddrPort(address)
		if err == nil || found && parseErr == nil {
			return true, nil
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) || !bytes.Contains(progress.Bytes(), []byte("==== STUN TEST ====")) {
			return false, err
		}
	}
	return false, nil
}

// ProxyTest is an on-demand observation from the controller; it never changes
// the entry's independently sampled policy or revision.
type ProxyTest struct {
	exitlink.Capabilities
	IP string `json:"ip,omitempty"`
}

func TestProxyNetworks(ctx context.Context, binary string, p exitlink.ProxyEndpoint) (ProxyTest, error) {
	var result ProxyTest
	result.Capabilities = exitlink.Probe{}.Capabilities(p.Type, time.Now())
	out := exitlink.Instance{Revision: exitlink.Revision{Target: exitlink.ProxyTarget(1), Version: 1}, Kind: p.Type, External: &p}
	if err := out.Validate(); err != nil {
		return result, ErrProxyTest
	}
	type observation struct {
		ok  bool
		err error
	}
	var udp chan observation
	if exitlink.SupportsUDP(p.Type) {
		udp = make(chan observation, 1)
		go func() {
			run, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			ok, err := probeUDP(run, binary, out)
			udp <- observation{ok, err}
		}()
	}
	ip, err := TestProxy(ctx, p)
	if err == nil {
		result.TCP = exitlink.Available
		result.IP = ip.String()
	} else {
		result.TCP = exitlink.Unavailable
	}
	if udp != nil {
		r := <-udp
		if r.ok && r.err == nil {
			result.UDP = exitlink.Available
		}
		// A single missed round is inconclusive.
	}
	if err != nil && result.UDP != exitlink.Available {
		return result, ErrProxyTest
	}
	return result, nil
}
