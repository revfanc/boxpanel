package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/revfanc/boxpanel/internal/app"
	"github.com/revfanc/boxpanel/internal/certs"
	"github.com/revfanc/boxpanel/internal/httpapi"
)

func TestLiveTLSHotReplacementAndReadiness(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	now := time.Now().Add(-time.Minute)
	cert, key, err := certs.Panel(netip.MustParseAddr("127.0.0.1"), now)
	if err != nil {
		t.Fatal(err)
	}
	first, err := tls.X509KeyPair(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	var current atomic.Pointer[tls.Certificate]
	current.Store(&first)
	p := &livePanel{ctx: ctx, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), getCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return current.Load(), nil }}
	done := make(chan error, 1)
	go func() {
		done <- p.run(listener, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(401) }))
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	file := filepath.Join(t.TempDir(), "active.pem")
	if err := os.WriteFile(file, cert, 0600); err != nil {
		t.Fatal(err)
	}
	cfg := app.Config{WebPort: listener.Addr().(*net.TCPAddr).Port}
	if err := panelReady(ctx, cfg, file); err != nil {
		t.Fatal(err)
	}
	// Simulate a CA-issued certificate chain, without contacting any CA.
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Offline CA"}, NotBefore: now, NotAfter: now.AddDate(1, 0, 0), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, err = x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, NotBefore: now, NotAfter: now.Add(160 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, first.PrivateKey.(*ecdsa.PrivateKey).Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	chain := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})...)
	second, err := tls.X509KeyPair(chain, key)
	if err != nil {
		t.Fatal(err)
	}
	current.Store(&second)
	if err := panelReady(ctx, cfg, file); err == nil {
		t.Fatal("readiness ignored changed trust anchor")
	}
	if err := os.WriteFile(file, append(chain, key...), 0600); err != nil {
		t.Fatal(err)
	}
	if err := panelReady(ctx, cfg, file); err != nil {
		t.Fatal("readiness rejected issued chain", err)
	}
	if bytes.Equal(first.Certificate[0], second.Certificate[0]) {
		t.Fatal("certificate did not change")
	}
}

func TestListenerReservationActivationAndCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	p := &livePanel{ctx: ctx, host: "127.0.0.1", port: port, dev: true, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), grace: 30 * time.Millisecond}
	var active atomic.Bool
	p.build = func(s httpapi.PanelSettings) (http.Handler, error) {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/"+s.WebPath {
				w.WriteHeader(404)
				return
			}
			active.Store(true)
			fmt.Fprint(w, "new")
		}), nil
	}
	done := make(chan error, 1)
	go func() {
		done <- p.run(listener, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "old") }))
	}()
	client := &http.Client{Timeout: time.Second}
	get := func(port int, path string) (int, string, error) {
		resp, err := client.Get("http://127.0.0.1:" + strconv.Itoa(port) + path)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		b, e := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), e
	}
	if _, body, err := get(port, "/"); err != nil || body != "old" {
		t.Fatal(body, err)
	}
	occupied, _ := net.Listen("tcp", "127.0.0.1:0")
	occupiedPort := occupied.Addr().(*net.TCPAddr).Port
	if _, _, err := p.prepare(ctx, httpapi.PanelSettings{WebPort: occupiedPort}); err == nil {
		t.Fatal("accepted occupied port")
	}
	occupied.Close()
	commit, abort, err := p.prepare(ctx, httpapi.PanelSettings{WebPort: occupiedPort, WebPath: "next"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.prepare(ctx, httpapi.PanelSettings{WebPort: port}); err == nil {
		t.Fatal("accepted parallel pending change")
	}
	abort()
	probe, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(occupiedPort))
	if err != nil {
		t.Fatal("cancel did not release listener")
	}
	probe.Close()
	commit, abort, err = p.prepare(ctx, httpapi.PanelSettings{WebPort: occupiedPort, WebPath: "next"})
	if err != nil {
		t.Fatal(err)
	}
	commit()
	abort()
	if _, body, err := get(port, "/"); err != nil || body != "old" {
		t.Fatal("changed before grace period")
	}
	deadline := time.Now().Add(2 * time.Second)
	for !active.Load() && time.Now().Before(deadline) {
		_, _, _ = get(occupiedPort, "/next")
		time.Sleep(time.Millisecond)
	}
	if !active.Load() {
		t.Fatal("new listener not activated")
	}
	if status, _, err := get(occupiedPort, "/old"); err != nil || status != 404 {
		t.Fatal("old path still available")
	}
	// Changing only the path reuses the listener and removes the old mount.
	commit, abort, err = p.prepare(ctx, httpapi.PanelSettings{WebPort: occupiedPort, WebPath: "final"})
	if err != nil {
		t.Fatal(err)
	}
	commit()
	abort()
	for time.Now().Before(deadline) {
		status, _, _ := get(occupiedPort, "/final")
		if status == 200 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if status, _, err := get(occupiedPort, "/final"); err != nil || status != 200 {
		t.Fatal("path-only activation failed")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, _, err := get(occupiedPort, "/final"); err == nil {
		t.Fatal("shutdown left listener open")
	}
}

func TestRestartRestoresOnlyOldHeartbeat(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listen := func() net.Listener {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return ln
	}
	current := listen()
	reserved := listen()
	old := reserved.Addr().(*net.TCPAddr).Port
	reserved.Close()
	p := livePanel{ctx: ctx, host: "127.0.0.1", dev: true, path: "new", logger: slog.Default(), aliases: func(context.Context) ([]panelAddress, error) { return []panelAddress{{old, "old"}}, nil },
		handoff: func(panelAddress) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
		}}
	done := make(chan error, 1)
	go func() {
		done <- p.run(current, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for _, v := range []struct {
		path string
		want int
	}{{"/old/api/agent/v1/heartbeat", 204}, {"/old/api/v1/settings", 404}, {"/new/", 404}} {
		for {
			resp, err := http.Get("http://127.0.0.1:" + strconv.Itoa(old) + v.path)
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode != v.want {
					t.Fatal(v, resp.StatusCode)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatal(err)
			}
			time.Sleep(time.Millisecond)
		}
	}
}
