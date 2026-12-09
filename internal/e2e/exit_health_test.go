package e2e_test

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/revfanc/boxpanel/internal/confgen"
	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/exitlink"
	"github.com/revfanc/boxpanel/internal/singbox"
)

type liveExitFixture struct {
	manager *singbox.Manager
	target  exitlink.Instance
}

func prepareLiveExit(t *testing.T, binary string, f *fixture, target exitlink.Instance) *liveExitFixture {
	t.Helper()
	config := filepath.Join(t.TempDir(), "config.json")
	f.options.ExitHealthDir = config + ".exit-health"
	if err := os.Mkdir(f.options.ExitHealthDir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.options.ExitHealthDir, confgen.ExitHealthTag(target.Revision)+".json")
	if err := os.WriteFile(path, []byte(`{"version":3,"rules":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	f.options.RouteMeters = map[confgen.MeterKey]int64{}
	for i, key := range confgen.MeterKeys(f.snapshot, f.options) {
		f.options.RouteMeters[key] = int64(i + 1)
	}
	manager, err := singbox.NewManager(f.writer, singbox.ApplyOptions{OS: "linux", Config: config, Binary: binary})
	if err != nil {
		t.Fatal(err)
	}
	return &liveExitFixture{manager, target}
}

// Multiple requests use the same CONNECT tunnel. An HTTP client allowed to
// reconnect would hide a shared-core restart.
func persistentExitRequest(t *testing.T, proxy, dest string) func() error {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxy, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	reader := bufio.NewReader(conn)
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", dest, dest); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(reader, &http.Request{Method: "CONNECT"})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("open persistent tunnel: %v, %v", resp, err)
	}
	get := func() error {
		if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\n\r\n", dest); err != nil {
			return err
		}
		resp, err := http.ReadResponse(reader, nil)
		if err != nil {
			return err
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return err
		}
		if resp.StatusCode != 200 || string(body) != targetBody {
			return fmt.Errorf("unexpected tunnel reply %d", resp.StatusCode)
		}
		return nil
	}
	if err := get(); err != nil {
		t.Fatal(err)
	}
	return get
}

func (f liveExitFixture) check(t *testing.T, binary string, entry fixture, affected string, port int, failure string, checkUDP func()) {
	t.Helper()
	mixed := reserveTCP(t)
	client := loopbackClient(t, entry.client, "reality", mixed.port())
	client["dns"] = hostsDNS(object{})
	core := startCore(t, binary, "unrelated-client", client, mixed.release, entry.secrets)
	core.waitTCP(t, mixed.address())
	unrelated := persistentExitRequest(t, mixed.address(), fmt.Sprintf("direct.test:%d", port))
	directException := persistentExitRequest(t, affected, fmt.Sprintf("direct.test:%d", port))
	prior := persistentExitRequest(t, affected, fmt.Sprintf("all.test:%d", port))
	for _, down := range []bool{true, false} {
		p := exitlink.Probe{Target: f.target.Target, Version: f.target.Version, CheckedAt: time.Now().Unix(), PolicyDown: down}
		if err := f.manager.ApplyExitProbe(t.Context(), f.target, func(ctx context.Context, tx *sql.Tx) error { return db.SaveProbe(ctx, tx, p) }); err != nil {
			t.Fatal(err)
		}
		// Entry and exit DNS give opposite answers for these names. The pair
		// distinguishes block, direct fallback and forwarding through the exit.
		deadline := time.Now().Add(5 * time.Second)
		for {
			get := func(name string) bool {
				status, body, err := proxyGET(affected, fmt.Sprintf("http://%s:%d/", name, port))
				return err == nil && status == 200 && body == targetBody
			}
			if get("all.test") == !down && get("fallback.exit-path.test") == (down && failure == exitlink.Fallback) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("affected inbound failed to switch, down=%v policy=%s", down, failure)
			}
			time.Sleep(25 * time.Millisecond)
		}
		if err := f.manager.CloseStaleExitConnections(t.Context(), entry.options.ClashAPIPort, entry.options.ClashAPISecret, entry.snapshot.Exit); err != nil {
			t.Fatal(err)
		}
		if prior != nil && prior() == nil {
			t.Fatal("connection still using previous exit policy")
		}
		if err := unrelated(); err != nil {
			t.Fatal("unrelated tunnel interrupted", err)
		}
		if err := directException(); err != nil {
			t.Fatal("same-inbound direct exception interrupted", err)
		}
		checkUDP()
		prior = nil
		if down && failure == exitlink.Fallback {
			prior = persistentExitRequest(t, affected, fmt.Sprintf("fallback.exit-path.test:%d", port))
		}
	}
}
