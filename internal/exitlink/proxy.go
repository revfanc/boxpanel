package exitlink

import (
	"errors"
	"strings"
	"unicode"

	"github.com/revfanc/boxpanel/internal/reality"
)

// ProxyEndpoint is private to the entry server. Panel responses use a separate view.
type ProxyEndpoint struct {
	Type     string `json:"type"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username,omitempty"`
	UDPIPv4  bool   `json:"udp_ipv4,omitempty"`
	Password string `json:"password,omitempty"`
}

func (p ProxyEndpoint) Validate() error {
	if p.Type != "socks5" && p.Type != "http" && p.Type != "https" {
		return errors.New("invalid proxy protocol")
	}
	if p.UDPIPv4 && p.Type != "socks5" {
		return errors.New("UDP IPv4 compatibility requires SOCKS5")
	}
	if !reality.ValidServer(p.Host) || p.Port < 1 || p.Port > 65535 {
		return errors.New("invalid proxy endpoint")
	}
	if len(p.Username) > 255 || len(p.Password) > 255 || strings.IndexFunc(p.Username+p.Password, unicode.IsControl) >= 0 ||
		(p.Username == "") != (p.Password == "") || p.Type != "socks5" && strings.Contains(p.Username, ":") {
		return errors.New("invalid proxy credentials")
	}
	return nil
}
