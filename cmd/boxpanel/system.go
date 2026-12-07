package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"github.com/revfanc/boxpanel/internal/acme"
	"github.com/revfanc/boxpanel/internal/app"
	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/filelock"
	"github.com/revfanc/boxpanel/internal/firewall"
	"github.com/revfanc/boxpanel/internal/harden"
	"github.com/revfanc/boxpanel/internal/singbox"
	"github.com/revfanc/boxpanel/internal/sysinfo"
)

type systemDependencies struct {
	os     string
	opener app.PortOpener
	bbr    func(context.Context) (sysinfo.BBR, error)
	apply  singbox.ApplyOptions
	harden func(context.Context, bool) harden.Result
}

// runHarden applies the optional host hardening set. Steps are idempotent and
// report per-item results, so a partially supported kernel or container never
// aborts the whole run.
func runHarden(ctx context.Context, args []string, deps systemDependencies, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("system harden", flag.ContinueOnError)
	flags.SetOutput(stdout)
	ssh := flags.Bool("ssh", false, "同时关闭 SSH 密码登录（需要已配置公钥）")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintln(stderr, "请运行 boxpanel system harden --help 检查参数。")
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(stderr, "请运行 boxpanel system harden --help 检查参数。")
		return 2
	}
	if deps.os != "linux" {
		fmt.Fprintln(stderr, "主机加固需要 Linux/systemd；请在 VPS 上重试。")
		return 1
	}
	if deps.harden == nil {
		release, err := filelock.TryAcquire("/run/boxpanel-host-hardening.lock")
		if err != nil {
			fmt.Fprintln(stderr, "无法取得主机加固锁。请以 root 运行，等待当前加固完成后重试。")
			return 1
		}
		defer release()
		service := harden.New(harden.Options{OS: deps.os})
		deps.harden = func(ctx context.Context, ssh bool) harden.Result {
			result := service.Apply(ctx)
			if ssh {
				result.Items = append(result.Items, service.ApplySSH(ctx).Items...)
			}
			return result
		}
	}
	result := deps.harden(ctx, *ssh)
	failed := false
	for _, current := range result.Items {
		label := "完成"
		switch current.Level {
		case harden.LevelWarn:
			label = "注意"
		case harden.LevelError:
			label = "失败"
			failed = true
		}
		fmt.Fprintf(stdout, "[%s] %s\n       %s\n", label, current.Title, current.Hint)
	}
	if failed {
		fmt.Fprintln(stderr, "主机加固未全部完成；按上面的提示修复后可重复运行同一命令，所有步骤都可以安全重跑。")
		return 1
	}
	fmt.Fprintln(stdout, "主机加固检查已完成，请查看上述各项结果。")
	return 0
}

func runSystem(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return systemCommand(ctx, args, systemDependencies{}, stdout, stderr)
}

func systemCommand(ctx context.Context, args []string, deps systemDependencies, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(stdout, "Usage: boxpanel system firewall-open|firewall-cleanup|exit-guard|bbr|ready|harden [--ssh] [path options]\nfirewall-cleanup requires both managed services to be stopped. exit-guard is used by systemd before starting sing-box. ready probes local HTTPS using the installed certificate. harden applies optional host hardening; --ssh also closes password login and requires an existing authorized key.")
		return 0
	}
	command := args[0]
	if command != "firewall-open" && command != "firewall-cleanup" && command != "bbr" && command != "ready" && command != "exit-guard" && command != "harden" {
		fmt.Fprintln(stderr, "未知系统命令；请运行 boxpanel system --help。")
		return 2
	}
	if command == "harden" {
		if deps.os == "" {
			deps.os = runtime.GOOS
		}
		return runHarden(ctx, args[1:], deps, stdout, stderr)
	}
	flags := flag.NewFlagSet("system "+command, flag.ContinueOnError)
	flags.SetOutput(stdout)
	paths := addPathFlags(flags)
	core := addSingboxPaths(flags)
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintln(stderr, "请运行 boxpanel system --help 检查参数。")
		return 2
	}
	resolved, err := paths.resolve(false)
	if err != nil || flags.NArg() != 0 {
		fmt.Fprintln(stderr, "请运行 boxpanel system --help 检查路径参数。")
		return 2
	}
	if deps.os == "" {
		deps.os = runtime.GOOS
	}
	if deps.os != "linux" {
		fmt.Fprintln(stderr, "系统操作需要 Linux/systemd；请在 VPS 上重试。")
		return 1
	}
	if command == "exit-guard" {
		fw := firewall.New(firewall.Options{OS: deps.os, Runner: deps.apply.Runner})
		if err := singbox.PrepareExitGuard(ctx, core.resolve(paths, false).config, fw); err != nil {
			fmt.Fprintln(stderr, "无法保护出口端口。请检查 sing-box 配置、nftables 和服务权限，再运行 boxpanel apply。")
			return 1
		}
		return 0
	}
	if command == "bbr" {
		if deps.bbr == nil {
			deps.bbr = sysinfo.New(sysinfo.Options{}).EnableBBR
		}
		_, err = deps.bbr(ctx)
	} else {
		conn, openErr := app.OpenExisting(ctx, resolved.Database)
		err = openErr
		if err == nil {
			defer conn.Close()
			var cfg app.Config
			if command == "ready" {
				role, roleErr := db.GetSetting(ctx, conn, db.NodeRole)
				if roleErr == nil && role == db.RoleAgent {
					err = agentReady(ctx, conn, resolved, core.resolve(paths, false), deps)
					if err == nil {
						fmt.Fprintln(stdout, "节点内核已运行。")
						return 0
					}
				} else if roleErr != nil && !errors.Is(roleErr, sql.ErrNoRows) {
					err = roleErr
				} else {
					cfg, err = app.LoadConfig(ctx, conn)
				}
			} else if command == "firewall-open" {
				var release func()
				release, err = beginMasterWrite(ctx, conn, resolved)
				if err == nil {
					defer release()
					cfg, err = app.LoadConfig(ctx, conn)
				}
			}
			if err == nil && command == "firewall-open" {
				if deps.opener == nil {
					deps.opener = firewall.New(firewall.Options{})
				}
				err = app.OpenPanelFirewall(ctx, conn, cfg.WebPort, true, deps.opener)
			} else if err == nil && command == "ready" {
				var file string
				file, err = acme.ActiveFile(ctx, conn, resolved.CertificateDir(), resolved.CertFile)
				if err == nil {
					err = panelReady(ctx, cfg, file)
				}
			} else if err == nil {
				deps.apply.OS = deps.os
				var manager *singbox.Manager
				manager, err = newApplyManager(conn, resolved, core.resolve(paths, false), deps.apply)
				if err == nil {
					err = manager.CleanupFirewall(ctx)
				}
			}
		}
	}
	if err != nil {
		// Raw database/command errors may contain credentials. Keep output actionable.
		fmt.Fprintln(stderr, "系统操作未完成。请检查已初始化的数据库、Linux 防火墙权限或 BBR 支持；清理规则前须停止 boxpanel 和 boxpanel-singbox 服务，保留文件并重试。")
		return 1
	}
	fmt.Fprintf(stdout, "系统操作 %s 已完成。\n", command)
	return 0
}

func agentReady(ctx context.Context, conn *sql.DB, paths app.Paths, core singboxPaths, deps systemDependencies) error {
	deps.apply.OS = deps.os
	manager, err := newApplyManager(conn, paths, core, deps.apply)
	if err != nil {
		return err
	}
	if !manager.CoreActive(ctx) {
		return fmt.Errorf("node sing-box service is not active")
	}
	return nil
}

// Probe loopback, never public_host or an environment proxy. Trust the installed
// certificate and validate its SAN/time normally, including self-signed panels.
func panelReady(ctx context.Context, cfg app.Config, certFile string) error {
	certificate, err := os.ReadFile(certFile)
	if err != nil {
		return fmt.Errorf("read readiness certificate: %w", err)
	}
	roots := x509.NewCertPool()
	block, _ := pem.Decode(certificate)
	if block == nil || block.Type != "CERTIFICATE" || !roots.AppendCertsFromPEM(certificate) {
		return fmt.Errorf("invalid readiness certificate")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return fmt.Errorf("parse readiness certificate: %w", err)
	}
	var name string
	if len(leaf.DNSNames) > 0 {
		name = leaf.DNSNames[0]
	} else if len(leaf.IPAddresses) > 0 {
		name = leaf.IPAddresses[0].String()
	} else {
		return fmt.Errorf("readiness certificate has no SAN")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: name}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	url := "https://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.WebPort)) + "/"
	if cfg.WebPath != "" {
		url += cfg.WebPath + "/"
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"api/v1/auth/me", nil)
	if err != nil {
		return fmt.Errorf("create readiness request: %w", err)
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("probe local panel: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		return fmt.Errorf("panel authentication endpoint is not ready")
	}
	return nil
}
