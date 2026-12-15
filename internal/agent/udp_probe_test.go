package agent

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net"
	"net/netip"
	"os/exec"
	"testing"
	"time"

	"github.com/revfanc/boxpanel/internal/confgen"
	"github.com/revfanc/boxpanel/internal/exitlink"
)

// Respond only to a STUN binding request and echo its transaction ID. All
// sockets in this test are on loopback, including the two proxy servers.
func localSTUN(t *testing.T, valid bool) string {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	go func() {
		request := make([]byte, 512)
		for {
			n, peer, err := conn.ReadFromUDP(request)
			if err != nil {
				return
			}
			if n < 20 || binary.BigEndian.Uint16(request) != 1 || binary.BigEndian.Uint32(request[4:]) != 0x2112a442 {
				continue
			}
			reply := make([]byte, 32)
			copy(reply, request[:20])
			binary.BigEndian.PutUint16(reply, 0x101)
			binary.BigEndian.PutUint16(reply[2:], 12)
			if !valid {
				reply[8] ^= 1
			}
			binary.BigEndian.PutUint16(reply[20:], 1)
			binary.BigEndian.PutUint16(reply[22:], 8)
			reply[25] = 1
			binary.BigEndian.PutUint16(reply[26:], uint16(peer.Port))
			copy(reply[28:], peer.IP.To4())
			conn.WriteToUDP(reply, peer)
		}
	}()
	return conn.LocalAddr().String()
}

func TestUDPProbeThroughLocalExits(t *testing.T) {
	bin, err := exec.LookPath("sing-box")
	if err != nil {
		t.Skip("make tools installs the pinned kernel")
	}
	good, bad := localSTUN(t, true), localSTUN(t, false)
	for _, kind := range []string{"server", "socks5"} {
		t.Run(kind, func(t *testing.T) {
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr, port := ln.Addr().String(), ln.Addr().(*net.TCPAddr).Port
			ln.Close()
			out := exitlink.Instance{Kind: kind, Revision: exitlink.Revision{Target: "s:2", Version: 1}}
			in := map[string]any{"listen": "127.0.0.1", "listen_port": port}
			if kind == "socks5" {
				out.Target = "p:2"
				out.External = &exitlink.ProxyEndpoint{Type: kind, Host: "proxy.example", Port: port, Username: "fixture", Password: "fixture-password"}
				in["type"], in["users"] = "socks", []any{map[string]string{"username": out.External.Username, "password": out.External.Password}}
			} else {
				out.Password, err = exitlink.NewPassword()
				if err != nil {
					t.Fatal(err)
				}
				out.Address, out.Port = "127.0.0.1", port
				in["type"], in["method"], in["password"] = "shadowsocks", "2022-blake3-aes-256-gcm", out.Password
			}
			server, err := json.Marshal(map[string]any{"inbounds": []any{in}, "outbounds": []any{map[string]string{"type": "direct"}}})
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), bin, "-c", "stdin", "run")
			cmd.Stdin = bytes.NewReader(server)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
			for deadline := time.Now().Add(3 * time.Second); ; {
				c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
				if err == nil {
					c.Close()
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("test proxy did not start")
				}
				time.Sleep(20 * time.Millisecond)
			}
			raw, err := confgen.ProbeConfig(out)
			if err != nil {
				t.Fatal(err)
			}
			// The public proxy validator deliberately excludes loopback.
			raw = bytes.ReplaceAll(raw, []byte("proxy.example"), []byte("127.0.0.1"))
			check := func(raw []byte, endpoint string, want bool) {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
				defer cancel()
				ok, err := stunThrough(ctx, bin, raw, []string{endpoint})
				if err != nil || ok != want {
					t.Fatalf("binding through %s: got %t, want %t, err %v", kind, ok, want, err)
				}
			}
			check(raw, good, true)
			check(raw, bad, false)
			if kind == "socks5" {
				check(bytes.ReplaceAll(raw, []byte("fixture-password"), []byte("wrong-password")), good, false)
			}
		})
	}
}

func TestIPv4STUNTargets(t *testing.T) {
	lookup := func(_ context.Context, network, host string) ([]netip.Addr, error) {
		if network != "ip4" {
			t.Fatalf("unexpected address family %s", network)
		}
		switch host {
		case "bad.test":
			return nil, net.ErrClosed
		case "private.test":
			return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("::1"), netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("::ffff:1.1.1.1"), netip.MustParseAddr("8.8.8.8")}, nil
	}
	got := ipv4STUNTargets(t.Context(), []string{"bad.test:1", "private.test:53", "one.test:3478", "two.test:19302"}, lookup)
	if len(got) != 2 || got[0] != "1.1.1.1:3478" || got[1] != "1.1.1.1:19302" {
		t.Fatalf("unexpected probe destinations: %v", got)
	}
}
