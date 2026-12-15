// Package agent implements node registration and authenticated state synchronization.
package agent

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/revfanc/boxpanel/internal/auth"
	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/exitlink"
	"github.com/revfanc/boxpanel/internal/singbox"
)

const (
	Prefix                    = "/api/agent/v1"
	HeaderServer              = "X-Boxpanel-Server"
	HeaderTimestamp           = "X-Boxpanel-Timestamp"
	HeaderNonce               = "X-Boxpanel-Nonce"
	HeaderSignature           = "X-Boxpanel-Signature"
	HeartbeatInterval         = 30 * time.Second
	SyncInterval              = 20 * time.Second
	OfflineAfter              = 90 * time.Second
	nonceLifetime             = 5 * time.Minute
	maxClockSkew              = 120
	TrafficPath               = Prefix + "/traffic"
	MaxTrafficBody            = 1 << 20
	MaxHeartbeatBody          = 4 << 20
	MaxTrafficUsers           = 10_000
	ExitTargetProtocol        = exitlink.ExitTargetProtocol
	UDPProbeProtocol          = exitlink.UDPProbeProtocol
	RealityProbeProtocol      = 10
	SharedRealityProtocol     = 11
	RealityCandidatesProtocol = 12
	CoreUpgradeProtocol       = 13
	InboundAccessProtocol     = db.InboundAccessProtocol
	UDPIPv4Protocol           = 15
	ProtocolVersion           = UDPIPv4Protocol
	MinNodeProtocol           = 2
	MinMasterProtocol         = 2
	InterfaceSamplesPath      = Prefix + "/interface-samples"
	MaxInterfaceSamplesBody   = 256 << 10
	MaxInterfaceSamples       = 1000
	MaxInterfaceNames         = 32
)

type Registration struct {
	Token     string `json:"token"`
	PublicKey string `json:"public_key"`
	Hostname  string `json:"hostname"`
	PublicIP  string `json:"public_ip"`
	Version   string `json:"version"`
	Protocol  int    `json:"protocol,omitempty"`
}

type Identity struct {
	ServerID int64 `json:"server_id"`
}

type Heartbeat struct {
	CoreUpgrade       *singbox.CoreUpgrade `json:"core_upgrade,omitempty"`
	PublicIP          string               `json:"public_ip,omitempty"`
	Metrics           *Metrics             `json:"metrics,omitempty"`
	Version           string               `json:"version"`
	Protocol          int                  `json:"protocol,omitempty"`
	Interfaces        []string             `json:"interfaces,omitzero"`
	SingboxActive     bool                 `json:"singbox_active"`
	Uptime            int64                `json:"uptime"`
	AppliedGeneration *int64               `json:"applied_generation,omitempty"`
	SyncError         string               `json:"sync_error,omitempty"`
	RestartResult     *RestartResult       `json:"restart_result,omitempty"`
	Exit              *ExitReport          `json:"exit,omitempty"`
}

var encoding = base64.RawURLEncoding.Strict()

func decodeBytes(value string, size int) []byte {
	if len(value) != encoding.EncodedLen(size) {
		return nil
	}
	b, err := encoding.DecodeString(value)
	if err != nil || len(b) != size {
		return nil
	}
	return b
}

func message(method, path, timestamp, nonce string, body []byte) []byte {
	return fmt.Appendf(nil, "%s\n%s\n%s\n%s\n%x", method, path, timestamp, nonce, sha256.Sum256(body))
}

func sign(r *http.Request, id int64, key ed25519.PrivateKey, now time.Time, body []byte) error {
	nonce, err := auth.RandomToken(16)
	if err != nil {
		return fmt.Errorf("generate request nonce: %w", err)
	}
	timestamp := strconv.FormatInt(now.Unix(), 10)
	r.Header.Set(HeaderServer, strconv.FormatInt(id, 10))
	r.Header.Set(HeaderTimestamp, timestamp)
	r.Header.Set(HeaderNonce, nonce)
	r.Header.Set(HeaderSignature, encoding.EncodeToString(ed25519.Sign(key, message(r.Method, r.URL.EscapedPath(), timestamp, nonce, body))))
	return nil
}

// Desired contains credentials and is only sent over the authenticated node channel.
type Desired struct {
	Generation int64                   `json:"generation"`
	Inbounds   []DesiredInbound        `json:"inbounds"`
	Users      []DesiredUser           `json:"users"`
	Route      DesiredRoute            `json:"route"`
	RestartID  string                  `json:"restart_id,omitempty"`
	Exit       *exitlink.Configuration `json:"exit,omitempty"`
}

type DesiredInbound struct {
	ID       int64           `json:"id"`
	KeyID    string          `json:"key_id"`
	Tag      string          `json:"tag"`
	Protocol string          `json:"protocol"`
	Port     int             `json:"port"`
	Enabled  bool            `json:"enabled"`
	Remark   string          `json:"remark"`
	Options  json.RawMessage `json:"options"`
}

type DesiredUser struct {
	InboundIDs []int64 `json:"inbound_ids,omitempty"` // omitted for server-wide access
	ID         int64   `json:"id"`
	Name       string  `json:"name"`
	UUID       string  `json:"uuid"`
	Password   string  `json:"password"`
}

type DesiredRoute struct {
	BlockBittorrent bool `json:"block_bittorrent"`
}

type InboundKeys struct {
	InboundID  int64  `json:"inbound_id"`
	KeyID      string `json:"key_id"`
	PublicKey  string `json:"reality_public_key,omitempty"`
	ShortID    string `json:"short_id,omitempty"`
	CertSHA256 string `json:"hy2_cert_sha256,omitempty"`
	CertPEM    string `json:"hy2_cert_pem,omitempty"`
}

type HeartbeatReply struct {
	CoreUpgradeAck    string               `json:"core_upgrade_ack,omitempty"`
	CoreUpgrade       *singbox.CoreUpgrade `json:"core_upgrade,omitempty"`
	RealityRequest    *RealityRequest      `json:"reality_request,omitempty"`
	ReportPublicIP    bool                 `json:"report_public_ip,omitempty"`
	DesiredGeneration int64                `json:"desired_generation"`
	Protocol          int                  `json:"protocol"`
	Version           string               `json:"version"`
	Interface         string               `json:"interface"`
	// AutoUpgrade asks the node to follow Version when it is a newer release.
	// Older nodes ignore the field, so the protocol version is unchanged.
	AutoUpgrade         bool        `json:"auto_upgrade,omitempty"`
	ReadOnly            bool        `json:"read_only,omitempty"`
	MasterURLs          []string    `json:"master_urls,omitempty"`
	MasterURLsKey       string      `json:"master_urls_key,omitempty"`
	MasterURLsSignature string      `json:"master_urls_signature,omitempty"`
	LogRequest          *LogRequest `json:"log_request,omitempty"`
	RestartPending      bool        `json:"restart_pending,omitempty"`
}

var releaseTag = regexp.MustCompile(`^v([0-9]+)\.([0-9]+)\.([0-9]+)(?:-rc\.([0-9]+))?$`)

// ReleaseTag reports whether version is a published release or release candidate.
func ReleaseTag(version string) bool { return releaseTag.MatchString(version) }

// NewerRelease reports whether target is a release newer than current. Either
// side being a development build never qualifies, so nothing is downgraded.
func NewerRelease(target, current string) bool {
	a, b := releaseTag.FindStringSubmatch(target), releaseTag.FindStringSubmatch(current)
	if a == nil || b == nil {
		return false
	}
	for i := 1; i <= 3; i++ {
		x, _ := strconv.ParseUint(a[i], 10, 64)
		y, _ := strconv.ParseUint(b[i], 10, 64)
		if x != y {
			return x > y
		}
	}
	// A final release sorts after its candidates.
	switch {
	case a[4] == b[4]:
		return false
	case a[4] == "":
		return true
	case b[4] == "":
		return false
	}
	x, _ := strconv.ParseUint(a[4], 10, 64)
	y, _ := strconv.ParseUint(b[4], 10, 64)
	return x > y
}

type RouteUsage struct {
	Bucket    int64  `json:"bucket"`
	InboundID int64  `json:"inbound_id"`
	Tag       string `json:"tag"`
	Target    string `json:"target"`
	Up        int64  `json:"up"`
	Down      int64  `json:"down"`
}
type InterfaceSamples struct {
	Routes  []RouteUsage      `json:"routes,omitempty"`
	Samples []InterfaceSample `json:"samples"`
}

type InterfaceSample struct {
	SampledAt int64  `json:"sampled_at"`
	Interface string `json:"interface"`
	RX        int64  `json:"rx"`
	TX        int64  `json:"tx"`
}

type TrafficReport struct {
	Counters []TrafficCounter `json:"counters"`
}

type TrafficCounter struct {
	UserID int64 `json:"user_id"`
	Epoch  int64 `json:"epoch"`
	Up     int64 `json:"up"`
	Down   int64 `json:"down"`
}

const (
	SyncCheckFailed    = "check_failed"
	SyncPortInUse      = "port_in_use"
	SyncRestart        = "restart_failed"
	SyncFirewall       = "firewall_failed"
	SyncTimeout        = "apply_timeout"
	SyncRollback       = "rollback_failed"
	SyncApply          = "apply_failed"
	SyncKeys           = "key_publication_failed"
	SyncMasterOutdated = "master_outdated"
)

func ValidSyncError(code string) bool {
	switch code {
	case "", SyncCheckFailed, SyncPortInUse, SyncRestart, SyncFirewall, SyncTimeout, SyncRollback, SyncApply, SyncKeys, SyncMasterOutdated:
		return true
	default:
		return false
	}
}
