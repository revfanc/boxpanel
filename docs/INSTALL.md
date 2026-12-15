# 一键安装 / CLI / 发布规格

## 1. 用户视角

```bash
bash <(curl -fsSL https://raw.githubusercontent.com/revfanc/boxpanel/main/scripts/install.sh)
```

> 仓库地址在脚本顶部定义为变量 `REPO="${BOXPANEL_REPO:-revfanc/boxpanel}"`，可通过环境变量覆盖（便于 fork 测试）。

首次初始化时立即打印并保存以下凭证（密码仅此一次；后续步骤失败也不会丢失这次输出）；
安装结束再次用 `boxpanel info` 显示地址和用户名，忘记密码用 `reset-admin`：

```
✅ boxpanel 安装完成
面板地址: https://1.2.3.4:23456/k3m9x2p7q1ab/
用户名:   admin-7fq2
密码:     xxxxxxxxxxxxxxxx
面板证书: ACME 证书（若申请未完成或失败，则明确显示自签证书和下一步提示）
请确认云服务商安全组已放行 TCP 23456 和 TCP 80。
地址不对时可运行 boxpanel set-host 你的公网IPv4或域名 修正（请替换示例占位内容）。
```

## 2. `scripts/install.sh` 行为

子命令：`install`（默认）、`update`、`uninstall`；选项 `--non-interactive`、
`--version <tag>`、`--port <n>`、`--harden`、`--harden-ssh`、`--yes`、`--purge`、`--dry-run`、`--help`。

install 流程：

1. 必须 root；`set -euo pipefail`；所有步骤打印 `[1/8]` 形式的进度。
2. 检测系统：Debian 11+/Ubuntu 20.04+/CentOS Stream 9/Rocky/Alma 8+/Alpine(后期)；架构 `amd64|arm64`（其他直接报错并说明）；需要 systemd。
3. 安装依赖：`curl tar ca-certificates coreutils`、`iproute2`（RHEL 系为 `iproute`）、`kmod`；
   没有 nft 时必须安装 `nftables`（T7.1c 内核流量计数必需，即使已有 iptables/ip6tables），不自动启用防火墙。
4. 从 GitHub Release 下载 `boxpanel-linux-{arch}.tar.gz` 与 `checksums.txt`，**sha256 校验**后安装到 `/usr/local/bin/boxpanel`。
5. 调用 `boxpanel init --port <随机或指定>`：初始化 DB、生成 web_path/sub_path/管理员账号/自签证书、探测公网 IP。
6. 调用 `boxpanel singbox install --preserve-version`：首次下载锁定版本，重装时保留 DB 已记录版本，必须通过官方校验文件或资产 API 的 SHA-256；
   缺少摘要时失败，不再允许仅结构/版本检查的兜底。单元仍由 Go 模板生成。
7. 调用 `boxpanel apply` 完成首次配置校验/生效，再调用 `boxpanel system firewall-open`，
   enable 两个单元并 restart 面板；同时确认服务 active 与本机 HTTPS 就绪。
8. 询问是否开启 BBR（非交互模式默认开启），输出 §1 的信息。
9. 仅当显式传入 `--harden` 时，调用 `boxpanel system harden` 做可选主机加固；`--harden-ssh`
   在加固后额外关闭 SSH 密码登录，交互模式下先二次确认。加固失败不会中断安装，
   也不会影响已就绪的面板，只需按输出提示（或面板「设置 → 主机」的只读检查）重试。

update：主控缺少 nft 时先补齐系统依赖，然后下载新版 boxpanel → 校验 → 同目录原子替换 → `systemctl restart boxpanel` → 检查就绪。
主控检查本机 HTTPS，节点检查受管内核，节点升级跳过系统依赖安装。
脚本不初始化/重置 DB、不安装/升级 sing-box；`serve` 仍按既有约定迁移 DB 并执行 Startup/Apply，
因此“不动 DB 与 sing-box”不表示阻止正常启动时的重新生效。失败尝试恢复旧二进制并重启，
不回退数据库迁移、不声称整机事务回滚；旧版也无法启动时提示检查数据库兼容性和 journal。
v0.9.0 使用旧版出口结构的数据库无法直接升级到 v1.0.x。请备份旧数据、记录需要重建的配置，
再重装并重新配置。启动失败的具体兼容性提示见 `journalctl -u boxpanel`。

uninstall：二次确认 → 停服务、删单元 → 清防火墙规则与端口跳跃规则 → 询问是否保留 `/etc/boxpanel`（默认保留，提示路径）。

脚本要求：幂等（重复执行 install 等于检测到已安装后提示改用 update）；`shellcheck` 无警告；不依赖 bash 4 以外的特性。

### T6.10 系统包管理锁等待

依赖安装遇到 apt/dnf 的锁占用时，每 5 秒重试，单条包管理操作的等待窗口最多 300 秒。
等待期间提示「系统正在自动更新软件，请稍候」，超时建议等待更新结束、检查 apt-daily/dnf
服务状态后重跑；不删除锁文件、不 kill 占锁进程。非锁错误立即失败并提示检查软件源、网络及包管理器。

apt update 的 lists 锁及 archives 锁并不都受
[`DPkg::Lock::Timeout`](https://github.com/Debian/apt/blob/main/apt-pkg/deb/debsystem.cc) 控制
（[APT 官方问题记录](https://bugs.debian.org/1069167)）。因此统一使用外层 300 秒有界重试，
显式 `DPkg::Lock::Timeout=0` 避免内部等待与外层窗口相加，并以 `LC_ALL=C` 的锁错误判定是否重试。
dnf 使用官方 [`exit_on_lock=True`](https://dnf.readthedocs.io/en/latest/conf_ref.html#exit-on-lock)
避免无限内置等待，进入同一重试窗口。离线测试覆盖 update/install 锁、释放后成功、apt/dnf
持续占锁超时及非锁失败；sleep 使用替身，不实际等待五分钟、不操作宿主包管理器。

### T6.1 参数、重试与验证边界

- 脚本兼容 macOS 自带 Bash 3.2 进行离线测试，真正安装仅支持 Linux/systemd + root。
  支持 Debian 11+、Ubuntu 20.04+、CentOS Stream 9+、Rocky/AlmaLinux 8+，仅 amd64/arm64。
  非 root、非 systemd、旧系统和其他架构在下载/修改前拒绝；Alpine 仍留待后续。
- 非 TTY 输入自动采用非交互模式。非交互安装默认尝试 BBR；不可用时保留可用面板并提示在自检中重试。
  非交互卸载必须显式 `--yes`，默认保留数据；只有 `--purge` 明确授权删除数据。交互卸载会确认停止连接，
  再询问是否永久删除数据（默认否）。不卸载系统依赖、不关闭 BBR，以免影响其他服务。
- `--version` 接受 `vX.Y.Z` 及 `vX.Y.Z-rc.N` 等预发布 tag。省略时只解析一次 GitHub latest 的最终 tag，
  随后两个资产都从同一个固定 tag 下载，避免发布切换造成版本混用；没有稳定 Release 时请显式指定 rc tag。
  下载仅 HTTPS，重定向也必须 HTTPS，有连接/总超时与有限重试；校验文件至多 1 MiB，包至多 128 MiB。
  `checksums.txt` 必须恰有一条匹配文件名的 64 位 SHA-256（支持普通和 `*filename` 格式）。
  哈希通过后检查 tar 只含根目录普通文件 `boxpanel`，拒绝链接、目录、重复/额外条目，再执行 `version`
  核对 tag；通过前不替换旧二进制。checksum/Release 元数据经 HTTPS 获取，不递归校验校验清单自身。
- 安装器固定使用 §3/§4 的生产默认路径，并向每个 CLI 调用显式导出一致的路径环境变量，
  不接受继承环境中不一致的路径覆盖；复杂自定义部署请直接使用 CLI。
  `BOXPANEL_REPO` 可覆盖 fork，`BOXPANEL_PUBLIC_IP` 可传给 init，shell 不解析 DB、不生成凭证/证书/配置/防火墙规则。
- `/run/boxpanel-installer.lock` 互斥 install/update/uninstall；正常退出或信号清理锁与下载/staging 临时文件。
  SIGKILL/断电遗留锁需确认没有安装进程后手动删除。`/etc/boxpanel/.installing` 记录安装未完成；
  重跑 install 续接，已初始化的 DB 跳过 init；init 自身仍拒绝覆盖已有业务数据。
  重复成功 install 只显示 info 并提示 update，相同二进制 update 不重启，重复 uninstall 不报不存在错误。
- 卸载停止/禁用两个服务后调用 Go CLI 清理规则；清理失败则保留单元、二进制和数据供重试。
  缺少 CLI 而仍有受管文件时拒绝盲删，提示先恢复安装；仅处理两个受管单元和受管二进制。
  保留数据后重新安装复用账号/证书。若已有配置但内核二进制缺失，只允许恢复 DB 记录的同版本内核；
  不以重装名义升级已有配置。`singbox install --preserve-version` 自动选择原版本；该选项不能与 `--version` 同用。
- 新 CLI `system ready` 用安装证书验证本机 127.0.0.1 HTTPS 的认证接口（预期 401），不走公网地址/代理。
  检查有效期、证书 SAN 与信任链，不使用 insecure；单次至多 2 秒。脚本在最多 30 轮中检查
  systemd active 和 HTTPS，并在一秒后复核，避免把进程启动中视为已就绪。
- `--dry-run` 只校验参数/发行版/架构并打印操作计划，不要求 root/systemd，不联网、不调用业务 CLI、
  不安装依赖、不写文件。它不能证明真实 systemd、防火墙或客户端连通性。
  `scripts/install_test.sh` 通过临时目录和 uname/id/curl/systemctl/CLI 替身覆盖成功、重复、失败续接、
  更新回退、卸载确认/保留/清除、下载失败、坏/重复/缺失摘要、版本不符、链接/多条目包与平台拒绝；
  真正运行 tar/SHA-256，不需要 bats、root、网络或 systemd。`make test` 自动执行。

```bash
bash scripts/install.sh install --non-interactive --version v0.1.0-rc.1 --port 23456
bash scripts/install.sh update --non-interactive --version v0.1.0-rc.2
bash scripts/install.sh uninstall --non-interactive --yes          # 保留数据
bash scripts/install.sh uninstall --non-interactive --yes --purge  # 明确删除数据
bash scripts/install_test.sh                                      # macOS/Linux 离线测试
shellcheck scripts/*.sh
```

## 3. CLI（`boxpanel` 二进制）

| 命令 | 作用 |
|---|---|
| `boxpanel serve` | 启动面板（systemd 用） |
| `boxpanel serve --dev` | 开发模式：`web_path=""`，HTTP，监听 127.0.0.1:2053，默认 DB 在 `./dev.db`；首次自动初始化并打印随机账号密码，不调用 systemctl |
| `boxpanel init [--port N]` | 首次初始化（已初始化则拒绝） |
| `boxpanel info` | 打印面板地址、用户名和角色（不打印密码） |
| `boxpanel set-host <IP\|域名>` | 修复节点/面板地址，打印新地址，并在 Linux/systemd 下尝试重启面板 |
| `boxpanel reset-admin` | 重置管理员用户名与密码并打印 |
| `boxpanel set port <N>` / `set path <p>` | 修改面板端口/路径并重启面板 |
| `boxpanel singbox install [--version v]` | 安装 sing-box；未生成配置时可切换稳定版本，已有配置时使用服务器状态页升级 |
| `boxpanel singbox status` | 版本、运行状态 |
| `boxpanel apply` | 重新生成并生效 sing-box 配置 |
| `boxpanel version` | |
| `boxpanel system firewall-open` | 读取 DB 面板端口并用既有防火墙适配器放行，记录可重放/清理的端口 |
| `boxpanel system firewall-cleanup` | 两个服务已停止时清理受管端口、跳跃规则和出口规则；保留 DB/配置/恢复记录 |
| `boxpanel system exit-guard` | systemd 启动 sing-box 前，从当前配置恢复出口端口的 nftables 公网源地址保护 |
| `boxpanel system bbr` | 复用 sysinfo.EnableBBR，不在 shell 写 sysctl |
| `boxpanel system ready` | 验证本机 HTTPS 认证接口已就绪，用于安装/更新存活检查 |
| `boxpanel system harden [--ssh]` | 可选主机加固：自动安全更新、NTP、journald 持久化、sysctl 加固项、fail2ban；`--ssh` 在确认已有公钥后关闭密码登录 |

T6.1 的 `system` 子命令支持已有数据/证书/内核路径参数，仅在 Linux 下工作，无开发 mock 成功。
`firewall-open` 在触碰防火墙前提交 `settings.panel_firewall_ports`（整数数组、去重），
保证部分失败仍能卸载清理；不改 schema。只有已登记的安装实例才在生产 serve 启动时重放当前面板端口。
保留历史端口便于清理，API 热切换端口仍遵守 T3.2 的手动放行约定；重启后登记并放行当前端口。
`firewall-cleanup` 复用 Apply 的进程锁/flock、DB 快照及 Firewall.Sync，合并 applied_firewall、
未完成 `.pending` 的前后计划和 panel_firewall_ports，目标为空；运行中服务、损坏恢复记录或
检测失败时拒绝清理。不重启来恢复 pending，不写 sing-box JSON，不删除恢复材料；重装后 Apply 可恢复。

### T10.2 可选主机加固

加固默认**不执行**：安装时加 `--harden`，或在服务器上运行 `boxpanel system harden`；
已有的面板可在「设置 → 主机」看到只读检查结果与下一步命令。各项配置的位置如下。RPM 系统会更新原有 DNF 配置中的 `[commands]` 段。

| 项目 | 写入位置 | 说明 |
|---|---|---|
| 自动安全更新 | `/etc/apt/apt.conf.d/20auto-upgrades`（apt）或 `/etc/dnf/automatic.conf` 和 `dnf-automatic.timer`（RPM） | 只装安全补丁，不自动重启 |
| 时间同步 | `timedatectl set-ntp true`，失败时回退 `chronyd` | Reality/TLS 握手与证书校验依赖准确时间 |
| 日志持久化 | `/etc/systemd/journald.conf.d/50-boxpanel.conf` | `Storage=persistent`，上限 512M |
| 内核加固 | `/etc/sysctl.d/60-boxpanel-hardening.conf` | dmesg/kptr/ptrace/链接保护/syncookies；**不改转发与路由** |
| fail2ban | `/etc/fail2ban/jail.d/boxpanel.local` | 校验、重载并确认 sshd jail 已运行，连续 5 次失败封禁 1 小时 |

运行 `boxpanel system harden --ssh` 会先执行基础加固，再处理 SSH。安装脚本确认后只调用一次组合命令。
SSH 加固通过 `sshd -t` 校验配置，并用 `sshd -T -C` 核对账号的生效认证策略和公钥文件。至少一个允许登录的账号需要有可解析的独立公钥。
保留已有的 root 登录限制。校验或重载失败时恢复原有 drop-in，新建的文件会被移除。
主机检查无法查看受保护的用户目录时会显示“无法确认”。请保持当前会话，用第二个 SSH 会话验证公钥。

不做的事：不改 SSH 端口、不动云安全组、不启用主机防火墙（避免与出口转发规则冲突）。
面板侧只读：`GET /system/check` 的 `hardening` 字段来自本机 `/proc`、`sshd -T` 与服务状态，
面板不会远程执行加固命令。

### T6.4 地址修复与证书信息

```bash
boxpanel set-host 203.0.113.8
boxpanel set-host panel.example.com --data-dir /etc/boxpanel
boxpanel set-host --data-dir /srv/boxpanel --db-path /srv/boxpanel/panel.db 2001:db8::8
```

- 将示例 IP/域名替换为本机实际公网地址。支持下表全部数据/证书路径参数及环境变量，
  参数可放在地址前后；显式参数优先于环境变量。数据库必须已初始化，缺失时不会新建。
  校验与 settings API 复用 `rules.ValidHost`：接受 ASCII 域名或裸 IPv4/IPv6，
  不接受 URL、端口、路径、IPv6 方括号/zone。此命令不联网探测或验证域名 DNS，需自行确认地址正确。
- 仅在事务中更新 `public_host`，保持端口、面板/订阅路径、TLS 策略及账号不变；成功后打印
  新面板 URL（IPv6 自动加方括号），不输出凭证。本机服务器记录在同一事务同步该地址。下一次订阅使用新地址，已导入客户端需更新订阅。
  不直接写 sing-box 配置；面板重启仍遵守正常 Startup/Apply 流程。
- CLI 与服务是不同进程，无法调用进程内通知；运行中的证书 worker 会在下一轮每分钟检查时
  发现主机变化，acme 模式自动重新签发，期间使用匹配新地址的自签备用证书。
  self_signed 模式保持自签。云安全组 TCP 80 和域名 A/AAAA 仍须正确配置，签发结果见设置页。
- 保存后提示 `执行 systemctl restart boxpanel 立即生效`，Linux 下通过已有 systemd 封装自动
  尝试重启 `boxpanel.service`。数据库已提交并释放事务后才重启；systemctl 缺失/失败时仅提示
  手动重试及查看 journal，地址不回滚、命令仍退出 0。保存失败退出非零且不尝试重启。
  自定义路径应与该服务使用的路径一致；非 Linux 不调用系统命令，非 systemd 部署可重启
  同路径的面板进程，或等待 worker 检查。`--dev` 使用已有开发路径规则且不重启服务。
- `info` 显示角色（默认 `master`，预留 `agent`）及已记录的实际证书类型、签发者和 UTC RFC3339 到期时间。
  信任提示以运行中 worker 持久化的 directory 为准，不受调用 `info` 的 shell 环境变量影响；
  只有已记录来源不是 LE 正式 directory 的 ACME 证书才提示 staging/自定义 CA 信任问题。
  来源缺失则提示核对/重新申请，不推断为 staging；尚无证书状态时显示自签备用说明。
  安装结束和重复安装提示均提供 `set-host` 修复入口。

### T1.2 初始化、路径与启动约定

`init`、`info`、`reset-admin`、`set-host`、`serve` 均支持以下路径参数；优先级是显式参数 > 环境变量 > 默认值。
不要求 root，只需目录可写且监听端口可用。

| 参数 | 环境变量 | 默认值 |
|---|---|---|
| `--data-dir` | `BOXPANEL_DATA_DIR` | `/etc/boxpanel` |
| `--db-path` | `BOXPANEL_DB_PATH` | `<data-dir>/boxpanel.db` |
| `--cert-file` | `BOXPANEL_CERT_FILE` | `<data-dir>/certs/panel.crt` |
| `--key-file` | `BOXPANEL_KEY_FILE` | `<data-dir>/certs/panel.key` |

- `init --port N` 指定端口；省略时用 `crypto/rand` 在 10000–60000 中选择当前可绑定的端口。
  检测后立即释放端口，不保证后续启动时仍空闲；占用时 `serve` 报错并提示更换 `--port`。
- `init --public-ip IP` / `BOXPANEL_PUBLIC_IP` 跳过网络探测，支持 IPv4/IPv6；本机验证用 `127.0.0.1`。
  未指定时按 CONFIG.md §6 探测，失败不猜测地址，提示显式传入 IP。
- 初始化创建随机 12 位 web_path/sub_path、`admin-` 加 8 位随机用户名、24 字节随机密码
  （base64url），仅存 Argon2id 哈希。账号、默认设置在同一 DB 事务提交；已有任何业务数据则拒绝，
  不覆盖已有账号、设置或证书。正常失败回滚 DB 并清理本次新建证书；中断遗留的证书需保留备份，
  再用新的 `--cert-file` / `--key-file` 路径重试。
- 自签证书使用 ECDSA P-256，有效期一年，SAN 包含指定或探测到的 IP。新目录权限为 `0700`，
  DB、证书与私钥为 `0600`。仅持久化业务设置，覆盖的文件路径由每次命令参数/环境变量提供。
- 普通 `serve` 必须先初始化，从 DB 读取 `web_port`、`web_path`、`public_host`、`panel_tls_mode`；
  默认在所有接口提供 HTTPS（TLS 1.2+）。支持 `--listen-host IP` / `BOXPANEL_LISTEN_HOST`
  限制监听地址。无有效已保存材料且原证书文件缺失时拒绝启动；原证书过期或 SAN 不匹配时生成新的自签备用材料（T6.3），不自动降级 HTTP。
- T0.2 的 `serve --port N --web-path p` 保留为本次启动覆盖项，不写回 DB。
  `--web-path` 接受不带斜杠的 `[a-z0-9]+` 或空字符串，端口范围 1–65535。
- `--dev` 固定 HTTP、`127.0.0.1:2053`、空路径，覆盖监听地址、端口和路径选项。
  无数据目录参数/环境变量时使用 `./dev.db`；显式指定数据目录时用其中的 `boxpanel.db`。
  `--db-path` 仍有最高优先级。`init/info/reset-admin --dev` 使用同一套开发路径规则。
  开发初始化不探测外网、不生成证书；自动初始化只在空库发生，重启不再输出凭证。
  开发模式仍保留完整认证、限流和 CSRF，只取消 cookie 的 Secure 属性。
  T3.1 起入站/用户 API 使用明确标注的开发替身：仍调用 Manager.Apply，但仅提交 DB，
  不生成/check/生效配置或创建证书；成功写响应带 `X-Boxpanel-Apply: dev-db-only`。
  restart 与 CLI apply 仍不支持开发环境，详细约定见 API.md。
- `info` 不打印密码；`reset-admin` 原子更新账号密码并撤销该管理员的全部会话。
  `info/reset-admin` 及普通 `serve` 不会创建不存在的 DB。
- T1.2 不生成 systemd 单元、不调用 systemctl、防火墙或 sing-box；systemd 与 sing-box
  封装及 dev mock 随 T2.1 接入。T1.3 增加系统诊断 API 和防火墙适配包，但启动时不修改防火墙；
  节点端口同步在 T2.3、安装时面板端口放行在 T6.1 接入。
- 各命令支持 `--help`。Ctrl+C / SIGTERM 关闭监听并等待在途请求（最多 5 秒）。

本机无需 root 的 HTTPS 验证：

```bash
DATA_DIR=$(mktemp -d)
bin/boxpanel init --data-dir "$DATA_DIR" --public-ip 127.0.0.1
bin/boxpanel info --data-dir "$DATA_DIR"
bin/boxpanel serve --data-dir "$DATA_DIR" --listen-host 127.0.0.1
# 另一个终端用 init 输出的地址/凭证请求 /api/v1/auth/login。
# curl --cacert "$DATA_DIR/certs/panel.crt" 可信任本次自签证书。
```

- `make dev-server` 先执行 `build-web`，确保全新检出也有可嵌入的页面，再启动 `serve --dev`。可同时运行 `make dev-web` 使用 Vite 热更新及 `/api` 代理。

### T1.3 自检运行环境

- macOS / `--dev` 下不会读取 Linux `/proc`、`/sys` 或执行 Linux 系统命令；系统 API 的
  占位值与 409 返回约定见 API.md。防火墙包在这些环境为 no-op。
- Linux 生产环境的端口检查需要 `iproute2`（`ss`）；完整虚拟化识别使用
  `systemd-detect-virt`，可选 `kmod` 的 modinfo/modprobe 用于 BBR 模块检测/加载。
  防火墙检查和 BBR 开启需相应 root/capability 权限；T1.3 不自动安装依赖。
- 单测不要求这些工具；所有命令、系统文件、磁盘信息和网络探测使用注入数据。

## 4. systemd 单元

T2.1 由 `internal/singbox.GenerateUnits` 生成以下两个单元。
`boxpanel singbox install` 写入单元并执行 `daemon-reload`，**不 enable/start/restart**；
启用服务属于 T6.1，配置生成与首次生效属于 T2.2/T2.3。
实际模板会为 ExecStart 中的绝对路径加引号，转义引号、反斜杠、`%`、`$`，
并显式传入 DB、证书和 sing-box 路径，保证重启后仍使用安装时的路径覆盖。
下方是默认路径下的简写示例。

`boxpanel.service`：

```ini
[Unit]
Description=boxpanel web panel
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=/usr/local/bin/boxpanel serve
Restart=on-failure
RestartSec=3
LimitNOFILE=65535
NoNewPrivileges=yes
PrivateTmp=yes
ProtectSystem=full
ReadWritePaths=-/etc/boxpanel -/etc/systemd/system -/etc/sysctl.d -/etc/ufw -/usr/local/bin -/usr/local/share/boxpanel
ProtectKernelLogs=yes
ProtectControlGroups=yes
RestrictSUIDSGID=yes
RestrictRealtime=yes
LockPersonality=yes
ProtectHome=yes

[Install]
WantedBy=multi-user.target
```

`boxpanel-singbox.service`：

```ini
[Unit]
Description=sing-box managed by boxpanel
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=/usr/local/share/boxpanel/sing-box run -c /etc/boxpanel/sing-box.json
Restart=on-failure
RestartSec=3
LimitNOFILE=1048576
CapabilityBoundingSet=CAP_NET_ADMIN CAP_NET_BIND_SERVICE CAP_NET_RAW
AmbientCapabilities=CAP_NET_ADMIN CAP_NET_BIND_SERVICE CAP_NET_RAW
NoNewPrivileges=yes
PrivateTmp=yes
ProtectSystem=strict
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
RestrictSUIDSGID=yes
RestrictRealtime=yes
LockPersonality=yes
ProtectHome=yes

[Install]
WantedBy=multi-user.target
```

两个服务都以 root 运行（面板要执行 nft、systemctl、modprobe，内核要 CAP_NET_ADMIN），
所以单元同时做文件系统与权限沙箱，避免一次代码执行直接拿到整台机器：

- 面板：`ProtectSystem=full` 把 `/usr`、`/etc`、`/boot` 变只读，只把运行时真正会写的目录
  （数据目录、unit 目录、`/etc/sysctl.d`、自身与内核二进制所在目录）列进 `ReadWritePaths`。
  这些路径由实际安装路径推导，自定义 `--data-dir`/`--unit-dir` 同样生效；`-` 前缀允许目录尚不存在。
  面板必须保留写 `/etc/sysctl.d` 和加载 `tcp_bbr` 的能力，因此**不能**给它加
  `ProtectKernelTunables` / `ProtectKernelModules`。
- 内核：`ProtectSystem=strict`，配置与证书只读即可。
- 主控在安装时准备 `<data-dir>.migration.lock` 文件。面板和 CLI 在同一文件上获取共享或独占锁，替换数据目录时保留该文件。
- 数据目录位于 `/home`、`/root` 或 `/run/user` 下时，两个单元会省略 `ProtectHome=yes`，
  否则 systemd 会把这些目录整个遮住，自定义路径反而启动失败。
- 单元只由 `boxpanel singbox install` 写入并 `daemon-reload`。**升级二进制不会自动重写单元**：
  v1.0.8 的更新脚本会给已启用沙箱的旧单元补充 UFW 可写目录并重载 systemd，保留自定义启动参数。要完整重建单元，执行 `boxpanel singbox install --preserve-version`，再
  `systemctl restart boxpanel boxpanel-singbox` 才会应用新的沙箱设置。

服务名带前缀，避免与用户已装的 `sing-box.service` 冲突；安装时若检测到 443 被已有 sing-box/xray/nginx 占用，引导自检中给出警告。

### T2.1 安装、校验与开发工具

- 锁定版本 **1.14.4**，官方 `published_at` 为 **2026-10-24T01:04:25Z**。
  2026-11-09 查证 [最新稳定 Release](https://github.com/SagerNet/sing-box/releases/tag/v1.14.4)
  及 [Release API](https://api.github.com/repos/SagerNet/sing-box/releases/tags/v1.14.4)：
  非 draft/prerelease，已发布超过 7 天。更新目标版本只改 `internal/singbox/version.go`，
  同步此处的查证记录；运行时不会自动跟随 latest。
- 该 Release 的 171 个资产中**没有独立 checksums/SHA-256 文件**，资产 API 的 `digest`
  提供 SHA-256。安装器核对该摘要，并检查 tar 结构与解包后二进制的 `sing-box version`。
  其他显式指定版本如提供校验文件则必须校验（支持 `SHA256  filename` / `SHA256 *filename`
  格式）；校验文件存在但缺项、损坏或格式不支持时失败，不降级跳过。
  T6.1 收紧：未提供校验文件/摘要时拒绝下载安装；结构与版本检查不能替代 SHA-256。
- 仅从官方固定仓库的 HTTPS Release API 和资产 URL 下载，校验实际 tag、发布时间和稳定状态；
  `--version` 接受 `1.14.4` 或 `v1.14.4`，拒绝 alpha/beta/rc、路径片段和发布未满 7 天的下载。
  Linux 生产支持 amd64/arm64，开发工具另支持 darwin/amd64、darwin/arm64；
  `x86_64`、`aarch64` 分别映射为 amd64、arm64。
- 下载总窗口 3 分钟，单 HTTP 请求至多 2 分钟；元数据 2 MiB、校验文件 1 MiB、
  压缩包 128 MiB、展开总量 256 MiB，最多 64 个 tar 条目。
  拒绝目录穿越、绝对路径、重复条目、链接及设备文件，必须有非空的
  `sing-box-{version}-{os}-{arch}/sing-box` 普通文件；只提取该二进制。
  在目标目录内 staging，校验 gzip CRC、摘要及版本后原子 rename，失败保留原二进制并清理临时文件。
- 生产安装需要先用同一套路径执行 `boxpanel init`，确认 Linux/systemd 与写入权限。
  相同版本重复安装会验证现有二进制，补写单元并 reload，不重复下载。
  安装锁在二进制目录 `.boxpanel-singbox-install.lock`；中断遗留时，确认没有安装进程后可删除锁重试。
  单元写入/reload/DB 记录失败会明确报错；此时二进制可能已经安装，重试可补齐剩余步骤。
  DB 的 `singbox_version` 仅在这些步骤成功后更新，status 始终从二进制和 systemd 读取实际状态。
- T2.1 不执行现有配置的升级验证与回滚；需要替换二进制时，运行中的服务或已有配置会使安装被拒绝。
  因此 `--version` 的版本切换仅适用于尚未配置的实例；已有配置时请在面板的服务器状态页升级。
  T6.1 增加卸载保留数据后的恢复例外：服务已停止且内核缺失时，可重新下载 DB 记录的相同版本；
  不改变配置，不允许此路径更换版本，之后仍须经 apply 校验/重启。
  不写入任何 sing-box JSON，不修改防火墙，不接入 `/singbox/*` 管理 API。
- systemctl 通过 `host.Runner` 的参数数组执行，每条命令最多 5 秒、输出最多 1 MiB；
  控制接口只接受 `boxpanel.service` 和 `boxpanel-singbox.service`。
  状态使用 `systemctl show` 的 LoadState/ActiveState/ActiveEnterTimestampMonotonic，
  运行时长结合 `/proc/uptime` 计算；未安装/未运行与检查失败分别处理，不将权限错误伪装为停止。
- `--dev` 的 install/status 为明确标注的 mock，不下载、不写文件/DB、不执行命令。
  非 Linux 的 status 返回同样占位状态，非 Linux 的服务安装报错并提示使用 `make tools`。
  `serve --dev` 和 macOS 自检仍不读取 Linux 系统数据。

路径优先级：显式参数 > 环境变量 > 默认值。`singbox install|status` 复用 §3 的数据路径参数；
`serve` 同样支持下表的前两项。所有写入路径不得互相重合或覆盖生成的服务单元。

| 参数 | 环境变量 | 默认值 |
|---|---|---|
| `--singbox-path` | `BOXPANEL_SINGBOX_PATH` | `/usr/local/share/boxpanel/sing-box` |
| `--singbox-config` | `BOXPANEL_SINGBOX_CONFIG` | `<data-dir>/sing-box.json`（不随独立 `--db-path` 移动） |
| `--unit-dir`（install） | `BOXPANEL_UNIT_DIR` | `/etc/systemd/system` |
| `--panel-binary`（install） | `BOXPANEL_BINARY` | `/usr/local/bin/boxpanel` |

非默认 unit-dir 需位于 systemd 的单元搜索路径；临时目录主要用于注入控制器的测试。

```bash
make tools                    # 下载锁定的宿主 OS/架构版本到 .tools/bin/sing-box
.tools/bin/sing-box version
make test                     # 工具存在时自动把 .tools/bin 加到 Go 测试的 PATH
```

`.tools/` 已忽略，不进入版本库；`make test` 本身不下载工具。
下载器、时钟、二进制命令、systemctl 和单元写入都可注入，单测只用假响应/假命令与临时文件，
不访问网络、不执行 systemctl。`make tools` 使用同一个安装器，但不访问 DB、配置或服务单元。

### T2.3 生效与恢复

`boxpanel apply` 复用数据路径参数及 `--singbox-path` / `--singbox-config`，优先级与 serve 一致。
必须先 init 和 singbox install，生产环境在 Linux/systemd 下运行；成功只在 check、重启存活与
防火墙同步全部完成后打印。macOS / `--dev` 返回失败说明；本机的真实 check 集成测试使用
`.tools/bin/sing-box`，不会调用真实 systemctl 或防火墙。`serve` 启动时重用同一生效路径。

配置目录必须已存在且可写，配置、`.tmp/.bak/.pending/.lock` 不得覆盖 DB、WAL/SHM、面板证书、
受管二进制或服务单元。Hysteria2 材料相对配置目录保存，重启无需额外路径参数。
`sing-box.json.lock` 不删除；`.pending` 由生效流程自动恢复/清理，不手工删除。
若提示自动恢复失败，检查 `.bak`、受管服务 journal 和面板专用防火墙表/链，修复权限/端口后
再次执行相同路径参数的 `boxpanel apply`。具体事务、恢复记录以及 T6.10 的 12 秒工作/12 秒恢复/24 秒总预算见 SPEC.md §7。

### T3.2 面板监听与订阅

`serve` 在 SPA 之前挂载独立的订阅 handler。管理 API 修改面板端口/路径时预先检查并绑定新监听，
持久化成功后 2 秒切换，原监听优雅关闭；进程、数据库连接与订阅限速状态保留。
新端口须在本机防火墙及云安全组放行；T6.3 的 acme 模式在 public_host 修改后自动重新签发。
`serve --dev` 仍固定 127.0.0.1:2053/根路径；开发创建的 Hysteria2 无生效证书，导出返回明确的 409。
这些接口不实现 CLI `set`、安装脚本、ACME、引导流程或内核升级。

### T3.3 本机离线回环测试

`make test` 默认执行 `internal/e2e`，仅当仓库 `.tools/bin/sing-box` 不存在或显式
`go test -short` 时跳过。工具存在但不可执行、版本不符、启动失败或请求失败均为测试失败，
不会自动下载工具或以 Skip 掩盖错误。版本仍以 `internal/singbox/version.go` 为准。

```bash
make tools                              # 首次准备工具时需要联网，测试本身完全离线
go test -count=1 -v ./internal/e2e       # 只跑两协议回环及错误 Reality 公钥反例
make lint
make test
make build
```

Linux/macOS 上均只需普通用户和回环 TCP/UDP 监听权限，不创建 TUN，不调用 systemd 或防火墙。
配置、DB、证书、日志和缓存全部使用临时目录，测试退出自动清理；失败日志脱敏后输出。
配置改写范围见 CONFIG.md 的 T3.3 说明。

macOS 受限沙箱可能禁止锁定内核注册系统 DNS 配置通知，报
`watch DNS configuration: register DNS configuration notification: status 9`；此时内核尚未启动代理。
应在允许该系统通知的普通终端/CI 环境复跑上述命令，不能将此环境错误当作协议测试通过，
也不为沙箱修改生产 DNS 或替换锁定内核。

## 5. 发布（`.github/workflows/release.yml`）

- 触发：推送 `v*` tag。
- 步骤：pnpm 构建前端 → `CGO_ENABLED=0` 交叉编译 `linux/amd64`、`linux/arm64`（`-trimpath -ldflags "-s -w -X main.version=<tag>"`）→ 打包 `boxpanel-linux-{arch}.tar.gz` → 生成 `checksums.txt` → 创建 GitHub Release 并上传。
- `ci.yml`：PR 与 main 推送时跑 `make lint test build`、`shellcheck scripts/install.sh`；安装 sing-box 锁定版本以便 golden test 跑 `sing-box check`。

T6.2 实现：CI 在 Linux 与 macOS 上使用 Go 1.27、Node 24 和 `web/package.json` 固定的 pnpm，
执行 `make tools lint test build` 及 `bin/boxpanel version`；Linux 强制运行 ShellCheck。
`make lint` 在本地工具存在时检查所有 `scripts/*.sh`，缺失时明确提示由 CI 强制检查。
CI 另用 `ubuntu:24.04` 容器执行 install dry-run、完整离线脚本测试以及真实 Linux 二进制 init/info。
容器步骤不启动 systemd，不代替干净 VPS 的端到端验收。

CI 和发布均由 setup-go 检查 Go 1.27 系列最新补丁，避免沿用运行器缓存的旧标准库。
release.yml 在 Ubuntu 24.04 上先 lint/test/构建前端，再调用 `scripts/build-release.sh`；
`RELEASE_TAG` 先校验后用于 ldflags，保持 CGO_ENABLED=0。两个压缩包均恰含一个普通文件 `boxpanel`，
单独生成 `checksums.txt`；上传前校验摘要、tar 清单和 amd64 的版本输出，并执行 Ubuntu 容器 dry-run。
采用 `gh release create --verify-tag --draft` → 上传三个资产 → 发布，避免 latest 指向未上传完整的 Release；
失败可续接 draft，已发布 Release 不覆盖资产。带 `-` 的 tag 标为 prerelease 且不成为 latest。
同一 tag 串行执行，只有发布 job 有 contents:write，不需要额外 PAT。没有新增前端/Go 项目依赖。
CLI 参数依据 [gh release create](https://cli.github.com/manual/gh_release_create) /
[edit](https://cli.github.com/manual/gh_release_edit)。

2026-11-09 经官方 Release API 核对，以下均为非 draft/prerelease、发布超过 7 天的稳定版本，
CI/release 都锁定其完整 commit SHA（详见工作流注释）：

| Action | 版本 | published_at（UTC） |
|---|---|---|
| [actions/checkout](https://github.com/actions/checkout/releases/tag/v7.0.1) | v7.0.1 | 2026-07-20T15:10:05Z |
| [actions/setup-go](https://github.com/actions/setup-go/releases/tag/v7.0.0) | v7.0.0 | 2026-07-16T02:50:50Z |
| [actions/setup-node](https://github.com/actions/setup-node/releases/tag/v7.1.0) | v7.1.0 | 2026-10-08T02:52:34Z |
| [pnpm/action-setup](https://github.com/pnpm/action-setup/releases/tag/v6.1.0) | v6.1.0 | 2026-09-05T07:31:28Z |

原 CI 的 pnpm/action-setup v6.1.1 发布于 2026-11-03，尚未满 7 天，因此使用 v6.1.0；
`web/package.json`、锁文件与 pnpm 冷静期策略均不修改。


## 6. T6.3 ACME 安装与运行

- 新 `init` 默认策略是 acme，同时准备原有自签备用证书；不在 init 中调用 CA。
  安装器在初始化后启动 serve，由服务后台自动申请，HTTPS 及 `system ready` 不等待 CA。
  `info` 和安装完成输出显示当前实际证书类型及已记录的失败提示；未完成时明确显示自签备用。
  原自签安装升级后不强制切换，可在设置点击“申请 / 重新申请可信证书”。
- `serve --acme-directory URL` / `BOXPANEL_ACME_DIRECTORY` 指定 CA，默认
  `https://acme-v02.api.letsencrypt.org/directory`。测试部署请使用
  `https://acme-staging-v02.api.letsencrypt.org/directory`，此 CA 的证书不受客户端信任。
  参数优先于环境变量。该覆盖不是 DB 设置；`singbox install --acme-directory URL` 将值写入
  panel systemd 单元的 serve 参数；安装脚本保留环境变量并通过该流程传递，更新/重启继续使用同一值。
  单元新增显式 `--data-dir`，即使独立覆盖 DB 或原自签文件位置，ACME 材料仍在 `<data-dir>/certs/`。
- 仅允许 HTTPS directory；离线测试额外允许回环 IP 的 HTTP 假服务器，无 insecure 选项。
  `serve --dev` 始终不签发、不生成证书、不开放端口，证书 API 返回开发状态及可操作的 409。
- 请持续在云安全组放行 TCP 80（包括域名使用的 IPv4/IPv6），域名 A/AAAA 应指向本机并关闭 CDN。
  本机通过现有防火墙适配器放行并登记端口；80 有其他服务占用时不会强行关闭该服务，
  申请立即失败并给出提示。:80 仅在签发/续期期间监听，其余时间 TCP 自连失败是正常现象。
- 单次申请最多 2 分钟；首次失败回退自签，续期失败保留有效可信证书。按实际寿命一半续期，
  5 分钟起指数退避至最多 6 小时；证书热替换不重启面板，不改变 Hysteria2 自签/指纹。
  设置改回 self_signed 后停止续期；原自签文件和账号保留；T7.5 成功切换后清理更早的 bundle，仅保留当前和上一份。
- `system ready` 读取 `panel_certificate` 指向的当前 PEM bundle（旧实例无状态则使用原 cert-file），
  仍只连接 127.0.0.1，不走外部网络/代理，使用安装材料作为本机信任锚并校验 SAN、有效期及 TLS 链，
  不用 insecure；因此能检查自签、正式或 staging 证书，**就绪成功不等于 staging 获得公开信任**。
- Go 最低版本为 1.26（x/crypto v0.58.0 profiles 支持的要求），开发/CI 使用 Go 1.27。
  依赖理由和证书存储/恢复细节见 SPEC.md §13。单测假 CA/假接口；本任务不调用 LE 正式签发。


## 7. T7.1c 内核计数部署与验证

Linux 生产统计必须有 `nft` 及 NET_ADMIN 权限，安装/更新在缺失时安装系统 `nftables` 包
（apt/dnf 同名），不自动启用 nftables 服务或清空系统规则。手动替换旧版二进制前请先安装此包。
`boxpanel apply` 管理独立 `inet boxpanel_traffic`，失败进入原回滚，卸载一并清理；
请为 `0xb7000001–0xb7ffffff` 预留 socket/conntrack mark，勿用于其他策略路由。

`internal/firewall.TestKernelTrafficCounters` 仅 Linux root+nft+ip+unshare 且有 network namespace
权限时执行，在隔离 namespace 验证 IPv4/IPv6 TCP/UDP 短连接、归属、运行期保留计数器及清理残表；其余环境 Skip。
`TestTrafficLoopback` 同样隔离执行真实计数，缺条件只跳过计数子断言，仍测试两协议连通性。
原 `TestLoopback`、原 Skip 条件不变；macOS status 9 仍需沙箱外复跑。平台专用 routing_mark
在 macOS check 的明确限制及校验副本规则见 CONFIG §7。统计口径/重启和删除边界见 SPEC §14。


## 8. T7.5 备份与迁移

```bash
boxpanel backup --output /root/boxpanel-backup.tar.gz.enc   # 从 /dev/tty 隐藏回显读取口令
boxpanel backup --output /root/boxpanel-backup.tar.gz.enc --passphrase-file /root/backup.pass
boxpanel restore /root/boxpanel-backup.tar.gz.enc --passphrase-file /root/backup.pass
boxpanel restore /etc/boxpanel/backups/boxpanel-auto-<时间>.tar.gz  # 本地自动备份无需口令
# 新 VPS（已有数据库时拒绝，避免误覆盖）：
bash scripts/install.sh --restore /root/boxpanel-backup.tar.gz.enc --passphrase-file /root/backup.pass
```

- 口令 ≥12 字符、≤1024 UTF-8 字节；交互从控制终端读取且隐藏回显。口令文件建议 0600，
  可有一个结尾 LF/CRLF（仅去掉这一行结束符）；不支持 `--passphrase`，不通过参数/环境变量保存口令。
  导出不覆盖已有文件，目录需事先存在；输出为 0600。手动备份固定加密；口令丢失无法恢复。
- `--data-dir` 及现有路径环境变量继续生效，但 T7.5 要求标准布局：boxpanel.db、certs/panel.crt/key、
  certs 下全部材料、sing-box.json 均在同一 data-dir；内核二进制在其外。独立外置 DB/证书/配置请先迁移到标准布局。
  CLI backup 可在 macOS 离线生成；restore 需要 Linux/systemd，不提供 dev 模拟恢复。
- CLI 先完成口令/manifest/文件 SHA-256/DB/schema/证书校验再停服务。schema 更新时先升级 boxpanel；
  旧 schema 使用现有迁移。停止两个服务并关闭连接，原数据目录整体留存 pre-restore，再恢复、完整校验生效、启动和本机 HTTPS 检查。
  恢复失败自动回到旧数据和原服务状态；回滚失败会明确提示检查 systemd、防火墙和保留目录，不报成功。
  成功后所有会话失效，使用备份中的管理员账号密码；用 `boxpanel info` 查看备份中的地址。
- 新机器 `install.sh --restore` 下载已校验面板后直接运行 CLI 恢复的安装模式，跳过 init，不生成管理员、
  UUID、token、Reality 密钥或替代 Hysteria2 证书。恢复的 singbox_version 决定缺失内核的安装版本，
  复用现有下载校验/单元生成；完成后仍走 Manager.Apply，不推进 T7.6。`--restore` 不可与 update/uninstall/--port 混用。
  内部 `restore --install` 仅用于此新机器流程，`restore-staged` 为面板工作进程交接命令，不是用户上传入口。
- 面板设置页支持用口令下载加密备份。确认恢复后，面板在数据目录内建立私有交接目录。独立的 systemd worker 在 3 秒后重新校验，在数据目录同级暂存候选，清理交接文件，再停止服务并原子切换。页面提示约 30 秒后使用备份中的账号重新登录。恢复时间取决于数据库大小与服务启动速度，后台结果可用 `journalctl -u 'boxpanel-restore-*'` 查看。
- 生产每日自动备份到 `<data-dir>/backups/`，UTC 每天首次运行一次，保留最近 7 份（0700/0600）。
  **自动备份与服务器同机**，请定期下载加密备份到别处；数据目录损坏时同机备份也会丢失。
- 换服务器并使用原域名：将 A/AAAA 指向新 VPS，放行原面板/节点/跳跃端口及 TCP 80，原订阅无需重新导入。
  public_host 是旧 IP 时 CLI 提示 `boxpanel set-host <新IP或域名>`；IP 链接随 IP 改变，需在客户端修改订阅地址。
- pre-restore 和失败候选包含完整敏感数据，不自动轮转删除。中断恢复锁在数据目录同级 `.restore-lock`；
  确认没有恢复进程后再移除，SIGKILL/断电时检查原目录与完整 pre-restore 目录并人工恢复。
  仅在新数据、服务与订阅验证正常后按需清理旧目录。

## 9. T8.2–T8.7 节点安装

在主控面板打开「服务器 → 添加服务器」，生成命令后在新节点以 root 执行。示例中的 URL 包含主控面板路径。

```bash
bash <(curl -fsSL https://raw.githubusercontent.com/revfanc/boxpanel/main/scripts/install.sh) \
  --join 'https://master.example:2053/k3m9x2p7q1ab/' --token '<一次性令牌>' \
  --master-pin '<固定回退密钥的 SPKI 指纹>'
```

- 主控总是附带固定回退密钥的 `--master-pin`。节点用该指纹校验有效的自签回退证书，并通过系统 CA 与主机名校验
  接受可信证书和续期。旧节点若没有 pin 或原 pin 对应的私钥已丢失，只能连接系统信任的证书。需要支持回退时，
  请用带当前 pin 的命令重新加入。T9.4 起，可用 `boxpanel set-master` 为仍使用旧地址的节点更新主控 URL，保留原身份。
- `--join` 仅支持 install，要求 `--token`，可带 `--master-pin`、`--public-ip`、`--version` 或 `--dry-run`。
  `--join` 自动采用非交互模式，不能和 `--port`、`--restore` 一起使用。dry-run 检查参数和平台并打印计划，
  不显示令牌或指纹。
- 节点位于 NAT 后时可在加入命令末尾加 `--public-ip <公网 IP>`，优先于 `BOXPANEL_PUBLIC_IP` 和自动探测。
  自动探测失败时主控检查 TCP 对端地址。主控拒绝私网、回环和保留地址，并允许修正地址后重试同一个有效令牌。
- 脚本安装依赖、验证发布产物，使用 `singbox install --for-join --preserve-version` 在未初始化的 DB 中
  安装受管内核和服务单元，再调用 `boxpanel join --master <URL> --token <令牌> [--master-pin <指纹>] [--public-ip <公网 IP>]`。
  加入后启用两个 systemd 单元，由 `boxpanel serve` 使用现有校验、生效和回滚流程启动内核。
  节点仅需能出站访问主控 HTTPS，安装不会打开管理端口或 TCP 80，也不会生成管理员或申请面板证书。
- `boxpanel info` 显示主控 URL、服务器编号和最近心跳结果。`boxpanel system ready` 在节点检查本机内核，
  不依赖主控在线。主控不可达时，心跳从 5 秒指数退避到 60 秒；恢复后回到 20 秒间隔。
  连续三次认证失败时，日志与 info 提醒从主控检查记录，执行 `boxpanel leave` 或重新加入。
  若 401 响应时间与本机相差超过 100 秒，日志与 info 优先报告偏差和 NTP 操作。请执行 `timedatectl set-ntp true`，
  并用 `timedatectl status` 确认时钟同步，心跳会自动重试。
- `boxpanel leave` 清除本地签名身份和同步镜像，保留已安装的程序、现有内核文件和历史网卡样本。重新加入后，只发送新身份下采集的样本。
  请在主控移除旧记录。
  若节点注册成功但服务启动失败，请排查 `journalctl -u boxpanel` 后执行
  `systemctl enable --now boxpanel.service boxpanel-singbox.service`。
  若加入响应丢失，请在主控检查是否留下待连接记录，移除后签发新令牌。
- 先升级主控，再升级节点。首次心跳后，在主控「服务器」打开对应详情，在「入站」新建入站，在「状态」查看版本与生效结果。
  位于 NAT 后的节点仍需按实际协议映射入站端口及配置的 UDP 跳跃端口。等待入站公开材料上报后再更新客户端订阅。
- 主控暂时不可达时节点继续使用已经生效的配置。节点恢复后缺少 Reality 或 Hysteria2 密钥时会重新生成并上报。
  使用原公钥或指纹的客户端需要刷新订阅。
- 主控和节点均支持当前协议后，节点采集的用户用量和网卡样本会随同步轮次汇总到主控。主控暂时不可达时，节点继续计数并在恢复后补报。
  若只重启节点的 boxpanel 服务，sing-box 和同次系统启动的 nft 计数器持续运行时可补记停机间隔的用量。

### T8.7 节点升级

- 官方脚本标准安装的主控可在「服务器 → 主控 → 状态」点击「升级主控」。确认后检查最新正式版，独立的 systemd 任务使用该 tag 的安装脚本升级。页面展示当前版本与结果，启动检查失败时脚本尝试恢复原二进制。
- 先升级主控，再在远端服务器的「状态」标签复制升级命令，以 root 在节点执行。主控为发布版时，命令从相同 tag 取脚本并显式指定该版本。
  主控为开发构建时，命令从 `main` 取脚本，使用默认的最新发布版。旧节点心跳可继续联系主控，协议恢复兼容后自动继续同步。
- `install.sh update` 在 `agent` 角色下校验并原子替换 boxpanel，重启 `boxpanel.service`，用节点的 `system ready` 检查本机内核。
  脚本保留 `agent.key`、镜像 DB、sing-box 配置及内核二进制，不运行初始化、加入向导或 sing-box 安装。节点启动仍按原流程迁移 DB，
  校验并恢复本地配置。失败按 §2 尝试恢复原二进制。升级无需新的加入令牌。
- T9.3 自动跟随主控升级（按服务器开启，默认关闭）：节点在心跳回复中收到 `auto_upgrade` 且主控版本是比本机更新的正式版
  （`vX.Y.Z` 或 `-rc.N`；任一方为开发构建时不升级，从不降级）时，下载该 tag 的 `scripts/install.sh` 到 `/run`，
  经 `systemd-run --unit=boxpanel-upgrade-<tag>` 执行 `update --version <tag> --non-interactive`，沿用上面的校验与失败回滚。
  仅当二进制位于 `/usr/local/bin/boxpanel`（安装脚本布局）时启用；开始前把 `{tag, at}` 记入 `agent_upgrade_attempt`，
  同一 tag 6 小时内不重试，重启后也不重复。`boxpanel info` 显示最近一次尝试，进度见 `journalctl -u 'boxpanel-upgrade-*'`。
  该功能需要节点已运行包含 T9.3 的版本，首次仍需手动升级一次。
- 各服务器网卡账期用量在其「流量」标签查看。网卡选择在「告警」设置，经心跳下发，无需重启节点内核。
  主控备份复制到节点留待后续。

## 10. T9.4 主控迁移

在旧主控的「设置 → 备份与迁移 → 迁移主控」确认并复制命令。在全新 Linux/systemd VPS 上以 root 执行。
新旧 VPS 都需要开放面板 TCP 端口，新机还需开放入站协议端口。若使用 ACME，确认云安全组允许 TCP 80。

```bash
bash <(curl -fsSL https://raw.githubusercontent.com/revfanc/boxpanel/vX.Y.Z/scripts/install.sh) \
  --migrate-from 'https://old.example.com:2053/panel/' --token '<一次性令牌>' \
  --master-pin '<固定回退密钥的 SPKI 指纹>' --version vX.Y.Z
```

- 发布版命令使用旧主控同一 tag 的脚本及 `--version`。安装器按原版本校验发布文件，恢复备份的受管内核版本。
  开发构建需要在两台机器部署同版本的本地构建，可在全新目标使用 `boxpanel migrate --help` 查看安装器调用方式。
- `--migrate-from` 仅用于 install，必填 `--token` 和 `--master-pin`。支持 `--version`、`--public-ip` 和 `--dry-run`，与 `--join`、`--restore`、`--port`、`update` 和 `uninstall` 互斥。
  令牌 30 分钟有效且只能认领一次。安装器将令牌从标准输入交给 CLI。请妥善保管生成的命令。
- 旧主控用 TCP 对端确定新机公网 IP。经过 NAT 或需要选择另一个可达公网 IP 时，在命令末尾添加 `--public-ip <IP>`。
  旧主控须能直接访问新机 HTTPS 端口以核对就绪。新机保持原端口、面板与订阅路径。
- 冻结从新机认领开始，本机入站持续到交接，远端线路继续服务并补报流量。普通迁移失败自动解冻并清理安装器本次创建的服务、二进制及数据。
  已安装的系统依赖保留。失联时旧主控在期限到达后恢复写入，也可在旧主控「迁移主控」点「中止迁移」立即解冻。
  第 5–7 步由 `boxpanel migrate` 在实际到达时输出。Ctrl-C、断开 SSH 或结束安装器都会先停止 `boxpanel migrate`（撤销认领）再清理新机；
  安装器被 SIGKILL 时 `boxpanel migrate` 经父进程退出信号自行撤销，但安装器来不及清理，重试前先运行 `bash install.sh uninstall --yes --purge`。
  恢复、sing-box 安装与安装器自身的锁都使用 flock，进程被强杀后不会残留阻塞（安装器在缺少 flock 时退回目录锁）。迁移完成后原登录会话全部失效，请用原管理员账号密码在新主控重新登录。若就绪请求无法确认，先保留新机，在两侧「备份与迁移」核对退役结果。
- 完成后使用原管理员账号登录新主控。域名模式保留原域名，修改 A/AAAA 后客户端可继续使用现有订阅；提前验证新机证书覆盖该域名。
  IP 模式请将客户端订阅地址更新为分享页显示的新地址。已更新的节点和客户端确认使用新机后，可关闭旧主控。

### 离线节点与故障恢复

节点上线后会先按照旧主控签名的地址列表尝试切换。也可在新主控查看未切换节点，并在这些节点上运行下方命令。

```bash
boxpanel set-master 'https://<新主控地址>:2053/<原面板路径>/'
```

命令验证 HTTPS 和节点签名心跳后写入首选地址，保留原地址作为备用。节点在下一次心跳采用新配置，可用 `boxpanel info` 核对。
这条路径保留服务器 ID、节点密钥、入站及授权。早期未保存当前回退 pin 的节点应使用带系统信任证书的主控 URL。
不支持迁移的旧节点可先升级至包含 T9.4 的版本，再执行 `set-master`。
若旧主控已经失效，在新机使用最近的异机备份 `install.sh --restore`，IP 地址改变时运行 `boxpanel set-host <新IP>`，再对节点执行 `set-master`。
恢复的数据截至备份时刻，已保存的各节点计数按现有协议补报。

### 面板升级已安装的 sing-box（T7.6）

用户按入站授权需要远端 boxpanel 通信协议 14。先升级主控与需要逐节点授权的远端，等待远端心跳后再编辑用户。升级数据库保留原整机授权；其余远端可继续使用原来的整机授权。

主控和节点都可在各自的服务器状态页单独升级。被选中的 VPS 必须能访问 GitHub 官方发布资源。节点至少需要通信协议 13，旧节点先更新 boxpanel 并等待一次心跳。安装脚本和 CLI 默认安装版本仍由 `internal/singbox/version.go` 决定。

执行主机将校验后的候选二进制暂存在当前内核所在文件系统。持配置锁运行 `candidate check -c <当前配置>`，通过后保存旧二进制、记录切换状态，再原子替换并重启 `boxpanel-singbox.service`。校验失败时旧进程继续服务。切换会断开现有连接；新进程启动失败或在启动观察期退出时，恢复旧二进制并重新检查服务。面板进程在切换中退出时，下次启动或执行 `boxpanel apply` 会优先恢复旧内核。内核目录需要容纳下载包、新二进制与恢复文件。

若显示「自动恢复未完成」，在目标 VPS 查看 `journalctl -u boxpanel-singbox.service`、磁盘空间与内核目录权限，修复后执行 `boxpanel apply`。恢复成功前面板保留备份并阻止同机继续升级。请勿删除内核目录中的 `.boxpanel-core-*` 恢复文件。

## 11. T9.6 出口链路部署

出口需要 Linux nftables 和 NET_ADMIN。安装或更新脚本生成含 `ExecStartPre` 的 core 单元，开机或单独重启也能先恢复出口源地址规则。
主控和子服务器都升级后，在「服务器 → 状态」可见各自探测的公网 IP。启动时探测一次，此后每五分钟重试或刷新。两端需能解析探测服务的域名并出站访问 HTTPS，子服务器还需能向主控发送心跳。更换 IP 后，主控按原链路更新地址，在入站列表可查看目标的恢复状态。
如果变更的是主控 IP，子服务器保存的主控 URL 也要能连通。使用域名时更新 DNS；使用旧 IP 时在子服务器执行上节的 `boxpanel set-master`。
探测记录的是服务器访问外部 HTTPS 服务时的公网源地址。使用 NAT 的出口服务器需要通过这个地址和分配的端口接收入站连接。
若出口 VPS 使用云安全组，可在出口主机查看 sing-box 已监听的内部端口（20000–29999），只向相应入口的公网 IP 放行该 TCP 和 UDP 端口。入口 IP 变化后，同步更新云安全组中的来源限制。

主控移除出口链路的节点后，可让节点重连收到清理指令。无法恢复连接、准备退役或重新加入时，在该节点停止
`boxpanel` 和 `boxpanel-singbox`，执行 `boxpanel system firewall-cleanup`，然后执行 `boxpanel leave`。
使用自定义数据目录或内核配置路径时，给清理命令传入相同路径参数。

### 演练出口节点内核宕机

在线节点发现自身受管内核停止后，会在同步时尝试重新生效配置并启动内核。要在保持节点面板在线时
验证持续故障，在专用测试 VPS 上以 root 执行以下命令。启动条件要求本次的配置片段不存在。片段留在运行时目录时，节点重试也会跳过启动。

```bash
install -d /run/systemd/system/boxpanel-singbox.service.d
drill_dropin=/run/systemd/system/boxpanel-singbox.service.d/90-boxpanel-exit-drill.conf
printf '[Unit]\nConditionPathExists=!%s\n' "$drill_dropin" > "$drill_dropin"
systemctl daemon-reload
systemctl stop boxpanel-singbox.service
systemctl is-active boxpanel-singbox.service   # 预期 inactive
```

从入口持续采样流量。入口每 30 秒探测一次，连续两次失败后执行入站配置的阻断或直连回退。
结束演练时移除本次的临时条件，启动内核，再确认入口恢复经原出口转发。

```bash
rm /run/systemd/system/boxpanel-singbox.service.d/90-boxpanel-exit-drill.conf
systemctl daemon-reload
systemctl start boxpanel-singbox.service
systemctl is-active boxpanel-singbox.service   # 预期 active
```

### 使用购买的 ISP 代理

在顶级「代理」页新建代理，填写供应商给出的协议、代理主机、端口及可选账号密码。入口需要能连接该代理。供应商启用 IP 白名单时，放行使用该代理的各入口公网 IP；使用面板连接测试还需放行主控公网 IP。HTTPS 代理应使用与证书匹配的主机名。远程入口需先升级到支持节点协议 8 的版本并上报心跳。

点击「测试连接」，主控本机通过代理访问 HTTPS 回显服务（api.ipify.org 或 icanhazip.com）。面板显示这次请求实际使用的公网 IP，轮换代理在后续连接中可能返回其他地址。SOCKS5 还测试经代理收发 UDP。协议 9 入口会通过出口访问 stun.cloudflare.com:3478 或 stun.l.google.com:19302，代理列表可查看各入口的结果。确认后保存，并在相应入站的「出口」选择该代理。外部代理无需安装 boxpanel 或开放 VPS 入站端口。

使用 AI 分流时，将入口升级到 v0.7.0 或以上。入口每 24 小时通过 HTTPS 访问 raw.githubusercontent.com 和 openai.com 更新规则。已有配置中勾选 AI 的入口自动启用。首次断网使用内置快照，后续失败继续使用最后成功的数据。可在入口的 boxpanel 服务日志查看失败原因。

流媒体每日分流要求入口版本 v0.7.1 或以上。已有入口勾选「流媒体」的，升级后直接生效。请允许入口通过 HTTPS 访问 raw.githubusercontent.com 和 stat.ripe.net。更新失败时入口继续使用上次的规则，首次离线启动使用内置规则；可在入口的 boxpanel 服务日志查看失败来源。

更改主控端口前，请在云安全组放行新 TCP 端口。由安装器管理的宿主防火墙自动切换。离线节点仍可向原地址发送签名心跳，验证新地址后保留原身份；所有节点重连或移除后自动关闭闲置的旧监听与托管规则。

备份支持至多 512 MiB 的 SQLite 快照和 256 MiB 的传输文件。快照压缩、恢复解压及主控迁移均顺序读写磁盘上的数据库，恢复前请预留临时目录和回滚副本空间。
