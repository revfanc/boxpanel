package singbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net"

	"github.com/revfanc/boxpanel/internal/confgen"
	"github.com/revfanc/boxpanel/internal/db"
)

// Only the host that runs the core allocates private ports. Persist the
// assignments with the apply transaction so retries and no-op edits are stable.
func sharedRealityBackends(ctx context.Context, tx *sql.Tx, s confgen.Snapshot, controlPort int) (map[string]int, error) {
	old, err := db.GetSetting(ctx, tx, db.RealityLoopbackPorts)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	shared := s.SharedRealityPorts()
	if len(shared) == 0 && len(old) == 0 {
		return nil, nil
	}
	panelPort, err := db.GetSetting(ctx, tx, db.WebPort)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	used := map[int]bool{controlPort: true, panelPort: true}
	for _, in := range s.Inbounds {
		if in.ServerID == s.ServerID {
			used[in.Port] = true
		}
	}
	for _, in := range s.Exit.Incoming {
		used[in.Port] = true
	}
	next := map[string]int{}
	var pending []string
	for _, in := range s.Inbounds {
		if in.ServerID != s.ServerID || !in.Enabled || in.Protocol != "vless_reality" || !shared[in.Port] {
			continue
		}
		if port := old[in.Tag]; port > 0 && port <= 65535 && !used[port] {
			next[in.Tag], used[port] = port, true
		} else {
			pending = append(pending, in.Tag)
		}
	}
	for _, tag := range pending {
		port, err := availableRealityPort(ctx, used)
		if err != nil {
			return nil, err
		}
		next[tag], used[port] = port, true
	}
	if !maps.Equal(old, next) {
		if err := db.SetSetting(ctx, tx, db.RealityLoopbackPorts, next); err != nil {
			return nil, err
		}
	}
	return next, nil
}

func availableRealityPort(ctx context.Context, used map[int]bool) (int, error) {
	var listen net.ListenConfig
	for range 64 {
		socket, err := listen.Listen(ctx, "tcp4", "127.0.0.1:0")
		if err != nil {
			return 0, fmt.Errorf("reserve Reality loopback listener: %w", err)
		}
		port := socket.Addr().(*net.TCPAddr).Port
		socket.Close()
		if !used[port] {
			return port, nil
		}
	}
	return 0, fmt.Errorf("reserve Reality loopback listener: no free port; free a local TCP port and retry")
}
