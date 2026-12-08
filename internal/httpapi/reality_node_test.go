package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/revfanc/boxpanel/internal/agent"
	"github.com/revfanc/boxpanel/internal/auth"
	"github.com/revfanc/boxpanel/internal/certs"
	"github.com/revfanc/boxpanel/internal/confgen"
	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/reality"
)

// Exercise the UI routes, signed transport, and a joined node's regular Sync.
// The controller probe always fails the test: a local fallback cannot pass.
func TestRealityProbeOnSelectedNode(t *testing.T) {
	f := newResources(t, true)
	master := agent.NewMaster(f.conn, nil, nil)
	service, err := auth.New(f.conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.h = New(service, Options{DB: f.conn, Agents: master, RealityProbe: func(context.Context, string, int) reality.Target {
		t.Error("controller made a remote probe")
		return reality.Target{}
	}})
	api := httptest.NewTLSServer(f.h)
	defer api.Close()
	pin := certs.SPKIPin(api.Certificate().RawSubjectPublicKeyInfo)
	client, err := agent.NewClient(api.URL, pin)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	edge, _ := joinTestNode(t, master, client, api.URL, pin, "edge", "8.8.8.8")
	beat := agent.Heartbeat{Version: "test", Protocol: agent.ProtocolVersion, SingboxActive: true}
	reply, err := client.SyncHeartbeat(t.Context(), edge.Master.ServerID, edge.Key, beat)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(t.Context(), edge.Writer, db.AgentAppliedGeneration, reply.DesiredGeneration); err != nil {
		t.Fatal(err)
	}
	// The controller already owns the fastest name; the node has not received it yet.
	if _, err := f.conn.Exec(`INSERT INTO inbounds(server_id,tag,protocol,port,options,created_at,updated_at) VALUES(2,'existing','vless_reality',443,'{"server_name":"WWW.MICROSOFT.COM"}',1,1)`); err != nil {
		t.Fatal(err)
	}
	edge.RealityProbe = func(_ context.Context, host string, port int) reality.Target {
		result := reality.Target{Server: host, LatencyMS: 5}
		switch host {
		case "site.example":
			result.OK = port == 443 || port == 8443
		case "www.microsoft.com", "www.apple.com":
			result.OK = true
			result.Locality = "prefix"
			if host == "www.microsoft.com" {
				result.LatencyMS = 1
			}
		case "www.bing.com":
			result.OK = true
			result.LatencyMS = 2
		}
		result.H2, result.TLS13 = result.OK, result.OK
		return result
	}
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "reality/recommend?server_id=2&facility=site.example", ""},
		{"GET", "reality/recommend?server_id=2&facility=site.example&unused=1", ""},
		{"POST", "inbounds/suggest", `{"server_id":2,"protocol":"vless_reality","include_targets":true}`},
		{"POST", "reality/check", `{"server_id":2,"server":"site.example","port":8443}`},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			req := httptest.NewRequestWithContext(ctx, tc.method, "https://example.test/api/v1/"+tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.AddCookie(f.cookie)
			w := httptest.NewRecorder()
			f.h.ServeHTTP(w, req)
			done <- w
		}()
		var response *httptest.ResponseRecorder
		for response == nil {
			select {
			case response = <-done:
			case <-ctx.Done():
				cancel()
				t.Fatal("timed out waiting for node result")
			case <-time.After(5 * time.Millisecond):
				if err := edge.Sync(ctx, beat, func() bool { return true }); err != nil {
					cancel()
					t.Fatal(err)
				}
			}
		}
		cancel()
		requireStatus(t, response, 200)
		if tc.method == http.MethodGet {
			out := decodeResult[struct{ Targets []reality.Target }](t, response)
			if len(out.Targets) != 3 {
				t.Fatal(out)
			}
			if strings.Contains(tc.path, "unused=1") {
				if out.Targets[0].Server != "www.apple.com" || out.Targets[1].Server != "www.bing.com" || out.Targets[2].Server != "site.example" {
					t.Fatal("filtered before receiving the node's complete four-candidate report", out)
				}
			} else if out.Targets[0].Server != "www.microsoft.com" {
				t.Fatal(out)
			}
		} else if tc.path == "inbounds/suggest" {
			got := decodeResult[struct {
				Port    int
				Options confgen.RealityOptions
				Targets []reality.Target
			}](t, response)
			if got.Port != 443 || got.Options.ServerName != "www.apple.com" || len(got.Targets) != 2 || got.Targets[1].Server != "www.bing.com" || got.Options.PrivateKey != "" {
				t.Fatal("node's ranked targets were not filtered against pending assignments")
			}
		} else if got := decodeResult[reality.Target](t, response); !got.OK || got.Server != "site.example" || got.LatencyMS != 5 {
			t.Fatal(got)
		}
	}
	for _, sql := range []string{"UPDATE servers SET protocol=9 WHERE id=2", "UPDATE servers SET protocol=10,status='offline' WHERE id=2"} {
		if _, err := f.conn.Exec(sql); err != nil {
			t.Fatal(err)
		}
		f.call(t, "GET", "reality/recommend?server_id=2", "", 409)
	}
	for _, query := range []string{"server_id=0", "server_id=1&server_id=2", "facility=127.0.0.1", "facility=https://site.example"} {
		f.call(t, "GET", "reality/recommend?"+query, "", 400)
	}
}
