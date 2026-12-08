package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/revfanc/boxpanel/internal/reality"
)

func TestRealityRequestIsolationAndCancellation(t *testing.T) {
	m := NewMaster(nil, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := m.ProbeReality(ctx, 2, reality.Survey{Server: "site.example", Port: 443})
		result <- err
	}()
	var req *RealityRequest
	for deadline := time.Now().Add(time.Second); req == nil && time.Now().Before(deadline); {
		req = m.realityRequest(2)
		if req == nil {
			time.Sleep(time.Millisecond)
		}
	}
	if req == nil || m.realityRequest(3) != nil {
		t.Fatal("request was not scoped to its node")
	}
	if _, err := m.ProbeReality(ctx, 2, reality.Survey{}); !errors.Is(err, ErrRealityBusy) {
		t.Fatal("overlapping request accepted", err)
	}
	report := RealityReport{ID: req.ID, Targets: []reality.Target{{Server: "site.example"}}}
	m.AcceptReality(authenticated{id: 3}, report)
	m.AcceptReality(authenticated{id: 2}, RealityReport{ID: "old", Failed: true})
	if m.AcceptReality(authenticated{id: 2}, RealityReport{ID: req.ID, Targets: []reality.Target{}}) {
		t.Fatal("invalid check result accepted")
	}
	m.realityMu.Lock()
	queued := len(m.realityRequests[2].done)
	m.realityMu.Unlock()
	if queued != 0 {
		t.Fatal("unrelated report was delivered")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, ErrRealityUnavailable) {
			t.Fatal("unrelated report completed the request", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancel did not release request")
	}
	if m.realityRequest(2) != nil {
		t.Fatal("canceled request still available for delivery")
	}
}
