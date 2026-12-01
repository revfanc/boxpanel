# boxpanel 产品与架构规格

## 1. 目标

让没有运维经验的用户，在一台全新的 Linux VPS 上：

1. 执行**一条命令**完成安装；
2. 打开面板，跟着**引导流程**点几下就生成可用节点；
3. 拿到**一个订阅链接/二维码**，导入任意主流客户端即可使用，分流规则自动生效。

非目标（MVP 不做）：多服务器集群、计费/售卖、Windows 服务端。

## 2. 关键决策

| 决策 | 选择 | 理由 |
|---|---|---|
| 内核 | sing-box（版本锁定，见 `internal/singbox/version.go`） | 协议全、性能好、客户端生态完整 |
| 后端 | Go 单二进制，内嵌前端 | 安装只需下载一个文件，无运行时依赖 |
| 存储 | SQLite（`modernc.org/sqlite`） | 零依赖、易备份 |
| 前端路由 | React Router **history 模式** + 运行时 basename | 面板挂在随机路径下，刷新深链接可用 |
| 面板控件 | shadcn/ui 的 Base UI 样式 `base-nova` | 表单、对话框、标签与导航使用同一组可访问组件 |
| 默认协议 | 无域名：VLESS+Reality；可选 Hysteria2 | 无需证书、抗探测 |
| 规则 | 远程 `.srs` / `.yaml` rule-set，客户端自动更新 | 规则保持活跃，不依赖已废弃的 geoip/geosite.db |
| 进程管理 | systemd 两个服务：`boxpanel`、`boxpanel-singbox` | 互相独立，面板挂了不影响代理 |

## 3. 运行时布局

```
/usr/local/bin/boxpanel                # 面板二进制（也是 CLI）
/usr/local/share/boxpanel/sing-box     # 受管的 sing-box 二进制（版本由面板管理）
/etc/boxpanel/
  boxpanel.db                          # SQLite
  agent.key                            # 节点专用 Ed25519 种子（0600）
  sing-box.json                        # 当前生效的服务端配置（面板生成，用户勿手改）
  sing-box.json.bak                    # 上一份可用配置，用于回滚
  certs/panel.{crt,key}                # 初始化的自签备用证书（保留）
  certs/panel-<sha256>.pem              # 当前/历史面板证书链与私钥，原子保存
  certs/account-<directory-sha256>.key  # 按 CA directory 隔离的 ACME 账号
  certs/hy2.{crt,key}                  # Hysteria2 等需要 TLS 的入站证书
/etc/systemd/system/boxpanel.service
/etc/systemd/system/boxpanel-singbox.service
```

以上为生产默认路径；T1.2 的数据、数据库和证书路径均可用参数/环境变量覆盖，
本机开发及测试无需 root，详见 INSTALL.md §3。systemd 与 sing-box 的路径覆盖见 INSTALL.md §4。

## 4. 网络入口

面板二进制监听一个端口（默认随机 10000–60000，HTTPS），按路径分流：

| 路径 | 作用 |
|---|---|
| `/{web_path}/` | 面板 SPA（history 模式，深链接回退到 index.html） |
| `/{web_path}/api/v1/...` | 管理 API（需登录） |
| `/{web_path}/api/agent/v1/...` | 节点注册、心跳、同步及流量上报（HTTPS，见 §17–19） |
| `/{sub_path}/{token}` | 订阅（无需登录，凭 token） |
| 其他任何路径 | 返回空白 404，不暴露面板特征 |

`web_path`、`sub_path` 均为安装时随机生成的 12 位 `[a-z0-9]`，可在设置中修改。

## 5. 目录结构

```
cmd/boxpanel/main.go          # CLI 入口：serve / info / reset-admin / set ... / version
internal/
  app/                        # 依赖装配、启动、优雅退出
  db/                         # 连接、迁移（embed SQL 文件）、查询
  auth/                       # 密码哈希(argon2id)、会话、登录限流、TOTP(后期)
  agent/                      # 节点注册、签名、TLS、心跳状态
  httpapi/                    # handler、中间件、错误格式
  spa/                        # 静态资源 + history 回退 + index.html 注入
  singbox/                    # 二进制安装/升级、systemd 控制、check、apply+回滚、日志
  confgen/                    # 服务端 sing-box 配置生成
  subscription/               # UA 识别 + sing-box JSON / mihomo YAML / base64 渲染
  share/                      # 单节点分享 URI（vless://、hysteria2:// ...）
  rules/                      # 规则预设、rule-set 源
  reality/                    # x25519 密钥、short_id、伪装目标检测
  certs/                      # 自签面板/Hysteria2 证书
  acme/                       # 面板 ACME 签发、续期与 TLS 热替换
  alerts/                     # 网卡计费、告警事件与通知投递
  sysinfo/                    # 环境自检、BBR、公网 IP 探测、端口占用
  firewall/                   # ufw / firewalld / nftables / iptables 适配
web/                          # Vite + React 前端；web/embed.go 内嵌 dist
scripts/install.sh            # 一键安装/升级/卸载
.github/workflows/            # ci.yml、release.yml
docs/
```

## 6. 数据模型（SQLite）

```sql
CREATE TABLE admins (
  id INTEGER PRIMARY KEY,
  username TEXT NOT NULL UNIQUE,
  password_hash TEXT NOT NULL,         -- argon2id
  totp_secret TEXT,                    -- 后期
  created_at INTEGER NOT NULL
);

CREATE TABLE sessions (
  id TEXT PRIMARY KEY,                 -- 32 字节随机，base64url
  admin_id INTEGER NOT NULL REFERENCES admins(id) ON DELETE CASCADE,
  expires_at INTEGER NOT NULL,
  created_at INTEGER NOT NULL
);

CREATE TABLE settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL                  -- JSON
);
-- 关键 key：web_port, web_path, sub_path, public_host, panel_tls_mode,
--          setup_completed, setup_step, setup_preferences(T5.1), rules(见 CONFIG.md), singbox_version, node_role

CREATE TABLE servers (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL,
  public_host TEXT NOT NULL,
  is_local INTEGER NOT NULL DEFAULT 0 CHECK (is_local IN (0, 1)),
  status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('local', 'online', 'offline', 'pending')),
  last_seen_at INTEGER,
  version TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  updated_at INTEGER NOT NULL DEFAULT (unixepoch()),
  agent_public_key TEXT,
  alert_preferences TEXT NOT NULL DEFAULT '{"interface":"","quota_gb":0,"billing_day":1,"billing_mode":"out"}'
);
CREATE UNIQUE INDEX servers_one_local ON servers (is_local) WHERE is_local = 1;

CREATE TABLE inbounds (
  id INTEGER PRIMARY KEY,
  tag TEXT NOT NULL,            -- 例：vless-reality-443
  protocol TEXT NOT NULL,              -- vless_reality | hysteria2 | (后期) tuic | anytls | trojan_ws
  port INTEGER NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  remark TEXT NOT NULL DEFAULT '',     -- 显示名，订阅里节点名用它
  options TEXT NOT NULL,               -- JSON，协议特定参数（含私钥），见 CONFIG.md
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  server_id INTEGER NOT NULL DEFAULT 1 REFERENCES servers(id),
  UNIQUE (server_id, port),
  UNIQUE (server_id, tag)
);

CREATE TABLE users (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,           -- [a-zA-Z0-9_-]{1,32}
  uuid TEXT NOT NULL UNIQUE,           -- vless / tuic 用
  password TEXT NOT NULL,              -- hysteria2 / tuic / anytls / trojan 用，24 字节随机 base64url
  sub_token TEXT NOT NULL UNIQUE,      -- 24 字节随机 base64url
  enabled INTEGER NOT NULL DEFAULT 1,
  traffic_limit INTEGER NOT NULL DEFAULT 0,   -- 字节，0=不限
  traffic_up INTEGER NOT NULL DEFAULT 0,
  traffic_down INTEGER NOT NULL DEFAULT 0,
  traffic_reset_day INTEGER NOT NULL DEFAULT 0, -- 0=不自动重置；1–28 为 UTC 每月重置日
  traffic_reset_at INTEGER NOT NULL DEFAULT 0,  -- 最近成功重置的 Unix 秒
  traffic_epoch INTEGER NOT NULL DEFAULT 0,     -- 内部采集代号，不出 API
  expire_at INTEGER NOT NULL DEFAULT 0,       -- unix 秒，0=永不
  remark TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  all_servers INTEGER NOT NULL DEFAULT 1      -- T9.2：1=全部服务器（含以后新增），0=仅 user_servers
);

CREATE TABLE user_servers (                   -- T9.2，仅 all_servers=0 的用户有行
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  server_id INTEGER NOT NULL REFERENCES servers(id),
  PRIMARY KEY (user_id, server_id)
);
```

启用的用户默认在所有服务器共享；`all_servers=0` 的用户只用于 `user_servers` 中的服务器（T9.2）。每台服务器仅生成属于自己的启用入站，
并只包含可用该服务器的用户：主控本机生成配置与下发远端期望状态都按服务器过滤，节点镜像收到的就是过滤后的用户（协议不变）。
超额或过期的用户从配置中剔除。用户订阅只含其可用服务器上的节点。

### T1.1 存储约定

- `internal/db.Open(ctx, path)` 接收文件路径（不接收 DSN 或内存库），父目录须已存在；
  自动连接并迁移，失败关闭连接，成功由调用者 `Close()`。本任务不接入 CLI/HTTP 启动流程。
- 使用纯 Go 驱动 `modernc.org/sqlite v1.38.2`；最低 Go 版本见 §13（T6.3 升至 1.26）；
  这是本任务唯一直接新增依赖，其余为驱动的间接依赖，无需 CGO。
- 打开时启用持久化的 `journal_mode=WAL` 并检查返回值；新库并发切换 WAL 时可能立即遇到
  `SQLITE_BUSY`，仅对此错误重试，等待窗口为 5 秒且支持 context 取消。
  每个连接通过驱动的 DSN 参数设置 `foreign_keys=on`、`busy_timeout=5000`（毫秒），
  写连接池最多保留/打开一个连接；T6.10 的独立只读池见 §7 补充。写事务使用 `BEGIN IMMEDIATE`，
  在读取后续写操作依赖的数据前取得写锁；跨连接竞争等待至多 5 秒。
  参数语义见 [驱动文档](https://pkg.go.dev/modernc.org/sqlite@v1.38.2#Driver.Open) 和
  [SQLite PRAGMA 文档](https://www.sqlite.org/pragma.html)。
- SQL 嵌入 `internal/db/migrations/`，文件名为 `0001_name.sql`，版本从 1 连续递增。
  `schema_migrations(version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)` 记录已应用版本
  与 Unix 秒时间戳。一次迁移中所有待执行 SQL 及版本记录在同一事务内顺序执行；失败整批回滚，
  保留迁移前的数据与版本。重复迁移/重新打开不重放已应用版本，不接受有缺口或超出当前二进制的版本历史。
  已发布的迁移不修改，变更以新版本 SQL 追加。
- `GetSetting(ctx, dbOrTx, key)` / `SetSetting(ctx, dbOrTx, key, value)` 用 `SettingKey[T]`
  将键绑定到 Go 类型；支持 `*sql.DB` 与 `*sql.Tx`，写入为 JSON upsert。事务内必须传 `*sql.Tx`，
  不得再次使用单连接池查询。缺失键返回可用 `errors.Is(err, sql.ErrNoRows)` 判定的错误；
  非法 JSON、类型不匹配或顶层 `null` 返回错误及零值，不隐式补默认值。业务取值校验由后续调用方负责。
- 类型映射：`web_port` 为 `int`；`setup_completed`、`block_bittorrent` 为 `bool`；
  `rules` 为 `RulesSettings`（含 `DNSSettings`，字段对应 CONFIG.md §3）；
  `web_path`、`sub_path`、`public_host`、`panel_tls_mode`、`setup_step`、`singbox_version`、
  `panel_name` 为 `string`。T1.1 的初始迁移仅建表。T8.1 新增的本机元数据在 §6 的服务器小节定义。
- 单测全部使用 `t.TempDir()` 下的文件数据库，覆盖迁移幂等/顺序/回滚/并发、连接参数、
  五张业务表的字段/约束/默认值，以及 settings 的持久化、类型检查、事务提交/回滚。

### T1.2 初始化默认值

- 初始化拒绝含有任何业务数据的 DB（允许仅迁移过的空库）；事务的写锁保证并发初始化只有一次成功。
- `setup_completed=false`、`setup_step="welcome"`、`panel_name="boxpanel"`、`block_bittorrent=true`。
- `rules` 使用 CONFIG.md §3 的 `bypass_cn` / `metacubex` / `1d` 和 DNS 默认值，
  自定义域名列表为空（文档中的 example 域名仅是示例）；广告过滤、fakeip、IPv6 默认关闭。
- `singbox_version=""` 表示尚未安装，不在 T1.2 硬编码或下载后续任务的内核版本。
- 不创建代理用户、入站或 sing-box 配置；仅初始化管理员、设置和面板证书。

### T8.1 服务器与角色

- 已初始化的库在迁移 0004 时默认获得 `node_role=master`，新安装由 `init` 写入。预留值 `agent` 由同一二进制存储并由
  `boxpanel info` 显示。两种角色在 T8.1 执行同一套本机流程。
- 迁移建立本机行 `id=1`、`is_local=1`、`status=local`、名称「本机」。空库的本机地址在初始化时填入。
  本机地址以 `settings.public_host` 为准。SQLite 触发器在插入或更新该设置的同一事务同步本机的
  `servers.public_host`，覆盖初始化、设置页、引导、CLI 和备份还原后的修改。其他服务器的地址记录在各自的行。
  面板与订阅链接仍由本机设置生成，订阅中的节点地址取入站所属服务器。服务器名称允许重复，订阅按原规则去重。
- `version` 是 boxpanel 版本，本机在 `serve` 启动时记录。空字符串表示尚无版本记录，`last_seen_at` 可为空。
  入站与服务器通过外键关联，端口和标识分别按服务器唯一。旧入站保留 ID、原始 options、状态、备注和时间戳。
- 迁移按 SQLite 的建表、复制、删除旧表、重命名顺序执行。在同一事务内重建表、恢复索引和触发器、检查外键并登记版本。
  外键模式仅在专用连接上暂时调整，结束时恢复。原入站 ID 的外键引用及告警发件箱对事件的引用一并保留。失败整批回滚。
  [SQLite 表结构迁移说明](https://www.sqlite.org/lang_altertable.html#making_other_kinds_of_table_schema_changes)
- `server_traffic_samples.server_id` 和 `alert_events.server_id` 引用 `servers.id`。
  原 `settings.alert_preferences` 移至本机行，保留计费网卡、额度、账期、口径和事件开关。
  本地采样、账期计算、事件归属与未读概览按本机 ID 读取，通知通道继续按原设置存储。
- 备份仍归档完整数据库和本机证书材料。从 v0.3 备份恢复时，候选数据库先迁移，再检查外键及本机的 Hysteria2 证书引用。

## 7. 配置生效流程（核心，务必严格实现）

```text
所有影响本机服务端配置的写操作（入站/用户/服务端设置/节点同步），以及启动、CLI apply、API restart
  → 进程内互斥锁 + sing-box.json.lock 的 flock（跨 serve/CLI 进程）
  → BEGIN IMMEDIATE（保持写锁直到恢复完成；调用方只能使用传入的 *sql.Tx）
  → 处理上次中断的 .pending 恢复记录
  → 在事务内写 DB，读取一致快照，confgen.Build
  → T7.1b：非 nil mutation + 已有配置逐字节相同 + 防火墙计划相同 + is-active
      → 仅更新 applied_firewall / applied_users / apply_generation 并 COMMIT，返回
    否则继续完整流程：
  → 写 sing-box.json.tmp（0600，同目录）
  → sing-box check -c tmp             失败：删除 tmp、ROLLBACK，不改变当前文件/服务
  → 当前 sing-box.json 原子复制为 .bak（0600）
  → 写 .pending 恢复记录（0600，无凭证）
  → rename(tmp, sing-box.json)        原子替换，文件与目录均同步落盘
  → systemctl restart boxpanel-singbox.service
  → 轮询 is-active，最多 5 秒
  → 同步防火墙服务端口及 Hysteria2 端口跳跃
  → 更新 applied_firewall / applied_users / apply_generation，COMMIT
  → 删除 .pending，释放锁
```

仅涉及远端的入站修改在主控提交期望状态，由节点在本机执行上述流程。见 §18。

### T7.1b 配置不变时只提交数据库

在原进程锁、flock、BEGIN IMMEDIATE 和 pending 恢复之后执行 mutation 并生成配置。
只有 mutation 非 nil、当前文件存在、生成结果与文件**逐字节相同**、前后防火墙计划相同，
且 `systemctl is-active` 成功返回 active 时，才走只提交 DB 的分支：同事务写入
applied_firewall、applied_users 和新随机 apply_generation，再提交资源变更。
不写配置、临时文件、备份或新 pending，不执行 check/restart/firewall；健康探测不是重启。
已有 pending 必须先核对/恢复并清理；这次恢复本身仍可能重启内核，不能跳过恢复直接短路。

显式 Restart/Startup/CLI apply 使用 nil mutation，无论配置是否相同都走完整流程。
内核未运行、状态探测失败、缺少当前配置、配置字节不同或防火墙计划不同也走完整流程；
例如只改 Hysteria2 跳跃范围虽不改变 JSON，仍必须同步防火墙。
状态探测或提交前的取消/超时不提交 mutation。
只提交 DB 的 COMMIT 失败同样丢弃底层 SQLite 连接，并在有界独立 context 中核对 generation：
未提交则返回失败，已提交则返回成功；无法确认返回 500 和核对建议，不声称已回滚。
因该分支没有改变外部状态，不通过重启旧配置来补偿 DB 失败，也不创建新恢复记录。

保持有效的用户编辑上限/有效期/备注/月度重置日、重置 token，以及不改变有效用户集合的
手动/月度清零，现在不会中断其他连接。用户名进入认证配置与路由，改有效用户名称仍会重启；
增加/删除/启停有效用户、变更其被启用协议使用的连接凭证、以及恢复或移除到期/超额用户仍会重启。
节点服务参数、端口、跳跃或 BT 设置改变同样走完整流程；节点备注/客户端 fingerprint 不改变服务端配置。
最终以生成字节、计划和运行状态为准，不按接口名白名单绕过。具体操作表见 [T7.1b.md](T7.1b.md)。

### T2.3 事务与恢复约定

原流程图的「先提交 DB」与校验失败回滚要求冲突，现明确采用**全程持有同一数据库事务**，
直到文件、服务、防火墙成功才提交；不采用事后补偿 DB 的方案。不增加表或依赖。
`singbox.Manager.Apply(ctx, mutation)` 是后续 T3 写操作的唯一入口，mutation 只能在传入事务中
读写，不可自行提交/回滚或执行外部副作用。`Restart` / CLI `apply` / `Startup` 复用此入口。

- 生成/check 失败返回 422；DB 所有写入（包括运行参数）均不提交。check 输出先脱敏，
  不把任意 SQL、命令或凭证原文写入日志。临时文件在所有正常退出路径清理。
- 替换后任一步失败（重启、5 秒内未存活、防火墙、DB 写入/提交）均恢复 `.bak` 并再次重启、
  再次检查存活；同时恢复旧防火墙计划，最后回滚 DB。首次生效没有旧配置时删除新文件并停止服务。
  不从不存在或上一轮遗留的 `.bak` 恢复首次配置。
- 失败响应为 500，附失败时 journal 最近 30 行的脱敏诊断。恢复失败使用
  `singbox_rollback_failed`，明确提示服务/防火墙可能尚未恢复；保留 `.bak` / `.pending`，
  下次生效先重试恢复，恢复仍失败则拒绝继续修改。恢复文件失败时尽力停止新服务。
- 请求取消不会提前释放 DB 写锁：事务生命周期独立于请求，正常工作仍检查请求 context；
  恢复使用独立 context（T6.10 收敛为最多 12 秒，总预算见下文）。外部命令沿用每条最多 5 秒、输出最多 1 MiB 的 runner。
- `.lock` 是持久的锁文件，不删除；进程退出由内核释放 flock，不需人工清理陈旧锁。
  同一受管配置必须对应同一 DB。持有事务期间其他写操作可能等待，只读请求走独立连接；跨连接写竞争仍受
  SQLite 的 5 秒 busy timeout 限制，超时需重试。
- 事务独占一个 `sql.Conn`。COMMIT 出错（例如延迟外键约束）后，丢弃并关闭底层连接，
  强制清理 SQLite 仍可能打开的事务；再用新连接核对 generation。确认未提交则恢复旧状态；
  已提交则保留匹配的新状态。若 DB 不可读、结果无法确认，保留恢复记录、返回 500 并明确提示
  「数据库状态无法确认」，修复 DB 后再自动核对，不声称已经回滚。
- `.pending` 保存本次随机 generation、原配置是否存在、前后防火墙计划。若进程在提交前中断，
  SQLite 回滚未提交事务；下次启动/生效先恢复 `.bak` 与旧规则，再从 DB 生成。
  若 DB 的 `apply_generation` 已匹配 `.pending`，说明已提交，仅清理记录，不错误恢复旧配置。
  这是崩溃后的恢复机制；SQLite、文件和系统服务之间不是硬件级分布式原子提交。
- 面板 Linux 生产启动时执行重新生成/check/生效并重放端口跳跃。失败拒绝启动并给修复建议。
  全新实例尚未安装二进制、无当前配置/恢复记录且无启用入站时，允许启动面板进入后续安装引导。
  非 Linux / `--dev` 启动跳过生效；管理 API 返回 409，CLI apply 失败并提示 Linux/systemd，
  不伪装为已成功生效、不写配置或执行系统命令。T3.1 为 `serve --dev` 资源编辑增加显式
  `DevDBOnly` 开发替身：仅非 nil mutation 可通过同一 Apply 入口提交 DB，始终不生效，
  响应以 `X-Boxpanel-Apply: dev-db-only` 标明；restart/CLI 不使用此替身，详见 API.md。
- `applied_firewall` 存储最近成功的 `{ports:[{port,proto}],hops:[{start,end,port}],traffic_users:[ID...]}` JSON；
  `apply_generation` 是 32 字节 crypto/rand 的 base64url 值，仅用于中断恢复。
  Clash API 运行参数和 Hysteria2 证书约定见 CONFIG.md §2 的 T2.3 补充。
- T2.3 单测以临时 DB/文件、fake runner/systemctl/firewall 覆盖成功、生成/check 失败、重启/存活失败、
  文件失败、防火墙失败、恢复也失败、提交失败、请求取消、并发、启动及恢复记录；真实集成测试只调用
  `.tools/bin/sing-box check` 校验双入站，服务控制/防火墙仍为 fake，无工具时 Skip。
  T3.3 另在 `internal/e2e` 启动临时服务端/客户端进程验证两协议的离线回环，不调用生产服务控制；
  测试专用配置调整与执行边界见 CONFIG.md/INSTALL.md 的 T3.3 说明。

### T6.10 生效期间的读取与超时

- `serve` 在迁移写库之后，对同一绝对文件路径调用 `db.OpenReader`，退出时先关闭读池再关闭写池。
  读池不迁移、不创建库，要求已启用 WAL；使用 `mode=ro`、`query_only=1`、`foreign_keys=1`、
  `busy_timeout=500`，最多 8 个连接，事务使用默认 deferred BEGIN，不能使用写库的 `_txlock=immediate`。
  仅将 `TxOptions.ReadOnly` 加在原写库上不足以解除 BEGIN IMMEDIATE 的锁竞争。
- 公开订阅（包括 sub_path 路由判断）、认证会话检查、用户/入站/规则/设置/引导状态读取、
  links/preview 和证书状态使用读池；多表读取保留单事务快照。生效未提交时返回上一份已提交数据，
  提交后新请求看到新数据；不返回候选用户或 token。不延长读事务到证书文件读取、网络或系统命令。
  Apply/资源 mutation、登录/凭证更新及普通设置写入继续使用写池；不缩短 Apply 的事务锁范围。
- 生效期间上述数据读取不因 Apply 排队超过 1 秒。日志和磁盘配置诊断仍需稳定配置/凭证视图，
  对进程锁使用 TryLock、跨进程 flock 最多等待 100ms；忙时立即返回
  `503 singbox_applying` + Retry-After=1，提示稍后刷新，不暴露候选配置或未经完整脱敏的日志。
- Apply 的进程锁等待、flock 等待和正常工作共用最多 **12 秒**预算。已开始的 SQLite 写事务
  生命周期仍独立于请求取消，以免在恢复前释放写锁；取连接用工作 context，BEGIN 的 SQLite
  busy timeout 仍为 5 秒。已有 pending 的核对/恢复也受总预算约束，恢复未完成不能开始新变更。
- 失败恢复使用独立于请求取消、最多 **12 秒**的 context；正常工作与恢复共用从 Apply 入口计算的
  **24 秒绝对截止时间**，小于 HTTP WriteTimeout=30 秒。COMMIT 失败后的 generation 核对
  也在此截止时间内。优先恢复服务/文件/防火墙，再用剩余预算（至多 1 秒）读取脱敏 journal。
  本地文件同步与 SQLite 调用完成后仍检查截止时间；不启动脱离请求的后台资源写入。
- 正常预算耗尽、恢复成功（或尚未替换配置）时返回 `503 singbox_apply_timeout`，数据库不提交，
  提示刷新核对后再重试。恢复失败/结果无法确认仍优先返回原 `500 singbox_rollback_failed` 语义，
  保留 `.pending/.bak`，后续 Apply 先恢复；不能用 503 声称已恢复。check 的子命令失败/5 秒健康检查
  失败本身不等于总时限耗尽，原 422/500 契约保持。
- sing-box **1.14.4** 没有经官方确认可保持连接的用户配置热替换路径。
  [官方服务管理文档](https://sing-box.sagernet.org/installation/package-manager/#service-management)
  提供 restart；[锁定版本 SIGHUP 处理源码](https://github.com/SagerNet/sing-box/blob/v1.14.4/cmd/sing-box/cmd_run.go#L178-L213)
  先 check，再 cancel/Close 旧实例，然后重新 create，仍会断开旧连接。
  因此不把 SIGHUP 当作无损重载；配置改变时保留 restart/check/回滚，T7.1b 仅优化配置未改变的写操作。
  不新增内核字段、动态用户 API 或 T7.1 流量采样/封禁。

## 8. 安全基线

- 面板默认 HTTPS；新安装尝试 ACME，未签发成功时使用自签备用证书。自签证书主题使用主机本身（IP 或域名），
  不再使用 `CN=boxpanel`，避免证书搜索引擎按主题批量列出面板；旧证书启动时以同一备用密钥重签，固定指纹不变。引导按实际证书类型解释浏览器警告，详见 §13。
- 会话 cookie：`HttpOnly; Secure; SameSite=Strict; Path=/{web_path}/`，有效期 7 天。
- 登录限流：同 IP 5 次失败锁 15 分钟。
- 管理 API 对写操作校验 `Origin`/`Sec-Fetch-Site`，防 CSRF。
- 订阅接口：token 常量时间比较；同 IP 每分钟 30 次限速；token 错误返回与「路径不存在」一致的 404。
- T3.2 的管理员 `/users/{id}/links` 和凭 token 的订阅是可导入凭证的专用出口，必须包含
  用户凭证/订阅 URL；普通 CRUD、预览和日志仍脱敏，服务端私钥永不导出。具体限流与接口边界见 API.md。
- 服务端出站拒绝私有 IP（防止被当跳板访问内网）。
- 面板进程以 root 运行（需要 systemctl、防火墙权限）；不执行任何来自请求参数拼接的 shell 命令，外部命令一律 `exec.Command` 参数数组。

### T1.2 认证实现约定

- 使用 `golang.org/x/crypto/argon2.IDKey`，PHC 格式保存 Argon2id v19：64 MiB 内存、3 次迭代、
  4 lanes、16 字节随机盐、32 字节输出；比较使用常量时间函数。参数见
  [Go Argon2 官方文档](https://pkg.go.dev/golang.org/x/crypto/argon2#IDKey)。仅接受本版本写出的参数，
  拒绝损坏哈希里的任意资源参数。新增直接依赖 `golang.org/x/crypto v0.41.0`，
  用于用户指定的 Argon2id 实现并保留 Go 1.23 最低版本；其间接依赖 `x/sys` 升至 v0.35.0。
- cookie 名称 `boxpanel_session`，32 字节 `crypto/rand` 随机 ID（base64url），数据库持久化，
  固定 7 天不过期续签；到期时刻即无效。登录替换当前 cookie 对应的旧会话并清理到期会话，
  登出删除当前会话；密码/用户名变更及 CLI 重置撤销该管理员全部会话，必须重新登录。
- 同一连接来源 IP 连续失败 5 次，**第 5 次即返回 429** 并锁定 15 分钟；
  正确密码也不能绕过锁定。成功登录清零；未锁定的失败记录在最后失败 15 分钟后清除。
  不存在的用户名也运行同参数的虚拟哈希。限流保存在单进程内存，重启清空；不信任转发 IP 头。
  哈希计算最多一个并发任务，忙时返回 `429 auth_busy` / `Retry-After: 1`；
  限流表最多 10000 个来源，满时拒绝新来源，不驱逐仍有效的锁定。
- 所有非 GET/HEAD/OPTIONS 管理请求（含登录）校验 CSRF。存在 Origin 时必须精确匹配
  实际请求的协议、主机、端口，拒绝 null、无效 Origin；Sec-Fetch-Site 若存在仅接受
  `same-origin` / `none`，同站的其他来源也拒绝。两者都缺失时允许 CLI 请求，
  含 JSON body 的认证操作要求 `application/json`。不添加通配 CORS 或信任代理头。
- 开发模式的 Vite 代理保留原 Host，浏览器仍走同源 `/api`；不放宽来源检查。
  `--dev` 是唯一 HTTP 模式，cookie 的 Path 为 `/`，仅 Secure 为 false。
- API 错误包含中文说明和下一步建议。请求日志仅记录已知 API 路由类别、状态、耗时；
  不记录原始 URL、query、body、Cookie、密码、哈希或 panic 值。panic 丢弃未提交的响应及 cookie，
  返回统一 JSON 500。当前仅缓冲小型认证 JSON 响应，不提供流式 API。
- T1.2 在可写路径、非特权端口运行无需 root；生产 root 要求针对后续 systemd/防火墙操作。

## 9. T1.3 系统自检与防火墙边界

本节补齐原规格未定义的采样、平台与防火墙行为；不实现 T2 的 sing-box 安装、systemd
服务管理、启动时规则同步或端口跳跃，也不增加 setup API、引导 UI 或防火墙 HTTP 写接口。
不新增依赖。

- `internal/host.Files` 封装文件读取、原子写入和删除，`host.Runner` 封装命令查找与执行。
  `/proc`、`/sys`、`/etc/os-release`、BBR 文件和全部系统命令均通过这些接口；磁盘统计、
  时钟、HTTP IP 探测及防火墙状态也可注入。原生命令用参数数组，无 shell，固定 `LC_ALL=C`，
  单条命令最多 5 秒，输出最多 1 MiB。单测只用假命令/假系统数据与临时普通文件。
- Linux 生产模式读取发行版 ID/版本、Go 架构名；虚拟化优先读取 `systemd-detect-virt`，
  缺失时从 cgroup / DMI 中识别常见类型，无法确定返回 `unknown`，不猜测为物理机。
  `ss -H -lntu` 检查推荐的 `443/tcp`、`8443/udp`；任一地址上的占用均视为该端口被占用，
  IPv4/IPv6 一并解析。此结果只是快照，不预留端口，也不代表云安全组已放行。
- 非 Linux 或 `--dev` 下自检只返回平台提示，状态指标为占位值；不读 Linux 系统文件、
  不探测外网、不执行系统命令。BBR 开启与重新探测 IP 返回不支持（API.md）；
  firewall `Status/Open/Close` 为 no-op（参数校验仍保留）。
- BBR `enabled` 表示默认 TCP 拥塞控制为 `bbr`；`available` 表示已注册 BBR 或
  `modinfo tcp_bbr` 确认模块可用。开启时按需 `modprobe tcp_bbr`，原子写入
  `/etc/sysctl.d/99-boxpanel-bbr.conf`（0644），仅包含 `net.core.default_qdisc=fq` 和
  `net.ipv4.tcp_congestion_control=bbr`，再用 `sysctl -p` 加载该文件并重读校验。
  不运行 `sysctl --system`。失败尽力恢复两个运行时参数及原文件（原来不存在则删除），
  即使请求取消也尝试恢复；恢复失败仍返回错误，不声称成功。已加载的模块不卸载。
  其作用是默认队列和新 TCP 连接，不替换已有连接或网卡现存队列。
  语义依据 [内核 TCP 参数](https://www.kernel.org/doc/html/latest/networking/ip-sysctl.html)
  与 [默认 qdisc 文档](https://www.kernel.org/doc/html/latest/admin-guide/sysctl/net.html)。
- firewall 暴露 `Status(ctx)`、`Open(ctx, port, proto)` / `Close(ctx, port, proto)`；
  `port` 为 1–65535，`proto` 仅接受小写 `tcp` / `udp`。操作串行化，每次重新检测，
  优先选择活动的 ufw → firewalld → nftables → iptables；已安装但未启用的工具不遮蔽
  后续活动后端。检测失败（含权限不足/异常输出）直接报错，不当成「没有防火墙」。
  没有活动后端则不写规则，也不自动启用防火墙、修改默认策略或清空规则集。
- ufw 使用带 `boxpanel:<proto>:<port>` 注释的 allow/delete；firewalld 使用默认 zone，
  分别查询/更新 runtime 和 permanent 的端口项，不 reload，避免丢弃其他运行时规则。
  这两个高层管理器按端口管理，调用方须保证端口专用于面板管理的服务；不以 Close
  强制 deny，也不删除其他形式的放行规则。自定义 firewalld zone 需管理员另行放行。
- nftables 解析 JSON 规则集，在每条 `inet/ip/ip6` 的 input filter 基链开头插入带标记的
  accept；重复 Open 不重复添加，Close 只按 handle 删除相同标记的规则，不建一个无法
  覆盖后续 drop 的孤立基链。iptables/ip6tables 用带相同标记的 INPUT 规则，先 `-C`
  检查，再 `-I/-D`，IPv4/IPv6 都处理，工具/权限不完整时报错。
  这两种后端只改运行时规则，持久重放留在 T2.3；不覆盖系统已有持久化配置。
  多条更新中途失败返回错误，可重试完成剩余更新，不做全局防火墙回滚。
  多套防火墙同时活动或 ingress/forward/云安全组规则不在单一后端适配范围。
  命令依据 [ufw 手册](https://manpages.ubuntu.com/manpages/jammy/man8/ufw.8.html)、
  [firewalld 手册](https://firewalld.org/documentation/man-pages/firewall-cmd) 与
  [nftables 手册](https://www.netfilter.org/projects/nftables/manpage.html)。

## 10. T2.1 二进制与 systemd 边界

- 锁定 sing-box 1.14.4（2026-10-24T01:04:25Z），版本与发布时间常量集中在
  `internal/singbox/version.go`；下载、校验、开发工具与路径覆盖约定见 INSTALL.md §4。
- 新增 CLI `singbox install|status`、两个 systemd 单元生成函数与可注入的控制接口。
  服务状态接入 T1.3 的系统自检与状态接口；状态不以 DB 版本记录代替实际二进制检查。
- 安装只原子替换验证后的二进制、写入单元并 daemon-reload；不启用/启动/重启服务。
  同版本可重试补齐单元及 DB 记录，已有配置时的版本升级需要 T7.6 的 check/回滚流程。
- 非 Linux/开发模式保持无系统副作用。下载和命令接口可注入，测试不依赖网络或 systemd。
  不新增 Go/前端依赖；配置生成、配置写入、check/apply、端口跳跃与防火墙同步留在 T2.2/T2.3。

## 11. T5.1 引导元数据

`setup_preferences` 是可选的 `{domain:string,hysteria2:bool}` 设置键，旧库不存在时按空域名、
Hysteria2=true 读取，首次保存时写入，不修改已发布迁移。setup/status 原子保存进度和场景，
域名需通过本机公网 A/AAAA 校验才写 public_host。这里仅更新客户端元数据；节点/用户创建仍
复用既有 API/Manager.Apply。端口自测只连接系统探测的本机公网 IP，不信任请求或 public_host。
详细 API、超时/注入及开发边界见 API.md 的 T5.1 约定；不实现 M6/M7。

## 12. T6.1/T6.2 安装与发布

`scripts/install.sh` 只协调系统依赖、经 SHA-256 校验的 Release 安装/替换和 systemd 生命周期。
初始化、内核安装、配置生效、防火墙、BBR、就绪探测都调用 Go CLI；不在 shell 解析 DB 或生成配置。
新增可选 settings 键 `panel_firewall_ports`（整数数组）记录安装器开放过的面板 TCP 端口，
无新迁移；成功安装实例的生产启动重放当前端口，卸载合并当前/未完成生效计划后清理规则。
保留数据的卸载不清除配置恢复记录，重装只允许恢复 DB 记录的同版本内核，不推进 T7.6。
生命周期、失败重试、非交互确认、路径/下载约束及 CI/release 产物契约详见 INSTALL.md §2/§3/§5。


## 13. T6.3 面板可信证书

- `panel_tls_mode` 是期望策略：生产 `acme | self_signed`，开发独有 `http`。
  新 init 写入 `acme` 并生成原有自签备用证书，首次签发由 serve 后台执行；HTTPS 先就绪，
  签发失败不阻断安装/启动。旧库保持原策略，由设置页主动申请。失败时期望策略仍为 acme，
  实际证书类型在 `/cert.type` 显示 self_signed，避免停止自动重试或把自签误报为可信。
- 新包 `internal/acme` 使用 `golang.org/x/crypto/acme v0.58.0`，复用依赖、不引入 lego、
  不手写 JWS。原 v0.41.0 缺少 profiles；v0.58.0（2026-10-09，已超过 7 天）新增
  [WithOrderIssuanceProfile](https://pkg.go.dev/golang.org/x/crypto/acme#WithOrderIssuanceProfile)
  并支持 IPIDs。按其 [go.mod](https://github.com/golang/crypto/blob/v0.58.0/go.mod)
  将项目最低 Go 版本从 1.23 提至 **1.26**，x/sys 随之更新为 v0.49.0；CI 继续用 Go 1.27，CGO=0。
- IP 使用 `ip` 标识符、IP SAN 和强制 `shortlived` profile；域名使用 `dns` 标识符、DNS SAN，
  不传 profile，采用 CA 默认（LE classic）。按 [LE 官方公告](https://letsencrypt.org/2026/01/15/6day-and-ip-general-availability/)
  IP 证书约 160 小时。续期统一按证书实际 NotBefore/NotAfter 的 **1/2 寿命**计算，
  不硬编码“classic 30 天”（90 天证书的半寿命实际是 45 天）。
- 仅 HTTP-01：每次签发/续期临时监听 TCP :80，其他路径空白 404，结束或取消关闭监听和在途连接；
  80 占用立即失败，不借用 443、不停止其他服务。每次签发总窗口 2 分钟。
  生产启动及签发前复用本机防火墙适配器放行 TCP 80，先登记 `panel_firewall_ports`，
  可供卸载清理；不修改云安全组。改回自签停止签发和续期，保留已登记放行规则供卸载清理。
- 账号按 directory 哈希隔离；材料在 `<data-dir>/certs/`，目录 0700、文件 0600。
  每次证书链和私钥作为一个 PEM bundle，临时文件 → fsync → rename → 目录 fsync，
  名称按内容 SHA-256 生成；原 `panel.crt/key` 不覆盖；T7.5 在成功切换后仅保留当前和上一份 panel-*.pem。
  切换主机或证书到期回退时，用同一长期回退密钥为当前主机签发自签证书，详见 §17。
- 可选 settings 键 `panel_certificate` 保存实际类型、主机、签发者、有效期、上次尝试/成功、
  固定错误码及下一步提示、连续失败数、下次重试、内部 bundle 文件名及 directory；没有新迁移。
  内部文件名和 directory 不出 API，私钥/账号/挑战 token/CA 原始错误不进日志或 API。
  证书启用前验证公私钥匹配、SAN、有效期、非 CA 叶证书及 serverAuth 用途。
- 后台每分钟检查一次；失败从 5 分钟指数退避，上限 6 小时，策略随重启保留。
  续期失败保留仍有效的当前可信证书；过期则恢复有效自签备用证书并继续重试。
  连续至少两次失败且当前证书剩余 <24 小时返回 warning，面板全局醒目显示下一步。
  `tls.Config.GetCertificate` 从原子指针读取当前证书；新连接立即使用新证书，现有连接无需重启。
- 设置提交后通知 worker；public_host 改变且策略为 acme 时自动重新申请；self_signed 保持自签。
  设置变更取消在途订单，激活前在数据库事务内重新核对主机/策略，丢弃过时的签发结果。
  签发、网络和防火墙操作不持有 settings/Apply 事务，不引入第二条 sing-box 配置写入路径。
- 时钟、Issuer、HTTP client、directory、challenge listener 和放行端口均可注入。
  测试使用临时 DB/文件、假 CA HTTP 服务器及本地 TLS 握手；不访问 LE 正式环境。
  未引入 Pebble 依赖或额外真实 CA 测试。


## 14. T7.1c 内核流量统计与自动停用

T7.1 的 Clash `/connections` 快照在真机 20 MB 下载中只计到约 26%，已移除连接轮询，
不提供近似退路。历史调研见 [T7.1.md](T7.1.md)，本节为当前契约。

- 每个合格用户仍使用 `auth_user` → `direct-u<ID>`，位于 sniff/BT reject/resolve/private reject
  之后。Linux 生产配置增加整数 `routing_mark = 0xb7000000 + ID`，保留高字节 `0xb7` 的范围，
  ID 必须在 1–16777215；超界拒绝生成并给修复建议，禁止截断/回绕。普通 direct、服务器 DNS
  和 Reality 握手不加 mark。开发/非 Linux 不加 mark、不操作 nft、不运行采集调度。
  字段依据 [锁定 v1.14.4 Dial Fields](https://github.com/SagerNet/sing-box/blob/v1.14.4/docs/configuration/shared/dial.md#routing_mark)：
  支持整数和十六进制字符串，仅 Linux。必须为此预留 fwmark/ct mark 范围，避免管理员策略路由冲突。
- 使用独立 `table inet boxpanel_traffic`，`output`、`input` 都是 filter 基链，priority mangle
  （-150，在 conntrack -200 之后），policy accept，不改变系统准入策略。output 匹配用户 meta mark
  及 TCP/UDP，执行 `ct mark set meta mark` 并累计 `up_u<ID>`；input 匹配用户 ct mark、
  TCP/UDP 且 `ct direction reply`，累计 `down_u<ID>`。因此 TCP、UDP/QUIC 的每个包都计数，
  不依赖连接是否仍存活；方向限制避免回环请求被算作下载。两地址族共用 inet 表。
  [nftables 官方手册](https://www.netfilter.org/projects/nftables/manpage.html) 的 CHAIN、COUNTER、
  CONNTRACK STATEMENT 为语法与优先级依据。
- 表、规则和用户计数器纳入 `applied_firewall.traffic_users` 及 pending 前后计划；旧记录缺字段视为空。
  完整 Apply 同步时原子 flush 本表两条链并重建规则引用，仅为新增用户创建命名计数器、删除离开用户的
  计数器；原有用户的 counter 对象不重置。恢复/启动重放同样差量处理，卸载清理本表。
  T7.1b 的配置/计划不变短路不触碰 nft。统计基链不参与“活动 INPUT 防火墙”的检测或端口放行。
  nft 缺失/权限/语法失败不能静默降级；生效按原机制回滚，并提示安装 nftables/核对 NET_ADMIN 后重试。
- 每 10 秒执行 `nft -j list counters table inet boxpanel_traffic`，不请求 Clash API。
  主控进程第一次成功读取仅建立基线，节点恢复上次落库的内核基线（§19）；随后每用户、每方向累计非负差值。
  某方向计数变小视为重建，以当前值计增量；新出现的用户以当前值计增量。未知用户忽略，
  删除用户回收基线，读取失败保留基线和待写增量；非法 JSON/负数/重复/不完整计数对不推进基线。
  uint64 超过 int64 时饱和处理。无生效用户时建立空基线，无需访问尚不存在的表。
- 口径为**服务器与目标站点之间的 IP 层字节**：上传=服务器发出、下载=服务器收到，包含 IP/TCP/UDP
  头、ACK 和重传，不含客户端到服务器的加密开销，也不含服务器自身 DNS 解析；与客户端显示可能相差
  几个百分点，小包占比高/重传多时差异更大。既有历史计数保留，不追溯补算旧版漏计。
  主控面板停止期间至重启首次基线的用量不补算，节点同一次系统启动内可按 §19 补算。系统重启/表被外部重建、用户计数器删除时
  尚未采样的尾段无法恢复。正常存活计数器保留短连接完整累计值，采集暂时失败后可补差值。

运行与一致性（延续 T7.1/T7.1b）：

- 主控每 60 秒、节点每 30 秒在同一个短写事务中批量 `traffic_up/down += 增量`，无网络、内核或防火墙操作。
  Flush 使用至多 1 秒 context（含写池排队），失败全部回滚、保留增量重试。
  SQLite BEGIN 的底层 busy timeout 仍沿用 §6；读请求继续走 T6.10 独立只读 WAL 池。
  写入同时保存内部 `settings.traffic_batch` 标记；若上次 COMMIT 结果无法确认，下次写入前核对标记，
  扣除已提交的批次后仅重试剩余增量，避免生效事务结果不确定时重复累计。
  正常退出尽力最后采样并落库（采样 5 秒、落库至多 1 秒）；失败记录下一步提示。
  主控崩溃或强制终止可能丢失尚未落库的增量，通常至多 60 秒，写失败期间可能更长。节点按 §19 从内核补差值。
- 页面/API/Subscription-Userinfo 均读取主控已落库值。自动停用检查额外纳入主控内存增量，
  不必等待下一轮落库。面板用户列表/详情每 60 秒刷新；不在读取请求中触发采样或落库。
- 新迁移 `0002_user_traffic.sql` 追加 reset_day/reset_at/epoch 三列，旧用户默认 0、不自动重置，旧计数保留。
  epoch 为内部防重置竞争代号。新建用户用 crypto/rand 生成正初值，用于隔离不同时期的采样。
  手动/月度清零与 epoch+1 在同一 Apply 事务中提交。旧 epoch 增量落库时条件更新并丢弃，
  同秒重复重置也不互相混淆。用户计数器跨 epoch 存续时，首次观察仅重建基线，不补记重置前字节。
- Manager 每次成功 Apply 在同一事务保存 `settings.applied_users`（ID 数组，无启用入站时为空），
  与 apply_generation 一起提交/回滚，表示当前配置实际包含的用户。启动重新生效会补齐旧实例的此键。
  调度器每 30 秒检查到期/超额且仍在该数组中的用户，使用与 confgen 相同的 UserEligible 判定，
  合并为一次 Manager.Apply；事务内再次核对并同步待写增量，禁止绕过 check/原子替换/重启/存活/回滚。
  成功后日志仅记用户 ID 和 expired/exhausted 原因，不修改 enabled；重启断开已有连接，入站不再接受其认证。
  普通情况到期/超额检测延迟至多约 30 秒，另加一次生效时间；失败从 30 秒指数退避至最多 10 分钟，
  下轮重试。用户提高限额、延期或清零时沿用资源 Apply 恢复，无额外手动操作。
- `traffic_reset_day=1–28` 时，在 **UTC 本月该日 00:00 后**首次检查清零并生效，
  `traffic_reset_at >= 本月边界` 即不重复。0 关闭；停机跨月后只补本月已到的边界，不补每个错过月份。
  手动重置也更新 reset_at，因此当月边界后的手动清零会抑制当月再次自动清零。
  月度清零在配置不变且内核运行时只提交 DB，不重启；跨 epoch 存续的计数器按上述规则重建基线。
  月度清零不限 enabled，可能恢复仅因超额被移除的用户（恢复会改变配置，仍重启）；到期/手动禁用仍保持不可用。
  多用户清零、到期、超额共用一次 Apply；失败时计数、reset_at、epoch、applied_users 一起回滚。

完整评审说明与验收记录见 [T7.1c.md](T7.1c.md)；前序记录见 T7.1/T7.1b。无新依赖。


## 15. T7.5 备份与恢复

实现集中在 `internal/backup`，CLI、HTTP 下载、每日 worker 共用归档生成；CLI 和面板后台共用恢复事务。
不增加依赖、迁移或 sing-box 配置入口，不涉及多服务器、告警和升级任务。

### 格式与密钥

- 归档 v1 为单个 gzip 压缩 tar，只有 `manifest.json`、`boxpanel.db` 和 `certs/<普通文件名>`。
  DB 使用参数绑定的 `VACUUM INTO ?` 生成一致性快照，不复制活动 db/wal。
  全部 certs 材料包括 Hysteria2、ACME 账号、当前/上一份面板 bundle、原自签材料和 `panel-fallback.key`。
  不含服务端 JSON、WAL/SHM、备份目录、锁或 bak/pending。manifest 记录 format=1、boxpanel_version、
  schema_version、created_at、public_host 及 files 的 SHA-256 小写 hex。
- 手动导出全部加密：外层文件 `.tar.gz.enc`，固定头 `BOXPANEL-BACKUP` + 0x00 + 0x01，
  接 16 字节随机盐、24 字节随机 nonce、XChaCha20-Poly1305 密文（含 tag）。整个头作为 AEAD AAD。
  scrypt 固定 N=32768、r=8、p=1，导出 32 字节密钥；不接受文件指定的任意 KDF 资源参数。
  使用现有 x/crypto/scrypt、chacha20poly1305.NewX；盐/nonce 均来自 crypto/rand。
  口令至少 12 个 Unicode 字符且不超过 1024 UTF-8 字节，不 trim、不保存，不通过进程参数传递。
- 输入上限 256 MiB，解压总量 576 MiB（含 tar 头与填充），至多 512 个数据文件加一份 manifest。数据库不超过 512 MiB，每个证书文件不超过 64 MiB，
  manifest 不超过 128 KiB。拒绝重复路径、路径穿越、绝对/Windows 路径、反斜杠、链接、目录、设备等非普通条目。
  要求 gzip CRC/尾部完整，拒绝多流/额外尾随内容；每个数据文件与 manifest 一一对应且 SHA-256 匹配。
- 本任务采用可迁移的标准目录布局：DB 为 `<data-dir>/boxpanel.db`，所有证书在 `<data-dir>/certs/`，
  主控回退密钥为 `certs/panel-fallback.key`，旧安装材料为 `certs/panel.crt/key`，
  配置为 `<data-dir>/sing-box.json`。内核二进制在数据目录之外。
  数据目录可覆盖；独立外置路径拒绝操作并给迁移建议，避免悄悄漏备份固定指纹材料。

### 生命周期与回滚

- 解密和验证在目标数据目录的同级 0700 临时目录完成；核对 manifest 与 DB 实际迁移号，
  新 schema 拒绝并提示升级，旧 schema 运行现有迁移。检查 integrity_check、foreign_key_check、
  管理员与面板配置，并验证引用的面板/Hysteria2 证书和匹配私钥、固定指纹，拒绝缺失材料。
  若存在 `panel_fallback_pin`，备份和恢复校验回退私钥与该 pin 一致。升级前的备份仍按原证书材料校验。
  在候选库清空 sessions、checkpoint 并关闭 DB；现有库尚不修改。
- 用数据目录同级 `.restore-lock` 互斥恢复（中断遗留时，确认无恢复进程后才人工移除）。
  systemctl stop 面板和内核，等待退出；读旧生效计划/已登记面板端口并关闭 CLI 连接，
  按既有 CleanupFirewall 清理目标旧规则（含 pending），不删除原恢复材料。
  原数据目录整体 rename 为 `.pre-restore-<UTC时间>-<随机后缀>`，候选目录 rename 到原位置并同步父目录。
- 备份中的 applied_firewall 是源机器运行记账，在目标先重置为空，再通过唯一的 Manager.Restart
  从 DB 生成 → 临时文件 → check → 原子替换 → 重启/存活 → 防火墙 → 提交；绝不恢复备份的 JSON。
  恢复面板端口，启动面板，其正常 Startup 同样完整生效；使用本机信任材料校验 HTTPS readiness。
  所有 SQLite 连接在目录替换前关闭；面板上传通过独立 systemd-run 工作进程完成上述操作。
- 停止、目录替换、生效或启动任一步失败，独立最多 90 秒恢复预算：再次停服务，失败候选另存 `.failed`，
  原目录移回，清理候选端口/计数器并恢复旧计划；原先运行的内核经 Manager.Restart 校验恢复，
  原先运行的面板重新启动并检查就绪。自动恢复也失败时明确报告需人工修复，不声称已恢复；保留诊断材料。
  普通失败有自动回滚；断电/SIGKILL 下不声称硬件级事务原子性，应使用完整 pre-restore 目录人工核对恢复。
- 成功保留整个原目录供审查/人工取回；备份身份保持不变，全部会话失效。
  public_host 为 IP 时尽力探测当前公网地址，不同或探测失败给出 set-host/DNS 提示；
  IP 迁移不能保持旧 IP 链接可达，使用域名并切 DNS 可保持客户端订阅地址。

### 每日与证书清理

- 生产 serve 每分钟检查，在 UTC 日期首次运行时备份（启动补当天一次），失败当天不重复，次日再试。
  `<data-dir>/backups/` 为 0700，自动 tar.gz 和状态文件为 0600；成功写完并 fsync 后才轮转，保留最近 7 份。
  状态 `{last_attempt,last_success,result}` 原子持久化，重启不重复当天任务；失败保留上次成功时间。
  不含该状态与自动备份自身，避免递归归档。面板提醒同机风险，建议定期异机保存加密文件。
- 成功切换证书后清理未引用的旧 panel-*.pem，DB panel_certificate.previous_file 记录上一份，跨重启保留。
  只删除文件名严格匹配的普通 bundle，不删除 fallback、账号或 Hysteria2 材料。
  备份快照/证书读取与证书激活/清理使用 certs.lock 的跨进程 flock，防止归档引用的 bundle 被并发清理。

依据：[SQLite VACUUM INTO](https://www.sqlite.org/lang_vacuum.html#vacuum_with_an_into_clause)、
[x/crypto scrypt](https://pkg.go.dev/golang.org/x/crypto/scrypt)、
[XChaCha20-Poly1305](https://pkg.go.dev/golang.org/x/crypto/chacha20poly1305)、
[systemd-run](https://www.freedesktop.org/software/systemd/man/latest/systemd-run.html)。

## 16. T7.9 服务器流量、通知与告警

### 网卡账期

- Linux 生产面板启动时读取 `/proc/net/dev`，随后每 60 秒保存所选网卡的 RX、TX 字节增量。`ip -4 route show default`
  优先选最低 metric 的 IPv4 默认路由，缺省时查 IPv6 默认路由。并列时采用首条适用路由，多路径采用该路由中首个 dev。
  设置可指定非回环网卡。首次采样和切换网卡时只建立基线。某个方向计数器减少时，以该方向当前计数作为增量。
- 样本按结束采样时刻归入 UTC 账期，周期为计费日 00:00 到下月同日 00:00，包含开始、排除结束。跨界采样间隔
  的整段增量归入结束侧。切换网卡时仍保留本期已记录的用量。样本保存最近 62 天，调整计费日后按新边界重算当前周期。
  面板停机到重启首次基线的间隔无法补计，系统重启前的未采样尾段也可能遗漏。
- `quota_gb` 为十进制 GB（10 亿字节每 GB）的非负整数，0 关闭服务器用量告警。默认计费日为 1，口径为 `out`。
  先汇总周期内 RX 和 TX，再按 `out=TX`、`in=RX`、`both=RX+TX`、`max=max(RX,TX)` 计算已用值。
  用户用量仍为 §14 的服务器与目标站点之间的 IP 层流量。双向网卡计费下，代理流量通常约为两倍用户用量，
  还含加密开销、端口扫描和系统流量。VPS 账单以服务商的账期、计费口径和计数为准。
- 迁移 `0003_alerts.sql` 添加 `server_traffic_samples`、`alert_events`、`alert_outbox` 和 `alert_attempts`。
  T8.1 将样本与告警事件的 `server_id` 关联到 `servers` 表。通知通过事件关联服务器。用户增加稳定的内部 `alert_identity`，
  从既有采集 epoch 初始化，新用户与随机初始 epoch 一起写入，避免复用 ID 与同一有效期的旧事件冲突。

### 事件与投递

- 默认打开各事件开关，三个通道默认关闭。扫描每分钟执行一次，使用已提交的用户流量和适用的告警开关。
  启用用户在用量达到 80%、100% 时按流量 epoch 去重，在剩余不超过 72 小时和已到期时按到期时间去重。
  有本机生效用户时，自动停用事件由 T7.1 调度器在实际生效事务内写入，并同时检查命中的用量和到期阈值。
  仅远端生效时，远端用量越额与告警在同一汇总事务提交（§19）。事务回滚时，关联的告警与通知行一并回滚。
- 服务器用量按账期起点、阈值去重。证书告警复用 `acme.Status.Warning`，按当前证书到期时间去重。
  Linux 生产内核探针复用 `systemctl is-active`，连续两次失败创建一次停机告警。连续失败数和告警状态跨面板重启保留。
  状态恢复时仅为已经记录停机告警的事件生成恢复告警。告警状态与去重表保存在 SQLite。
- 告警与当时启用的通道各一条发件箱行在同一事务提交。概览从告警表读取未读事件，独立于外部投递结果。
  每通道独立领取和发送，网络请求在事务外执行。投递失败按 30 秒、60 秒、120 秒等指数退避，上限一小时，
  24 小时停止重试并保留失败摘要。重启后继续待投递事务，领取后未记录结果的请求在短租约过期后可再投递。
  服务商已经接收请求而响应或本地提交丢失时，重试可能产生重复的外部通知。
- 每个通道滚动一小时最多发起 30 次 HTTPS 请求，含重试和测试。第 30 次有多条待发送时合并为一个摘要。
  满额期间的新待投递项排队合并，在下一可用名额发出一条摘要。每项事件和投递状态仍可在面板查询。
  停用通道时结束其待发的自动通知。已保存凭证的停用通道仍可测试，已经发出的请求按原接收方处理。
- 通道配置使用 SQLite settings。面板只返回掩码和固定错误代码。外发正文仅从服务器地址、事件、用户名、
  用量和 UTC 时间构造。所有投递要求 TLS 证书校验，且禁止代理和重定向。自建 Bark 在保存时校验 DNS，
  HTTPS 建连时使用 `reality.PublicIP` 和特殊地址检查验证全部 DNS 答案，并连接验证通过的 IP，TLS 仍验证原域名。
- 开发与非 Linux 环境可配置通道及发送测试。网卡和 systemd 探针仅在 Linux 生产模式启用。
  API 和页面行为见 [API.md](API.md#t79-通知与告警)、[FRONTEND.md](FRONTEND.md#12-t79-服务器流量与通知)，
  请求格式依据和评审记录见 [T7.9.md](T7.9.md)。

## 17. T8.2 / T8.2b 节点注册与心跳

- 同一个二进制按 `node_role` 运行主控或节点。节点的 `serve` 启动本机受管 sing-box、用户计数与网卡采样，
  并主动连接主控。节点没有管理监听、面板用户或 ACME worker。主控通过节点主动发起的 HTTPS 请求进行双向身份校验。
- 迁移 0005 扩展 `servers.status`，加入 `removed` 并保留原 ID、外键和历史流量。主控移除节点时清空公钥，
  保留服务器行及其历史，服务器列表和订阅忽略该行。离线节点仍沿用 T8.1 的订阅规则。
- `agent_join_tokens` 保存令牌的 SHA-256 摘要、服务器名称、过期秒数和用于撤销的编号。令牌是 32 字节随机值，
  以无填充 base64url 传输，主控对 UTF-8 令牌字符串计算摘要。消耗令牌与写入 `pending` 服务器行在同一事务完成。
  T8.6 的迁移 0008 保存已使用令牌与服务器 ID 的关联。已使用令牌立刻失效，只在原有效期内提供关联状态。
  签发时清理过期记录。备份恢复会清空尚存的加入令牌，防止快照恢复已使用或已撤销的令牌。
- Ed25519 密钥在节点生成。私钥种子存数据目录 `agent.key`（0600），公钥随注册发送。
  节点 SQLite 保存角色、主控 URL、可选证书 pin、服务器 ID、公钥和最近心跳结果。
- 主控首次启动证书管理时，将回退私钥持久化为 `certs/panel-fallback.key`（0600）。升级优先迁移当前或上一份
  自签 bundle 中的密钥，其次使用原 `panel.crt/key` 的自签密钥。没有可用自签材料时生成新密钥。
  `panel_fallback_pin` 记录该密钥的公钥指纹，已记录身份但文件缺失或不匹配时提示恢复原密钥。
  新 host、到期及 ACME 续期失败回退时沿用同一密钥签发自签叶证书。ACME 使用独立密钥。
- 节点以主控面板首页 HTTPS URL 为基地址，拒绝重定向。TLS 最低 1.2。HTTPS 主控生成的每条加入命令附带
  固定回退公钥 SPKI DER 的 SHA-256（无填充 base64url）。节点可凭有效期内匹配的叶证书 pin 建连，或凭
  标准 `x509.Verify` 验证系统 CA 链和主控 URL 的主机名建连。旧 pin 不匹配时可通过 CA 链建连。空 pin 只走系统信任，
  主控回退到系统未信任的自签证书时需要使用带固定 pin 的命令重新加入。若旧自签密钥已丢失，旧 pin 节点适用同一限制。
- 注册只接受公网节点地址。未提供 `public_ip` 时检查实际 TCP 对端地址。私网、回环、共享地址、文档示例和保留地址
  返回 422，令牌仍可用于修正后的请求。节点可通过 `--public-ip` 提供 NAT 对外映射的地址。
  [IANA IPv4 特殊用途地址](https://www.iana.org/assignments/iana-ipv4-special-registry/) ·
  [IANA IPv6 特殊用途地址](https://www.iana.org/assignments/iana-ipv6-special-registry/)
- 签名覆盖 HTTP 方法、含面板路径的完整 URL 路径、Unix 秒、nonce 和原始请求体 SHA-256。
  主控校验时间偏差上限 120 秒，公钥取自活动服务器行。每个节点的 nonce 在进程内缓存 5 分钟。
  缓存按最近成功用时清理过期项，最多 65,536 条。缓存已满时拒绝新 nonce，活动项保留到期。
  重放、时间偏差、未知或已移除节点、验签失败均返回同一 401。
  节点收到 401 后按秒比较响应 `Date` 和本地时钟。偏差超过 100 秒时记录 NTP 提示并清除连续认证失败计数。
  缺少有效 `Date` 或偏差不超过 100 秒时沿用原认证失败提示。
- 首次心跳使服务器变为 `online`，更新版本及最近联系时间。主控每 30 秒检查，超过 90 秒未成功联系则标为
  `offline`，重新联系时转为 `online`。`pending` 等待首次联系。断线时本地内核和计数继续运行。
- 心跳携带内核是否运行及节点进程运行秒数。主控更新健康、联系时间和版本。T8.6 还保存最近一次报告的运行秒数，未知时为空。

## 18. T8.3 期望状态同步

- 迁移 0006 为远端服务器保存期望版本、已生效版本、最近同步错误和内核健康。入站变更和受影响远端服务器的版本在同一事务提交。
  用户凭证或有效性变化、服务端 BT 开关的版本变更由数据库触发器纳入同一事务。流量样本只有越过配额边界时才使版本失效。
  自然到期通过每台节点的上次核对时间与当前时间比较，在主控响应心跳或读取期望快照的事务中推进版本。
  客户端专用分流规则、服务器名称和订阅地址不进入节点生效版本。
- 节点成功联系后每 20 秒发起一轮心跳，为通常 30 秒内生效留出配置校验和启动时间。收到不同版本立即签名拉取。
  拉取在同一事务核对身份、读取版本与入站、筛选已启用且未到期、未超额的用户，以及读取服务端路由设置。
  主控不可达按原 5–60 秒退避，继续使用最后成功生效的版本。节点采集、保存并上报本地流量（§19），由主控执行到期、超额和月度重置。
- 节点在一次 `Manager.Apply` 事务内替换镜像入站和有效用户，保存路由和已生效版本。镜像使用主控 ID 及节点的本机
  `server_id`。同 ID 和 UUID 的用户保留本地累计用量。镜像的到期、配额和月度重置为零，由主控提供成员资格。
  core 校验、原子替换、回滚、配置/防火墙计划不变时免重启与单机路径相同。节点完成尝试后立即心跳报告版本和安全错误代码。
- Reality 私钥只在节点 SQLite 和生成的内核配置中保存。Hysteria2 私钥文件只落在节点，权限为 0600。已应用证书使用
  与入站材料版本关联的独立路径，重试可复用暂存材料，旧路径供回滚。节点从已提交的配置读取可上报材料。
  若恢复后的本地 Reality 私钥或 Hysteria2 证书/密钥缺失，即使版本相同也重新同步并签发材料。
- 入站首次创建、换服务器或远端 Hysteria2 SNI 变更后等待匹配材料版本的上报。公开材料上报在写事务内校验签名身份仍有效、
  入站确实属于该服务器且版本匹配。上报只保存公开材料，不递增期望版本。订阅只导出远端已就绪入站，离线时继续导出。
  手工预置的旧版远端行在升级后会清除原有密钥字段，进入等待节点生成状态。单机配置和订阅沿用原输出。
- 节点 `leave` 清除镜像行和节点身份，保留现有内核文件及历史网卡样本。重新加入时按新服务器 ID 重新下发入站。
  切换入站归属涉及两个节点时，各节点按自己的下一轮心跳独立生效。
  LXD 和真实防火墙、端口转发及客户端连通性由部署验收确认。

## 19. T8.4 远端流量汇总

- 主控总量为本机和所有远端服务器的已确认用户用量之和。迁移 0007 增加 `server_user_traffic`，每个 `(server_id, user_id)`
  保存最近 epoch、两个方向的最高确认值和跨 epoch 累计。每次签名上报在同一事务内检查节点身份、推进基线并饱和增加 `users.traffic_up/down`。
  移除服务器保留账目，删除用户级联清除其账目。主控用户 ID 递增分配，防止离线节点的迟到报告归入新用户。
- 节点的镜像 epoch 对同一 ID 单调递增。新镜像或 UUID 更换时分配新 epoch，旧版本已有的本地 epoch 保留。
  收到更大的 epoch 时从零计算，较旧 epoch 忽略。同一 epoch 下某个方向回退时保留该方向的最高确认值，增量为零并记录无用户信息的警告。
  允许较低快照移动基线会使后续重放重复入账，因此节点用新 epoch 表示真正的累计重建。累计值和单调 epoch 共同实现幂等排序。
- 节点每 10 秒采样、30 秒落库，在正常每 20 秒的同步轮次上报有变化的已落库快照。先由心跳确认主控协议兼容，
  本轮尝试上报用户用量后再次核对期望版本。成功响应丢失时重试同一数据，主控只计一次。
  正常用量约一分钟内可在主控读取，其余节点在各自的下一轮心跳接收配额变更。
  上报失败不阻止节点拉取主控策略。镜像同步前尽力追加一次采样，在 Apply 事务中落库待写增量并留存被移除或替换用户的最终快照。
  留存快照跨进程重启，节点按照 epoch 顺序上报，同一用户的较旧快照确认后再送较新快照。`leave` 清理旧身份的待确认快照。
- Linux 节点把同次系统启动的内核采样基线与用量一并提交。在 sing-box 与 nft 计数器继续运行的情况下，boxpanel 重启后可从已落库基线补差值。
  内核计数器被重建、系统重启前未保存的旧内核尾量，以及首次建立基线前的用量，仍可能无法恢复。
- 主控已落库的总量越过配额时，沿用期望状态触发器推进所有远端版本，节点在下一轮同步移除用户。本机按原调度器生效。
  对未在本机生效的用户，主控在远端汇总事务内用相同的 T7.9 规则写入 80%、100% 和自动停用事件及发件箱，每周期一次。
  此处自动停用事件表示主控已提交停用策略，离线节点会在恢复联系后执行。到期仍由主控的期望状态检查处理。
- 手动或月度清零只重置用户周期总量，保留节点确认基线和服务器累计。自上次上报起、清零前仍未确认的用量可能进入新周期。
  月度清零使用户重新有效时，所有节点随下一轮期望状态恢复。主控忽略未知用户 ID，节点负责只上报实际镜像过的用户。
- `GET /servers` 展示每台远端服务器所记全部未删除用户的累计上传和下载字节。该口径与 T7.9 的网卡计费统计分开。
  用户按服务器拆分的明细见 §21。

## 20. T8.5 多服务器订阅

- 同一 SQLite 快照读取用户已确认的全网用量、订阅设置、服务器和入站。所有订阅格式、分享页和管理员 links
  统一按本机优先、远端服务器 ID 升序、同服务器内入站 ID 升序排列。沿用启用、远端就绪和服务器移除的过滤规则。
- 单机默认名为「协议 · 端口」。多台未移除服务器时，无备注节点前缀为「服务器名 · 」，已清理的非空备注优先。
  增删无命名碰撞的入站不改变现有节点名。顺序分配的去重后缀会随冲突顺序变化，切换单机和多服务器时默认名前缀也随之变化。
- `settings.subscription_auto_group` 存为 JSON 布尔值。缺失时按 `false` 读取，升级无需数据库迁移。
  该设置只影响客户端配置，不属于节点期望状态。开启且实际导出的节点至少三个时，sing-box / Clash
  在手动组最后加入自动测速选项，仍使用首个节点作为默认选项。
- 公开订阅的 GET/HEAD 通过响应头提供汇总流量、限额和可选到期时间。配置下载名基于面板名称，
  HTML 分享页继续内联。格式、字段与编码见 CONFIG.md §4。

## 21. T8.6 服务器与用户周期流量明细

- 迁移 0008 给远端用户账目增加 `user_epoch`、`cycle_up`、`cycle_down`。已有行记录当前 `users.traffic_epoch`，两个周期计数从零开始。
  以前已计入本周期的远端流量继续保留在用户总量中，在该周期结束前计入「本机及未归属」。节点上报基线与跨周期累计保持原值。
- 主控在接收新远端增量的事务内比较账目中的 `user_epoch` 与用户当前 `traffic_epoch`。不同时从零开始累计新的周期用量，
  更新账目 epoch，继续原样更新远端累计和用户总量。查询把旧 epoch 的周期用量视为零，清零后无需等待新的远端上报。
- 用户详情列出所有未移除的服务器。本机各方向的用量为用户周期总量减去已列出的远端周期用量，下限为零。
  因此本机项包含本机实际用量及未归属用量，后者包括本周期已移除服务器的用量。每台远端各自的用量在该服务器累计中独立记账。

## 22. T8.7 节点版本兼容与服务器告警

- 通信协议独立于 boxpanel 发布版本。`ProtocolVersion`、`MinNodeProtocol`、`MinMasterProtocol` 均从 2 起。迁移 0009 为
  服务器保存协议和最近报告的网卡名称。前序版本没有显式协议字段，既有远端行和省略协议的请求按 1 处理，包含已经能上报用户用量的旧二进制。
  节点升级后下一次心跳自动协商，无需重新加入。主控允许旧节点心跳，限制其配置和用量接口。节点发现主控不兼容时继续使用上次配置。
  拒绝新字段或错误码的旧主控仍可收到兼容心跳，升级提示显示在节点日志和 `boxpanel info`。
- 节点继续每分钟采样，根据主控心跳回复设置计费网卡。切换网卡只建立新基线，已记录用量仍归入原账期。
  网卡样本使用现有纳秒时间戳和区间字节增量。节点按时间升序发送，每批成功后持久化最后确认的时间戳，断线时继续在本地采样，
  恢复后补报最近 62 天。签名身份决定主控记账的服务器，`(server_id, sampled_at)` 重放保留原样本。重新加入时将确认位置设为已有样本的最后时间，
  避免将旧用量归入新身份。
- 主控逐台计算未移除服务器的 UTC 账期用量，额度、网卡、计费日、口径由各台服务器独立设置。远端达到 80% 或 100% 时按服务器、账期和阈值去重。
  本机保留 80% / 90% / 100% 事件。远端偏好通过心跳传递，不参与期望版本和内核生效。
- 远端超过 90 秒无心跳进入离线，离线键以 `server:<id>:offline:<last_seen_at>` 去重。恢复使用同一次离线的上次联系时间，
  保存两次心跳的间隔秒数。主控每 30 秒检查，晚到的第一条心跳也会识别漏掉的离线转换。服务器状态、事件和发件箱在同一事务提交，
  重启后沿用已提交状态。待连接和已移除服务器不触发离线通知。默认开启离线和恢复通知，恢复仅对应已有离线告警的事件。
  概览显示所有服务器的未读告警。T9.5 起，概览按各服务器自身口径展示账期用量。
- 主控备份复制到节点的异机备份留待后续。

## 23. T9.4 主控迁移

- 管理员签发 32 字节一次性令牌，旧主控只保存 SHA-256 摘要。每个主控至多保留一个未认领令牌，重签使上一条失效。
  认领令牌须使用同版本，期限从签发起为 30 分钟。主控在 `settings.master_migration_outgoing` 持久化签发、冻结和退役决策。
- 认领先等待在途的业务写入结束，再冻结旧主控。管理写接口、节点加入、配置拉取与密钥上报暂停，旧主控继续提供只读面板、订阅和经过认证的心跳。
  登录与退出仍允许建立、撤销会话。流量报表和网卡样本返回 503，节点保留计数和确认水位，以原累计值与采样时间在新主控补报。
  本机入站持续运行到退役，本机累计数据以快照中已提交的账目为准。TLS 证书维护仍可通过原有证书锁运行。
- 快照用 §15 的 VACUUM、归档格式及完整性检查，经已验证的 HTTPS 连接从私有临时文件传输，包内不包含迁移授权、决策或进度。
  恢复会撤销旧会话及加入令牌，沿用管理员、订阅、用户凭证、固定回退密钥、证书、入站和已注册服务器身份。
  `public_host` 为 IP 时写入新机公网 IP，为域名时保持原域名。两种模式都沿用面板端口与路径、订阅路径和 TLS 策略。
  迁移使用新机公网 IP 访问就绪接口。域名模式的目标同时为无 SNI 的连接提供使用原回退密钥签发的 IP 证书，为域名连接保留域名证书。
- 新机完成 check、原子生效、防火墙、启动与本机 HTTPS 探测后报告就绪。旧主控用新机地址及双方共享的握手标识验证远端就绪，
  持久化退役决策并停用本机内核。旧主控重启禁止自动生效，并重试未完成的停用。新主控收到或查到退役决策后解除只读。
  就绪前的静态校验、传输或服务失败会取消该次认领并回滚新机，失联的认领到期后自动解冻，维护任务同时把到期记录清为空闲。新机被销毁或强杀时，管理员可在旧主控「中止迁移」立即解冻，交换标识随之作废，仍在运行的新机无法确认就绪并回滚。`boxpanel migrate` 自行输出第 5–7 步进度，收到 SIGINT/SIGTERM/SIGHUP 或启动它的安装器退出（Linux 父进程退出信号）时取消传输并撤销认领。迁移与恢复一样撤销全部登录会话，新主控须用原管理员账号密码重新登录。若就绪请求结果因断线无法确认，新机保留只读服务，
  待查到旧主控的持久化决策后继续。确认退役后无自动回切。
- 退役后的心跳携带有序目标与旧地址，列表由固定回退密钥签名并绑定本次心跳 nonce。节点校验存储的 pin 与签名后，
  通过 HTTPS 和签名心跳验证候选地址，成功后原子保存首选地址及最多三个备用地址。主地址暂不可用时按保存顺序尝试备用，后续心跳优先重试首选。
  `set-master` 采用相同的验证与持久化路径。协议 2 继续兼容，支持 CA 握手但缺少当前 pin 的节点可使用 `set-master` 及系统信任的面板地址。
- 迁移 0012 的 `master_migration_nodes` 记录快照中的已注册远端节点及其在新主控上的正常心跳。验证候选所用的探测心跳不计入进度。
  新主控统计已切换节点，分母会排除之后被移除的服务器。旧主控以受限 HTTPS 接口读取并持久化最新计数，重启后继续刷新。
- 退役主控对机器订阅输出 301，保留订阅路径及格式。旧响应和重定向目标均可提供格式内的地址变更提示节点，自动选择组保持原线路。
  浏览器分享页仍可访问，二维码、订阅地址及导入指向新主控。域名用户切 DNS 后继续使用旧链接，IP 用户应更新客户端订阅地址。

## 24. T9.5 以服务器为中心的面板

- 概览和服务器详情共用状态与流量结构。本机状态即时采集，远端状态使用最后一次已确认的心跳。CPU 保留一位小数，
  内存和磁盘用十进制 MB，网速用字节/秒，运行时间用秒。节点在普通的 20 秒同步轮次和日志快速轮次都携带可选的紧凑指标。
  常见采样新增约 120–150 字节，20 秒间隔下约 16–20 MB/月，不含 HTTP/TLS 开销和按需日志。
  主控的迁移 0013 在服务器行保存一份 `monitoring`，每次替换。采样失败仍报告监控能力，缺少字段表示节点需要升级。
  降级后的旧心跳会清除原采样。节点可连接较旧的严格 JSON 主控，收到 400 时去掉本任务的可选字段再发。
- 日志标签打开时，浏览器登记查看租约，每 15 秒续期。主控只在节点主动心跳的回复中下发请求。
  节点用与本机相同的凭证脱敏逻辑读取最近 200 行，之后每 3 秒根据已确认的本机 journal 游标读取新增日志。
  逐批确认后推进游标，丢失响应时重传同一批。主控只将每台正在查看的服务器最近 200 行缓存在内存，每行最多 1024 字节。
  离开标签页即撤销租约，60 秒未续期也会过期。最后一个租约结束后丢弃缓存，节点在下次心跳或租约期满后恢复普通间隔。
  主控重启会清空日志租约和缓存，仍打开的页面重新续期。游标保留在节点。系统日志轮转后，以节点 journal 仍可读取的范围为准。
  [systemd journalctl 游标与输出限制](https://www.freedesktop.org/software/systemd/man/latest/journalctl.html)
- 远端重启为独立的一次性指令。主控为每台服务器保存最新指令和结果，已有待执行指令时返回原 ID。
  心跳告知节点拉取期望状态，独立于配置版本。节点先持久化指令 ID，再以空 mutation 运行完整的检查、生效、重启与回滚流程。
  心跳只上报固定结果码。网络重试、boxpanel 重启及主控迁移后，节点可重报结果。执行与记账之间进程被中断时报告
  `interrupted`，管理员核对状态和日志后可重新发指令。
- 服务器流量页并列展示网卡账期和用户当前周期。网卡账期沿用 §16，远端与本机用同一表单设置 80% / 90% / 100% 阈值。
  原远端未评估 90%，升级后此档默认关闭，保存启用后才纳入评估。全局通知通道和用户、证书、本机内核及节点离线事件仍由主控设置。
- 用户流量沿用 §21，当前 epoch 且服务器未移除的已确认账目计入对应服务器。主控本机与未归属用量取用户总量减去这些远端分量。
  已移除服务器以及升级前未归属的本期用量可在该项中看到。概览的全网用户用量是所有用户当前周期的已提交总量，
  各服务器占比按上传和下载之和计算。概览同时读取各服务器自己的网卡账期、用量最高用户、72 小时内到期用户、超额用户和未读告警。
- 服务器详情、入站筛选和用户详情使用 history 路由与运行时 basename。服务器状态、流量、告警、日志和全局概览接口见 [API](API.md#t95-服务器详情与概览)。

## 25. T9.6 出口服务器

> T9.15 起，出口的定义方式以[第 26 节](#26-t915-出口服务器与代理)为准；本节的链路传输、端口、防火墙、探测和计量规则继续适用。

客户端连接已有用户入站。入口按本机的出口策略选择用自己的公网 IP 直连，或经 Shadowsocks-2022 将流量发到另一台已管理服务器。
出口只负责一跳出网。每台入口服务器可配置默认出站和多个命名出站，入站分别选择路由策略。同一目标服务器可服务多个入口。客户端 `/rules` 决定是否连入入口，
服务器出口规则只对到达入口的流量生效，两者独立存储。入口也可使用外部 SOCKS5、HTTP 或 HTTPS 代理。L4 端口转发另行排期。

- 迁移 `0014` 的 `exit_links` 保存入口/出口 ID、修订号、分流方式、故障策略、规则、专用端口和预共享密钥。
  换出口分配新密钥。修订号在链路地址变化时增加，用来丢弃旧探测。服务凭证与端口随完整数据库进入加密备份与迁移快照。
  T9.4 在目标库写入新主控的链路公网地址。相关节点在迁移后同步新地址，沿用链路 ID、端口和密钥。
- 主控和节点在启动时及之后每五分钟探测本机公网 IP，优先 IPv4，其次 IPv6。迁移 `0016` 用 `servers.public_ip` 保存最近一次有效探测，`exit_address` 保存已用于链路的地址。节点经签名心跳报告自己的探测结果。
  首次探测前沿用安装、登记或升级时已有的链路地址。探测失败保留上次结果。主控每轮检查变更，更新相关链路的对端地址与入口源地址并重新探测；跨地址族切换等待相连服务器具备一致的地址族。校验或生效失败时保留原配置并重试。
  服务器的订阅地址 `public_host`、管理连接使用的主控 URL 和云安全组由各自的配置管理。
- 链路修改与远端期望版本在同一个写事务提交。涉及本机时由 Apply 校验并协调内核与防火墙，其余改动以期望状态下发。
  节点按自己的角色生成配置，旧协议 2 只同步既有用户入站和功能。已管理出口要求协议 3+，外部代理要求协议 4+，常规功能的门槛维持为 2。
  私有入站记录和密钥通过独立的 `exit` 对象定向下发。密钥不进入用户入站、用户授权、订阅或管理接口响应。
- 内部端口从 20000–29999 选取，同时预留 TCP 和 UDP，避开用户入站、跳跃范围和系统监听。目标节点心跳上报监听端口，
  首次配置使用新鲜的端口快照。快照以后出现的端口占用由节点的 Apply 检查和回滚处理。
- Linux nftables 专用规则按入站端口和入口公网地址保护 TCP、UDP。生效时预装新守卫，关掉旧服务端口后再移除旧守卫。
  systemd 从已校验的当前配置读取公网源，用于独立重启或开机时在内核监听前恢复防火墙。
  内核配置另有源地址校验。两端均执行 BT 保护。入口拒绝用户直接指定的私有 IP，走出口的域名由出口解析；
  直连和故障回退的域名由入口解析。实际出网的一端在连接前拒绝解析到私有地址的目标。
- 暂停、更换或删除会清理原链路。删除节点立即撤销其常规身份。曾参与链路的节点可凭原签名收到清理回执，
  重连后把本机的出口镜像和防火墙规则清空。失联期间仍保留各节点最后一次生效的配置。
- 入口独立探测，连续两次失败确认故障，一次成功确认恢复。故障策略通过标准 Apply 生效，单独报告探测失败和策略待生效。
  告警复用现有事件和投递队列。同一故障连发多次失败报告不会重复告警。
- 入口按已有用户 socket mark 计量直连或加密链路字节。出口对内部流量的下一跳使用独立 mark，并累计发往目标和返回的字节
  （含探测）。累计值跨进程重启保留，节点用绝对值上报，主控去重。历史总量不加入用户周期用量或网卡计费。

### 外部代理出口（T9.6c）

迁移 `0017` 保留已管理链路的 ID、端口、密钥、修订号和探测记录。每个出站可以选择一台已管理服务器，或保存一组外部代理协议、地址、端口和可选认证信息。外部出口不占用已管理服务器的入站端口。对端或凭证变更后，入口重新探测新修订。远程期望状态只向持有该配置的协议 4+ 入口下发代理凭证。

手动连接测试使用当前表单的参数，独立于已保存的链路和定时健康探测。主控入口本地发起测试，节点入口通过下一次已认证心跳领取一次性测试指令。面板显示目标 HTTPS 服务经代理看到的公网 IP。

### 自动更新 AI 出口规则（T9.6d）

启用 AI 分流的主控入口或子服务器入口各自维护一份域名及目的 IP 规则。初始快照随单文件二进制分发。后续通过本机 SQLite `exit_ai_rules` 保存生效快照，`exit_ai_last_attempt` 记录最近一次更新尝试。每次整体替换两个来源的数据，保留入口单跳、按用户计量、故障策略以及自定义域名的原有语义。全部流量模式和未选 AI 的入口无需下载。来源和匹配顺序见 CONFIG `8。

### 自动更新流媒体出口规则（T9.6e）

勾选 `streaming` 的入口每 24 小时更新 Netflix、Disney+ 域名和可归属到流媒体网络的目的 IP 段。主控入口和远程入口分别在自己的 SQLite 中保存 `exit_streaming_rules`、`exit_streaming_last_attempt`。两个预设各自保存最近一次成功的数据，沿用 `split` 的账号范围、人工补充规则与故障策略。升级已有入口后，原有勾选直接生效。来源与筛选方式见 [服务器出口规则](CONFIG.md#流媒体出口规则)。

### T9.8 入站路由与命名出站

迁移 `0018` 将原有链路保留为服务器默认出站，保留 ID、密钥、端口、修订号和健康记录。每台入口服务器可以再保存 16 个命名出站，供本机多个入站引用。托管链路的端口、源地址授权和探测状态按各条链路保存。`inbounds.route_policy` 为空表示沿用默认策略。协议 5 支持命名出站和入站策略。已配置这些功能的节点降级时需清除高级配置或重新升级。

## 流量历史（T9.9）

`traffic_hours` 按 UTC 小时保存服务器、流量口径、用户身份及上下行增量，保留 62 天。用户的稳定身份跨配额周期保留。清零只重置配额周期计数。网卡样本按采样时间归桶，用户计量和托管转发按主控接受增量的时间归桶。三种口径独立。网卡历史从现存分钟采样回填，用户及转发历史从升级后开始。

勾选共享的命名出站由主控统一维护，任意支持协议 5 的服务器上的入站都可以引用。首次引用自动建立本机实例，托管目标按入口分别分配端口、密钥及来源限制。

## 26. T9.15 出口：服务器与代理

T9.6–T9.10 先后引入了服务器默认出站、每台服务器的命名出站、共享出站和入站的继承策略。同一个出口可能定义在三处，分流规则也分散在两处。T9.15 把出口简化成两种可直接选择的目标：

- **服务器**：已管理的服务器本身就能当出口，不需要另外定义；
- **代理**：外部 SOCKS5、HTTP、HTTPS 代理，是唯一需要单独管理的出口资源。

**入站直接选择出口目标，故障策略也由入站决定。** 服务器不再持有出口配置，也不存在“出站定义”这一层。第 25 节的链路传输、端口、防火墙、探测、计量和告警语义保持不变，本节取代其中“默认出站”“命名出站”“共享”“继承”相关的部分。

### 概念

- **出口目标**：三种取值，在策略、下发、计量和界面中统一用字符串表示：
  - `direct`：入口服务器本机直连；
  - `s:<服务器ID>`：经 Shadowsocks-2022 中转到这台已管理服务器，从它的公网 IP 出网；
  - `p:<代理ID>`：经外部代理出网。
- **代理**：主控统一维护，最多 64 个。
  - 字段：名称（全局唯一，可改名，规则同 T9.8）、协议（`socks5`、`http`、`https`）、主机、端口、可选认证（字段与 T9.6c 相同），以及可选的 **经由服务器**。
  - 设置了经由服务器时形成两跳：入口 → 经由服务器 → 代理。入口用 sing-box 的 `detour` 实现，代理握手和凭证都在入口完成，经由服务器的下发配置里没有代理凭证。HTTPS 代理用 TLS 保护认证；明文 HTTP 或 SOCKS5 的认证和数据，经由服务器能看到。只支持这一种两跳组合。
- **入站出口策略**：`{"default":<目标>,"rules":[{"match":…,"target":<目标>}],"failure":"block"|"direct"}`。
  - 规则上限 32 条，按顺序首次命中，匹配字段同 T9.8（`presets`、`domains`、`domain_suffixes`）。
  - `failure` 是这个入站的故障策略：所选目标不可用时，命中它的流量阻断或回退本机直连。默认 `block`。
  - 策略为空等于全部直连，不再有“继承”。
  - 界面提供两种常用形式，高级规则是同一结构的完整编辑：
    - 全部流量走目标 X：`{"default":X,"rules":[]}`
    - 仅匹配的流量走 X，其余直连：`{"default":"direct","rules":[{"match":…,"target":X}]}`
- **链路实例**：某台入口服务器上第一次有入站引用某个目标时，主控自动为 `(入口, 目标)` 建立实例。代理的经由服务器也算被间接引用。
  - 服务器目标的实例分配内部端口、密钥和来源限制，规则沿用第 25 节。
  - 代理目标的实例不占端口，只保存修订号和探测记录。
  - 没有任何引用时，实例在同一事务中删除，两端撤销端口和防火墙。
  - 实例对用户不可见。

### 目标不可用

目标是否可用分两层判断，**两层都不删除配置，也不改写入站策略**。

**配置层：由主控判断，会改变下发。** 适用于服务器被移除、需要升级、缺少公网地址（或与入口的地址族不一致），以及代理的经由服务器出现这些情况。这些是配置事实，主控掌握的信息最准确。

- 主控把这类目标以 `unavailable:true` 下发，入口按各入站的 `failure` 生成阻断或直连。
- 写入告警事件（`exit_target_unavailable`，同一入口和目标只告警一次，恢复时发送 `exit_target_recovered`）。
- 界面在入站和代理上标出“目标已移除”“等待升级”“缺少公网地址”或“经由服务器已失效”。用户改选目标或经由服务器，或者条件恢复后即恢复。
- 被移除的服务器只要仍被引用，它的 `s:<ID>` 就保持为“已移除”，不会被新服务器复用（服务器 ID 本来就不复用）。

**运行层：由入口探测判断，不改变下发。** 出口服务器宕机、sing-box 未运行或网络不通，都由入口的探测发现（第 25 节：连续两次失败判定故障，一次成功判定恢复），然后在入口本地按入站的 `failure` 生效。

- 主控看到的节点心跳离线或 `singbox_active=0`，**只用于告警和界面显示**，不作为下发依据，不修改实例的修订号、探测记录或期望状态版本，也不触发任何入口重新生效。管理连接和数据通路是两条独立的路径：主控自身的网络抖动、重启或迁移，不应影响正在工作的出口链路。
- 心跳离线的服务器仍然可以被新选为出口目标。如果新建实例需要的端口快照已过期，按“校验”一节等待节点心跳，这与可用性判断无关。

### 数据模型（迁移 `0023`）

- 新表 `proxies(id, name UNIQUE, proxy, via_server_id)`。`proxy` 是 T9.6c 的 JSON 结构，`via_server_id` 可为空。被入站引用的代理不能删除。
- `exit_links` 改为实例表：保留 `id, entry_id, revision, port, password` 和探测字段，目标由 `exit_id`（服务器）和 `proxy_id`（代理）二选一表示。唯一键为 `(entry_id, exit_id)` 和 `(entry_id, proxy_id)`。
  - 服务器公网地址变化、代理参数或经由服务器修改时，相关实例的修订号加一，旧探测作废。
- `inbounds.route_policy` 使用上面的新结构。
- 迁移旧数据：
  1. 旧默认出站、命名出站和共享出站中，托管类型直接换成 `s:<exit_id>`；外部代理类型转成 `proxies`。协议、主机、端口和认证都相同的代理合并为一个；重名但参数不同时，后者名称追加 ` (服务器名)`；原默认出站的代理命名为 `服务器名 默认`。
  2. 原 `route_policy` 为空、所在服务器有默认出站的入站，展开成显式策略：`all` 模式写成 `default=X`；`split` 模式写成 `default=direct` 加一条 `{match: 原规则, target: X}`。原策略中的名称引用换成对应目标。
  3. 入站的 `failure` 取它引用到的旧出站的故障策略。引用的多个出站策略不一致时取 `block`。
  4. 原有链路成为对应 `(入口, 目标)` 的实例。同一入口有多条旧链路落到同一目标时，保留最早那条的 ID、端口、密钥、修订号和健康记录，其余合并。客户端订阅不受影响。
  5. 删除 `shared_outbounds`。
  6. `route_meters.target` 和 `route_hours.target` 原来保存出站名称，迁移改为对应的目标字符串，`direct` 和故障回退的标记不变。流量历史按目标汇总，显示时使用服务器或代理的当前名称，改名后历史连续。
- 节点离线升级时，本机没有代理表。`0023` 把节点本地的旧出口镜像和计量来源一次性转换成目标字符串。主控对同一批计量来源建立同样的映射。协议 7 的计量按来源的绝对值去重后累加，所以补报和合并都不会丢字节。旧镜像缺少主控的服务器或代理 ID，离线期间使用按旧名称生成的稳定来源标识，主控在本次迁移中保存来源到实际目标的映射。新的期望状态会替换离线镜像。

### 下发与节点协议

- 期望状态的 `exit` 对象：
  `exit:{targets:[{target,kind,revision,address?,port?,password?,proxy?,via?}],routes:{<入站ID>:{default,rules,failure}},incoming:[…]}`。
  - `targets` 只包含该入口实际用到的目标。`kind` 为 `server` 或代理协议。`via` 是另一条服务器目标的 `target` 字符串。
  - 当前不可用的目标不下发拨号参数，而是标为 `unavailable:true`，由节点按入站的 `failure` 生成阻断或直连。
  - 内核标签由目标字符串生成，名称不进入节点配置。
  - `incoming` 与第 25 节相同。
- `ProtocolVersion` 为 7（`ExitTargetProtocol`），入口和服务器出口都要求协议 7+。节点按 T9.3 自动跟随主控升级。升级完成前，主控不向低版本节点下发新的 `exit`，节点保留最后一次生效的出口配置；对其他入口来说，这台服务器暂时按“目标不可用”处理。
- 心跳上报 `exit.probes:[{target,revision,…}]`，以及各接入链路的转发计数。心跳请求体上限为 4 MiB。

### 探测、健康与测试

- 探测按实例在入口进行，规则同第 25 节：连续两次失败判定故障，一次成功判定恢复，故障后按入站的 `failure` 生效。有经由服务器的代理探测完整两跳。
- 代理列表显示健康汇总（例如“3 个入口中 1 个异常”），详情逐个列出入口的状态、最近探测时间和出口 IP。
- 服务器详情的「出口」标签显示两部分：本机入站在用的目标及其健康状态；本机作为出口时服务的入口、各自状态和转发流量。旧库只有服务器总量，逐链路统计从升级开始。节点在心跳的 `exit.forwarded` 中按内部链路 ID 上报出口实际计量的绝对值，主控只接受该出口拥有的链路；该值不叠加到已有服务器总量。
- 代理的连接测试可选一台入口服务器，用当前表单参数（含经由服务器）发起，流程同 T9.6c。未保存的草稿也能测试经由跳：测试专用监听与已保存的实例分开管理，遵守同样的端口和防火墙规则，三分钟租约用于中断后的清理。

### 校验

- 入站选择的服务器目标就是入站所在服务器时拒绝，提示“该入站所在服务器就是此出口，请选择直连”。所选代理的经由服务器是入站所在服务器时同样拒绝，提示“经由服务器就是本机，请去掉经由”。
- 入站换服务器时策略继续有效，只重新做上面的自指检查和协议检查。
- 删除被入站引用的代理返回 409 `proxy_in_use`，并列出引用它的入站。
- 新建服务器目标的实例时，要求目标节点在最近两分钟内上报过端口快照（同 T9.6），否则保存失败并提示等待节点心跳。
- 选择时已被移除的服务器不能新选，但已有引用保留（见“目标不可用”）。

### API 与界面概要

详细契约在实现时写入 API.md 和 FRONTEND.md。

- `GET/POST /proxies`、`GET/PUT/DELETE /proxies/{id}`、`POST /proxies/test`（请求体为代理草稿加 `server_id`）。密码脱敏，`use_saved_password` 的规则同 T9.6c。
- `GET /exit-targets?server_id=` 返回某台入口可选的目标：`direct`、服务器列表（附不可选的原因：本机、已移除、需升级、缺少公网地址）和代理列表（附健康状态）。
- `/servers/{id}/exit` 只保留 GET，内容同上面的「出口」标签。PUT 和 DELETE 返回 410。入站 API 的 `route_policy` 使用新结构，传 `"inherit"` 或旧的名称引用返回 400。
- 面板顶级导航新增「代理」：列表、健康汇总、新建和编辑、经由服务器选择、测试连接。选择经由服务器并使用 HTTP 或 SOCKS5 时，提示“需要加密认证请使用 HTTPS 代理”。
- 入站编辑器的「出口」区块：
  - 出口选择：分组下拉框，包括 `直连`、`服务器 ›`、`代理 ›` 和「新建代理…」；
  - 流量范围：全部，或仅匹配（AI、流媒体预设和自定义域名）；
  - 故障时：阻断，或回退直连；
  - 默认折叠的「高级规则」。
- 服务器详情的「出口」标签只读。

### 重构要求

这是对出口功能的重构，不是在现有结构上打补丁。实现时：

- 删除旧概念的全部代码路径，不保留兼容分支：服务器默认出站（`Configuration.Outgoing`、`name=''` 链路）、按名称引用的出站、`shared_outbounds` 和共享开关、`inherit`、`DefaultTarget`、`/servers/{id}/exit` 的写接口和前端旧出口编辑页。旧数据只在迁移 `0023` 里转换一次，运行时代码不再识别旧格式。
- 本分支上一版实现的“全局出站”模型（`outbounds` 表、`/outbounds` API、出站页面、出站级故障策略、`o<ID>` 目标）尚未发布，**直接改写成本节的模型**：重写迁移 `0023`，不新增 `0024`，也不保留从“全局出站”过渡的代码。
- `internal/exitlink` 的类型围绕 `Target`、`Proxy`、`Instance`、`RoutePolicy` 组织。代理和实例的增删改、实例调和以及“目标不可用”的判定，集中在一个服务里。入站保存、代理保存、服务器移除和服务器状态变化都通过这个服务调和，HTTP 处理函数里不再分散拼 SQL。
- 删除协议 3–6 中与出口相关的协商代码，只保留常规功能对协议 2 的兼容。
- 测试和 golden 按新模型重写，不在旧测试上逐条修改。必须覆盖：
  - 迁移：合并、重名、继承展开、故障策略推导、流量历史改键、节点离线镜像；
  - 实例自动建立与回收、自指拒绝、代理引用保护；
  - 目标不可用：服务器移除、经由失效、等待升级，在 `block` 和 `direct` 下的行为、配置不丢失、告警去重与恢复；
  - 心跳离线和 `singbox_active=0` 只产生告警，不改变期望状态版本、实例修订号或下发内容；离线服务器仍可被选为目标；
  - 配置 golden（含两跳）和回环 TCP/UDP 实测；
  - 低版本节点保持原配置。
