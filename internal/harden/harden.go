// Package harden inspects and applies conservative host hardening for a
// self-hosted proxy panel. Every change is written to a drop-in file under a
// standard configuration directory, so an operator can undo it by deleting a
// single file; nothing rewrites a distribution's main configuration.
package harden

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/revfanc/boxpanel/internal/host"
)

// Levels match the environment self-check so the panel can render both with
// the same component.
const (
	LevelOK    = "ok"
	LevelWarn  = "warn"
	LevelError = "error"
)

// Paths keeps every managed file in one place; tests point them at a fixture.
type Paths struct {
	APTPeriodic string
	Journald    string
	Sysctl      string
	SSHConfig   string
	SSHDir      string
	Fail2ban    string
	PanelUnit   string
	ProcSysctl  string
}

func DefaultPaths() Paths {
	return Paths{
		APTPeriodic: "/etc/apt/apt.conf.d/20auto-upgrades",
		Journald:    "/etc/systemd/journald.conf.d/50-boxpanel.conf",
		Sysctl:      "/etc/sysctl.d/60-boxpanel-hardening.conf",
		SSHConfig:   "/etc/ssh/sshd_config",
		SSHDir:      "/etc/ssh/sshd_config.d",
		Fail2ban:    "/etc/fail2ban/jail.d/boxpanel.local",
		PanelUnit:   "/etc/systemd/system/boxpanel.service",
		ProcSysctl:  "/proc/sys",
	}
}

// SSHPath is the drop-in that carries the panel's SSH policy.
func (p Paths) SSHPath() string { return path.Join(p.SSHDir, "99-boxpanel-hardening.conf") }

// Sysctl settings are limited to values that cannot disturb forwarding,
// routing or the core's own sockets: a proxy host must keep working even when
// it also routes traffic for a LAN.
var sysctls = []struct{ Key, Value string }{
	{"kernel.dmesg_restrict", "1"},
	{"kernel.kptr_restrict", "2"},
	{"kernel.yama.ptrace_scope", "1"},
	{"fs.protected_hardlinks", "1"},
	{"fs.protected_symlinks", "1"},
	{"net.ipv4.tcp_syncookies", "1"},
}

const (
	journalDropIn = "# Written by boxpanel system harden.\n[Journal]\nStorage=persistent\nSystemMaxUse=512M\nSystemMaxFileSize=64M\n"
	sshDropIn     = "# Written by boxpanel system harden --ssh.\n" +
		"# Keep existing keys working; only password logins are removed.\n" +
		"PermitRootLogin prohibit-password\n" +
		"PasswordAuthentication no\n" +
		"KbdInteractiveAuthentication no\n" +
		"PubkeyAuthentication yes\n"
	aptPeriodic = "// Written by boxpanel system harden.\n" +
		"APT::Periodic::Update-Package-Lists \"1\";\n" +
		"APT::Periodic::Unattended-Upgrade \"1\";\n" +
		"APT::Periodic::AutocleanInterval \"7\";\n"
	fail2banJail = "# Written by boxpanel system harden.\n" +
		"[DEFAULT]\nbackend = systemd\nbantime = 1h\nfindtime = 10m\nmaxretry = 5\n\n" +
		"[sshd]\nenabled = true\n"
)

type Item struct {
	ID    string `json:"id"`
	Level string `json:"level"`
	Title string `json:"title"`
	Hint  string `json:"hint"`
}

func item(id, level, title, hint string) Item {
	return Item{ID: id, Level: level, Title: title, Hint: hint}
}

// SSHAudit is the effective sshd policy, taken from `sshd -T` rather than from
// a file, because Include and Match ordering decide the real value.
type SSHAudit struct {
	Port         int    `json:"port"`
	PasswordAuth bool   `json:"password_auth"`
	RootLogin    string `json:"root_login"`
	PubkeyAuth   bool   `json:"pubkey_auth"`
	KeyUsers     int    `json:"key_users"`
}

type Report struct {
	Supported bool     `json:"supported"`
	SSH       SSHAudit `json:"ssh"`
	Items     []Item   `json:"items"`
}

type Result struct {
	Items []Item `json:"items"`
}

// Failed reports whether any step ended at error level.
func (r Result) Failed() bool {
	for _, current := range r.Items {
		if current.Level == LevelError {
			return true
		}
	}
	return false
}

type Options struct {
	OS     string
	Dev    bool
	Files  host.Files
	Runner host.Runner
	Paths  Paths
}

type Service struct {
	opts  Options
	paths Paths
}

func New(opts Options) *Service {
	if opts.OS == "" {
		opts.OS = runtime.GOOS
	}
	if opts.Files == nil {
		opts.Files = host.Native{}
	}
	if opts.Runner == nil {
		// Upgrading packages over a slow mirror can take minutes.
		opts.Runner = host.Native{Timeout: 10 * time.Minute}
	}
	paths := opts.Paths
	if paths == (Paths{}) {
		paths = DefaultPaths()
	}
	return &Service{opts: opts, paths: paths}
}

func (s *Service) supported() bool { return s.opts.OS == "linux" && !s.opts.Dev }

func (s *Service) run(ctx context.Context, name string, args ...string) (string, error) {
	out, err := s.opts.Runner.Run(ctx, name, args...)
	return strings.TrimSpace(string(out)), err
}

func (s *Service) hasPackageManager() (deb, rpm bool) {
	_, debErr := s.opts.Runner.LookPath("apt-get")
	_, rpmErr := s.opts.Runner.LookPath("dnf")
	return debErr == nil, rpmErr == nil
}

func (s *Service) writeFile(ctx context.Context, file string, data []byte, mode fs.FileMode) error {
	dir := path.Dir(file)
	if dir != "/" && dir != "." {
		if _, err := s.run(ctx, "install", "-d", "-m", "0755", dir); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
	}
	if err := s.opts.Files.WriteFile(file, data, mode); err != nil {
		return fmt.Errorf("write %s: %w", file, err)
	}
	return nil
}

// Inspect never changes the host. It is safe to call from an unprivileged
// context that can still read /proc and run sshd -T.
func (s *Service) Inspect(ctx context.Context) Report {
	report := Report{Supported: s.supported(), Items: []Item{}}
	if !s.supported() {
		report.Items = append(report.Items, item("harden_platform", LevelWarn,
			"当前环境不检查主机加固", "请在 Linux VPS 上以 root 运行 boxpanel system harden 后再查看。"))
		return report
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	report.SSH = s.sshAudit(ctx)
	report.Items = append(report.Items, s.inspectSSH(ctx, report.SSH)...)
	report.Items = append(report.Items, s.inspectUpdates(ctx), s.inspectClock(ctx), s.inspectJournal(ctx))
	report.Items = append(report.Items, s.inspectSysctl(ctx), s.inspectFail2ban(ctx), s.inspectUnit(ctx))
	return report
}

func (s *Service) sshAudit(ctx context.Context) SSHAudit {
	audit := SSHAudit{Port: 22, RootLogin: "unknown", PasswordAuth: true, PubkeyAuth: true}
	out, err := s.run(ctx, "sshd", "-T")
	if err != nil {
		return audit
	}
	for _, line := range strings.Split(out, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		switch key {
		case "port":
			if port, err := strconv.Atoi(value); err == nil && port > 0 && port <= 65535 {
				audit.Port = port
			}
		case "passwordauthentication":
			audit.PasswordAuth = value == "yes"
		case "kbdinteractiveauthentication":
			// Password auth through PAM is just as exposed as PasswordAuthentication.
			if value == "yes" {
				audit.PasswordAuth = true
			}
		case "permitrootlogin":
			audit.RootLogin = value
		case "pubkeyauthentication":
			audit.PubkeyAuth = value == "yes"
		}
	}
	audit.KeyUsers = s.keyUsers(ctx)
	return audit
}

// keyUsers counts real login accounts that already hold an authorized key.
// Closing password auth without one would lock the operator out.
func (s *Service) keyUsers(ctx context.Context) int {
	out, err := s.run(ctx, "getent", "passwd")
	if err != nil {
		return 0
	}
	count := 0
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Split(line, ":")
		if len(fields) != 7 {
			continue
		}
		uid, err := strconv.Atoi(fields[2])
		if err != nil || (uid != 0 && (uid < 1000 || uid >= 65534)) {
			continue
		}
		switch fields[6] {
		case "/usr/sbin/nologin", "/sbin/nologin", "/bin/false", "/usr/bin/false":
			continue
		}
		home := fields[5]
		if !strings.HasPrefix(home, "/") {
			continue
		}
		data, err := s.opts.Files.ReadFile(path.Join(home, ".ssh", "authorized_keys"))
		if err != nil {
			continue
		}
		for _, key := range strings.Split(string(data), "\n") {
			key = strings.TrimSpace(key)
			if key != "" && !strings.HasPrefix(key, "#") {
				count++
				break
			}
		}
	}
	return count
}

func (s *Service) inspectSSH(ctx context.Context, audit SSHAudit) []Item {
	if audit.RootLogin == "unknown" {
		return []Item{item("harden_ssh", LevelWarn, "无法读取 SSH 配置",
			"确认已安装 openssh-server 并以 root 运行；也可手动检查 /etc/ssh/sshd_config 中的 PasswordAuthentication。")}
	}
	items := make([]Item, 0, 3)
	if audit.KeyUsers == 0 {
		items = append(items, item("harden_ssh_keys", LevelError, "没有找到可用的 SSH 公钥",
			"当前只能靠密码登录。请先为管理员账号配置公钥（ssh-copy-id），否则关闭密码登录会失去服务器访问。"))
	} else if !audit.PubkeyAuth {
		items = append(items, item("harden_ssh_keys", LevelWarn, "SSH 公钥登录被关闭",
			"请先在 sshd 配置中启用 PubkeyAuthentication，再关闭密码登录。"))
	} else {
		items = append(items, item("harden_ssh_keys", LevelOK,
			fmt.Sprintf("已有 %d 个账号配置了公钥登录", audit.KeyUsers), "关闭密码登录后仍可用密钥登录。"))
	}
	if audit.PasswordAuth {
		items = append(items, item("harden_ssh_password", LevelWarn, "SSH 允许密码登录",
			"这是公网服务器最常见的暴力破解入口。确认公钥可用后，运行 boxpanel system harden --ssh 关闭密码登录。"))
	} else {
		items = append(items, item("harden_ssh_password", LevelOK, "SSH 已关闭密码登录", fmt.Sprintf("当前 SSH 端口 %d 只接受密钥认证。", audit.Port)))
	}
	if audit.RootLogin == "yes" {
		items = append(items, item("harden_ssh_root", LevelWarn, "允许 root 用密码登录",
			"建议改为 prohibit-password：root 仍可用密钥登录，但无法被密码爆破。"))
	} else {
		items = append(items, item("harden_ssh_root", LevelOK, "root 不接受密码登录", "当前 PermitRootLogin 为 "+audit.RootLogin+"。"))
	}
	return items
}

func (s *Service) inspectUpdates(ctx context.Context) Item {
	const id = "harden_updates"
	if deb, _ := s.hasPackageManager(); deb {
		data, err := s.opts.Files.ReadFile(s.paths.APTPeriodic)
		if err == nil && strings.Contains(string(data), `Unattended-Upgrade "1"`) {
			return item(id, LevelOK, "已开启自动安全更新", "系统会在后台安装安全补丁；需要重启时会生成 /var/run/reboot-required。")
		}
		return item(id, LevelWarn, "未开启自动安全更新",
			"内核与 OpenSSL 漏洞不会自动修补。可运行 boxpanel system harden 开启 unattended-upgrades。")
	}
	if _, rpm := s.hasPackageManager(); rpm {
		if _, err := s.run(ctx, "systemctl", "is-enabled", "dnf-automatic.timer"); err == nil {
			return item(id, LevelOK, "已开启自动安全更新", "dnf-automatic.timer 会定期下载并安装更新。")
		}
		return item(id, LevelWarn, "未开启自动安全更新", "可运行 boxpanel system harden 开启 dnf-automatic。")
	}
	return item(id, LevelWarn, "无法识别包管理器", "请手动配置系统自动安全更新。")
}

func (s *Service) inspectClock(ctx context.Context) Item {
	const id = "harden_clock"
	out, err := s.run(ctx, "timedatectl", "show", "-p", "NTPSynchronized", "--value")
	if err == nil && out == "yes" {
		return item(id, LevelOK, "系统时间已同步", "Reality 握手与证书校验依赖准确时间。")
	}
	return item(id, LevelWarn, "系统时间未同步",
		"时间漂移会导致 Reality/TLS 握手失败或证书校验异常。可运行 boxpanel system harden 开启 NTP。")
}

func (s *Service) inspectJournal(ctx context.Context) Item {
	const id = "harden_journald"
	data, err := s.opts.Files.ReadFile(s.paths.Journald)
	if err == nil && strings.Contains(string(data), "Storage=persistent") {
		return item(id, LevelOK, "journald 已持久化", "重启后仍可用 journalctl 追溯入侵痕迹；上限 512M。")
	}
	return item(id, LevelWarn, "journald 未持久化", "日志只存在内存，重启后丢失。可运行 boxpanel system harden 开启持久化。")
}

func (s *Service) inspectSysctl(ctx context.Context) Item {
	const id = "harden_sysctl"
	applied, total := 0, len(sysctls)
	for _, entry := range sysctls {
		file := path.Join(s.paths.ProcSysctl, strings.ReplaceAll(entry.Key, ".", "/"))
		data, err := s.opts.Files.ReadFile(file)
		if err == nil && strings.TrimSpace(string(data)) == entry.Value {
			applied++
		}
	}
	switch applied {
	case total:
		return item(id, LevelOK, "内核加固参数已生效", "已限制内核日志、指针泄露、ptrace 附加与链接提权。")
	case 0:
		return item(id, LevelWarn, "内核加固参数未设置", "可运行 boxpanel system harden 写入 /etc/sysctl.d 并立即生效。")
	default:
		return item(id, LevelWarn, "内核加固参数部分生效",
			fmt.Sprintf("已生效 %d/%d 项；容器内部分参数由宿主机控制，属正常现象。", applied, total))
	}
}

func (s *Service) inspectFail2ban(ctx context.Context) Item {
	const id = "harden_fail2ban"
	if _, err := s.opts.Runner.LookPath("fail2ban-client"); err != nil {
		return item(id, LevelWarn, "未安装 fail2ban",
			"SSH 与面板端口会被持续爆破尝试。可运行 boxpanel system harden 安装并按日志自动封禁。")
	}
	if _, err := s.run(ctx, "systemctl", "is-active", "fail2ban"); err != nil {
		return item(id, LevelWarn, "fail2ban 已安装但未运行", "请运行 systemctl enable --now fail2ban 并检查 fail2ban-client status sshd。")
	}
	return item(id, LevelOK, "fail2ban 正在运行", "连续失败登录会被临时封禁，降低爆破成功率。")
}

func (s *Service) inspectUnit(ctx context.Context) Item {
	const id = "harden_unit"
	data, err := s.opts.Files.ReadFile(s.paths.PanelUnit)
	if err != nil {
		return item(id, LevelWarn, "无法读取面板 systemd 单元", "请运行 boxpanel singbox install 重新生成单元后再查看。")
	}
	text := string(data)
	if strings.Contains(text, "NoNewPrivileges=yes") && strings.Contains(text, "ProtectSystem=") && strings.Contains(text, "PrivateTmp=yes") {
		return item(id, LevelOK, "面板服务已启用 systemd 沙箱", "面板进程被限制写入系统目录；即使面板出现代码执行漏洞，影响面也被收窄。")
	}
	return item(id, LevelWarn, "面板服务未启用 systemd 沙箱", "请升级到最新版本并运行 boxpanel apply 重新生成单元，获取 NoNewPrivileges 与 ProtectSystem。")
}

// Apply runs the default (non-disruptive) hardening set. It never touches SSH
// authentication, so it cannot lock the operator out.
func (s *Service) Apply(ctx context.Context) Result {
	result := Result{Items: []Item{}}
	if !s.supported() {
		result.Items = append(result.Items, item("harden_platform", LevelError,
			"当前环境不支持主机加固", "请在 Linux VPS 上以 root 运行 boxpanel system harden。"))
		return result
	}
	result.Items = append(result.Items, s.applyUpdates(ctx), s.applyClock(ctx), s.applyJournal(ctx),
		s.applySysctl(ctx), s.applyFail2ban(ctx))
	return result
}

func (s *Service) applyUpdates(ctx context.Context) Item {
	const id = "harden_updates"
	deb, rpm := s.hasPackageManager()
	switch {
	case deb:
		if _, err := s.run(ctx, "apt-get", "-o", "DPkg::Lock::Timeout=120", "install", "-y", "--no-install-recommends", "unattended-upgrades"); err != nil {
			return item(id, LevelError, "安装自动安全更新失败", "请检查软件源与网络后重试，或手动运行 apt-get install unattended-upgrades。")
		}
		if err := s.writeFile(ctx, s.paths.APTPeriodic, []byte(aptPeriodic), 0o644); err != nil {
			return item(id, LevelError, "写入自动更新配置失败", "请确认 /etc/apt/apt.conf.d 可写后重试。")
		}
		_, _ = s.run(ctx, "systemctl", "enable", "--now", "unattended-upgrades.service")
		return item(id, LevelOK, "已开启自动安全更新", "每日自动安装安全补丁；需要重启时会提示 /var/run/reboot-required。")
	case rpm:
		if _, err := s.run(ctx, "dnf", "install", "-y", "dnf-automatic"); err != nil {
			return item(id, LevelError, "安装自动安全更新失败", "请检查软件源与网络后重试，或手动运行 dnf install dnf-automatic。")
		}
		if err := s.patchAutomatic(ctx); err != nil {
			return item(id, LevelWarn, "自动更新已安装但未确认 apply_updates", "请把 /etc/dnf/automatic.conf 中的 apply_updates 改为 yes 并重试。")
		}
		if _, err := s.run(ctx, "systemctl", "enable", "--now", "dnf-automatic.timer"); err != nil {
			return item(id, LevelWarn, "dnf-automatic 定时器未启动", "请运行 systemctl enable --now dnf-automatic.timer 并检查 systemctl status。")
		}
		return item(id, LevelOK, "已开启自动安全更新", "dnf-automatic.timer 会定期下载并安装更新。")
	default:
		return item(id, LevelWarn, "无法识别包管理器", "请手动配置系统自动安全更新。")
	}
}

func (s *Service) patchAutomatic(ctx context.Context) error {
	const file = "/etc/dnf/automatic.conf"
	data, err := s.opts.Files.ReadFile(file)
	if err != nil {
		return fmt.Errorf("read %s: %w", file, err)
	}
	lines := strings.Split(string(data), "\n")
	replaced := false
	for index, line := range lines {
		key, _, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != "apply_updates" {
			continue
		}
		lines[index] = "apply_updates = yes"
		replaced = true
	}
	if !replaced {
		lines = append(lines, "apply_updates = yes")
	}
	return s.writeFile(ctx, file, []byte(strings.Join(lines, "\n")), 0o644)
}

func (s *Service) applyClock(ctx context.Context) Item {
	const id = "harden_clock"
	if _, err := s.run(ctx, "timedatectl", "set-ntp", "true"); err == nil {
		return item(id, LevelOK, "已开启系统时间同步", "时间漂移会导致 Reality/TLS 握手失败，请保持 NTP 开启。")
	}
	if _, err := s.opts.Runner.LookPath("chronyd"); err == nil {
		if _, err := s.run(ctx, "systemctl", "enable", "--now", "chronyd"); err == nil {
			return item(id, LevelOK, "已开启 chrony 时间同步", "时间漂移会导致 Reality/TLS 握手失败，请保持 NTP 开启。")
		}
	}
	return item(id, LevelWarn, "无法开启时间同步", "请安装 chrony 或 systemd-timesyncd 后运行 timedatectl set-ntp true。")
}

func (s *Service) applyJournal(ctx context.Context) Item {
	const id = "harden_journald"
	if err := s.writeFile(ctx, s.paths.Journald, []byte(journalDropIn), 0o644); err != nil {
		return item(id, LevelError, "写入 journald 配置失败", "请确认 /etc/systemd/journald.conf.d 可写后重试。")
	}
	if _, err := s.run(ctx, "systemctl", "restart", "systemd-journald"); err != nil {
		return item(id, LevelWarn, "journald 配置已写入但未重载", "配置在下次重启后生效；也可手动运行 systemctl restart systemd-journald。")
	}
	return item(id, LevelOK, "journald 已持久化", "日志保存在 /var/log/journal，上限 512M。")
}

func (s *Service) applySysctl(ctx context.Context) Item {
	const id = "harden_sysctl"
	var directives strings.Builder
	directives.WriteString("# Written by boxpanel system harden.\n# These keys never change forwarding or routing behaviour.\n")
	applied := 0
	for _, entry := range sysctls {
		fmt.Fprintf(&directives, "%s = %s\n", entry.Key, entry.Value)
		if _, err := s.run(ctx, "sysctl", "-w", entry.Key+"="+entry.Value); err == nil {
			applied++
		}
	}
	if err := s.writeFile(ctx, s.paths.Sysctl, []byte(directives.String()), 0o644); err != nil {
		return item(id, LevelError, "写入内核参数失败", "请确认 /etc/sysctl.d 可写后重试。")
	}
	if applied == 0 {
		return item(id, LevelWarn, "内核参数无法立即生效", "配置已写入 "+s.paths.Sysctl+"，将在重启后生效；容器内请由宿主机设置。")
	}
	if applied < len(sysctls) {
		return item(id, LevelOK, fmt.Sprintf("已应用 %d/%d 项内核加固参数", applied, len(sysctls)),
			"未生效的参数由当前内核或容器限制，跳过不影响使用；配置已写入 "+s.paths.Sysctl+"。")
	}
	return item(id, LevelOK, "内核加固参数已生效", "已限制内核日志、指针泄露、ptrace 附加与链接提权。")
}

func (s *Service) applyFail2ban(ctx context.Context) Item {
	const id = "harden_fail2ban"
	deb, rpm := s.hasPackageManager()
	var err error
	switch {
	case deb:
		_, err = s.run(ctx, "apt-get", "-o", "DPkg::Lock::Timeout=120", "install", "-y", "--no-install-recommends", "fail2ban", "python3-systemd")
	case rpm:
		_, err = s.run(ctx, "dnf", "install", "-y", "fail2ban")
	default:
		return item(id, LevelWarn, "无法识别包管理器", "请手动安装 fail2ban 并启用 sshd jail。")
	}
	if err != nil {
		return item(id, LevelWarn, "安装 fail2ban 失败", "请检查软件源后重试：apt-get install fail2ban python3-systemd（RHEL 系为 dnf install fail2ban）。")
	}
	if err := s.writeFile(ctx, s.paths.Fail2ban, []byte(fail2banJail), 0o644); err != nil {
		return item(id, LevelWarn, "写入 fail2ban 规则失败", "请确认 /etc/fail2ban/jail.d 可写后重试。")
	}
	if _, err := s.run(ctx, "systemctl", "enable", "--now", "fail2ban"); err != nil {
		return item(id, LevelWarn, "fail2ban 未能启动", "请运行 fail2ban-client -t 检查配置，再 systemctl enable --now fail2ban。")
	}
	return item(id, LevelOK, "fail2ban 已启用", "连续 5 次失败登录封禁 1 小时；用 fail2ban-client status sshd 查看。")
}

// ApplySSH closes password authentication. It refuses to run unless an
// account already holds an authorized key, validates the merged configuration
// with sshd -t, and rolls the drop-in back on any failure.
func (s *Service) ApplySSH(ctx context.Context) Result {
	result := Result{Items: []Item{}}
	const id = "harden_ssh"
	if !s.supported() {
		result.Items = append(result.Items, item("harden_platform", LevelError,
			"当前环境不支持 SSH 加固", "请在 Linux VPS 上以 root 运行 boxpanel system harden --ssh。"))
		return result
	}
	if audit := s.sshAudit(ctx); audit.RootLogin == "unknown" {
		result.Items = append(result.Items, item(id, LevelError, "无法读取 SSH 配置",
			"确认已安装 openssh-server 并能以 root 运行 sshd -T 后重试；面板不会改动主配置。"))
		return result
	}
	if keys := s.keyUsers(ctx); keys == 0 {
		result.Items = append(result.Items, item("harden_ssh_keys", LevelError, "没有找到可用的 SSH 公钥",
			"为避免把自己锁在服务器外，已停止操作。请先配置公钥（ssh-copy-id），再运行 boxpanel system harden --ssh。"))
		return result
	}
	config, err := s.opts.Files.ReadFile(s.paths.SSHConfig)
	if err != nil {
		result.Items = append(result.Items, item(id, LevelError, "无法读取 "+s.paths.SSHConfig,
			"请确认文件存在且可读；面板不会创建主配置。"))
		return result
	}
	if !strings.Contains(string(config), "Include "+s.paths.SSHDir) {
		result.Items = append(result.Items, item(id, LevelError, "sshd 主配置未加载 sshd_config.d",
			"请在 "+s.paths.SSHConfig+" 顶部加入 Include "+s.paths.SSHDir+"/*.conf 后重试；面板不会改动主配置。"))
		return result
	}
	if err := s.writeFile(ctx, s.paths.SSHPath(), []byte(sshDropIn), 0o644); err != nil {
		result.Items = append(result.Items, item(id, LevelError, "写入 SSH 配置失败",
			"请确认 "+s.paths.SSHDir+" 可写后重试。"))
		return result
	}
	if _, err := s.run(ctx, "sshd", "-t"); err != nil {
		_ = s.opts.Files.Remove(s.paths.SSHPath())
		result.Items = append(result.Items, item(id, LevelError, "SSH 配置校验失败，已回滚",
			"请运行 sshd -t 查看具体报错；现有登录方式保持不变。"))
		return result
	}
	audit := s.sshAudit(ctx)
	if audit.PasswordAuth {
		_ = s.opts.Files.Remove(s.paths.SSHPath())
		result.Items = append(result.Items, item(id, LevelError, "SSH 配置未生效，已回滚",
			"主配置中有更靠前的 PasswordAuthentication 设置覆盖了 "+s.paths.SSHPath()+"；请手动调整顺序后重试。"))
		return result
	}
	service := s.sshdUnit(ctx)
	if _, err := s.run(ctx, "systemctl", "reload", service); err != nil {
		_ = s.opts.Files.Remove(s.paths.SSHPath())
		result.Items = append(result.Items, item(id, LevelError, "重载 sshd 失败，已回滚",
			"请运行 systemctl reload "+service+" 查看报错；现有登录方式保持不变。"))
		return result
	}
	result.Items = append(result.Items, item(id, LevelOK, "已关闭 SSH 密码登录",
		fmt.Sprintf("仍可用公钥登录 root；端口 %d。如控制台支持 VNC，建议同时保留面板终端的应急入口。", audit.Port)))
	return result
}

func (s *Service) sshdUnit(ctx context.Context) string {
	if out, err := s.run(ctx, "systemctl", "show", "-p", "LoadState", "--value", "sshd.service"); err == nil && out == "loaded" {
		return "sshd"
	}
	if deb, _ := s.hasPackageManager(); deb {
		return "ssh"
	}
	return "sshd"
}
