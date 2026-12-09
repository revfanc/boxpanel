package singbox

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/revfanc/boxpanel/internal/confgen"
	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/exitlink"
)

var connectionID = regexp.MustCompile(`^[[:xdigit:]]{8}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{12}$`)

// A routing rule runs when a flow is opened. Close existing flows that used
// the forwarding branch of a now-failed protocol, or the fallback branch of a
// recovered one. A revision-specific chain tag also excludes unrelated flows
// on the same inbound (direct exceptions, other exits and healthy protocols).
func (m *Manager) CloseStaleExitConnections(ctx context.Context, port int, secret string, config exitlink.Configuration) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	return m.withCoreLock(ctx, func() error {
		fallback := map[exitlink.Target]bool{}
		for _, policy := range config.Routes {
			if policy.Failure != exitlink.Fallback {
				continue
			}
			fallback[policy.Default] = true
			for _, step := range policy.Rules {
				fallback[step.Target] = true
			}
		}
		type networks struct{ tcp, udp bool }
		stale := map[string]networks{}
		for _, out := range config.Targets {
			if out.Unavailable {
				continue
			}
			p, err := db.ReadProbe(ctx, m.readDB, out.Target)
			if err != nil {
				return err
			}
			if p.Revision() != out.Revision {
				continue
			}
			tcp, udp := failedExitNetworks(out, p)
			if tcp || udp {
				stale[confgen.ExitMeterGroup(out.Revision, false)] = networks{tcp, udp}
			}
			if fallback[out.Target] && (!tcp || !udp) {
				stale[confgen.ExitMeterGroup(out.Revision, true)] = networks{!tcp, !udp}
			}
		}
		if len(stale) == 0 {
			return nil
		}

		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		endpoint := "http://127.0.0.1:" + strconv.Itoa(port) + "/connections"
		request := func(method, address string) (*http.Response, error) {
			req, err := http.NewRequestWithContext(ctx, method, address, nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("Authorization", "Bearer "+secret)
			return client.Do(req)
		}
		resp, err := request(http.MethodGet, endpoint)
		if err != nil {
			return fmt.Errorf("list active exit connections: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("list active exit connections: HTTP %d", resp.StatusCode)
		}
		var state struct {
			Connections []struct {
				ID       string
				Chains   []string
				Metadata struct{ Network string }
			}
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&state); err != nil {
			return fmt.Errorf("read active exit connections: %w", err)
		}
		for _, flow := range state.Connections {
			if len(flow.Chains) != 1 {
				continue
			}
			idx := strings.LastIndexByte(flow.Chains[0], '/')
			if idx < 0 {
				continue
			}
			n := stale[flow.Chains[0][:idx]]
			if !(n.tcp && flow.Metadata.Network == "tcp" || n.udp && flow.Metadata.Network == "udp") {
				continue
			}
			// Only address one controller-issued UUID. The collection endpoint
			// deletes every connection, so an empty or malformed ID is an error.
			if !connectionID.MatchString(flow.ID) {
				return fmt.Errorf("close stale exit connection: invalid connection ID")
			}
			closed, err := request(http.MethodDelete, endpoint+"/"+flow.ID)
			if err != nil {
				return fmt.Errorf("close stale exit connection: %w", err)
			}
			closed.Body.Close()
			if closed.StatusCode != http.StatusNoContent {
				return fmt.Errorf("close stale exit connection: HTTP %d", closed.StatusCode)
			}
		}
		return nil
	})
}
