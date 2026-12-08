package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"time"

	"github.com/revfanc/boxpanel/internal/auth"
	"github.com/revfanc/boxpanel/internal/reality"
)

const RealityPath = Prefix + "/reality-results"

var ErrRealityBusy = errors.New("node already has a pending Reality probe")
var ErrRealityUnavailable = errors.New("node did not complete the Reality probe")

type RealityRequest struct {
	ID string `json:"id"`
	reality.Survey
}

type RealityReport struct {
	ID      string           `json:"id"`
	Targets []reality.Target `json:"targets"`
	Failed  bool             `json:"failed,omitempty"`
}

type pendingReality struct {
	request RealityRequest
	done    chan RealityReport
}

func (m *Master) ProbeReality(ctx context.Context, serverID int64, survey reality.Survey) ([]reality.Target, error) {
	id, err := auth.RandomToken(16)
	if err != nil {
		return nil, fmt.Errorf("generate Reality request ID: %w", err)
	}
	p := pendingReality{request: RealityRequest{ID: id, Survey: survey}, done: make(chan RealityReport, 1)}
	m.realityMu.Lock()
	if _, ok := m.realityRequests[serverID]; ok {
		m.realityMu.Unlock()
		return nil, ErrRealityBusy
	}
	m.realityRequests[serverID] = p
	m.realityMu.Unlock()
	defer func() {
		m.realityMu.Lock()
		delete(m.realityRequests, serverID)
		m.realityMu.Unlock()
	}()
	// Leave time for the API to return a hint before the HTTP write deadline.
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	select {
	case report := <-p.done:
		if report.Failed {
			return nil, ErrRealityUnavailable
		}
		return report.Targets, nil
	case <-ctx.Done():
		return nil, ErrRealityUnavailable
	}
}

func (m *Master) realityRequest(id int64) *RealityRequest {
	m.realityMu.Lock()
	defer m.realityMu.Unlock()
	p, ok := m.realityRequests[id]
	if !ok {
		return nil
	}
	return &p.request
}

// Ignore expired/retried results. A signed node can only complete its own
// current request and only with a result of the requested kind.
func (m *Master) AcceptReality(identity authenticated, report RealityReport) bool {
	m.realityMu.Lock()
	defer m.realityMu.Unlock()
	p, ok := m.realityRequests[identity.id]
	if !ok || p.request.ID != report.ID {
		return true
	}
	if !report.Failed {
		limit := 3
		if p.request.AllCandidates {
			limit = reality.MaxSurveyTargets
		}
		if len(report.Targets) > limit || report.Targets == nil {
			return false
		}
		if p.request.Server != "" && (len(report.Targets) != 1 || report.Targets[0].Server != p.request.Server) {
			return false
		}
		for i, t := range report.Targets {
			if ip, err := netip.ParseAddr(t.IP); t.IP != "" && (err != nil || !reality.PublicIP(ip) || reality.Cloudflare(ip)) {
				return false
			}
			if !reality.ValidServer(t.Server) || t.LatencyMS < 0 || t.LatencyMS > reality.ProbeTimeout.Milliseconds() {
				return false
			}
			if t.Locality != "" && t.Locality != "prefix" && t.Locality != "facility" {
				return false
			}
			if t.OK && (!t.TLS13 || !t.H2) || p.request.Server == "" && !t.OK {
				return false
			}
			if t.OK {
				report.Targets[i].Hint = ""
			} else if t.Hint != reality.CloudflareHint {
				report.Targets[i].Hint = reality.ProbeHint
			}
		}
	}
	select {
	case p.done <- report:
	default:
	}
	return true
}

func (n *Node) probeReality(ctx context.Context, request *RealityRequest) {
	if request == nil || len(decodeBytes(request.ID, 16)) == 0 || !request.Valid() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	targets, err := request.Run(ctx, n.Reader, n.RealityProbe)
	if err != nil {
		targets = []reality.Target{}
	}
	report := RealityReport{ID: request.ID, Targets: targets, Failed: err != nil}
	resp, err := n.Client.post(ctx, "/reality-results", report, n.Master.ServerID, n.Key)
	if err == nil {
		defer resp.Body.Close()
		err = nodeResponse(resp, http.StatusNoContent)
	}
	if err != nil && n.Logger != nil {
		n.Logger.Warn("Reality 检测结果未送达，请在面板重试。")
	}
}
