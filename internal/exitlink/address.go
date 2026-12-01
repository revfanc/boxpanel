package exitlink

import (
	"github.com/revfanc/boxpanel/internal/reality"
	"net/netip"
)

// Special-purpose ranges not already excluded by reality.PublicIP. IPv6 node
// addresses must be in the global unicast allocation and outside special use.
var specialNodeRanges = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

var globalNodeIPv6 = netip.MustParsePrefix("2000::/3")

func ValidPublicIP(ip netip.Addr) bool {
	if ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if !reality.PublicIP(ip) || ip.Is6() && !globalNodeIPv6.Contains(ip) {
		return false
	}
	for _, prefix := range specialNodeRanges {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}
