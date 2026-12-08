package e2e_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/revfanc/boxpanel/internal/confgen"
	"github.com/revfanc/boxpanel/internal/reality"
	"github.com/revfanc/boxpanel/internal/subscription"
)

func TestSharedRealityListener(t *testing.T) {
	if testing.Short() {
		t.Skip("loopback integration test disabled by -short")
	}
	binary := singboxBinary(t)
	f := newFixture(t, handshakeServer(t))
	first := f.snapshot.Inbounds[0]
	second := first
	second.ID, second.Tag = 3, "reality-second"
	var opts confgen.RealityOptions
	if err := json.Unmarshal(first.Options, &opts); err != nil {
		t.Fatal(err)
	}
	pair, err := reality.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	sid, err := reality.GenerateShortID()
	if err != nil {
		t.Fatal(err)
	}
	opts.ServerName, opts.PrivateKey, opts.PublicKey, opts.ShortIDs = "WWW.Example.Com", pair.PrivateKey, pair.PublicKey, []string{sid}
	second.Options = encode(t, opts)
	if _, err := f.writer.Exec(`INSERT INTO inbounds(id,tag,protocol,port,options,remark,created_at,updated_at) VALUES(?,?,?,?,?,?,1,1)`, second.ID, second.Tag, second.Protocol, second.Port, string(second.Options), second.Tag); err != nil {
		t.Fatal(err)
	}
	f.snapshot.Inbounds = append(f.snapshot.Inbounds, second)
	a, b := reserveTCP(t), reserveTCP(t)
	f.options.RealityPorts = map[string]int{first.Tag: a.port(), second.Tag: b.port()}
	cfg, err := confgen.Build(f.snapshot, f.options)
	if err != nil {
		t.Fatal(err)
	}
	f.secrets = append(f.secrets, pair.PrivateKey)
	core := startCore(t, binary, "shared", loopbackServer(t, cfg), func() { a.release(); b.release(); f.releaseServerPorts() }, f.secrets)
	core.waitTCP(t, f.realityAddress)
	store := subscription.Store{DB: f.reader}
	data, err := store.Load(t.Context(), 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	client, err := subscription.Render(data.Snapshot, subscription.Singbox)
	if err != nil {
		t.Fatal(err)
	}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, targetBody) }))
	defer target.Close()
	for _, tc := range []struct {
		node, sni string
		ok        bool
	}{{first.Tag, "", true}, {second.Tag, "", true}, {first.Tag, "www.example.com", false}, {first.Tag, "unknown.example", false}} {
		t.Run(tc.node+"_"+tc.sni, func(t *testing.T) {
			mixed := reserveTCP(t)
			cfg := loopbackClient(t, client, tc.node, mixed.port())
			if tc.sni != "" {
				for _, obj := range cfg["outbounds"].([]any) {
					o := obj.(object)
					if o["tag"] == tc.node {
						o["tls"].(object)["server_name"] = tc.sni
					}
				}
			}
			c := startCore(t, binary, "client", cfg, mixed.release, f.secrets)
			c.waitTCP(t, mixed.address())
			code, body, err := proxyGET(mixed.address(), target.URL)
			if tc.ok != (err == nil && code == 200 && body == targetBody) {
				t.Fatalf("unexpected shared listener result: HTTP %d, err=%v", code, err)
			}
			core.assertAlive(t)
		})
	}
}
