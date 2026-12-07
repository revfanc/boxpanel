package exitlink

import "time"

type NetworkState string

const (
	Unknown     NetworkState = "unknown"
	Available   NetworkState = "available"
	Unavailable NetworkState = "unavailable"
	Unsupported NetworkState = "unsupported"

	UDPProbeEvery    = 90 * time.Second
	UDPProbeExpires  = 5 * time.Minute
	SubscriptionHold = 10 * time.Minute
)

type Capabilities struct {
	TCP NetworkState `json:"tcp"`
	UDP NetworkState `json:"udp"`
}

type UDPSample struct {
	CheckedAt  int64 `json:"checked_at"`
	Failures   int   `json:"failures,omitempty"`
	DownSince  int64 `json:"down_since,omitempty"`
	Available  *bool `json:"available,omitempty"`
	PolicyDown bool  `json:"policy_down,omitempty"`
}

// Record two consecutive failed rounds before withdrawing UDP. Keep the last
// applied policy until the config transaction succeeds, including after restart.
func (u UDPSample) Observe(now time.Time, ok bool) UDPSample {
	if u.CheckedAt == 0 || now.Unix()-u.CheckedAt > int64(UDPProbeExpires/time.Second) {
		u.Failures, u.DownSince, u.Available = 0, 0, nil
	}
	u.CheckedAt = now.Unix()
	if ok {
		u.Failures, u.DownSince, u.Available = 0, 0, new(true)
	} else {
		if u.Failures == 0 {
			u.DownSince = u.CheckedAt
		}
		u.Failures = min(2, u.Failures+1)
		if u.Failures == 2 {
			u.Available = new(false)
		}
	}
	return u
}

func (u UDPSample) Valid(at int64) bool {
	if u.CheckedAt == 0 {
		return u.Available == nil && !u.PolicyDown && u.DownSince == 0 && u.Failures == 0
	}
	if u.CheckedAt < 0 || u.CheckedAt > at || u.Failures < 0 || u.Failures > 2 {
		return false
	}
	if u.Failures == 0 {
		return u.Available != nil && *u.Available && u.DownSince == 0
	}
	return u.DownSince > 0 && u.DownSince <= u.CheckedAt && (u.Failures != 2 || u.Available != nil && !*u.Available)
}

func state(value *bool, checked int64, now time.Time, expires time.Duration) NetworkState {
	if value == nil || checked == 0 || now.Sub(time.Unix(checked, 0)) > expires {
		return Unknown
	}
	if *value {
		return Available
	}
	return Unavailable
}

func SupportsUDP(kind string) bool { return kind != "http" && kind != "https" }

func (p Probe) Capabilities(kind string, now time.Time) Capabilities {
	udp := Unsupported
	if SupportsUDP(kind) {
		udp = Unknown
		if p.UDP.Failures != 1 {
			udp = state(p.UDP.Available, p.UDP.CheckedAt, now, UDPProbeExpires)
		}
	}
	return Capabilities{TCP: state(p.Available, p.CheckedAt, now, ProbeExpires), UDP: udp}
}

// AppliedCapabilities uses only committed decisions, including a UDP policy
// carried forward from the previous schema until a new probe succeeds.
func (p Probe) AppliedCapabilities(kind string) Capabilities {
	result := Capabilities{TCP: Available, UDP: Available}
	if p.PolicyDown {
		result.TCP = Unavailable
	}
	switch {
	case !SupportsUDP(kind):
		result.UDP = Unsupported
	case p.UDP.PolicyDown:
		result.UDP = Unavailable
	}
	return result
}

// Short-lived outages change the entry's policy only. Subscription downloads
// can outlive a probe by hours, so require sustained, fresh, applied failures.
func (p Probe) SubscriptionBlocksUDP(kind string, now time.Time) bool {
	switch p.Capabilities(kind, now).UDP {
	case Unsupported:
		return true
	case Unavailable:
		return p.UDP.PolicyDown && p.UDP.Failures == 2 && p.UDP.CheckedAt-p.UDP.DownSince >= int64(SubscriptionHold/time.Second)
	default:
		return false
	}
}

func (p Probe) SubscriptionBlocksTCP(downSince int64, now time.Time) bool {
	return p.PolicyDown && downSince > 0 && p.CheckedAt-downSince >= int64(SubscriptionHold/time.Second) &&
		state(p.Available, p.CheckedAt, now, ProbeExpires) == Unavailable
}
