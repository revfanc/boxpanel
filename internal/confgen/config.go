package confgen

import "github.com/revfanc/boxpanel/internal/exitlink"

// These intentionally small output types track only the supported 1.14 fields.
// They prevent stored panel options from leaking into sing-box's schema.
type config struct {
	Log          logConfig          `json:"log"`
	DNS          dnsConfig          `json:"dns"`
	Inbounds     []inboundConfig    `json:"inbounds"`
	Outbounds    []outboundConfig   `json:"outbounds"`
	Route        routeConfig        `json:"route"`
	Experimental experimentalConfig `json:"experimental"`
}

type logConfig struct {
	Level     string `json:"level"`
	Timestamp bool   `json:"timestamp"`
}

type dnsConfig struct {
	Servers []dnsServer `json:"servers"`
	Final   string      `json:"final"`
}

type dnsServer struct {
	Type string `json:"type"`
	Tag  string `json:"tag"`
}

type inboundConfig struct {
	Network               string       `json:"network,omitempty"`
	Type                  string       `json:"type"`
	Tag                   string       `json:"tag"`
	Listen                string       `json:"listen"`
	ListenPort            int          `json:"listen_port"`
	Users                 []serverUser `json:"users,omitzero"`
	UpMbps                int          `json:"up_mbps,omitempty"`
	DownMbps              int          `json:"down_mbps,omitempty"`
	IgnoreClientBandwidth bool         `json:"ignore_client_bandwidth,omitempty"`
	Obfs                  *obfsConfig  `json:"obfs,omitempty"`
	TLS                   *tlsConfig   `json:"tls,omitempty"`
	Masquerade            *masquerade  `json:"masquerade,omitempty"`
	Method                string       `json:"method,omitempty"`
	Password              string       `json:"password,omitempty"`
}

// masquerade is the sing-box 1.11+ object form (type proxy: url, rewrite_host).
type masquerade struct {
	Type        string `json:"type"`
	URL         string `json:"url"`
	RewriteHost bool   `json:"rewrite_host"`
}

type serverUser struct {
	Name     string `json:"name"`
	UUID     string `json:"uuid,omitempty"`
	Flow     string `json:"flow,omitempty"`
	Password string `json:"password,omitempty"`
}

type obfsConfig struct {
	Type     string `json:"type"`
	Password string `json:"password"`
}

type tlsConfig struct {
	Enabled         bool           `json:"enabled"`
	ServerName      string         `json:"server_name,omitempty"`
	ALPN            []string       `json:"alpn,omitempty"`
	CertificatePath string         `json:"certificate_path,omitempty"`
	KeyPath         string         `json:"key_path,omitempty"`
	Reality         *realityConfig `json:"reality,omitempty"`
}

type realityConfig struct {
	Enabled    bool            `json:"enabled"`
	Handshake  handshakeConfig `json:"handshake"`
	PrivateKey string          `json:"private_key"`
	ShortID    []string        `json:"short_id"`
}

type handshakeConfig struct {
	Server     string `json:"server"`
	ServerPort int    `json:"server_port"`
}

type outboundConfig struct {
	Username       string     `json:"username,omitempty"`
	Version        string     `json:"version,omitempty"`
	TLS            *tlsConfig `json:"tls,omitempty"`
	RoutingMark    uint32     `json:"routing_mark,omitempty"`
	Type           string     `json:"type"`
	Tag            string     `json:"tag"`
	Server         string     `json:"server,omitempty"`
	ServerPort     int        `json:"server_port,omitempty"`
	Method         string     `json:"method,omitempty"`
	Password       string     `json:"password,omitempty"`
	ConnectTimeout string     `json:"connect_timeout,omitempty"`
}

type ruleSetConfig struct {
	Path  string                      `json:"path,omitempty"`
	Type  string                      `json:"type"`
	Tag   string                      `json:"tag"`
	Rules []exitlink.DestinationRules `json:"rules,omitempty"`
}

type routeConfig struct {
	RuleSet               []ruleSetConfig `json:"rule_set,omitempty"`
	Rules                 []routeRule     `json:"rules"`
	Final                 string          `json:"final"`
	DefaultDomainResolver string          `json:"default_domain_resolver"`
}

type routeRule struct {
	Sniffer         []string    `json:"sniffer,omitempty"`
	OverrideAddress string      `json:"override_address,omitempty"`
	OverridePort    int         `json:"override_port,omitempty"`
	RuleSet         []string    `json:"rule_set,omitempty"`
	Network         []string    `json:"network,omitempty"`
	AuthUser        []string    `json:"auth_user,omitempty"`
	Outbound        string      `json:"outbound,omitempty"`
	Protocol        string      `json:"protocol,omitempty"`
	Strategy        string      `json:"strategy,omitempty"`
	IPIsPrivate     bool        `json:"ip_is_private,omitempty"`
	Action          string      `json:"action,omitempty"`
	Server          string      `json:"server,omitempty"`
	Inbound         []string    `json:"inbound,omitempty"`
	SourceIP        []string    `json:"source_ip_cidr,omitempty"`
	Invert          bool        `json:"invert,omitempty"`
	Type            string      `json:"type,omitempty"`
	Mode            string      `json:"mode,omitempty"`
	Rules           []routeRule `json:"rules,omitempty"`
	Domain          []string    `json:"domain,omitempty"`
	Suffix          []string    `json:"domain_suffix,omitempty"`
}

type experimentalConfig struct {
	ClashAPI clashAPIConfig `json:"clash_api"`
}

type clashAPIConfig struct {
	ExternalController string `json:"external_controller"`
	Secret             string `json:"secret"`
}
