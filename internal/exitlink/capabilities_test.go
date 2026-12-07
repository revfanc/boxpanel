package exitlink

import (
	"testing"
	"time"
)

func TestIndependentUDPCapabilities(t *testing.T) {
	now := time.Unix(1800000000, 0)
	r := Revision{Target: "p:3", Version: 2}
	p := Probe{}.WithResult(r, now, true)
	sample := func(success bool) {
		now = now.Add(UDPProbeEvery)
		p = p.WithResult(r, now, true)
		p.UDP = p.UDP.Observe(now, success)
		if !p.UDP.Valid(now.Unix()) {
			t.Fatal("invalid sample", p.UDP)
		}
	}
	check := func(want NetworkState, blocked bool) {
		t.Helper()
		cap := p.Capabilities("socks5", now)
		if cap.TCP != Available || cap.UDP != want || p.SubscriptionBlocksUDP("socks5", now) != blocked {
			t.Fatalf("got %+v and subscription blocked=%v", cap, p.SubscriptionBlocksUDP("socks5", now))
		}
	}
	check(Unknown, false)
	for _, kind := range []string{"http", "https"} {
		if !p.SubscriptionBlocksUDP(kind, now) || p.Capabilities(kind, now).UDP != Unsupported {
			t.Fatal(kind)
		}
	}
	p.PolicyDown = true
	if p.AppliedCapabilities("socks5").UDP != Available {
		t.Fatal("a TCP failure changed the unmeasured UDP route")
	}
	p.PolicyDown = false
	sample(true)
	check(Available, false)
	sample(false)
	check(Unknown, false)
	sample(false)
	check(Unavailable, false)
	for range 7 {
		sample(false)
	}
	check(Unavailable, false) // Failed config validation must not change subscriptions.
	p.UDP.PolicyDown = true
	check(Unavailable, true)
	if p.AppliedCapabilities("socks5") != (Capabilities{TCP: Available, UDP: Unavailable}) {
		t.Fatal("TCP withdrew with UDP")
	}
	if p.SubscriptionBlocksUDP("socks5", now.Add(UDPProbeExpires+time.Second)) {
		t.Fatal("used stale observation")
	}
	now = now.Add(UDPProbeExpires)
	sample(false)
	check(Unknown, false)
	sample(true)
	check(Available, false)
	p = p.WithResult(Revision{Target: r.Target, Version: r.Version + 1}, now, true)
	check(Unknown, false)
	if p.UDP.PolicyDown {
		t.Fatal("applied withdrawal leaked across revisions")
	}
}
