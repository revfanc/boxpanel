#!/usr/bin/env bash
# boxpanel installer; business operations belong to the boxpanel CLI.
# Requires Bash 3.2+ (also testable on macOS). No eval or unverified executable.
REPO="${BOXPANEL_REPO:-revfanc/boxpanel}"
BINARY=/usr/local/bin/boxpanel
DATA_DIR=/etc/boxpanel
CORE_BINARY=/usr/local/share/boxpanel/sing-box
UNIT_DIR=/etc/systemd/system
LOCK_DIR=/run/boxpanel-installer.lock
LOCK_FILE=/run/boxpanel-installer.flock
FLOCK_BIN=flock
OS_RELEASE=/etc/os-release
SYSTEMD_DIR=/run/systemd/system
COMMAND=install
TAG=
PORT=
RESTORE_FILE=
JOIN_MASTER=
MIGRATE_FROM=
JOIN_TOKEN=
MASTER_PIN=
JOIN_PUBLIC_IP=
PASSPHRASE_FILE=
NON_INTERACTIVE=false
DRY_RUN=false
YES=false
PURGE=false
HARDEN=false
HARDEN_SSH=false
TEMP_DIR=
STAGED_BINARY=
LOCKED=false
MIGRATION_INSTALLING=false
MIGRATE_PID=

say() { printf '%s\n' "$*"; }
die() { say "错误：$*" >&2; exit 1; }
progress() { say "[$1/8] $2"; }

usage() {
    cat <<'EOF'
用法：bash install.sh [install|update|uninstall] [选项]
  --version <vX.Y.Z[-rc.N]>  指定 Release tag；省略使用最新稳定版
  --port <1-65535>           仅用于首次初始化；省略由 CLI 随机选择
  --restore <文件>           仅全新安装：直接恢复，不生成新账号或密钥
  --passphrase-file <文件>   恢复口令文件（口令不出现在参数中）
  --join <主控 HTTPS URL>    将空实例作为节点安装，自动采用非交互模式
  --migrate-from <旧主控 URL> 在全新 VPS 接收主控迁移，自动采用非交互模式
  --token <令牌>             主控生成的一次性加入或迁移令牌
  --master-pin <指纹>        主控固定回退密钥的 SPKI SHA-256 指纹
  --public-ip <公网 IP>      用于 --join 或 --migrate-from，指定公网 IPv4 或 IPv6
  --non-interactive         不读取输入；安装时默认尝试开启 BBR
  --harden                  可选主机加固：自动安全更新、NTP、日志持久化、内核参数、fail2ban
  --harden-ssh              在 --harden 基础上关闭 SSH 密码登录；需要已配置公钥，会先确认
  --yes                     确认卸载（非交互卸载必需）
  --purge                   卸载时删除 /etc/boxpanel（默认保留）
  --dry-run                 只检查平台并打印计划，不下载、不修改系统
  --help                    显示帮助
环境变量：BOXPANEL_REPO（默认 revfanc/boxpanel）、BOXPANEL_PUBLIC_IP。
EOF
}

valid_tag() { [[ $1 =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9]+(\.[A-Za-z0-9]+)*)?$ ]]; }

parse_args() {
    local command_seen=false
    while (($#)); do
        case "$1" in
            install|update|uninstall)
                [[ $command_seen == false ]] || die '只能指定一个子命令；运行 --help 查看用法。'
                COMMAND=$1; command_seen=true; shift ;;
            --non-interactive) NON_INTERACTIVE=true; shift ;;
            --harden) HARDEN=true; shift ;;
            --harden-ssh) HARDEN=true; HARDEN_SSH=true; shift ;;
            --yes) YES=true; shift ;;
            --purge) PURGE=true; shift ;;
            --dry-run) DRY_RUN=true; shift ;;
            --version|--port|--restore|--passphrase-file|--join|--migrate-from|--token|--master-pin|--public-ip)
                [[ $# -ge 2 && -n $2 ]] || die '选项缺少值；运行 --help 查看用法。'
                case "$1" in
                  --version) TAG=$2 ;; --port) PORT=$2 ;;
                  --restore) RESTORE_FILE=$2 ;; --passphrase-file) PASSPHRASE_FILE=$2 ;;
                  --join) JOIN_MASTER=$2 ;; --token) JOIN_TOKEN=$2 ;; --master-pin) MASTER_PIN=$2 ;;
                  --migrate-from) MIGRATE_FROM=$2 ;;
                  --public-ip) JOIN_PUBLIC_IP=$2 ;;
                esac
                shift 2 ;;
            --help|-h) usage; exit 0 ;;
            *) die '未知参数；运行 --help 查看用法。' ;;
        esac
    done
    [[ $REPO =~ ^[A-Za-z0-9_-]+/[A-Za-z0-9_.-]+$ ]] || die '仓库名无效；请将 BOXPANEL_REPO 设为 owner/repo。'
    [[ -z $TAG ]] || valid_tag "$TAG" || die '版本必须是 vX.Y.Z 或 vX.Y.Z-rc.N 格式；请检查 Release tag。'
    if [[ -n $PORT ]]; then
        [[ $PORT =~ ^[0-9]{1,5}$ ]] || die '端口无效；请选择 1–65535。'
        PORT=$((10#$PORT))
        ((PORT >= 1 && PORT <= 65535)) || die '端口无效；请选择 1–65535。'
        [[ $COMMAND == install ]] || die '--port 仅用于 install；请通过面板设置修改端口。'
    fi
    [[ $COMMAND != uninstall || -z $TAG ]] || die '卸载不接受 --version；请移除此选项。'
    [[ $COMMAND == uninstall || ( $YES == false && $PURGE == false ) ]] || die '--yes/--purge 仅用于 uninstall；请检查参数。'
    [[ $COMMAND == install || ( $HARDEN == false && $HARDEN_SSH == false ) ]] || die '--harden/--harden-ssh 仅用于 install；已有实例请运行 boxpanel system harden。'
    if [[ -n $MIGRATE_FROM ]]; then
        [[ $COMMAND == install && -z $JOIN_MASTER && -z $RESTORE_FILE && -z $PORT ]] || die '--migrate-from 仅用于 install，不能与 --join、--restore、--port 同用。'
        [[ $MASTER_PIN =~ ^[A-Za-z0-9_-]{43}$ ]] || die '迁移需要有效的 --master-pin；请从旧主控复制完整迁移命令。'
    fi
    if [[ -n $RESTORE_FILE ]]; then
        [[ $COMMAND == install && -z $PORT ]] || die '--restore 仅用于全新 install，且不能与 --port 同用。'
        [[ -r $RESTORE_FILE && -f $RESTORE_FILE ]] || die '请提供可读的备份文件。'
    fi
    [[ -z $PASSPHRASE_FILE || ( -n $RESTORE_FILE && -f $PASSPHRASE_FILE && -r $PASSPHRASE_FILE ) ]] || die '--passphrase-file 需要 --restore 及可读的口令文件。'
    if [[ -n $JOIN_MASTER || -n $MIGRATE_FROM ]]; then
        [[ $COMMAND == install && -z $PORT && -z $RESTORE_FILE ]] || die '--join 仅用于 install，且不能与 --port 或 --restore 同用。'
        local master_pattern='^https://([A-Za-z0-9.-]+|\[[A-Fa-f0-9:.]+\])(:[0-9]{1,5})?(/[a-z0-9]+)?/?$'
        [[ ${JOIN_MASTER:-$MIGRATE_FROM} =~ $master_pattern ]] || die '请复制包含面板路径的主控 HTTPS 地址。'
        local master_port=${BASH_REMATCH[2]:-}
        if [[ -n $master_port ]]; then
            master_port=$((10#${master_port#:}))
            ((master_port >= 1 && master_port <= 65535)) || die '主控端口无效；请从主控复制完整命令。'
        fi
        [[ $JOIN_TOKEN =~ ^[A-Za-z0-9_-]{43}$ ]] || die '缺少有效 --token；请从主控复制新命令。'
        [[ -z $MASTER_PIN || $MASTER_PIN =~ ^[A-Za-z0-9_-]{43}$ ]] || die '--master-pin 格式错误；请从主控复制加入命令。'
        [[ -z $JOIN_PUBLIC_IP || $JOIN_PUBLIC_IP =~ ^([0-9.]+|[A-Fa-f0-9.]*:[A-Fa-f0-9:.]*)$ ]] || die '--public-ip 格式错误；请填写裸 IPv4 或 IPv6 地址。'
        NON_INTERACTIVE=true
    elif [[ -n $JOIN_TOKEN || -n $MASTER_PIN || -n $JOIN_PUBLIC_IP ]]; then
        die '--token、--master-pin 和 --public-ip 需要 --join 或 --migrate-from；请从主控复制完整命令。'
    fi
    # Piped input is never treated as a confirmation.
    if [[ ! -t 0 ]]; then NON_INTERACTIVE=true; fi
}

detect_platform() {
    [[ $(uname -s) == Linux ]] || die '仅支持 Linux/systemd；请在 Linux VPS 上运行。'
    case "$(uname -m)" in
        x86_64|amd64) ARCH=amd64 ;;
        aarch64|arm64) ARCH=arm64 ;;
        *) die '仅支持 amd64/arm64；请更换受支持的 VPS 架构。' ;;
    esac
    [[ -r $OS_RELEASE ]] || die '缺少 /etc/os-release；请使用受支持的 Linux 发行版。'
    local ID='' VERSION_ID='' NAME='' major minor
    # This is a root-owned OS file, never downloaded content.
    # shellcheck disable=SC1090
    . "$OS_RELEASE"
    [[ $VERSION_ID =~ ^[0-9]+(\.[0-9]+)*$ ]] || die '无法识别系统版本；请使用 Debian 11+、Ubuntu 20.04+ 或受支持的 RHEL 系发行版。'
    major=${VERSION_ID%%.*}
    minor=${VERSION_ID#*.}; minor=${minor%%.*}
    case "$ID" in
        debian) ((major >= 11)) || die '请先升级到 Debian 11 或更新版本。'; PACKAGE_MANAGER=apt ;;
        ubuntu)
            ((major > 20 || (major == 20 && 10#$minor >= 4))) || die '请先升级到 Ubuntu 20.04 或更新版本。'
            PACKAGE_MANAGER=apt ;;
        centos)
            if [[ $NAME != *Stream* ]] || ((major < 9)); then die '仅支持 CentOS Stream 9+；请更换系统。'; fi
            PACKAGE_MANAGER=dnf ;;
        rocky|almalinux) ((major >= 8)) || die '请先升级到 Rocky/AlmaLinux 8 或更新版本。'; PACKAGE_MANAGER=dnf ;;
        *) die '发行版不支持（Alpine 尚未支持）；请使用 Debian、Ubuntu、CentOS Stream、Rocky 或 AlmaLinux。' ;;
    esac
}

preflight() {
    [[ $(id -u) == 0 ]] || die '需要 root；请使用 sudo bash install.sh。'
    if [[ ! -d $SYSTEMD_DIR ]] || ! command -v systemctl >/dev/null; then die '需要运行中的 systemd；请使用以 systemd 启动的 VPS/容器。'; fi
    systemctl show --property=Version --value >/dev/null || die '无法连接 systemd；请检查系统服务管理器后重试。'
}

configure_cli() {
    # Keep all CLI invocations and generated units on the same production paths.
    export BOXPANEL_DATA_DIR="$DATA_DIR" BOXPANEL_DB_PATH="$DATA_DIR/boxpanel.db"
    export BOXPANEL_CERT_FILE="$DATA_DIR/certs/panel.crt" BOXPANEL_KEY_FILE="$DATA_DIR/certs/panel.key"
    export BOXPANEL_SINGBOX_PATH="$CORE_BINARY" BOXPANEL_SINGBOX_CONFIG="$DATA_DIR/sing-box.json"
    export BOXPANEL_UNIT_DIR="$UNIT_DIR" BOXPANEL_BINARY="$BINARY"
    unset BOXPANEL_LISTEN_HOST
}

# flock(1) ships with util-linux on every supported distribution. The kernel
# drops the lock when the last holder exits, so an installer killed by SIGKILL
# leaves nothing behind; boxpanel migrate inherits the descriptor and keeps the
# lock while it is still running. mkdir remains only as a fallback.
acquire_install_lock() {
    if command -v "$FLOCK_BIN" >/dev/null; then
        exec 9>>"$LOCK_FILE"
        "$FLOCK_BIN" -n 9 || die '另一个安装或迁移进程正在运行；请等待其结束后重试。'
        return
    fi
    mkdir -- "$LOCK_DIR" 2>/dev/null || die "另一个安装进程可能正在运行；确认没有运行后删除 $LOCK_DIR 再重试。"
    LOCKED=true
}

cleanup() {
    local status=$?
    trap - EXIT
    [[ -z $STAGED_BINARY ]] || rm -f -- "$STAGED_BINARY"
    [[ -z $TEMP_DIR ]] || rm -rf -- "$TEMP_DIR"
    if [[ $LOCKED == true ]]; then rmdir -- "$LOCK_DIR"; fi
    if [[ -n $MIGRATE_PID ]] && kill -0 "$MIGRATE_PID" 2>/dev/null; then
        # SIGTERM makes boxpanel migrate withdraw its claim and roll back first.
        kill -TERM "$MIGRATE_PID" 2>/dev/null || true
        wait "$MIGRATE_PID" 2>/dev/null || true
    fi
    if ((status != 0)); then
        if [[ -n $MIGRATE_FROM ]]; then
            if [[ $MIGRATION_INSTALLING == true ]]; then cleanup_migration; fi
            say '主控迁移未完成。请在旧主控查看冻结状态，解冻后生成新的迁移命令。' >&2
        elif [[ -n $JOIN_MASTER ]]; then
            say '节点安装未完成。请按上方提示检查主控服务器记录及本机服务状态，令牌已失效时请生成新命令。' >&2
        else
            say '操作未完成。请按上方提示修复后重试相同命令；安装可续接，忘记初始密码可运行 boxpanel reset-admin。' >&2
        fi
    fi
    exit "$status"
}

cleanup_migration() {
    if [[ -f $DATA_DIR/.migration-handoff ]]; then
        say '新机已进入交接确认阶段，已保留新机服务。请在两台主控核对迁移状态。' >&2
        return
    fi
    local unit
    for unit in boxpanel.service boxpanel-singbox.service; do
        if [[ -f $UNIT_DIR/$unit ]] && ! systemctl disable --now "$unit"; then
            say '迁移服务未能停止，已保留新机文件；请检查 systemd 后清理。' >&2
            return
        fi
    done
    if [[ -f $DATA_DIR/boxpanel.db ]] && ! "$BINARY" system firewall-cleanup; then
        say '迁移防火墙规则未能清理，已保留新机文件；请检查防火墙权限后重试清理。' >&2
        return
    fi
    rm -f -- "$UNIT_DIR/boxpanel.service.d/50-boxpanel-ufw.conf"
    rmdir "$UNIT_DIR/boxpanel.service.d" 2>/dev/null || true
    rm -f -- "$UNIT_DIR/boxpanel.service" "$UNIT_DIR/boxpanel-singbox.service" "$CORE_BINARY" "$BINARY"
    rm -rf -- "$DATA_DIR"
    systemctl daemon-reload || say '请运行 systemctl daemon-reload 刷新单元。' >&2
}

# Retry only lock contention, including apt's lists/archive locks which are not
# covered by DPkg::Lock::Timeout. Never remove locks or stop the owning process.
package_command() {
    local output status waited=0 started=$SECONDS elapsed delay
    while :; do
        if output=$(LC_ALL=C DEBIAN_FRONTEND=noninteractive "$@" 2>&1); then
            [[ -z $output ]] || say "$output"
            return
        else
            status=$?
        fi
        case "$output" in
            *'Permission denied'*|*'Read-only file system'*)
                say "$output" >&2
                die '系统包目录权限不足；请检查 root 权限和文件系统状态后重试。' ;;
            *'Could not get lock'*'Resource temporarily unavailable'*|*'Could not get lock'*'is held by process'*|*'Unable to acquire the dpkg frontend lock'*|*'Failed to obtain the transaction lock'*|*'Another app is currently holding the'*lock*|*'another copy is running'*|*' already locked by '[0-9]*|*'clean command already locked'*) ;;
            *) say "$output" >&2; die "系统依赖安装失败（退出码 ${status}）；请检查软件源、网络和包管理器状态后重试。" ;;
        esac
        elapsed=$((SECONDS - started))
        ((elapsed >= waited)) || elapsed=$waited
        if ((elapsed >= 300)); then
            say "$output" >&2
            die '等待软件管理器锁已超过 5 分钟；请等待系统自动更新完成，检查 apt-daily/dnf 服务状态后重新运行安装命令。'
        fi
        say '系统正在自动更新软件，请稍候（最多等待 5 分钟）。'
        delay=$((300 - elapsed))
        ((delay <= 5)) || delay=5
        sleep "$delay"
        waited=$((elapsed + delay))
    done
}

install_dependencies() {
    local packages=(curl tar ca-certificates)
    if ! command -v nft >/dev/null; then
        packages+=(nftables)
    fi
    if [[ $PACKAGE_MANAGER == apt ]]; then
        package_command apt-get -o DPkg::Lock::Timeout=0 update
        package_command apt-get -o DPkg::Lock::Timeout=0 install -y --no-install-recommends "${packages[@]}" iproute2 kmod coreutils
    else
        package_command dnf --setopt=exit_on_lock=True install -y "${packages[@]}" iproute kmod coreutils
    fi
}

download() {
    curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
        --connect-timeout 15 --max-time 180 --retry 2 --retry-max-time 240 \
        --max-filesize "$3" --output "$2" "$1"
}

resolve_tag() {
    if [[ -z $TAG ]]; then
        local effective
        effective=$(curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
            --connect-timeout 15 --max-time 60 --output /dev/null --write-out '%{url_effective}' \
            "https://github.com/$REPO/releases/latest")
        [[ $effective == "https://github.com/$REPO/releases/tag/"* ]] || die '无法解析最新 Release；请用 --version 指定已发布 tag。'
        TAG=${effective##*/}
    fi
    valid_tag "$TAG" || die 'Release tag 格式无效；请用 --version 指定有效版本。'
}

sha256() {
    if command -v sha256sum >/dev/null; then sha256sum "$1"; else shasum -a 256 "$1"; fi
}

verify_archive() {
    local archive=$1 name=$2 checksums=$3 expected actual listing details
    expected=$(awk -v name="$name" '
        { file=$2; sub(/^\*/, "", file) }
        file == name { if (NF != 2) exit 1; count++; hash=$1 }
        END { if (count != 1) exit 1; print hash }
    ' "$checksums") || die 'checksums.txt 缺少唯一的压缩包条目；请检查 Release 后重试。'
    [[ $expected =~ ^[a-fA-F0-9]{64}$ ]] || die 'SHA-256 摘要格式无效；请重新发布正确的 checksums.txt。'
    actual=$(sha256 "$archive"); actual=${actual%% *}
    [[ $(printf '%s' "$expected" | tr 'A-F' 'a-f') == "$actual" ]] || die 'SHA-256 不匹配；已停止安装，请重新下载官方 Release。'
    # The release contract is exactly one regular file at archive root.
    listing=$(tar -tzf "$archive") || die '压缩包损坏；请重新下载。'
    [[ $listing == boxpanel ]] || die '压缩包必须只包含 boxpanel；请检查发布产物。'
    details=$(LC_ALL=C tar -tvzf "$archive") || die '无法检查压缩包；请重新下载。'
    [[ $details == -* && $details != *$'\n'* ]] || die '压缩包包含链接或特殊文件；请检查发布产物。'
}

stage_release() {
    resolve_tag
    local name="boxpanel-linux-$ARCH.tar.gz" base="https://github.com/$REPO/releases/download/$TAG" got
    TEMP_DIR=$(mktemp -d)
    download "$base/checksums.txt" "$TEMP_DIR/checksums.txt" 1048576
    download "$base/$name" "$TEMP_DIR/$name" 134217728
    verify_archive "$TEMP_DIR/$name" "$name" "$TEMP_DIR/checksums.txt"
    mkdir -p -- "${BINARY%/*}"
    STAGED_BINARY=$(mktemp "${BINARY%/*}/.boxpanel-new.XXXXXX")
    tar -xOzf "$TEMP_DIR/$name" boxpanel >"$STAGED_BINARY"
    [[ -s $STAGED_BINARY ]] || die '压缩包中的二进制为空；请检查 Release。'
    chmod 0755 "$STAGED_BINARY"
    got=$("$STAGED_BINARY" version)
    [[ $got == "boxpanel $TAG" ]] || die '二进制版本与 tag 不一致；请检查 Release 构建参数。'
}

replace_binary() {
    mv -f -- "$STAGED_BINARY" "$BINARY"
    STAGED_BINARY=
}

wait_panel() {
    local attempt
    # serve performs core startup/apply before binding HTTPS; allow that work.
    for ((attempt=0; attempt<30; attempt++)); do
        if systemctl is-active --quiet boxpanel.service && "$BINARY" system ready >/dev/null 2>&1; then
            sleep 1
            if systemctl is-active --quiet boxpanel.service && "$BINARY" system ready >/dev/null 2>&1; then return 0; fi
        fi
        sleep 1
    done
    return 1
}

confirm() {
    local reply
    printf '%s [y/N] ' "$1"
    read -r reply || return 1
    [[ $reply == y || $reply == Y || $reply == yes ]]
}

# Optional, opt-in hardening. It never runs by default and never blocks a
# working installation: every failure keeps the panel usable and points at the
# read-only host check in the panel for the remaining steps.
apply_hardening() {
    [[ $HARDEN == true ]] || return 0
    say '可选主机加固：自动安全更新、时间同步、日志持久化、内核参数、fail2ban'
    local args=(system harden)
    if [[ $HARDEN_SSH == true ]]; then
        if [[ $NON_INTERACTIVE == true ]] || confirm '将关闭 SSH 密码登录，仅保留公钥登录。确认继续？'; then
            args+=(--ssh)
        else
            say '已跳过 SSH 加固，继续基础加固。'
        fi
    fi
    if ! "$BINARY" "${args[@]}"; then
        say '主机加固未全部完成，面板仍可正常使用；请根据逐项提示修复后重试。'
    fi
}

install_panel() {
    local marker="$DATA_DIR/.installing"
    if [[ -n $RESTORE_FILE && -e $DATA_DIR/boxpanel.db ]]; then
        die '--restore 仅用于无数据库的全新安装；已有实例请使用 boxpanel restore。'
    fi
    if [[ -x $BINARY && -f $CORE_BINARY && -f $UNIT_DIR/boxpanel.service && -f $UNIT_DIR/boxpanel-singbox.service && ! -e $marker ]] && "$BINARY" info >/dev/null 2>&1; then
        say 'boxpanel 已安装；升级请运行 install.sh update。'
        "$BINARY" info
        say '地址不对或无法打开面板时，可运行 boxpanel set-host <IP或域名> 修正节点地址；请将占位内容替换为实际地址。'
        return
    fi
    progress 3 '安装系统依赖'
    install_dependencies
    progress 4 '下载并校验 boxpanel'
    stage_release
    mkdir -p -- "$DATA_DIR"
    chmod 0700 "$DATA_DIR"
    touch "$marker"
    replace_binary
    progress 5 '初始化或续接已有数据库（凭证只显示一次，请保存）'
    if [[ -n $RESTORE_FILE ]]; then
        local restore_args=(restore "$RESTORE_FILE" --install)
        [[ -z $PASSPHRASE_FILE ]] || restore_args+=(--passphrase-file "$PASSPHRASE_FILE")
        "$BINARY" "${restore_args[@]}"
    elif ! "$BINARY" info >/dev/null 2>&1; then
        if [[ -n $PORT ]]; then "$BINARY" init --port "$PORT"; else "$BINARY" init; fi
    else
        say '已初始化，沿用原账号、证书和设置；忘记密码请运行 boxpanel reset-admin。'
    fi
    progress 6 '通过 CLI 安装并校验锁定的 sing-box'
    if [[ -z $RESTORE_FILE ]]; then "$BINARY" singbox install --preserve-version; fi
    progress 7 '校验生效、放行面板端口并启用服务'
    if [[ -z $RESTORE_FILE ]]; then "$BINARY" apply; fi
    "$BINARY" system firewall-open
    systemctl enable boxpanel-singbox.service boxpanel.service
    if [[ -z $RESTORE_FILE ]]; then systemctl restart boxpanel.service; fi
    wait_panel || die '面板服务未存活；请运行 journalctl -u boxpanel 检查后重试 install。'
    progress 8 '完成安装及可选 BBR 设置'
    if [[ $NON_INTERACTIVE == true ]] || confirm '是否开启 BBR？'; then
        if ! "$BINARY" system bbr; then say 'BBR 未开启，面板仍可使用；请在面板自检中查看内核支持并重试。'; fi
    fi
    apply_hardening
    rm -f -- "$marker"
    say 'boxpanel 安装完成。'
    "$BINARY" info
    say '证书类型见上方 info 输出。服务会自动尝试申请可信证书；若仍为自签，请到面板设置查看签发结果及修复建议。请在云安全组放行面板 TCP 端口及 ACME 验证所需的 TCP 80。'
    say '地址不对或无法打开面板时，可运行 boxpanel set-host <IP或域名> 修正节点地址；请将占位内容替换为实际地址。'
}

install_agent() {
    if [[ -x $BINARY ]] && "$BINARY" info >/dev/null 2>&1; then
        die '实例已初始化。请在空节点安装；若已成功加入，可运行 systemctl enable --now boxpanel.service boxpanel-singbox.service。'
    fi
    progress 3 '安装节点依赖'
    install_dependencies
    progress 4 '下载并校验 boxpanel'
    stage_release
    mkdir -p -- "$DATA_DIR"
    chmod 0700 "$DATA_DIR"
    progress 5 '安装并校验锁定的 sing-box'
    # Prepare against the checked binary before overwriting any existing CLI.
    "$STAGED_BINARY" singbox install --for-join --preserve-version
    replace_binary
    progress 6 '向主控注册节点'
    local join_args=(join --master "$JOIN_MASTER" --token "$JOIN_TOKEN")
    [[ -z $MASTER_PIN ]] || join_args+=(--master-pin "$MASTER_PIN")
    [[ -z $JOIN_PUBLIC_IP ]] || join_args+=(--public-ip "$JOIN_PUBLIC_IP")
    "$BINARY" "${join_args[@]}"
    progress 7 '启用并启动节点服务'
    systemctl enable boxpanel-singbox.service boxpanel.service
    systemctl restart boxpanel.service
    wait_panel || die '节点服务未就绪；请运行 journalctl -u boxpanel 排查，再运行 systemctl restart boxpanel.service。'
    progress 8 '完成节点安装'
    apply_hardening
    "$BINARY" info
}

install_migration() {
    local path
    for path in "$BINARY" "$CORE_BINARY" "$UNIT_DIR/boxpanel.service" "$UNIT_DIR/boxpanel-singbox.service"; do
        [[ ! -e $path && ! -L $path ]] || die '新机已有 boxpanel 安装文件；请使用全新 VPS。若是上次中断的迁移残留，先运行 bash install.sh uninstall --yes --purge 再重新执行迁移命令。'
    done
    [[ ! -L $DATA_DIR && ( ! -e $DATA_DIR || ( -d $DATA_DIR && -z $(ls -A -- "$DATA_DIR") ) ) ]] || die '新机数据目录需要为空；请使用全新 VPS。若是上次中断的迁移残留，先运行 bash install.sh uninstall --yes --purge 再重新执行迁移命令。'
    progress 3 '安装主控依赖'
    install_dependencies
    progress 4 '下载并校验旧主控同版本的 boxpanel'
    stage_release
    MIGRATION_INSTALLING=true
    replace_binary
    # boxpanel migrate prints steps 5-7 as it reaches them. It runs as a tracked
    # child so cleanup can stop it (and withdraw the claim) before removing files.
    local migrate_args=(migrate --from "$MIGRATE_FROM" --master-pin "$MASTER_PIN" --token-stdin)
    [[ -z $JOIN_PUBLIC_IP ]] || migrate_args+=(--public-ip "$JOIN_PUBLIC_IP")
    printf '%s\n' "$JOIN_TOKEN" | "$BINARY" "${migrate_args[@]}" &
    MIGRATE_PID=$!
    wait "$MIGRATE_PID"
    MIGRATE_PID=
    MIGRATION_INSTALLING=false
    progress 8 '迁移命令执行结束，请查看上方结果'
}

# Keep custom ExecStart arguments on upgrades. Older generated sandboxes
# omitted the UFW directory; only extend those units, before restarting.
prepare_panel_sandbox() {
    local unit="$UNIT_DIR/boxpanel.service" dir="$UNIT_DIR/boxpanel.service.d"
    if grep -qx 'ProtectSystem=full' "$unit" && ! grep -q '/etc/ufw' "$unit"; then
        mkdir -p -- "$dir"
        local staged
        staged=$(mktemp "$dir/.boxpanel-ufw-XXXXXX")
        printf '[Service]\nReadWritePaths=-/etc/ufw\n' >"$staged"
        if cmp -s "$staged" "$dir/50-boxpanel-ufw.conf"; then
            rm -f -- "$staged"
            return
        fi
        chmod 0644 "$staged"
        mv -f -- "$staged" "$dir/50-boxpanel-ufw.conf"
        systemctl daemon-reload
        sandbox_changed=true
    fi
}
update_panel() {
    [[ -x $BINARY && -f $UNIT_DIR/boxpanel.service && ! -e $DATA_DIR/.installing ]] || die '安装尚未完成；请先运行 install。'
    local info
    info=$("$BINARY" info)
    progress 3 '检查下载工具与内核计数依赖'
    if [[ ${info%%$'\n'*} != '节点模式（agent）' ]] && ! command -v nft >/dev/null; then install_dependencies; fi
    for tool in curl tar; do command -v "$tool" >/dev/null || die "缺少 $tool；请通过系统包管理器安装后重试。"; done
    progress 4 '下载并校验新版本'
    stage_release
    if [[ ${info%%$'\n'*} != '节点模式（agent）' ]]; then
        (umask 077; : >>"${DATA_DIR}.migration.lock")
    fi
    local sandbox_changed=false
    prepare_panel_sandbox
    if cmp -s "$STAGED_BINARY" "$BINARY"; then
        if [[ $sandbox_changed == true ]]; then
            if ! systemctl restart boxpanel.service || ! wait_panel; then die '请检查面板服务状态后重新运行 update。'; fi
        fi
        say '已是相同二进制，无需更新。'
        return
    fi
    progress 5 '暂存原二进制'
    cp -p -- "$BINARY" "$TEMP_DIR/boxpanel.previous"
    progress 6 '原子替换面板二进制'
    replace_binary
    progress 7 '重启面板并检查存活'
    if ! systemctl restart boxpanel.service || ! wait_panel; then
        STAGED_BINARY=$(mktemp "${BINARY%/*}/.boxpanel-restore.XXXXXX")
        cp -p -- "$TEMP_DIR/boxpanel.previous" "$STAGED_BINARY"
        replace_binary
        if systemctl restart boxpanel.service && wait_panel; then
            die '新版启动失败，已恢复原二进制；请检查 journalctl -u boxpanel 后重试。'
        fi
        die '新版启动失败且旧版未恢复运行；已恢复原二进制，请检查数据库兼容性和 journalctl -u boxpanel。'
    fi
    progress 8 '更新完成'
    "$BINARY" info
}

uninstall_panel() {
    if [[ $YES != true ]]; then
        [[ $NON_INTERACTIVE != true ]] || die '非交互卸载需显式 --yes；默认保留数据，删除数据另加 --purge。'
        confirm '卸载会停止面板及所有代理连接，确认卸载？' || { say '已取消。'; return; }
    fi
    if [[ $NON_INTERACTIVE != true && $PURGE == false ]]; then
        if confirm '默认保留 /etc/boxpanel；是否改为永久删除这些数据？'; then PURGE=true; fi
    fi
    if [[ ! -e $BINARY && ! -e $UNIT_DIR/boxpanel.service && ! -e $UNIT_DIR/boxpanel-singbox.service && ! -e $CORE_BINARY ]]; then
        say 'boxpanel 已卸载。'
        if [[ $PURGE == true ]]; then rm -rf -- "$DATA_DIR"; else say "数据目录保留在 ${DATA_DIR}。"; fi
        return
    fi
    [[ -x $BINARY ]] || die '缺少可用 CLI，无法安全清理规则；请先运行 install 恢复二进制后重试卸载。'
    progress 3 '停止并禁用受管服务'
    local unit state
    for unit in boxpanel.service boxpanel-singbox.service; do
        state=$(systemctl show --property=LoadState --value "$unit")
        if [[ $state != not-found ]]; then
            systemctl stop "$unit"
            systemctl disable "$unit"
        fi
    done
    progress 4 '通过 CLI 清理端口和 UDP 跳跃规则'
    if [[ -e $DATA_DIR/boxpanel.db ]]; then "$BINARY" system firewall-cleanup; fi
    progress 5 '删除受管单元'
    rm -f -- "$UNIT_DIR/boxpanel.service" "$UNIT_DIR/boxpanel-singbox.service"
    systemctl daemon-reload
    progress 6 '删除受管二进制'
    rm -f -- "$CORE_BINARY" "$BINARY"
    progress 7 '处理数据目录'
    if [[ $PURGE == true ]]; then
        rm -rf -- "$DATA_DIR"
    else
        rm -f -- "$DATA_DIR/.installing"
        say "数据保留在 ${DATA_DIR}；重新安装将复用原设置和凭证。"
    fi
    progress 8 '卸载完成；系统依赖、BBR 与可选主机加固设置保留'
}

main() {
    set -euo pipefail
    umask 077
    parse_args "$@"
    progress 1 '检测 Linux 发行版和架构'
    detect_platform
    if [[ $DRY_RUN == true ]]; then
        say "DRY-RUN: $COMMAND repo=$REPO version=${TAG:-latest} arch=$ARCH port=${PORT:-random}"
        if [[ -n $JOIN_MASTER ]]; then
            say 'join: dependencies → download + SHA-256 → singbox install → join → enable/restart → node readiness → info (non-interactive)'
            return
        fi
        if [[ -n $MIGRATE_FROM ]]; then
            say 'migration: dependencies → download + SHA-256 → claim → verify snapshot → restore → HTTPS readiness (non-interactive)'
            return
        fi
        if [[ -n $RESTORE_FILE ]]; then say 'restore: install verified binary → restore --install → original credentials/certificates → validate/apply → start panel'; fi
        say 'install: dependencies → download + SHA-256 → init → singbox install → apply → firewall-open → enable/restart → bbr → info'
        if [[ $HARDEN == true ]]; then say 'harden: apt/dnf security updates → NTP → journald persistent → sysctl drop-in → fail2ban'; fi
        if [[ $HARDEN_SSH == true ]]; then say 'harden --ssh: require key login → sshd drop-in → sshd -t → reload (rollback on failure)'; fi
        say 'update: download + SHA-256 → atomic replace → restart → health check (restore binary on failure)'
        say "uninstall: confirmation → stop/disable → firewall-cleanup → remove units/binaries → purge=$PURGE"
        return
    fi
    progress 2 '检查 root/systemd 并锁定安装操作'
    preflight
    acquire_install_lock
    trap cleanup EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    trap 'exit 129' HUP
    configure_cli
    case "$COMMAND" in
        install)
            if [[ -n $JOIN_MASTER ]]; then install_agent
            elif [[ -n $MIGRATE_FROM ]]; then install_migration
            else install_panel; fi ;;
        update) update_panel ;;
        uninstall) uninstall_panel ;;
    esac
}

# Also run when piped (curl ... | bash), where BASH_SOURCE[0] is empty.
if [[ ${BASH_SOURCE[0]:-$0} == "$0" ]]; then main "$@"; fi
