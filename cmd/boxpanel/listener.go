package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/revfanc/boxpanel/internal/agent"
	"github.com/revfanc/boxpanel/internal/httpapi"
)

type panelAddress struct {
	port int
	path string
}
type handlerSlot struct {
	handler http.Handler
	active  int
	aliases map[panelAddress]http.Handler
}
type livePanel struct {
	path           string
	servers        map[int]*http.Server
	aliases        func(context.Context) ([]panelAddress, error)
	handoff        func(panelAddress) http.Handler
	allow          func(context.Context, int) error
	cleanup        func(context.Context, int) error
	mu             sync.Mutex
	ctx            context.Context
	host           string
	port           int
	dev            bool
	certificate    tls.Certificate
	getCertificate func(*tls.ClientHelloInfo) (*tls.Certificate, error)
	logger         *slog.Logger
	build          func(httpapi.PanelSettings) (http.Handler, error)
	handler        atomic.Pointer[handlerSlot]
	pending        bool
	closed         bool
	reserved       net.Listener
	timer          *time.Timer
	failures       chan error
	grace          time.Duration // production uses two seconds; injectable for tests
}

func (p *livePanel) start(listener net.Listener) *http.Server {
	port := listener.Addr().(*net.TCPAddr).Port
	dispatch := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slot := p.handler.Load()
		if alias := slot.aliases[panelAddress{port, r.URL.Path}]; alias != nil {
			alias.ServeHTTP(w, r)
			return
		}
		if port != slot.active {
			http.NotFound(w, r)
			return
		}
		slot.handler.ServeHTTP(w, r)
	})
	s := &http.Server{Handler: dispatch, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 * 1024, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{p.certificate}}, ErrorLog: slog.NewLogLogger(p.logger.Handler(), slog.LevelWarn)}
	if p.getCertificate != nil {
		s.TLSConfig.Certificates = nil
		s.TLSConfig.GetCertificate = p.getCertificate
	}
	go func() {
		var err error
		if p.dev {
			err = s.Serve(listener)
		} else {
			err = s.ServeTLS(listener, "", "")
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			select {
			case p.failures <- err:
			default:
			}
		}
	}()
	return s
}
func stopPanel(s *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		_ = s.Close()
	}
}
func (p *livePanel) prepare(ctx context.Context, next httpapi.PanelSettings) (func(), func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pending || p.closed || p.ctx.Err() != nil || ctx.Err() != nil {
		return nil, nil, fmt.Errorf("listener change already pending or shutting down")
	}
	handler, err := p.build(next)
	if err != nil {
		return nil, nil, fmt.Errorf("prepare next panel handler: %w", err)
	}
	var listener net.Listener
	if next.WebPort != p.port && p.servers[next.WebPort] == nil {
		listener, err = net.Listen("tcp", net.JoinHostPort(p.host, strconv.Itoa(next.WebPort)))
		if err != nil {
			return nil, nil, fmt.Errorf("reserve next panel listener: %w", err)
		}
	}
	if next.WebPort != p.port && p.allow != nil {
		if err := p.allow(ctx, next.WebPort); err != nil {
			if listener != nil {
				listener.Close()
			}
			return nil, nil, err
		}
	}
	p.pending = true
	p.reserved = listener
	committed := false
	cancel := func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if committed {
			return
		}
		if listener != nil {
			_ = listener.Close()
		}
		p.reserved = nil
		p.pending = false
	}
	commit := func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if committed {
			return
		}
		committed = true
		p.timer = time.AfterFunc(p.grace, func() {
			p.mu.Lock()
			if p.closed || p.ctx.Err() != nil {
				if listener != nil {
					_ = listener.Close()
				}
				p.reserved = nil
				p.pending = false
				p.mu.Unlock()
				return
			}
			p.port, p.path = next.WebPort, next.WebPath
			p.handler.Store(&handlerSlot{handler: handler, active: p.port})
			if listener != nil {
				p.servers[p.port] = p.start(listener)
			}

			p.refresh(handler)
			p.reserved = nil
			p.pending = false
			p.mu.Unlock()
			p.logger.Info("panel listener settings activated")
		})
	}
	return commit, cancel, nil
}

// Called with mu held. Each listener dispatches by its actual bound port.
func (p *livePanel) refresh(handler http.Handler) {
	aliases := map[panelAddress]http.Handler{}
	keep := map[int]bool{p.port: true}
	if p.aliases != nil {
		addresses, err := p.aliases(p.ctx)
		if err != nil {
			p.logger.Warn("读取节点旧地址失败，将自动重试")
			return
		}
		for _, a := range addresses {
			if a.port == p.port && a.path == p.path {
				continue
			}
			keep[a.port] = true
			prefix := ""
			if a.path != "" {
				prefix = "/" + a.path
			}
			aliases[panelAddress{a.port, prefix + agent.Prefix + "/heartbeat"}] = p.handoff(a)
			if p.servers[a.port] != nil {
				continue
			}
			ln, err := net.Listen("tcp", net.JoinHostPort(p.host, strconv.Itoa(a.port)))
			if err == nil && p.allow != nil {
				err = p.allow(p.ctx, a.port)
				if err != nil {
					ln.Close()
				}
			}
			if err != nil {
				p.logger.Warn("节点旧端口暂不可用，将重试", "port", a.port)
				continue
			}
			p.servers[a.port] = p.start(ln)
		}
	}
	p.handler.Store(&handlerSlot{handler: handler, active: p.port, aliases: aliases})
	for port, s := range p.servers {
		if !keep[port] {
			delete(p.servers, port)
			go stopPanel(s)
		}
	}
	if p.cleanup != nil {
		if err := p.cleanup(p.ctx, p.port); err != nil {
			p.logger.Warn("清理旧面板端口失败，将自动重试")
		}
	}
}
func (p *livePanel) run(listener net.Listener, handler http.Handler) error {
	p.mu.Lock()
	p.port = listener.Addr().(*net.TCPAddr).Port
	p.handler.Store(&handlerSlot{handler: handler, active: p.port})
	p.failures = make(chan error, 1)
	p.servers = map[int]*http.Server{p.port: p.start(listener)}
	p.refresh(handler)
	p.mu.Unlock()
	var err error
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
loop:
	for {
		select {
		case <-p.ctx.Done():
			break loop
		case err = <-p.failures:
			break loop
		case <-ticker.C:
			p.mu.Lock()
			if !p.pending {
				p.refresh(p.handler.Load().handler)
			}
			p.mu.Unlock()
		}
	}
	p.mu.Lock()
	p.closed = true
	if p.timer != nil {
		p.timer.Stop()
	}
	if p.reserved != nil {
		_ = p.reserved.Close()
	}
	servers := p.servers
	p.mu.Unlock()
	for _, s := range servers {
		stopPanel(s)
	}
	if err != nil {
		return fmt.Errorf("serve panel: %w; restart the panel and retry", err)
	}
	return nil
}
