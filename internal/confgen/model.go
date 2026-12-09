// Package confgen builds sing-box server JSON without I/O or service changes.
package confgen

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/revfanc/boxpanel/internal/exitlink"
)

// Snapshot contains only the database fields needed for server generation.
// The caller must obtain it from one consistent transaction. It contains secrets.
type Snapshot struct {
	InboundGrants   map[int64][]int64 // user ID to sorted inbound IDs; absent for whole-server users
	ServerID        int64             // selects inbounds for this server; zero matches unassigned inbounds
	Inbounds        []Inbound
	Users           []User
	BlockBittorrent bool
	Exit            exitlink.Configuration
	Probes          map[exitlink.Target]exitlink.Probe
	PresetRules     map[string]exitlink.DestinationRules
}

type Inbound struct {
	ServerID int64
	ID       int64
	Tag      string
	Protocol string
	Port     int
	Enabled  bool
	Options  json.RawMessage
}

type User struct {
	ID           int64
	Name         string
	UUID         string
	Password     string
	Enabled      bool
	TrafficLimit int64
	TrafficUp    int64
	TrafficDown  int64
	ExpireAt     int64
}

func (s Snapshot) allowsInbound(userID, inboundID int64) bool {
	ids, limited := s.InboundGrants[userID]
	if !limited {
		return true
	}
	_, ok := slices.BinarySearch(ids, inboundID)
	return ok
}

// Options supplies stable runtime inputs. Build never invents paths, secrets,
// ports or a clock, and never reads certificates. File checks belong to apply.
type Options struct {
	ExitHealthDir    string         // runtime rule sets used by metered entry routes
	RealityPorts     map[string]int // private loopback ports for shared Reality listeners, keyed by inbound tag
	RouteMeters      map[MeterKey]int64
	UserRoutingMarks bool // Linux production only; fixed per-user socket marks
	Now              time.Time
	Hysteria2TLS     map[int64]CertificateFiles // keyed by inbound ID
	ClashAPIPort     int                        // binds only to 127.0.0.1
	ClashAPISecret   string
}

type CertificateFiles struct {
	CertificatePath string
	KeyPath         string
}

type RealityOptions struct {
	ServerName      string   `json:"server_name"`
	HandshakeServer string   `json:"handshake_server"`
	HandshakePort   int      `json:"handshake_port"`
	PrivateKey      string   `json:"private_key"`
	PublicKey       string   `json:"public_key"`
	ShortIDs        []string `json:"short_ids"`
	Fingerprint     string   `json:"fingerprint"` // client metadata, never emitted here
}

// Hysteria2Masquerade answers unauthenticated HTTP/3 requests when Salamander
// obfuscation is off. It is a fixed public site, not an option, so nodes that
// predate it keep decoding stored options.
const Hysteria2Masquerade = "https://www.bing.com/"

type Hysteria2Options struct {
	SNI          string      `json:"sni"`
	CertMode     string      `json:"cert_mode"`
	ObfsPassword string      `json:"obfs_password"`
	UpMbps       int         `json:"up_mbps"`
	DownMbps     int         `json:"down_mbps"`
	PortHopping  PortHopping `json:"port_hopping"` // applied by T2.3, not a sing-box inbound field
}

type PortHopping struct {
	Enabled bool `json:"enabled"`
	Start   int  `json:"start"`
	End     int  `json:"end"`
}
