# 配置生成规格

> ⚠️ 以下 JSON 是**结构示意**。字段名以 `internal/singbox/version.go` 锁定版本的
> [官方文档](https://sing-box.sagernet.org/configuration/) 为准，实现时逐项核对，并用 `sing-box check` 验证。
> 服务端目标版本：sing-box **1.14.4**（新 DNS server 格式、rule action，不使用已移除的 geoip/geosite 字段与 block/dns 特殊出站）。
> T2.2 已逐字段核对 §1/§2，并用锁定二进制校验所有服务端 golden；T3.2 客户端也按 **1.14** 字段生成并用同一锁定二进制逐份校验。

## 1. 入站 options（存于 `inbounds.options`）

### vless_reality

```json
{
  "server_name": "www.example.com",
  "handshake_server": "www.example.com",
  "handshake_port": 443,
  "private_key": "<x25519 私钥 base64url>",
  "public_key": "<对应公钥>",
  "short_ids": ["<8~16 位 hex>"],
  "fingerprint": "chrome"
}
```

- 密钥用 Go `crypto/ecdh` X25519 生成；私钥输出前按 X25519 规则 clamp（最低 3 位清零，
  最高位清零、次高位置一）。私钥、公钥均为 32 字节、43 字符的**无 padding base64url**，
  与 `sing-box generate reality-keypair` 一致；测试实际调用该命令检查格式、位掩码和公私钥对应关系。
- `GenerateShortID` 生成 8 字节随机数，输出 16 位小写 hex；面板接受偶数长度的 8–16 位 hex。
  [TLS 文档](https://sing-box.sagernet.org/configuration/shared/tls/#short_id) 中 “zero to eight digits”
  表述有歧义：1.14.4 实际接受至多 **8 字节**（16 位 hex），已用二进制校验 8/16 位 short ID。
  `short_ids` 是面板存储字段，服务端字段为 `tls.reality.short_id` 数组；`public_key` 和
  `fingerprint` 仅供客户端使用，不输出到服务端配置。
- 伪装目标默认从所属服务器探测合格的候选域名中挑选，见 §5。

#### 同端口的多个 Reality 入站

同一台 VPS 上可为多个入站填写同一个 TCP 端口（例如 443）。每个入站使用独立的 SNI 域名、公私钥、Short ID 与入站标识。订阅导出公网端口和该入站自己的客户端参数。

有两个及以上启用成员时，sing-box 在公网端口创建一个 TCP direct 入站，限定此入口嗅探 TLS。每个已配置的 SNI 精确匹配到一个固定的回环地址和端口；无匹配规则的连接在该入口拒绝。内层 VLESS 继续处理 Reality 握手、认证、路由和流量记账，其 TCP 对端地址为回环地址。分流规则先于常规路由执行。[direct 入站（1.14.4）](https://github.com/SagerNet/sing-box/blob/v1.14.4/docs/configuration/inbound/direct.md) · [路由动作（1.14.4）](https://github.com/SagerNet/sing-box/blob/v1.14.4/docs/configuration/route/rule_action.md)

节点在本机分配后端端口，和配置变更一起提交；后续生效复用相同的端口。防火墙为公网端口保留一条 TCP 放行规则。只剩一个启用成员时恢复为该 VLESS 入站直接监听，原有订阅参数继续有效。

### hysteria2

```json
{
  "sni": "<证书 CN/SAN，默认 www.bing.com 或用户域名>",
  "cert_mode": "self_signed",          // self_signed | acme(后期)
  "obfs_password": "",                 // 空=不启用 salamander
  "up_mbps": 0, "down_mbps": 0,        // 0=省略该方向的上限；两者均为 0 时强制 BBR
  "port_hopping": { "enabled": false, "start": 20000, "end": 30000 }
}
```

- 自签证书默认在 `certs/hy2.{crt,key}`；`certs.Hysteria2(sni, now)` 只返回内存中的 PEM 证书、
  PKCS#8 私钥和指纹，不写文件。使用 ECDSA P-256，CN/SAN 为传入的 DNS 名或 IP，
  有效期为 `now-5分钟` 至 `now+1年`，仅用于 serverAuth，不是 CA。
  SHA-256 指纹为**叶证书 DER** 的 64 位小写 hex，不是 PEM 文本或 SPKI 公钥的哈希。
  后续调用方负责以 0600 保存证书/私钥并记录指纹；多入站可传各自证书路径，不新增 DB 字段。
- 依据 [Hysteria2 入站文档](https://sing-box.sagernet.org/configuration/inbound/hysteria2/)，
  两个带宽值均为 0 时省略 `up_mbps/down_mbps` 并设置 `ignore_client_bandwidth=true`，
  强制客户端使用 BBR；任一值为正时输出正值并省略 `ignore_client_bandwidth`。
  因此不能仅靠“不填带宽”表达“强制 BBR”。非空 `obfs_password` 映射到
  `obfs:{type:"salamander",password:...}`，为空则省略整个 `obfs`。
  未启用混淆时固定输出 `masquerade:{type:"proxy",url:"https://www.bing.com/",rewrite_host:true}`
  （常量 `confgen.Hysteria2Masquerade`，sing-box 1.11+ 对象写法），让认证失败的 HTTP/3 请求得到真实站点而非 Hysteria 自带 404，
  避免被主动探测识别；启用 Salamander 时 HTTP/3 不可达，省略 masquerade。不是存储选项，旧节点解码不受影响。
- 端口跳跃：面板用 nftables（无则 iptables）把 UDP `start-end` DNAT/REDIRECT 到 `port`，面板启动时重新下发，删除入站时清理。

## 2. 服务端配置（confgen）

```json
{
  "log": { "level": "warn", "timestamp": true },
  "dns": {
    "servers": [{ "type": "local", "tag": "dns-local" }],
    "final": "dns-local"
  },
  "inbounds": [
    {
      "type": "vless", "tag": "vless-reality-443",
      "listen": "::", "listen_port": 443,
      "users": [{ "name": "alice", "uuid": "<uuid>", "flow": "xtls-rprx-vision" }],
      "tls": {
        "enabled": true,
        "server_name": "www.example.com",
        "reality": {
          "enabled": true,
          "handshake": { "server": "www.example.com", "server_port": 443 },
          "private_key": "<private>",
          "short_id": ["<sid>"]
        }
      }
    },
    {
      "type": "hysteria2", "tag": "hy2-8443",
      "listen": "::", "listen_port": 8443,
      "users": [{ "name": "alice", "password": "<pwd>" }],
      "ignore_client_bandwidth": true,
      "tls": {
        "enabled": true, "alpn": ["h3"],
        "certificate_path": "/etc/boxpanel/certs/hy2.crt",
        "key_path": "/etc/boxpanel/certs/hy2.key"
      }
    }
  ],
  "outbounds": [
    { "type": "direct", "tag": "direct" },
    { "type": "direct", "tag": "direct-u1", "routing_mark": 3070230529 }
  ],
  "route": {
    "rules": [
      { "action": "sniff" },
      { "protocol": "bittorrent", "action": "reject" },
      { "action": "resolve", "server": "dns-local" },
      { "ip_is_private": true, "action": "reject" },
      { "auth_user": ["alice"], "action": "route", "outbound": "direct-u1" }
    ],
    "final": "direct",
    "default_domain_resolver": "dns-local"
  },
  "experimental": {
    "clash_api": { "external_controller": "127.0.0.1:<随机端口>", "secret": "<随机>" }
  }
}
```

- 用户列表仅包含「启用 && 未超额 && 未过期」的用户；`traffic_limit=0` 不限流量，
  否则 `traffic_up + traffic_down >= traffic_limit` 即剔除（计算避免 int64 溢出）；
  `expire_at=0` 永不到期，否则 `expire_at <= now` 即剔除。负流量/负到期值报错。
  每个启用入站仅加入全局授权、对应整机授权或指定该入站的合格用户；用户路由及入站计量跟随同一范围。禁用入站跳过。无合格用户时保留入站及 `users:[]`，
  不创建匿名用户；没有启用入站时输出 `inbounds:[]`。
- 入站按 `id` 排序，用户按 `id` 排序，保证输出稳定（golden test）。
- 「屏蔽 BT」做成设置项，默认开。
- 私网拦截前显式 `resolve`，使域名目标解析出的私网地址也参与 `ip_is_private` 判断；
  仅有原示意中的 IP 规则不足以覆盖域名目标。使用系统 DNS 的新 `local` server，
  并设置 `default_domain_resolver`，也供 Reality 握手域名解析使用。

### T2.2 接口与字段核对

`confgen.Build(snapshot, options) ([]byte, error)` 是纯生成函数：调用方提供一致 DB 快照中的
`Inbounds/Users/BlockBittorrent`，以及 `Options.Now`、共享端口时按 tag 索引的回环端口 `RealityPorts`、按入站 ID 索引的 `Hysteria2TLS`
证书绝对路径、`ClashAPIPort/ClashAPISecret` 和 Linux 生产的 `UserRoutingMarks=true`。这些运行时参数必须明确提供；生成器不读取 DB、
时钟或证书文件，也不选择端口或生成随机值。Clash API 固定绑定 `127.0.0.1`，要求非空 secret，
拒绝与 VLESS TCP 端口冲突。调用方在后续生效流程中一次性生成/保存控制端口和随机 secret，
再在重新生成时复用；本任务不修改初始化设置或增加持久化键。

快照切片不会被排序操作修改；相同快照、时间及运行参数产生逐字节一致的两空格缩进 JSON，
末尾一个换行。T7.1b 的短路依赖此保证：重复生成、切片顺序变化、options 对象键顺序及
证书 map 插入顺序变化均有逐字节测试；用户出站与 auth_user 路由跟随 ID 顺序。输出包含真实凭证，只可交给后续校验/生效流程；不得直接写日志或作为预览响应。
启用入站 options 拒绝非法 JSON、未知字段、未知协议；错误只包含记录 ID、字段说明和修复建议，
不包含 options 原文、私钥、UUID 或密码。禁用记录及已剔除用户的凭证不参与生成。

2026-11-09 对照 1.14 官方文档（在线文档还可能列出更新版本字段，本实现不使用那些字段）：

| 输出字段 | 官方依据 / 处理 |
|---|---|
| `log.level/timestamp` | [Log](https://sing-box.sagernet.org/configuration/log/)，`warn`、`true` |
| `type/tag/listen/listen_port` | [Listen](https://sing-box.sagernet.org/configuration/shared/listen/)，监听 `::` |
| VLESS `users.name/uuid/flow`、`tls` | [VLESS](https://sing-box.sagernet.org/configuration/inbound/vless/)，flow 固定 `xtls-rprx-vision` |
| TLS `enabled/server_name/reality.enabled/handshake.server/handshake.server_port/private_key/short_id` | [TLS](https://sing-box.sagernet.org/configuration/shared/tls/)，存储字段映射见 §1 |
| Hysteria2 `users.name/password/up_mbps/down_mbps/ignore_client_bandwidth/obfs` | [Hysteria2](https://sing-box.sagernet.org/configuration/inbound/hysteria2/)，带宽与混淆见 §1 |
| Hysteria2 TLS `enabled/alpn/certificate_path/key_path` | [TLS](https://sing-box.sagernet.org/configuration/shared/tls/)，ALPN 为 `h3`，不输出 `cert_mode/port_hopping` |
| `dns.servers.type/tag`、`dns.final` | [Local DNS](https://sing-box.sagernet.org/configuration/dns/server/local/)、[DNS](https://sing-box.sagernet.org/configuration/dns/) |
| `outbounds.type/tag` | [Direct](https://sing-box.sagernet.org/configuration/outbound/direct/)，普通 direct 出站 |
| `route.rules.action/protocol/ip_is_private/server` | [Rule](https://sing-box.sagernet.org/configuration/route/rule/)、[Rule Action](https://sing-box.sagernet.org/configuration/route/rule_action/)，sniff → 可选 BT reject → resolve → private reject |
| `route.final/default_domain_resolver` | [Route](https://sing-box.sagernet.org/configuration/route/)，`direct` / `dns-local` |
| `experimental.clash_api.external_controller/secret` | [Clash API](https://sing-box.sagernet.org/configuration/experimental/clash-api/)，固定 loopback + 调用方提供的凭证 |

golden 覆盖两种单入站、双入站、无用户、用户过滤边界、BT 关闭、带宽/混淆/端口跳跃元数据、
无入站。`go test ./internal/confgen -update` 更新 `testdata/*.golden`；`make test` 自动发现
`.tools/bin/sing-box`，每份 golden 只替换证书路径为临时生成的证书/私钥，然后实际运行
锁定版本 `sing-box check -c`。PATH 无二进制时仅跳过 check 子测试，golden 比对仍运行。

T2.2 不写服务端 JSON、不重启服务、不生成端口跳跃规则、不实现 Reality 目标探测或 HTTP API；
这些分别属于 T2.3/T3.1。不新增依赖，不修改前端包清单或锁文件。

### T2.3 运行参数、证书与端口跳跃

- 首次成功生效在同一事务内持久化 `clash_api_port`（int）和 `clash_api_secret`（string）；
  端口用 crypto/rand 从 10000–60000 选择并探测 loopback 可绑定，排除面板端口及 VLESS 端口，
  secret 为 32 字节 crypto/rand 的无 padding base64url。后续生效/重启复用，端口抢占由重启检查发现。
- Hysteria2 自签证书由生效入口按入站生成，位于 `<singbox-config 所在目录>/certs/`，
  文件名 `hy2-<入站 ID>-<SNI SHA-256 前 16 位 hex>.{crt,key}`。此处细化原单入站 `hy2.{crt,key}`
  默认示意，以支持不同 SNI 并在修改失败时保留旧证书。目录 0700、文件 0600；不覆盖已有证书对，
  重用前校验私钥匹配、SAN 和有效期；缺半对/损坏/过期须恢复或更新证书后重试。
  证书在 DB 事务外是不可变材料；失败或删除入站时保留未引用文件，供回滚/人工恢复，避免误删有效凭证。
  `hysteria2_fingerprints` 为 settings 中按 ID 字符串索引的指纹 map，仅在成功生效时提交。
- 只为启用的入站开放服务端口：VLESS TCP、Hysteria2 UDP；删除/禁用会关闭上次成功计划中对应端口。
  端口跳跃的入站范围须在 1–65535、有序、互不重叠，不得覆盖其他启用的 Hysteria2 服务端口。
  本机 INPUT 在 PREROUTING 重定向后匹配目标端口，故开放目标 UDP 端口即可；云安全组仍需放行跳跃范围。
- nft 存在时使用专用 `inet boxpanel_hopping` 表，prerouting NAT 基链、priority dstnat，
  仅匹配本机目的地址（`fib daddr type local`）的 UDP 范围并 REDIRECT 到服务端口；
  一次 nft 批处理原子替换本表，空计划删除本表，不修改其他 NAT 表或系统规则集。
  nft 不存在时使用 iptables + ip6tables 的专用 `BOXPANEL_HY2` 链和带 `boxpanel:hy2`
  注释的 PREROUTING 跳转，同样只匹配 LOCAL 目的地址；两地址族都必需。
  iptables 更新不具备跨地址族原子性，部分失败交由 §7 恢复旧计划。
- 启动重放、重复生效、删除/禁用均重建或清理面板专有规则。专用表/链名称保留给面板；
  不在其他用途手动使用。只在工具缺失时降级，nft 权限/语法失败不会改用 iptables 绕过。
  生效过程中不要切换防火墙后端；多管理器、其他规则/云安全组的限制沿用 SPEC.md §9。
  外部命令通过可注入 host.Runner 参数数组调用；单测只用假输出，不操作宿主防火墙。
  语义依据 [nftables 官方手册](https://www.netfilter.org/projects/nftables/manpage.html)
  和 [iptables REDIRECT 手册](https://www.man7.org/linux/man-pages/man8/iptables-extensions.8.html#REDIRECT)。

## 3. 规则设置（`settings.rules`）

```json
{
  "preset": "bypass_cn",                // bypass_cn | gfw_only | global
  "block_ads": false,
  "custom_direct": ["example.cn"],      // 域名后缀
  "custom_proxy": ["example.com"],
  "source": "metacubex",                // metacubex | sagernet
  "mirror": "",                         // 空=GitHub 原始地址；可填 jsDelivr 等前缀
  "update_interval": "1d",
  "dns": { "remote": "https://1.1.1.1/dns-query", "local": "https://223.5.5.5/dns-query", "fakeip": true },
  "ipv6": false
}
```

### rule-set 源（实现时须确认 URL 仍然有效，放在 `internal/rules/sources.go`）

| 用途 | 名称 | metacubex（sing-box `.srs`） | metacubex（Clash `.yaml`） |
|---|---|---|---|
| 国内域名 | `geosite-cn` | `MetaCubeX/meta-rules-dat@sing/geo/geosite/cn.srs` | `@meta/geo/geosite/cn.yaml` |
| 国内 IP | `geoip-cn` | `@sing/geo/geoip/cn.srs` | `@meta/geo/geoip/cn.yaml` |
| GFW 列表 | `geosite-gfw` | `@sing/geo/geosite/gfw.srs` | `@meta/geo/geosite/gfw.yaml` |
| 非中国 | `geosite-geolocation-!cn` | `@sing/geo/geosite/geolocation-!cn.srs` | `@meta/geo/geosite/geolocation-!cn.yaml` |
| 广告 | `geosite-ads` | `@sing/geo/geosite/category-ads-all.srs` | `@meta/geo/geosite/category-ads-all.yaml` |

`sagernet` 源：`SagerNet/sing-geosite@rule-set/geosite-*.srs`、`SagerNet/sing-geoip@rule-set/geoip-*.srs`（仅 sing-box 订阅使用；mihomo 始终用 metacubex）。

URL 拼接：`https://raw.githubusercontent.com/{repo}/{branch}/{path}`；设置了 mirror 时用 `{mirror}{原 URL}` 或镜像规则（实现成可插拔函数）。

### 预设语义

| 预设 | 直连 | 代理 | final |
|---|---|---|---|
| `bypass_cn` | 私有 IP、custom_direct、geosite-cn、geoip-cn | custom_proxy | proxy |
| `gfw_only` | 私有 IP、custom_direct | custom_proxy、geosite-gfw | direct |
| `global` | 私有 IP、custom_direct | 其余全部 | proxy |

`block_ads=true` 时在最前面加 geosite-ads → reject。

## 4. 客户端订阅

### 4.1 格式识别（`internal/subscription/detect.go`）

优先级：查询参数 `?format=singbox|clash|base64` > User-Agent：

| UA 包含（不区分大小写） | 格式 |
|---|---|
| `sing-box`、`SFA`、`SFI`、`SFM`、`SFT` | singbox |
| `clash`、`mihomo`、`stash`、`verge`、`flclash`、`nyanpasu` | clash |
| 其他（v2rayN、Shadowrocket、NekoBox、浏览器…） | base64 |

浏览器直接访问（UA 含 `Mozilla` 且无上述关键字、`Accept` 含 `text/html`）时，返回 HTML 分享页，
提供二维码、客户端一键导入和到期/流量信息。多服务器时显示按服务器归组的订阅节点。

### 4.2 通用响应头

```
Subscription-Userinfo: upload=<n>; download=<n>; total=<limit>; expire=<unix>
Profile-Update-Interval: 12
Content-Disposition: attachment; filename*=UTF-8''<编码后的下载名>
```

- 上传与下载为主控已落库的全网汇总字节数。不限流量时 `total=0`。设置到期时 `expire` 为 UTC Unix 秒，不限期时省略。
- 下载名取面板名称，缺省为 `boxpanel`，Clash 追加 `.yaml`。使用 [RFC 5987](https://www.rfc-editor.org/rfc/rfc5987.html#section-3.2.1)
  的 UTF-8 百分号编码表示空格、引号、控制字符等。GET 和 HEAD 均携带这些头，HTML 分享页以内联方式返回，省略下载头。

### 4.3 sing-box 客户端 JSON（结构示意）

```json
{
  "log": { "level": "warn" },
  "dns": {
    "servers": [
      { "type": "https", "tag": "dns-remote", "server": "1.1.1.1", "detour": "proxy" },
      { "type": "https", "tag": "dns-local", "server": "223.5.5.5" },
      { "type": "fakeip", "tag": "dns-fakeip", "inet4_range": "198.18.0.0/15" }
    ],
    "rules": [
      { "query_type": ["AAAA"], "action": "predefined", "rcode": "NOERROR" },
      { "rule_set": ["geosite-cn"], "action": "route", "server": "dns-local" },
      { "query_type": ["A", "AAAA"], "action": "route", "server": "dns-fakeip" }
    ],
    "final": "dns-remote"
  },
  "inbounds": [
    { "type": "tun", "tag": "tun-in",
      "address": ["172.19.0.1/30"],
      "auto_route": true, "strict_route": true },
    { "type": "mixed", "tag": "mixed-in", "listen": "127.0.0.1", "listen_port": 2080 }
  ],
  "outbounds": [
    { "type": "selector", "tag": "proxy", "outbounds": ["<节点…>"], "default": "<第一个节点>" },   // 手动分组；无节点时为 ["direct"]
    { "<各节点 outbound>": "..." },
    { "type": "direct", "tag": "direct" }
  ],
  "route": {
    "rules": [
      { "action": "sniff" },
      { "protocol": "dns", "action": "hijack-dns" },
      { "ip_is_private": true, "outbound": "direct" },
      "<按预设生成的规则>"
    ],
    "rule_set": [
      { "type": "remote", "tag": "geosite-cn", "format": "binary",
        "url": "<见 §3>", "http_client": { "detour": "proxy" }, "update_interval": "1d" }
    ],
    "final": "proxy",
    "auto_detect_interface": true,
    "default_domain_resolver": "dns-local"
  },
  "experimental": { "cache_file": { "enabled": true, "store_fakeip": true } }
}
```

- 默认使用 T6.9 的手动 selector，按显示顺序列出实际节点，显式以首个节点为 `default`。
  T8.5 开启 `subscription_auto_group` 且至少导出三个节点时，在 `proxy` 的候选列表末尾增加 `自动选择`。
  该出站为 `urltest`，候选仅包含实际节点，`url` 为 `https://www.gstatic.com/generate_204`，
  `interval: "5m"`、`tolerance: 50`（毫秒）。route final、远端 DNS detour 与 rule-set detour
  沿用 `proxy` 引用（gfw_only 的 final 仍为 `direct`）。
  字段见 [Selector](https://sing-box.sagernet.org/configuration/outbound/selector/) 和
  [URLTest](https://sing-box.sagernet.org/configuration/outbound/urltest/)。
- 启用 [DNS 反向映射](https://github.com/SagerNet/sing-box/blob/v1.14.4/docs/configuration/dns/index.md#reverse_mapping)。应用经内核查询真实 IP 后，即使后续 TUN 数据包没有可嗅探的主机名，内核也可用已记录的域名分流。系统缓存、应用自行解析或多个域名共用 IP 时，真实 IP 与域名的对应关系可能不完整。启用 FakeIP 且有节点时，代理域名的 A/AAAA 继续使用 FakeIP。
- 节点 outbound：
  - vless_reality：`type: vless`, `flow: xtls-rprx-vision`, `tls.reality.{enabled, public_key, short_id}`, `tls.utls.{enabled, fingerprint}`, `tls.server_name`
  - hysteria2：`tls.server_name`；自签证书时在 `tls.certificate` 内嵌 PEM（优于 `insecure`）；端口跳跃用 `server_ports: ["20000:30000"]`；有 obfs 时 `obfs.{type: salamander, password}`
- 客户端版本：MVP 只生成 **1.14+** 格式，不做旧格式兼容；订阅页提示「sing-box 客户端需 1.14 或更新」，后续引导页沿用此文案。

### 4.4 mihomo（Clash Meta）YAML

```yaml
mixed-port: 7890
allow-lan: false
mode: rule
log-level: warning
ipv6: false
dns:
  enable: true
  ipv6: false
  enhanced-mode: fake-ip
  respect-rules: true              # mihomo DNS 出站遵守 rules
  follow-rule: true                # Stash 的对应选项
  fake-ip-range: 198.18.0.1/16
  fake-ip-filter:
    - '*.lan'
    - '*.local'
    - localhost.ptlink
    - localhost.ptlogin2.qq.com
    - 'time.*.com'
    - 'ntp.*.com'
    - '+.pool.ntp.org'
    - '+.msftconnecttest.com'
    - '+.msftncsi.com'
    - captive.apple.com
    - 'rule-set:geosite-cn'          # 仅 bypass_cn
  default-nameserver: [https://223.5.5.5/dns-query]
  nameserver: [https://1.1.1.1/dns-query]  # bypass_cn / global 的默认流量走代理
  nameserver-policy:
    '*.lan': [https://223.5.5.5/dns-query, https://doh.pub/dns-query]
    '*.local': [https://223.5.5.5/dns-query, https://doh.pub/dns-query]
    localhost.ptlink: [https://223.5.5.5/dns-query, https://doh.pub/dns-query]
    localhost.ptlogin2.qq.com: [https://223.5.5.5/dns-query, https://doh.pub/dns-query]
    'rule-set:geosite-cn': [https://223.5.5.5/dns-query, https://doh.pub/dns-query]
    'time.*.com': ['https://1.1.1.1/dns-query']
    'ntp.*.com': ['https://1.1.1.1/dns-query']
    '+.pool.ntp.org': ['https://1.1.1.1/dns-query']
    '+.msftconnecttest.com': ['https://1.1.1.1/dns-query']
    '+.msftncsi.com': ['https://1.1.1.1/dns-query']
    captive.apple.com: ['https://1.1.1.1/dns-query']
  proxy-server-nameserver: [https://223.5.5.5/dns-query, https://doh.pub/dns-query]
proxies:
  - name: <节点显示名，见 §4.5 后的命名约定>
    type: vless
    server: <host>
    port: 443
    uuid: <uuid>
    network: tcp
    tls: true
    udp: true
    flow: xtls-rprx-vision
    servername: <server_name>
    client-fingerprint: chrome
    reality-opts: { public-key: <pub>, short-id: <sid> }
  - name: <节点显示名>
    type: hysteria2
    server: <host>
    port: 8443
    ports: 20000-30000             # 端口跳跃时
    password: <pwd>
    sni: <sni>
    skip-cert-verify: false        # 指纹固定验证自签证书
    fingerprint: <sha256>         # 必填，叶证书 DER 的 SHA-256 hex
proxy-groups:
  - { name: 节点选择, type: select, proxies: [<节点…>] }   # 手动点选节点，默认第一个；无节点时为 [REJECT]
rule-providers:
  geosite-cn: { type: http, behavior: domain, format: yaml, url: <见 §3>, interval: 86400, proxy: 节点选择 }
  geoip-cn:   { type: http, behavior: ipcidr, format: yaml, url: <见 §3>, interval: 86400, proxy: 节点选择 }
rules:
  - IP-CIDR,1.1.1.1/32,节点选择,no-resolve
  - IP-CIDR,223.5.5.5/32,DIRECT,no-resolve
  - DOMAIN,doh.pub,DIRECT
  - IP-CIDR,10.0.0.0/8,DIRECT,no-resolve
  - <其他私网规则与自定义域名，按预设生成>
  - RULE-SET,geosite-cn,DIRECT
  - RULE-SET,geoip-cn,DIRECT,no-resolve
  - MATCH,节点选择
```

默认使用 T6.9 的「节点选择」手动组。T8.5 开启 `subscription_auto_group` 且至少导出三个节点时，
在手动组末尾加入「自动选择」，首项仍是第一个节点。「自动选择」为 `url-test` 组，候选仅包含实际节点，
使用 `https://www.gstatic.com/generate_204`、`interval: 300`（秒）、`tolerance: 50`（毫秒）和
`lazy: true`。规则、provider 下载和远端 DNS 继续引用「节点选择」。组名取自 zh-CN.ts。
字段见 [mihomo URL-test](https://wiki.metacubex.one/en/config/proxy-groups/url-test/)。

T6.5（2026-11-09）防泄漏与兼容边界：

- 上例为 bypass_cn。Clash 输出固定 Fake-IP、`198.18.0.1/16`，顶层与 DNS 的 IPv6 均关闭；
  `settings.rules.dns.fakeip/ipv6` 继续保留，只控制 sing-box 输出，规则页注明区别，不迁移旧设置。
- 默认国内 DoH 用于直连域名及节点地址；显式修改 `dns.local` 时保留该单一服务器，管理员应选择
  国内可用的 DoH。`default-nameserver` 固定为 IP 地址的国内 DoH，只引导解析 DNS 服务器域名。
  普通代理 A 查询返回 Fake-IP。TCP 连接可以携带域名交服务端解析。所有 IP-CIDR/IP-CIDR6 和 geoip-cn
  规则均带 no-resolve，不为规则匹配提前查目标 IP。已知 IP 仍可命中国内/私网规则。
- custom_proxy、gfw_only 的 GFW DNS 策略使用 `dns.remote`，通过 `respect-rules: true` 遵守路由；
  远端 DoH 的精确域名/IP 路由置于最前并指向节点选择，国内 DoH/引导地址明确 DIRECT。
  同一主机同时用作 local/remote 时代理优先；空节点时远端 DNS 为 REJECT，不能自动直连。
  `proxy-server-nameserver` 隔离节点解析，Stash 用 `follow-rule: true` 遵守相同路由；
  bypass_cn/global 的默认流量走代理，未命中域名策略的真实查询使用远程 DoH，包括 HTTPS 记录和
  [mihomo 建立 UDP 连接时所需的目标 IP](https://github.com/MetaCubeX/mihomo/blob/v1.19.33/adapter/outbound/base.go#L168-L177)。
  LAN/本机登录域名例外使用本地 DNS，NTP/连通性检测例外使用远程 DNS，显式自定义后缀优先。
  custom_direct 仍使用本地 DNS，同一后缀 direct 优先；gfw_only 中非 GFW 域名直连是预期。
  首次导入没有缓存时，远程规则集需要通过节点下载。在 mihomo 的 gfw_only 下，若 GFW 列表下载失败，
  依赖该列表的域名可能命中最终直连。可检查节点或镜像，刷新规则后重试。
  不输出直连境外 fallback。直连使用客户端自带的直连模式，防泄漏路径以选择代理节点为前提。
- 应用自带 DNS/DoH 时，其解析路径取决于客户端是否接管相应流量。远程 DoH 经过所选入口后，
  由该入站的路由策略决定是否继续走外部出口。
- [mihomo DNS](https://wiki.metacubex.one/config/dns/) 确认 `respect-rules`、节点独立 DNS、Fake-IP 与
  AAAA 回空；[规则说明](https://wiki.metacubex.one/config/rules/#no-resolve) 确认 no-resolve；
  [规则集合](https://wiki.metacubex.one/config/rule-providers/) 确认 YAML、behavior 和代理下载。
  [mihomo 集合语法](https://wiki.metacubex.one/handbook/syntax/) 与
  [Stash DNS 文档](https://stash.wiki/features/dns-server) 均确认 filter 支持 rule-set，
  因此仅在有 geosite-cn provider 的 bypass_cn 中加入该 filter；Stash 文档标注 iOS/tvOS 3.6+、macOS 4.3+。
  不使用 mihomo 的 rule 模式过滤器；旧客户端须升级，App 名称为“Clash”不能证明内核支持这些字段。
- 所有 Clash provider 使用 MetaCubeX 同路径 `.yaml`，包括 sagernet 选择和镜像前缀；
  保持通过节点选择下载，sing-box 仍用 `.srs`。URI 无分流/DNS 语义，保持原样。

### 4.5 base64 URI

每行一个节点 URI，整体 base64（标准编码）：

```
vless://<uuid>@<host>:<port>?encryption=none&flow=xtls-rprx-vision&security=reality&sni=<sni>&fp=chrome&pbk=<pub>&sid=<sid>&type=tcp#<urlencoded 节点显示名>
hysteria2://<urlencoded pwd>@<host>:<port>/?sni=<sni>&insecure=1&pinSHA256=<hex>[&obfs=salamander&obfs-password=<p>][&mport=20000-30000]#<urlencoded 节点显示名>
```

规则不随 URI 下发（URI 格式不支持），订阅页需提示「此类客户端请在客户端内选择『绕过大陆』等规则」。

### T3.2 客户端字段核对与生成边界

2026-11-09 对照以下官方文档核对；在线文档中的 1.15+ 字段不采用。
所有客户端 golden 直接交给锁定的 **1.14.4** `sing-box check`，不改写远程规则为本地规则；
check 只校验格式，不启动 TUN、不连接节点、不下载 rule-set。

| 字段 | 文档与具体选择 |
|---|---|
| TUN `type/tag/address/auto_route/strict_route` | [TUN](https://sing-box.sagernet.org/configuration/inbound/tun/)；只用统一 `address`，不用旧 inet4/inet6 字段或已弃用 stack；IPv6 关闭时不分配 IPv6 TUN 地址 |
| mixed `type/tag/listen/listen_port` | [Mixed](https://sing-box.sagernet.org/configuration/inbound/mixed/)；只监听 127.0.0.1:2080 |
| DNS `servers.type/tag/server/server_port/path/detour/domain_resolver` | [HTTPS server](https://sing-box.sagernet.org/configuration/dns/server/https/)；将 HTTPS URL 拆成新 server 对象；DNS 域名用独立的 local `dns-bootstrap` 解析，避免递归依赖 |
| DNS `rules.action/server/query_type/rcode`、`final` | [DNS actions](https://sing-box.sagernet.org/configuration/dns/rule_action/)；显式 route/reject；IPv6 关闭时 AAAA 回空 NOERROR，不输出已弃用 strategy；gfw_only 默认 local，其余默认 remote |
| FakeIP `type/tag/inet4_range/inet6_range` | [FakeIP server](https://sing-box.sagernet.org/configuration/dns/server/fakeip/)；198.18.0.0/15，可选 2001:2::/48；仅 A/AAAA 的代理查询使用 FakeIP，其他类型正常解析；缓存开启 store_fakeip |
| route `action/outbound/protocol/ip_is_private/domain_suffix/rule_set` | [Route rule](https://sing-box.sagernet.org/configuration/route/rule/)、[actions](https://sing-box.sagernet.org/configuration/route/rule_action/)；sniff → DNS hijack → 广告 reject → 私网 → custom_direct → custom_proxy → 预设；显式 route action，不使用 block/dns 特殊出站 |
| route `final/auto_detect_interface/default_domain_resolver` | [Route](https://sing-box.sagernet.org/configuration/route/)；节点域名通过 dns-local，接口自动检测避免 TUN 回环 |
| rule-set `type/tag/format/url/http_client/update_interval` | [Rule-set](https://sing-box.sagernet.org/configuration/rule-set/)、[HTTP client](https://sing-box.sagernet.org/configuration/shared/http-client/)；remote/binary，`http_client:{detour:"proxy"}` 取代 1.14 已弃用 download_detour，仅引用预设需要的规则 |
| selector / urltest `type/tag/outbounds/default/url/interval/tolerance` | [Selector](https://sing-box.sagernet.org/configuration/outbound/selector/)、[URLTest](https://sing-box.sagernet.org/configuration/outbound/urltest/)；proxy 默认为首个节点，可选测速组参数见 §4.3 |
| VLESS `server/server_port/uuid/flow/tls` | [VLESS](https://sing-box.sagernet.org/configuration/outbound/vless/)、[TLS](https://sing-box.sagernet.org/configuration/shared/tls/)；Vision、Reality 公钥和首个 short ID、uTLS 指纹；绝不包含服务器私钥 |
| Hysteria2 `server/password/up_mbps/down_mbps/obfs/tls/server_ports` | [Hysteria2](https://sing-box.sagernet.org/configuration/outbound/hysteria2/)；TLS 内嵌已生效证书 PEM、SNI、h3，不设置 insecure；端口跳跃时仅输出 server_ports，省略冲突的 server_port |
| mihomo VLESS / Reality | [VLESS](https://wiki.metacubex.one/config/proxies/vless/)、[TLS](https://wiki.metacubex.one/config/proxies/tls/)；TCP 传输、Vision、servername、client-fingerprint、reality-opts.public-key/short-id。支持 UDP 的线路使用 XUDP。 |
| mihomo Hysteria2 | [Hysteria2](https://wiki.metacubex.one/config/proxies/hysteria2/)；ports 用 `start-end`，up/down 仅正数，obfs=salamander 与 obfs-password；skip-cert-verify=false + fingerprint，按官方 TLS 文档固定叶证书指纹，无需系统信任自签根 |
| mihomo rule-providers | [规则集合](https://wiki.metacubex.one/config/rule-providers/)；type=http、format=yaml、behavior=domain/ipcidr、interval 为整秒、proxy=节点选择；始终使用 MetaCubeX（T6.5） |

补齐的输入与输出约定：

- VLESS 订阅省略 sing-box 的 `multiplex` 与 mihomo 的 `smux`。mihomo 使用 XUDP 转发 UDP 时也会建立 VLESS Mux 连接。
  服务端的 `mux connection closed: read frame header: EOF` 表示读取下一帧时连接已关闭。排查时请对照客户端的 UDP 连接和入站的出口策略。[mihomo v1.19.33 实现](https://github.com/MetaCubeX/mihomo/blob/v1.19.33/adapter/outbound/vless.go#L410-L434)
- 下载订阅时逐条检查入站规则和默认出口。配置为阻断且所有可达路径都阻断同一种流量时，才收窄该节点的能力。HTTP/HTTPS 的 UDP 限制立即生效。探测故障须有近期样本、已应用阻断并持续至少 10 分钟。允许故障回退直连或存在直连分流时保留两种能力。两种流量都持续阻断的节点暂时从订阅中移除，恢复后在下次刷新时重新出现。协议 8 入口的故障阻断覆盖整条链路。已同步且目标配置不可用的路径也按两种协议均阻断处理。
- sing-box 的 VLESS 和 Hysteria2 出站用 `network: "tcp"` 或 `"udp"` 限制业务流量。mihomo 的 VLESS 用 `udp: false`，Hysteria2 通过 `disable-udp` 选择组关闭 UDP 业务，连接入口仍使用 QUIC。订阅中含仅 TCP 节点时，代理规则后追加相同匹配条件的 REJECT，防止切换节点后跳过代理规则而误走直连。mihomo 节点缺少单独禁用 TCP 业务的选项，单节点 URI 也无法表达完整的路由策略，这些流量由入口执行限制。[mihomo 规则匹配](https://github.com/MetaCubeX/mihomo/blob/v1.19.33/tunnel/tunnel.go#L624-L648)

- `rules` 更新是整体替换；三种预设、两种源之外的值拒绝。DNS 仅接受无凭证的 HTTPS URL，
  支持域名、IPv4/IPv6、端口与路径。sing-box 1.14.4 将 DoH 的 `path` 作为 URL 路径编码，保存时拒绝含查询串的 DNS 地址，包括末尾单独的 `?`。路径中的 `%3F` 可用。
  升级和恢复备份保留原 DNS 设置及订阅输出。已有地址依赖查询参数时，请在规则页换用服务商提供的无查询参数地址，再更新客户端订阅。
  更新间隔 1h–30d。mirror 为空或以 `/` 结尾的 HTTPS 前缀，
  默认拼接 `{mirror}{原 URL}`；`rules.Mirror` 函数可注入其他重写策略。
- 自定义域名每组至多 128 项，只接受 ASCII DNS 后缀，不接受 URL、通配符、IP、逗号。
  直连优先于代理，代理优先于预设国内规则，广告优先于其他业务规则。已被直连父域覆盖的代理后缀从导出的连接和 DNS 规则中一并省略。
  Clash 的 gfw_only 使用本地默认 DNS，并为 GFW rule-set 指定经代理的远程 nameserver-policy（§4.4）。
  sing-box 的 bypass_cn 对已知目标 IP 匹配私网与国内 IP 规则。目标只有域名时，按域名规则分流；
  未收录的域名保留给代理解析，即使它最终解析到国内 IP。需要直连时可将该后缀加入自定义直连。
  FakeIP 只处理 A/AAAA，代理域名的其他查询类型仍显式路由到远程 DNS。
- 节点在 `subscription.Store.Load` 的统一导出路径中按本机优先、远端服务器 ID 升序、同服务器内入站 ID 升序处理。
  remark 去首尾空白；空白/清理后为空时按协议使用 `Reality · <端口>` / `Hysteria2 · <端口>`，
  模板集中在 zh-CN.ts。不再回退到内部 tag，不回写数据库或影响服务端入站 tag。
  ASCII 逗号替换为全角逗号；控制字符和 Unicode 空白（含换行、行/段分隔符）替换为空格并合并连续空白。
  多台未移除的服务器时，仅默认名加上「服务器名 · 」前缀。其余标点由 yaml.v3 / JSON / net/url 编码。
  所有格式、分享页及单节点 links 使用同一显示名。
  与已分配名称、proxy/auto/manual/direct、mihomo 内置名称（DIRECT、REJECT、REJECT-DROP、PASS、PASS-RULE、COMPATIBLE、GLOBAL）、「节点选择」或「自动选择」冲突时，
  从原显示名追加 ` (2)`、` (3)`，取第一个未占用的名称；自然带后缀的备注也参与碰撞检查。
  按显示顺序先到先分配，例如 `A, A, A (2)` 得到 `A, A (2), A (2) (2)`。
  「自动选择」始终保留，开关切换或节点数跨越门槛时不改节点名。升级时正好使用该旧备注的节点将加后缀。
  IPv6 URI 使用方括号；凭证、query、显示名片段由 net/url 编码。
- 每次订阅读取一致 DB 快照，只导出启用入站及当前用户凭证；公开订阅对禁用/超额/过期用户返回 404。
  无节点仍输出可解析配置，未匹配直连规则的流量 reject；base64 是空列表。
  空节点时 sing-box 的 selector 保留 direct 占位。配置省略远程 DoH、远程规则集与 FakeIP，DNS 和连接均以 reject 收尾。私网 IP 仍可直连，关闭广告过滤时显式自定义直连后缀可使用本地 DNS 和直连。开启广告过滤时需要远程广告规则才能确认域名，此时暂停域名直连。刷新到有节点的订阅后恢复完整预设。
  Clash 节点选择为 `[REJECT]`，远端 DNS 及 MATCH 仍为 REJECT。
- Hysteria2 读取 T2.3 的不可变公开证书文件，校验 SNI、有效期与 DB 中叶证书指纹；缺失/不一致时
  返回不可用，不生成无指纹的 insecure 订阅。开发模式没有 Apply 证书，须在 Linux 成功生效后导出。
- 新增 Go 依赖 `gopkg.in/yaml.v3 v3.0.1`（结构化 YAML 编码）与
  `github.com/skip2/go-qrcode` 的 2020-06-17 固定版本（本地 PNG 二维码，无外部 QR 服务）；均为纯 Go。
  不改 web/package.json 或 pnpm-lock.yaml，不实现 M4 页面。独立订阅 HTML 的文案仍集中在
  `web/src/i18n/zh-CN.ts` 的标记 JSON 对象，通过 Go embed 共享，不加载外部脚本或资源。

### T3.2 / T6.5 规则源实测（2026-11-09）

源 URL 定义于 `internal/rules/sources.go`；实现时逐 URL 实际发送 HTTPS **HEAD**，测试不联网。
下表文件均相对 §3 对应 raw.githubusercontent.com 仓库/分支，最终常量共 14 个不同 URL。

| 规则 | MetaCubeX `sing/geo` `.srs` | MetaCubeX `meta/geo` `.yaml`（T6.5 重新 HEAD 均 200） | SagerNet `rule-set` `.srs` |
|---|---|---|---|
| 国内域名 | geosite/cn：200 | geosite/cn：200 | sing-geosite / geosite-cn：200 |
| 国内 IP | geoip/cn：200 | geoip/cn：200 | sing-geoip / geoip-cn：200 |
| GFW | geosite/gfw：200 | geosite/gfw：200 | geosite-gfw：**404**，最终常量回退至左列 MetaCubeX URL（200） |
| 非中国 | geosite/geolocation-!cn：200 | geosite/geolocation-!cn：200 | sing-geosite / geosite-geolocation-!cn：200 |
| 广告 | geosite/category-ads-all：200 | geosite/category-ads-all：200 | sing-geosite / geosite-category-ads-all：200 |

这是原规格的可用性缺口：SagerNet 没有 GFW 产物，只对这一列表回退 MetaCubeX；
不能用 geolocation-!cn 替代，否则会改变 gfw_only 的语义。选择 sagernet 时其余规则保持该源。
bypass_cn/global 通过默认 nameserver 覆盖未收录域名，生成的订阅无需下载非中国列表。

### T3.3 离线端到端验证边界

`internal/e2e` 使用同一份固定入站/用户模型生成服务端，并将该模型写入临时 SQLite；
客户端通过生产 `subscription.Store.Load`（含 token、证书有效期和指纹校验）及 `Render` 生成。
服务端直接调用生产 `confgen.Build`，不手写协议 JSON，不增加生产代码例外。

- 测试生成随机 Reality 密钥、short ID、用户凭证和 Hysteria2 自签证书，所有文件仅在临时目录。
  `127.0.0.1` 上的 HTTPS handshake 目标强制 TLS 1.3、ALPN=h2、X25519；启动后实际握手验证
  TLS/ALPN。独立 HTTP 目标返回固定内容并计数。两者均不依赖公网证书、域名解析或外网服务。
- 服务端双入站、Clash API 使用预留的随机端口；仅在测试中将入站监听改成 `127.0.0.1`，
  移除唯一的 `ip_is_private` reject，其余生成字段（包括凭证、Vision、TLS、BT 规则）保持。
- 客户端保留生成的 mixed 入站并改为随机端口，移除 TUN；route 使用空规则和被测节点 final，
  移除 TUN 所需的自动网卡绑定。测试输入选用无远程 rule-set 的 global 预设，DNS URL 指向回环。
  移除 urltest 出站并将 selector 固定到被测节点，避免后台访问默认 gstatic 测速地址；协议出站保持
  原样。字段依据 [Route](https://sing-box.sagernet.org/configuration/route/) 和
  [URLTest](https://sing-box.sagernet.org/configuration/outbound/urltest/)。缓存落在子进程临时工作目录。
- 服务端及每份客户端配置均先执行锁定内核 `check` 再 `run`。经显式 HTTP mixed 代理分别验证
  VLESS Reality、Hysteria2 的 HTTP 200、固定内容及目标请求计数；HTTP client 禁止直连和重定向。
  反例仅替换客户端 Reality public_key 为另一份合法 X25519 公钥，要求请求失败且目标计数不变，
  并确认两个内核仍存活，避免把进程崩溃误判为认证失败。
- 端口预留至启动前，等待 TCP 连接成功及 UDP 绑定；每次请求、启动、内核进程寿命均有超时。
  `t.Cleanup` 杀掉并 `Wait` 回收子进程，失败打印脱敏后的日志。不执行 systemd、防火墙或生产 Apply，
  不覆盖受管配置；该临时测试进程不属于 SPEC.md §7 的生产配置生效操作。

运行及 Skip 边界见 INSTALL.md 的 T3.3 说明。此测试覆盖两种协议实际连接，不代替 T2.3 的
生效/回滚测试或 T3.2 的预设 golden，也不提前实现 M4。

## 5. Reality 伪装目标检测（`internal/reality`）

- 内置候选：若干大型站点域名，集中在 `internal/reality/probe.go` 的 `CandidateDomains` 常量。
  不含 Cloudflare、CloudFront 等多租户 CDN 入口：Reality 会把未认证连接原样转发给目标，此类目标会让服务器被当作
  「优选 IP」替他人中转流量。检测、推荐、新建与修改入站均拒绝解析到 Cloudflare 公布 IP 段（`internal/reality/cdn.go`）的目标；
  T3.1 不新增设置覆盖入口（设置接口属于 T3.2）。域名只是候选，每次须重新验证可用性。
- 对每个候选从**服务器本机**发起 TLS 握手，判定：支持 TLS 1.3、ALPN 协商到 `h2`、证书有效、握手耗时。
- 所属 VPS 从本机已配置的 Reality SNI（最近 12 个）、APT/YUM 软件源的镜像域名（最多 8 个）、内置域名和本次填写的同机房域名（最多 12 个）中去重取候选。软件源只提供域名，探测统一使用 443 和系统信任链。
- 手动检测时，实际握手地址与 VPS 公网地址同前缀（IPv4 /24、IPv6 /64）或管理员标注的同机房候选进入优先组，两组各自按握手耗时升序，合并后取前 3 个。
- 新建入站及引导自动选择时，先排除本服务器已分配的 Reality SNI（含停用记录），再优先选择实际握手地址同前缀的候选。各组按握手耗时升序，同耗时按域名升序。协议 12 的远端返回完整候选给主控筛选，协议 10/11 的远端只能从原推荐的前 3 项中筛选。
- 同前缀是一项地址匹配；物理机房信息来自管理员。DNS 回答含 VPS 自身地址时跳过整个候选。多个合规地址先尝试同前缀地址，以实际成功的那次握手计时。推荐结果中的 IP 用于展示，选用后入站仍保存域名。
- API 也支持检测用户自填的目标。T3.1 的超时、公网地址限制、可注入 DNS/TLS 与失败返回见 API.md；
  探测在写事务之前完成，mutation 不访问网络。自动选择没有合格结果时拒绝创建并给出重试建议。

## 6. 节点地址 `public_host`

- T6.4：初始化、环境检查、`/system/public-ip`、域名校验和端口探测统一复用
  `internal/sysinfo` 的 **IPv4 优先**探测，最多 3 秒，不使用环境代理或跟随重定向。
  先并发请求 `https://api.ipify.org`、`https://ipv4.icanhazip.com`、`https://ifconfig.me/ip`，
  HTTP 拨号强制 `tcp4`。初始化得到有效 IPv4 后立即采用；没有可用 IPv4 才请求
  `https://api6.ipify.org`、`https://ipv6.icanhazip.com`、`https://ifconfig.me/ip`，拨号强制 `tcp6`。
  [ipify 官方说明](https://www.ipify.org/) 区分 IPv4/IPv6 专用入口与双栈 api64，
  不能仅靠双栈响应中的地址选择保证 IPv4；拨号地址族遵循 [Go net 文档](https://pkg.go.dev/net#Dialer.DialContext)。
- 超时预算补齐：IPv4 阶段至多占剩余总窗口的一半（通常 1.5 秒），其余留给 IPv6；
  父 context 更短时按其剩余时间分配，IPv4 超时不会耗尽回退预算。每阶段三个源并发，
  仅采纳 HTTP 200、最多 64 字节、合法非私网/非回环且属于当前地址族的 IP。
  每族独立取有效响应的严格多数（仅一个成功响应也可用）；缺失或冲突视为该族不可用。
  两族均不可用才整体失败，提示重试或 `init --public-ip IP`，初始化不写入业务数据。
- 自检/重新探测/域名校验/端口探测在完成 IPv4 阶段后仍收集 IPv6，供双栈展示和校验；
  返回结构保持 `{ipv4,ipv6}`，没有可用地址的族为空。选择单一地址及端口探测目标列表均先 IPv4。
  探测不会覆盖已有 `public_host`；旧实例地址可用 `boxpanel set-host <IP|域名>` 修复。
  探测函数、HTTP 客户端/拨号器可注入；显式 IP 可离线初始化，所有网络单测不访问外网。
- 可将本机公网地址改为域名。订阅链接由本机设置生成。各格式订阅和单节点 URI 使用节点所属的 `servers.public_host`。
- 导出未移除服务器的启用入站。远端入站须已收到节点上报的公开材料，离线时继续导出已就绪入站。只有一台未移除服务器时沿用既有名称。至少两台时，
  无备注节点使用「服务器名称 · 协议 · 端口」，有备注时仍用备注。名称清理和全局去重沿用 §4。
- Reality 公钥与首个 short ID 来自入站 options。本机 Hysteria2 沿用 Apply 保存的指纹和磁盘上的证书。
  非本机 Hysteria2 的 options 提供 `fingerprint`（SHA-256 小写十六进制）和 `certificate`（公开叶证书 PEM）。
  sing-box 订阅仍需要 PEM，Clash 和 URI 使用指纹。导出校验 SNI、有效期及指纹匹配。
- 服务端 `confgen.Build` 根据快照的 `ServerID` 选择入站。运行期读取本机的快照，用于配置、证书、端口开放、
  端口跳跃及用户流量规则。至少有一个启用的本机入站时才安装用户计数规则。
- IPv6-only 机器：URI 中 IPv6 需加方括号。


## 7. T7.1 服务端用户归属与流量采样

§2 示例假设 alice 的数据库 ID 为 1。每个合格用户按 ID 顺序增加一个 `direct-u<ID>` direct 出站，
在所有原有安全规则之后添加 `auth_user:[当前用户名]` → 对应出站的 route action。
停用/到期/超额的用户既不加入入站，也不生成其出站/用户路由；保留原 direct final。
用户改名后按新 name 匹配，出站仍使用稳定 ID；客户端订阅的分组/出站无需改变。

T7.1c 在 Linux 生产每用户出站增加整数 `routing_mark=0xb7000000+ID`，ID 范围
1–16777215，超出拒绝生成。默认 direct、DNS 和 Reality 握手不加 mark；开发/非 Linux 不启用。
依据 [锁定 v1.14.4 Dial Fields](https://github.com/SagerNet/sing-box/blob/v1.14.4/docs/configuration/shared/dial.md#routing_mark)，
字段支持整数/十六进制字符串且仅 Linux。安全路由顺序与客户端订阅输出不变。

`inet boxpanel_traffic` 的 TCP/UDP output 保存用户 meta mark 到 ct mark 并统计上传；
input 按 ct mark + reply 方向统计下载；两条 filter 链的 mangle 优先级在 conntrack 之后，
不使用只处理首包的 NAT 链。独立命名计数器在用户集合变化时保留交集、不清零；
规则引用一次原子替换，启停、恢复及 pending 处理复用 Firewall.Sync。卸载在两个服务停止后清理端口规则，
再移除受管计量表及残留路由计数器。
语法依据 [nftables 官方手册](https://www.netfilter.org/projects/nftables/manpage.html)。
主控每 10 秒采样、60 秒落库。节点使用相同 nft 规则，每 10 秒采样、30 秒落库并随心跳上报累计值。
节点的用户集合由主控总量决定，跨配额边界和月度恢复都通过期望状态同步，复用标准 Apply 流程。
内核基线、离线补报和重置归属见 SPEC §14、§19。

服务端 golden 包含 Linux marks。macOS 的锁定内核连 check 也会拒绝 marks，
测试先断言这个平台限制，再仅从临时校验副本去掉 routing_mark、校验其他字段；
Linux 对带 mark 的原始 golden/check/apply 配置直接校验。生产 staged 文件始终不改写。
Linux root+nft+ip+unshare 在私有 network namespace 做真实双栈 TCP/UDP 计数；
`TestTrafficLoopback` 在同样条件下验证两协议传输结束后 Poll+Flush 的用量，
缺条件时只跳过其计数子断言、保留连通性；原 `TestLoopback` 不改。

## 8. T9.6 服务端出口

内部链路使用 sing-box 1.14 的单密钥 Shadowsocks-2022 `2022-blake3-aes-256-gcm`。每条链路生成独立 32 字节密钥，
按标准 Base64（含填充）存放。主控根据两端探测并保存的公网 IP 生成对端地址和入口源地址规则。地址变更沿用原链路 ID、端口、凭证及分流策略，涉及本机的配置和防火墙通过同一 Apply 流程生效。公网出口使用数字 IP，入站和出站均省略 `network` 以支持 TCP 和 UDP。
内部入站为 `type: "shadowsocks"`，使用 `listen`、`listen_port`、`method` 和 `password`。
出口的内部入站不使用 `users`，也不参与任何订阅。
[Shadowsocks 入站文档](https://sing-box.sagernet.org/configuration/inbound/shadowsocks/) ·
[Shadowsocks 出站文档](https://sing-box.sagernet.org/configuration/outbound/shadowsocks/)

配置顺序如下。

1. 对每个内部入站使用逻辑 AND 规则。第一项匹配 `inbound` 标签，第二项反匹配入口公网 IP 的 `source_ip_cidr`
   （IPv4 用 /32，IPv6 用 /128）。命中即 `reject`。
2. 两端都执行 `sniff` 和可选的 BitTorrent `reject`。配置了出口的入口还会拒绝用户直接指定的私有 IP。
3. 入口在本机 `resolve` 之前按用户入站及 `auth_user` 匹配出口规则。分流用 `domain` / `domain_suffix`
   匹配精确域名和后缀，全部模式省略域名条件。命中的域名原样通过 Shadowsocks 交给出口。
   出口故障且策略为阻断时，入口在这一步拒绝匹配的请求。
4. 本机出网前执行 `resolve`，再用 `ip_is_private` 拒绝私有目标。出口用自己的 DNS 解析内部入站交来的域名，
   检查通过后走带出口统计标记的 `direct`。内部入站始终只转发一跳。
5. 分流未命中或故障后回退直连的请求由入口解析、检查，再走该用户的直连出站。
   用户直连及 Shadowsocks 出站使用同一个 `routing_mark`，最终路由仍为 `direct`。

[sing-box 路由规则](https://sing-box.sagernet.org/configuration/route/rule/) ·
[路由动作](https://sing-box.sagernet.org/configuration/route/rule_action/) ·
[Linux 套接字标记](https://sing-box.sagernet.org/configuration/shared/dial/#routing_mark)

探测专用出站使用同一个链路密钥，不使用入口用户 mark。入口通过带鉴权的本机 Clash API 访问
`/proxies/<探测出站>/delay`，先尝试 Cloudflare 的 HTTPS 204 目标，再尝试 gstatic。两次连续链路探测失败才切换故障策略，
探测恢复后切回出口。控制接口不可用时保留上次生效策略，面板会将过期状态标出。
[锁定版 Clash API 实现](https://github.com/SagerNet/sing-box/blob/v1.14.4/experimental/clashapi/proxies.go)

勾选 AI 分流时，入口读取 MetaCubeX `category-ai-!cn` 的文本规则集，精确域名和 `+.` 后缀分别生成 `domain`、`domain_suffix`。目标 IP 段取自 OpenAI 公布的 ChatGPT Voice 清单，转换为 `ip_cidr`。IPv4 和 IPv6 均受支持，覆盖范围取决于服务商公布的目的地址。域名在入口解析前匹配，直接访问 IP 时按目标地址匹配。流媒体预设和自定义规则与 AI 规则取并集，每个用户的流量仍由其入站与账号限定。

每个启用 AI 分流的入口独立运行更新。首次启用即可使用安装包内的两份快照。入口每 24 小时通过 HTTPS 检查两个来源，检查时间持久化到 SQLite。两份数据均下载、解析并通过原有 Apply 流程后提交。任一来源失败或内核拒绝新配置时，已有数据和路由继续生效。下次启动可离线从本机数据库恢复。规则未变化时沿用 Apply 的免重启路径。

初始域名快照取自 [MetaCubeX/meta-rules-dat 的规则数据](https://github.com/MetaCubeX/meta-rules-dat/blob/2dde1a519985f7822ed291c498f31e52a4621851/geo/geosite/category-ai-%21cn.list)。语音 IP 快照保留上游 JSON 的 `creationTime`。

[MetaCubeX AI 域名源](https://raw.githubusercontent.com/MetaCubeX/meta-rules-dat/meta/geo/geosite/category-ai-%21cn.list) · [OpenAI 语音目的地址](https://openai.com/chatgpt-voice.json) · [OpenAI 官方网络说明](https://help.openai.com/en/articles/9247338-network-recommendations-for-chatgpt-errors-on-web-and-apps)
`ordered_routes`、`managed_route`、`probe_down_block`、`probe_down_direct` golden 覆盖规则顺序和标记，用锁定版 `sing-box check` 校验。`external_http`、`external_https`、`unavailable_targets` 额外覆盖只转发 TCP 的出口前面的 UDP 拦截规则。
`TestExitLoopback` 为同一域名在入口和出口配置不同的 DNS 答案，在回环网络验证 TCP 和 UDP 使用哪一端的解析结果，并检查私有目标拦截。

### 流媒体出口规则

入口勾选 `streaming` 后，从 MetaCubeX 的 Netflix 清单读取域名和后缀，从 ACL4SSR 的 DisneyPlus 清单读取精确域名及后缀。Disney+ 保留带 Disney 标识的域名和 BAM、DSS 的已知服务域名。AWS 区域网关、通用统计和广告域名会被过滤。Disney+ 域名规则由 ACL4SSR 发布，筛选后的这部分数据同样按 CC BY-SA 4.0 分发。[Netflix 域名源](https://github.com/MetaCubeX/meta-rules-dat/blob/meta/geo/geosite/netflix.list) · [Disney+ 域名源](https://github.com/ACL4SSR/ACL4SSR/blob/master/Clash/Ruleset/DisneyPlus.list) · [ACL4SSR 许可证](https://github.com/ACL4SSR/ACL4SSR/blob/master/LICENCE)

IP 分流使用 RIPE RIS 观察到的 BGP 起源前缀。Netflix 使用 Open Connect 的 AS2906 和 AS40027，Disney 使用 Disney Streaming Edge 的 AS23344。每个来源校验 ASN、两类地址的记录数和公网 CIDR。只读取起源字段，排除转接前缀和共享云厂商的网段。Disney 同一流媒体边缘网络可以服务多个产品，IP 命中表示流量去往该网络。其他共享 CDN 上的请求可通过已知域名匹配。[Netflix Open Connect 网络配置](https://openconnect.zendesk.com/hc/en-us/articles/360035533071-Network-configuration) · [Disney Streaming Edge 网络资料](https://www.peeringdb.com/net/26506) · [RIPEstat RIS Prefixes](https://stat.ripe.net/docs/data-api/api-endpoints/ris-prefixes.html)

两个域名源和三个 ASN 查询全部成功后，入口通过原有 Apply 流程校验并整体替换快照。首次启动可使用内置数据，此后每 24 小时尝试更新；任一来源或配置生效失败，入口继续使用最近成功的流媒体规则。入口离线重启时直接读取本地规则。AI 与流媒体分别记录更新时间，一项下载失败时另一项仍可更新。

### 外部代理出站

选择外部代理时，入口按同一分流规则、用户计量标记和故障策略生成出站。SOCKS5 使用 `type: socks`、`version: "5"`。HTTP 使用 `type: http` 和 CONNECT。HTTPS 另设 `tls.enabled`、`tls.server_name` 并验证代理证书。按配置传入用户名和密码。外部代理只配置出站，无需分配内部监听端口。

SOCKS5 可单独启用 `udp_ipv4`。sing-box 1.14.4 对域名使用 IPv6 未指定地址发起 UDP ASSOCIATE，部分代理返回地址类型不支持（回复码 8）。兼容模式在匹配出口并处理故障分支后，仅对发往该代理的 UDP 用 `dns-local` 执行 [resolve，策略 ipv4_only](https://github.com/SagerNet/sing-box/blob/v1.14.4/docs/configuration/route/rule_action.md#resolve)，拒绝解析到私网的请求。入口 DNS 会获知这些域名。仅有 AAAA 记录的域名无法用此模式转发 UDP。显式 IPv6 地址不做转换，TCP 仍交由代理解析。主控和入口探测会从每个 STUN 目标选取一个公网 IPv4，保留端口。全部解析失败时本轮未完成，不累计代理失败。

入口按「入口、出口、配置修订」保存能力。HTTP/HTTPS 的 CONNECT 只转发 TCP。SOCKS5 和托管 Shadowsocks 出口通常每 90 秒探测一次，每轮轮询最多八条路径。探测经同一出站参数向 Cloudflare、Google 的 STUN 服务依次尝试 UDP Binding，收到有效应答即成功。TCP 沿用每 30 秒的 HTTPS 探测。两个协议独立累计，连续两轮失败才调整对应路由，一轮成功即可恢复。探测始终经过原出口，故障回退后仍能发现恢复。UDP 超过 5 分钟无新样本时面板显示待确认。[锁定版本的 STUN 实现](https://github.com/SagerNet/sing-box/blob/v1.14.4/common/stun/stun.go)

入口为每个出口修订保留一个本地规则集，匹配当下故障的 TCP、UDP。主配置预先生成出口、阻断或回退分支，回退直连与原出口分别计量。探测确认状态变化时，用已安装的内核校验候选规则集，原子替换后由运行中的内核热加载。新连接按更新后的策略处理。入口通过本机 Clash API 按出口修订、出站和协议逐条关闭仍在使用失效路径的连接，后续探测轮次会重试。其他入站、同入站的直连分流及健康协议可维持已建立的连接。入口启动时从 SQLite 恢复已提交状态；编辑入站、更换出口参数等配置变更仍走完整 Apply。[sing-box 1.14.4 本地规则集](https://github.com/SagerNet/sing-box/blob/v1.14.4/docs/configuration/rule-set/index.md#path)

入口保留规则顺序、用户计量和回退直连的私网保护。仅一种协议探测失败时，按入站配置阻断该协议或将它回退直连，健康协议继续使用原出口。HTTP/HTTPS 正常时，命中它的 UDP 直接拒绝；只有确认链路故障且显式允许回退时才使用直连。应用程序是否改用 TCP 由其自身决定。

主控的「测试连接」使用草稿参数，分别检查 HTTPS 出口 IP 和 SOCKS5 UDP 往返。主控与各入口的网络位置可能不同，路由和订阅使用入口报告。

[sing-box 1.14.4 SOCKS 出站](https://github.com/SagerNet/sing-box/blob/v1.14.4/docs/configuration/outbound/socks.md) · [HTTP 出站](https://github.com/SagerNet/sing-box/blob/v1.14.4/docs/configuration/outbound/http.md)

### T9.8 入站路由

每个启用的用户入站可设置有序目的地规则及默认出站。每条规则内各匹配条件取并集。首条命中后使用对应出站，否则使用该入站的默认选择。走本机直连或故障回退的请求继续通过本机 DNS 和私有目标检查。阻断策略只影响当前规则匹配的请求。不可用目标按命中它的入站策略处理。相同用户和链路复用一个带用户计数标记的出站。每条链路有独立探测，托管目标仍只转发一跳。

Linux 为入站、用户、实际出站组合分配持久路由标记（0xb8000001–0xb8ffffff）。nftables 在同一包上累计用户及路由计数；直连和故障回退分别计量，均先解析并拒绝私有地址。

本机 Hysteria2 自签证书在到期前 7 天自动续签，已到期的证书也可在启动时恢复。新证书通过完整配置校验并生效后发布新指纹；失败保留原证书和配置。使用证书固定的客户端需刷新订阅。

### T9.16 一跳出口目标与故障

协议 8 的 `exit.targets` 只含入口入站所引用的 `s:<ID>` 和 `p:<ID>`。入口直接拨号到目标：服务器生成 Shadowsocks-2022 出站，外部代理生成 SOCKS5 或 HTTP(S) 出站。用户或路由的 `routing_mark` 落在对应的拨号出站。入口为可用目标生成独立探测出站。

`exit.routes` 的默认目标和有序规则共享该入站的 `failure`，缺省为 `block`。标为 `unavailable:true` 的目标没有拨号参数，也不生成探测出站。入口探测单条路径连续失败两次时，匹配流量同样按各自入站策略拒绝或本机直连。回退计量键为 `fallback/<原目标>`。一次探测成功即可恢复该路径。入站策略和可恢复的端口、密钥均保留。

出口一侧按内部监听生成独立的直连出站和 Linux socket mark（`0xb9000000 + 监听端口`）。同一连接在 nftables 中同时累计服务器总量和该链路的转发量。手动测试仅从主控访问外部代理，不经过托管出口监听。

[sing-box 1.14.4 拨号字段](https://github.com/SagerNet/sing-box/blob/v1.14.4/docs/configuration/shared/dial.md) · [SOCKS 出站](https://github.com/SagerNet/sing-box/blob/v1.14.4/docs/configuration/outbound/socks.md) · [HTTP 出站](https://github.com/SagerNet/sing-box/blob/v1.14.4/docs/configuration/outbound/http.md)
