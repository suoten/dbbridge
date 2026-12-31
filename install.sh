#!/usr/bin/env bash
# ============================================================================
#  DBBridge 一键安装部署脚本
#  数据库迁移与SQL转换工具
#  GitHub: https://github.com/suoten/dbbridge
# ============================================================================
set -euo pipefail

# ============================ 颜色定义 ============================
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
CYAN='\033[0;36m'
BOLD='\033[1m'
NC='\033[0m' # No Color

# ============================ 全局变量 ============================
APP_NAME="DBBridge"
APP_USER="dbbridge"
APP_DIR="/opt/dbbridge"
DATA_DIR="/var/lib/dbbridge"
APP_BIN="${APP_DIR}/dbbridge"
PID_FILE="/var/run/dbbridge.pid"
LOG_DIR="/var/log/dbbridge"
LOG_FILE="${LOG_DIR}/dbbridge.log"
WORK_DIR="/opt/dbbridge"
DEFAULT_PORT=8989
WEB_PORT="${DBBRIDGE_PORT:-$DEFAULT_PORT}"
if ! [[ "$WEB_PORT" =~ ^[0-9]{1,5}$ ]] || (( WEB_PORT < 1 || WEB_PORT > 65535 )); then
    echo "DBBRIDGE_PORT 必须是 1-65535 之间的整数" >&2
    exit 1
fi
REPO_URL="${REPO_URL:-}"
BRANCH="${BRANCH:-master}"

# 下载地址（GitHub Release），可被环境变量覆盖
DOWNLOAD_URL="${DOWNLOAD_URL:-}"

# ============================ 工具函数 ============================
print_banner() {
    echo -e "${CYAN}"
    cat << 'EOF'
  ____  ____  ____  ___  _____ _____
 |  _ \|  _ \|  _ \|   \| ____|_   _|
 | | | | |_) | | | | |) |  _|   | |
 | |_| |  __/| |_| | _ <| |___  | |
 |____/|_|   |____/|_| \_\_____| |_|

    数据迁移，一键搞定
    让数据库之间的数据流通变得简单
EOF
    echo -e "${NC}"
}

info()    { echo -e "${GREEN}[信息]${NC} $*"; }
warn()    { echo -e "${YELLOW}[警告]${NC} $*"; }
error()   { echo -e "${RED}[错误]${NC} $*" >&2; }
fatal()   { echo -e "${RED}[致命]${NC} $*" >&2; exit 1; }
step()    { echo -e "\n${BLUE}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${NC}"; echo -e "${BOLD}  步骤 $1: $2${NC}"; echo -e "${BLUE}  ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${NC}\n"; }

check_root() {
    if [[ $EUID -ne 0 ]]; then
        error "此脚本需要 root 权限运行，请使用 sudo 或切换到 root 用户"
        error "  用法: sudo bash install.sh"
        exit 1
    fi
}

# 检测包管理器
detect_pkg_manager() {
    if command -v apt-get &>/dev/null; then
        echo "apt-get"
    elif command -v yum &>/dev/null; then
        echo "yum"
    elif command -v dnf &>/dev/null; then
        echo "dnf"
    elif command -v zypper &>/dev/null; then
        echo "zypper"
    elif command -v apk &>/dev/null; then
        echo "apk"
    else
        echo ""
    fi
}

# 安装系统依赖
install_dependencies() {
    local pm
    pm=$(detect_pkg_manager)
    if [[ -z "$pm" ]]; then
        fatal "无法识别包管理器，请手动安装 Go 1.21+ 和 Node.js 18+"
    fi
    info "检测到包管理器: $pm"

    local pkgs="curl wget git"
    info "安装基础依赖: $pkgs ..."
    case "$pm" in
        apt-get)
            export DEBIAN_FRONTEND=noninteractive
            apt-get update -qq
            apt-get install -y -qq $pkgs >/dev/null 2>&1 || true
            ;;
        yum|dnf)
            $pm install -y -q $pkgs >/dev/null 2>&1 || true
            ;;
        zypper)
            zypper --non-interactive --quiet refresh
            zypper --non-interactive --quiet install $pkgs 2>/dev/null || true
            ;;
        apk)
            apk add --no-cache $pkgs >/dev/null 2>&1 || true
            ;;
    esac
    info "基础依赖安装完成"
}

# 检查或安装 Go（项目 go.mod 要求 Go 1.25.0+）
ensure_go() {
    local installed=""
    if command -v go &>/dev/null; then
        installed=$(go version 2>/dev/null | sed -E 's/.* go([0-9]+\.[0-9]+).*/\1/')
        local major minor
        major="${installed%%.*}"
        minor="${installed#*.}"
        if [[ "$major" =~ ^[0-9]+$ && "$minor" =~ ^[0-9]+$ ]] && (( major > 1 || (major == 1 && minor >= 25) )); then
            info "已安装 Go，版本: $(go version)"
            return 0
        fi
        warn "当前 Go 版本过低（$installed），项目要求 Go 1.25.0+，正在升级..."
    else
        warn "未检测到 Go，正在安装 Go 1.25.0..."
    fi
    local go_ver="1.25.0"
    local arch
    arch=$(uname -m)
    case "$arch" in
        x86_64) arch="amd64" ;;
        aarch64) arch="arm64" ;;
        *) fatal "不支持的架构: $arch" ;;
    esac
    local url="https://go.dev/dl/go${go_ver}.linux-${arch}.tar.gz"
    info "下载 Go: $url"
    wget -q -O /tmp/go.tar.gz "$url"
    rm -rf /usr/local/go
    tar -C /usr/local -xzf /tmp/go.tar.gz
    rm -f /tmp/go.tar.gz
    export PATH=/usr/local/go/bin:$PATH
    grep -q '/usr/local/go/bin' /etc/profile || echo 'export PATH=/usr/local/go/bin:$PATH' >> /etc/profile
    info "Go 安装完成: $(go version)"
}

# 检查或安装 Node.js
ensure_node() {
    if command -v node &>/dev/null; then
        local ver
        ver=$(node --version 2>/dev/null)
        info "已安装 Node.js，版本: $ver"
        return 0
    fi
    warn "未检测到 Node.js，正在安装 Node.js 20.x..."
    local pm
    pm=$(detect_pkg_manager)
    case "$pm" in
        apt-get)
            curl -fsSL https://deb.nodesource.com/setup_20.x | bash - >/dev/null 2>&1
            apt-get install -y -qq nodejs >/dev/null 2>&1
            ;;
        yum|dnf)
            curl -fsSL https://rpm.nodesource.com/setup_20.x | bash - >/dev/null 2>&1
            $pm install -y -q nodejs >/dev/null 2>&1
            ;;
        *)
            warn "无法自动安装 Node.js，请手动安装后重试"
            fatal "参考: https://nodejs.org/en/download/package-manager/"
            ;;
    esac
    info "Node.js 安装完成: $(node --version)"
}


# 创建专用用户
create_user() {
    if id "$APP_USER" &>/dev/null; then
        info "用户 $APP_USER 已存在"
    else
        info "创建系统用户: $APP_USER"
        useradd --system --no-create-home --shell /usr/sbin/nologin "$APP_USER"
    fi
}

# 从源码编译构建
build_from_source() {
    local src_dir="/tmp/dbbridge-build"
    if [[ -n "$REPO_URL" ]]; then
        info "从 Git 仓库克隆源码: $REPO_URL (分支: $BRANCH)"
        rm -rf "$src_dir"
        git clone --depth 1 -b "$BRANCH" "$REPO_URL" "$src_dir" 2>/dev/null || \
            git clone --depth 1 "$REPO_URL" "$src_dir"
    elif [[ -f "$(pwd)/go.mod" ]]; then
        info "使用当前目录源码"
        src_dir="$(pwd)"
    else
        fatal "未找到源码。请设置 REPO_URL 环境变量或在项目根目录运行此脚本\n  示例: REPO_URL=https://github.com/suoten/dbbridge sudo bash install.sh"
    fi

    cd "$src_dir"
    info "安装前端依赖（严格使用 lockfile）..."
    cd "$src_dir/frontend"
    npm ci --legacy-peer-deps
    info "构建前端资源..."
    rm -rf dist
    npm run build
    [[ -s dist/index.html ]] || fatal "前端构建完成但 dist/index.html 不存在"
    cd "$src_dir"

    info "编译 Go 后端（headless 模式）..."
    export GOPROXY=https://goproxy.cn,direct
    # Web 服务无需 Wails/GTK 桌面运行时，使用纯 Go 构建。
    CGO_ENABLED=0 go build -ldflags "-s -w" -o "$src_dir/dbbridge" .

    [[ -s "$src_dir/dbbridge" ]] || fatal "Go 构建未生成有效二进制文件"

    local built_bin="$src_dir/dbbridge"

    info "构建成功: $built_bin"

    # 安装到目标目录
    mkdir -p "$APP_DIR"
    cp "$built_bin" "$APP_BIN"
    chmod +x "$APP_BIN"
    info "二进制已安装到 $APP_BIN"

    # 复制前端静态资源（如果存在）
    if [[ -d "$src_dir/frontend/dist" ]]; then
        mkdir -p "$APP_DIR/web"
        cp -r "$src_dir/frontend/dist/"* "$APP_DIR/web/"
        info "前端资源已部署到 $APP_DIR/web/"
    fi
}

# 下载预编译二进制
download_binary() {
    local arch
    arch=$(uname -m)
    case "$arch" in
        x86_64)  arch="amd64" ;;
        aarch64) arch="arm64" ;;
        *) fatal "不支持的架构: $arch" ;;
    esac

    if [[ -z "$DOWNLOAD_URL" ]]; then
        fatal "未设置下载地址。请设置 DOWNLOAD_URL 环境变量\n  示例: DOWNLOAD_URL=https://github.com/suoten/dbbridge/releases/download/v1.3.0/dbbridge-linux-amd64 sudo bash install.sh"
    fi

    info "下载 DBBridge 二进制: $DOWNLOAD_URL"
    mkdir -p "$APP_DIR"
    wget -q -O "$APP_BIN" "$DOWNLOAD_URL"
    chmod +x "$APP_BIN"
    info "二进制已安装到 $APP_BIN"
}

# 写入 systemd 服务
setup_systemd() {
    info "配置 systemd 服务..."

    local unit_file="/etc/systemd/system/dbbridge.service"
    cat > "$unit_file" << EOF
[Unit]
Description=DBBridge - 数据库迁移与SQL转换工具
Documentation=https://github.com/suoten/dbbridge
After=network.target network-online.target
Wants=network-online.target

[Service]
Type=simple
User=${APP_USER}
Group=${APP_USER}
WorkingDirectory=${WORK_DIR}
Environment=XDG_CONFIG_HOME=${DATA_DIR}
ExecStart=${APP_BIN} --web --host 127.0.0.1 --port ${WEB_PORT}
ExecStop=/bin/kill -TERM \$MAINPID
Restart=on-failure
RestartSec=5
LimitNOFILE=65536

# 日志
StandardOutput=append:${LOG_FILE}
StandardError=append:${LOG_FILE}
SyslogIdentifier=dbbridge

# 安全加固
NoNewPrivileges=true
ProtectSystem=full
ProtectHome=true
PrivateTmp=true
ReadWritePaths=${DATA_DIR} ${LOG_DIR}

[Install]
WantedBy=multi-user.target
EOF

    mkdir -p "$LOG_DIR" "$DATA_DIR"
    chown -R root:root "$APP_DIR"
    chmod 755 "$APP_DIR"
    chown -R "$APP_USER":"$APP_USER" "$LOG_DIR" "$DATA_DIR"
    chmod 750 "$LOG_DIR" "$DATA_DIR"

    systemctl daemon-reload
    systemctl enable dbbridge
    info "systemd 服务已配置（开机自启已启用）"
}

# 启动服务
start_service() {
    info "启动 DBBridge 服务..."
    if ! systemctl start dbbridge; then
        journalctl -u dbbridge -n 30 --no-pager 2>/dev/null || true
        fatal "systemd 启动失败。为避免绕过 dbbridge 专用服务账号，已禁止以 root 身份直接运行程序。请检查服务日志后重试。"
    fi

    local health_url="http://127.0.0.1:${WEB_PORT}/api/health"
    local health_body=""
    local attempt
    for attempt in $(seq 1 15); do
        if systemctl is-active --quiet dbbridge; then
            if command -v curl >/dev/null 2>&1; then
                health_body="$(curl --fail --silent --max-time 1 "$health_url" 2>/dev/null || true)"
            elif command -v wget >/dev/null 2>&1; then
                health_body="$(wget -qO- --timeout=1 "$health_url" 2>/dev/null || true)"
            fi
            if [[ "$health_body" =~ "status"[[:space:]]*:[[:space:]]*"ok" ]]; then
                info "DBBridge 服务已启动并通过 HTTP 健康检查"
                return 0
            fi
        fi
        sleep 1
    done

    journalctl -u dbbridge -n 30 --no-pager 2>/dev/null || true
    if ! dbbridge_stop_service_safely dbbridge; then
        fatal "DBBridge 未通过 HTTP 健康检查，且无法确认服务已停止。请立即检查 systemctl status dbbridge 和日志: $LOG_FILE"
    fi
    fatal "DBBridge 未能通过 HTTP 健康检查。已确认停止不健康服务，且未降级为 root 进程。请检查日志: $LOG_FILE"
}


# 打印安装结果
print_result() {
    echo
    echo -e "${GREEN}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${NC}"
    echo -e "${GREEN}  ${BOLD}✅ DBBridge 安装部署完成！${NC}"
    echo -e "${GREEN}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${NC}"
    echo
    echo -e "  ${BOLD}本机访问:${NC}  http://127.0.0.1:${WEB_PORT}"
    echo -e "  ${YELLOW}安全提示:${NC} 服务仅监听本机回环地址，请通过 Nginx/宝塔反向代理访问。不要直接开放 ${WEB_PORT} 端口。"
    echo -e "  ${BOLD}安装目录:${NC}  ${APP_DIR}"
    echo -e "  ${BOLD}配置文件:${NC}  ${APP_DIR}/config.yaml"
    echo -e "  ${BOLD}日志文件:${NC}  ${LOG_FILE}"
    echo -e "  ${BOLD}服务端口:${NC}  ${WEB_PORT}"
    echo
    echo -e "  ${BOLD}常用命令:${NC}"
    echo -e "    systemctl start dbbridge      # 启动服务"
    echo -e "    systemctl stop dbbridge       # 停止服务"
    echo -e "    systemctl restart dbbridge    # 重启服务"
    echo -e "    systemctl status dbbridge     # 查看状态"
    echo -e "    journalctl -u dbbridge -f     # 查看日志"
    echo
    echo -e "  ${BOLD}宝塔面板反向代理:${NC}"
    echo -e "    1. 宝塔面板 → 网站 → 添加站点（绑定域名）"
    echo -e "    2. 站点设置 → 反向代理 → 添加反向代理"
    echo -e "    3. 代理名称: DBBridge"
    echo -e "    4. 目标URL:  http://127.0.0.1:${WEB_PORT}"
    echo -e "    5. 发送域名: \$host"
    echo
    echo -e "${CYAN}  数据迁移，一键搞定。开始你的数据库迁移之旅吧！${NC}"
    echo
}

# ============================ 主流程 ============================
main() {
    print_banner
    check_root

    local script_dir
    script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
    source "${script_dir}/deploy/safety.sh"
    if ! dbbridge_acquire_operation_lock /run/dbbridge/install.lock; then
        exit 1
    fi
    if ! dbbridge_validate_managed_paths "$APP_DIR" "$DATA_DIR" "$LOG_DIR" "/etc/systemd/system/dbbridge.service"; then
        exit 1
    fi

    step 1 "检查安装来源"
    if [[ -n "$DOWNLOAD_URL" ]]; then
        download_binary
    elif [[ -f "$(pwd)/dbbridge" || -f "$(pwd)/DBBridge" ]]; then
        local_binary="$(pwd)/dbbridge"
        [[ -f "$local_binary" ]] || local_binary="$(pwd)/DBBridge"
        info "检测到发布包中的预编译二进制: $local_binary"
        mkdir -p "$APP_DIR"
        install -m 0755 "$local_binary" "$APP_BIN"
    else
        step 2 "环境检查与依赖安装"
        install_dependencies
        ensure_go
        ensure_node
        build_from_source
    fi

    step 3 "创建专用用户"
    create_user

    step 4 "配置 systemd 服务"
    setup_systemd

    # 不开放后端端口：Web 服务默认只绑定 127.0.0.1，由反向代理对外提供访问。

    step 5 "启动服务"
    start_service

    print_result
}

# 命令行参数处理
case "${1:-}" in
    --uninstall|-u)
        check_root
        script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
        source "${script_dir}/deploy/safety.sh"
        if ! dbbridge_acquire_operation_lock /run/dbbridge/install.lock; then
            exit 1
        fi
        if ! dbbridge_validate_managed_paths "$APP_DIR" "$DATA_DIR" "$LOG_DIR" "/etc/systemd/system/dbbridge.service"; then
            exit 1
        fi
        echo -e "${YELLOW}卸载 DBBridge...${NC}"
        if ! dbbridge_stop_service_safely dbbridge; then
            fatal "无法确认 DBBridge 服务已停止，拒绝删除程序文件。"
        fi
        if ! systemctl disable dbbridge; then
            fatal "无法禁用 DBBridge 服务，拒绝继续卸载。"
        fi
        if systemctl is-enabled --quiet dbbridge; then
            fatal "DBBridge 服务仍处于 enabled 状态，拒绝继续卸载。"
        fi
        if ! rm -f /etc/systemd/system/dbbridge.service; then
            fatal "无法删除 DBBridge systemd unit，程序文件已保留。"
        fi
        if ! systemctl daemon-reload; then
            fatal "systemd daemon-reload 失败，程序文件已保留，请手动检查。"
        fi
        rm -rf "$APP_DIR" "$LOG_DIR"
        rm -f "$PID_FILE"
        userdel "$APP_USER" 2>/dev/null || true
        echo -e "${GREEN}DBBridge 已卸载${NC}"
        ;;
    --help|-h)
        echo "DBBridge 一键安装部署脚本"
        echo ""
        echo "用法:"
        echo "  sudo bash install.sh            # 安装当前发布包二进制或从源码编译"
        echo "  sudo bash install.sh -u         # 卸载 DBBridge"
        echo ""
        echo "环境变量:"
        echo "  DOWNLOAD_URL=xxx  下载预编译二进制（跳过编译）"
        echo "  REPO_URL=xxx      从 Git 仓库克隆源码编译"
        echo "  BRANCH=xxx        指定 Git 分支（默认 master）"
        echo "  DBBRIDGE_PORT=xxx 指定本机服务端口（默认 8989）"
        ;;
    *)
        main "$@"
        ;;
esac
