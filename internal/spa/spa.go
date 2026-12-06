// Package spa serves an embedded frontend under a runtime-selected base path.
package spa

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"
)

const injectionMarker = "<!--BOXPANEL_INJECT-->"

type Options struct {
	WebPath string
	Version string
	// API receives paths with the panel base removed, e.g. /api/v1/users.
	// It must return JSON for unmatched routes. If nil, all API requests get
	// the default JSON 404 without falling back to the frontend.
	API http.Handler
	// HSTS reports whether the certificate currently served is trusted. Sending
	// Strict-Transport-Security while the self-signed fallback is active would
	// make browsers refuse the certificate warning and lock the operator out.
	HSTS func() bool
}

type handler struct {
	assets fs.FS
	base   string
	index  []byte
	api    http.Handler
	csp    string
	hsts   func() bool
}

// ValidateWebPath accepts one lowercase alphanumeric segment, or an empty
// string to mount at the root (development mode).
func ValidateWebPath(webPath string) error {
	if strings.Trim(webPath, "abcdefghijklmnopqrstuvwxyz0123456789") != "" {
		return fmt.Errorf("invalid web_path: use lowercase letters and digits without slashes, or an empty string")
	}
	return nil
}

// New prepares the injected index once. assets must be rooted at dist.
func New(assets fs.FS, opts Options) (http.Handler, error) {
	if err := ValidateWebPath(opts.WebPath); err != nil {
		return nil, fmt.Errorf("create SPA handler: %w", err)
	}
	index, err := fs.ReadFile(assets, "index.html")
	if err != nil {
		return nil, fmt.Errorf("read frontend index (run make build, then restart the rebuilt binary): %w", err)
	}
	if bytes.Count(index, []byte(injectionMarker)) != 1 {
		return nil, fmt.Errorf("prepare frontend index: expected one %s marker; restore web/index.html and run make build", injectionMarker)
	}
	base := ""
	if opts.WebPath != "" {
		base = "/" + opts.WebPath
	}
	// encoding/json escapes HTML-sensitive characters, including a closing
	// script tag in a version supplied through build flags.
	runtime, err := json.Marshal(struct {
		Base    string `json:"base"`
		Version string `json:"version"`
	}{Base: base, Version: opts.Version})
	if err != nil {
		return nil, fmt.Errorf("encode frontend runtime: %w", err)
	}
	// The runtime injection is the only inline script, so its hash replaces
	// 'unsafe-inline' in the policy. Keep the text and the hash in sync: any
	// whitespace change invalidates the hash and the panel would not boot.
	script := "window.__BOXPANEL__=" + string(runtime)
	sum := sha256.Sum256([]byte(script))
	csp := "default-src 'self'; script-src 'self' 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'; " +
		"style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; connect-src 'self'; " +
		"object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'"
	injection := `<base href="` + html.EscapeString(base+"/") + `">` + "\n" +
		`<script>` + script + `</script>`
	api := opts.API
	if api == nil {
		api = http.HandlerFunc(apiNotFound)
	}
	if base != "" {
		api = http.StripPrefix(base, api)
	}
	hsts := opts.HSTS
	if hsts == nil {
		hsts = func() bool { return false }
	}
	return &handler{
		assets: assets,
		base:   base,
		index:  bytes.Replace(index, []byte(injectionMarker), []byte(injection), 1),
		api:    api,
		csp:    csp,
		hsts:   hsts,
	}, nil
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != h.base && !strings.HasPrefix(r.URL.Path, h.base+"/") {
		// Outside the panel mount: an empty 404. Leave it bare so it matches the
		// subscription handler's 404s byte for byte (see subscription.Handler);
		// adding headers here would reveal which paths belong to the panel.
		w.WriteHeader(http.StatusNotFound)
		return
	}
	h.setHeaders(w, r)
	relative := strings.TrimPrefix(r.URL.Path, h.base+"/")
	if relative == "api" || strings.HasPrefix(relative, "api/") {
		h.api.ServeHTTP(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if h.base != "" && r.URL.Path == h.base {
		target := h.base + "/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusMovedPermanently)
		return
	}
	name := strings.TrimSuffix(relative, "/")
	if relative != "" && !fs.ValidPath(name) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	// Always inject the entry point, including explicit /index.html requests.
	if name == "" || relative == "index.html" {
		h.serveIndex(w, r)
		return
	}
	info, err := fs.Stat(h.assets, name)
	if err == nil && !info.IsDir() && !strings.HasSuffix(relative, "/") {
		content, err := fs.ReadFile(h.assets, name)
		if err != nil {
			http.Error(w, "无法读取页面资源，请重试或重新构建前端后重启。", http.StatusInternalServerError)
			return
		}
		if strings.HasPrefix(name, "assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		http.ServeContent(w, r, name, info.ModTime(), bytes.NewReader(content))
		return
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		http.Error(w, "无法读取页面资源，请重试或重新构建前端后重启。", http.StatusInternalServerError)
		return
	}
	if path.Ext(name) != "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	h.serveIndex(w, r)
}

// setHeaders applies the panel's own security policy. The frontend only loads
// same-origin assets, so no third-party origin has to be allowed.
func (h *handler) setHeaders(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("Content-Security-Policy", h.csp)
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("X-Frame-Options", "DENY")
	header.Set("Referrer-Policy", "no-referrer")
	header.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=()")
	if r.TLS != nil && h.hsts() {
		header.Set("Strict-Transport-Security", "max-age=31536000")
	}
}

func (h *handler) serveIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	http.ServeContent(w, r, "index.html", time.Time{}, bytes.NewReader(h.index))
}

func apiNotFound(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNotFound)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"接口不存在","hint":"请检查请求地址，确认使用当前版本支持的 API。"}}`))
	}
}
