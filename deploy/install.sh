#!/bin/bash
# ============================================================================
#  DBBridge 一键安装脚本（发布包模式）
#  数据库迁移与SQL转换工具
#  GitHub: https://github.com/suoten/dbbridge
# ============================================================================
#
# 用法:
#   sudo bash install.sh                        # 从完整发布包安装（需包含 safety.sh 和二进制）
#
# 本脚本从同目录或当前目录寻找 dbbridge 二进制并安装，不需要编译。
# 如需源码编译，请使用根目录的 install.sh。
#
set -e

# ============================ 颜色定义 ============================
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
CYAN='\033[0;36m'
BOLD='\033[1m'
NC='\033[0m'

echo -e "${CYAN}"
echo "╔══════════════════════════════════════════════════╗"
echo "║        DBBridge 一键安装脚本                     ║"
echo "║        数据库迁移与SQL转换工具                   ║"
echo "║        数据迁移，一键搞定                        ║"
echo "╚══════════════════════════════════════════════════╝"
echo -e "${NC}"

# ============================ 全局变量 ============================
INSTALL_DIR="/opt/dbbridge"
APP_USER="dbbridge"
LISTEN_PORT="${DBBRIDGE_PORT:-8989}"
if ! [[ "$LISTEN_PORT" =~ ^[0-9]{1,5}$ ]] || (( LISTEN_PORT < 1 || LISTEN_PORT > 65535 )); then
  echo "DBBRIDGE_PORT 必须是 1-65535 之间的整数" >&2
  exit 1
fi
LOG_DIR="/var/log/dbbridge"
DATA_DIR="/var/lib/dbbridge"

# 检查 root 权限
if [ "$EUID" -ne 0 ]; then
  echo -e "${RED}请使用 root 用户运行此脚本${NC}"
  echo -e "  sudo bash install.sh"
  exit 1
fi

# Serialize installs so two upgrades cannot overwrite each other.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
if [ ! -f "${SCRIPT_DIR}/safety.sh" ]; then
  echo "缺少 safety.sh。请先下载并解压完整 DBBridge Linux 发布包，再运行其中的 install.sh。" >&2
  exit 1
fi
source "${SCRIPT_DIR}/safety.sh"
if ! dbbridge_acquire_operation_lock /run/dbbridge/install.lock; then exit 1; fi

# Check managed paths only after acquiring the shared install/uninstall lock,
# so no cooperating DBBridge operation can replace them between validation
# and the subsequent filesystem mutations.
# Refuse symlinked managed paths before mkdir, chown, cp, or rm can follow them.
# These locations contain executable code, persistent data, logs, and the
# systemd unit; silently following a pre-existing link could modify unrelated
# files outside DBBridge's installation boundaries.
if ! dbbridge_validate_managed_paths "$INSTALL_DIR" "$DATA_DIR" "$LOG_DIR" "/etc/systemd/system/dbbridge.service"; then exit 1; fi


# Require an HTTP client before changing the existing installation.
if ! command -v curl >/dev/null 2>&1 && ! command -v wget >/dev/null 2>&1; then
  echo -e "${RED}缺少 curl 或 wget，无法执行 HTTP 健康检查。请先安装其中一个工具。 ${NC}" >&2
  exit 1
fi

# ── 宝塔面板环境检测 ──────────────────────────────────────────
BAOTA_PANEL_PATH="/www/server/panel"
IS_BAOTA=false
if [ -d "$BAOTA_PANEL_PATH" ] && [ -f "/etc/init.d/bt" ]; then
  IS_BAOTA=true
  echo -e "${YELLOW}[INFO]${NC} 检测到宝塔面板环境"
fi

# ── 检测架构 ──────────────────────────────────────────────────
ARCH=$(uname -m)
case "$ARCH" in
  x86_64)
    ARCH_NAME="amd64"
    BINARY_NAMES=("dbbridge-linux-amd64" "dbbridge" "dbbridge-linux-x86_64")
    ;;
  aarch64)
    ARCH_NAME="arm64"
    BINARY_NAMES=("dbbridge-linux-arm64" "dbbridge" "dbbridge-linux-aarch64")
    ;;
  *)
    echo -e "${RED}不支持的架构: $ARCH${NC}"
    exit 1
    ;;
esac

# ── 端口冲突检测 ──────────────────────────────────────────────
if command -v ss &> /dev/null; then
  if ss -tlnp | grep -q ":${LISTEN_PORT} "; then
    echo -e "${YELLOW}[WARN]${NC} 端口 ${LISTEN_PORT} 已被占用"
    echo -e "  如果是旧版 DBBridge，请先卸载: sudo bash uninstall.sh"
    echo -e "  或修改端口: sudo env DBBRIDGE_PORT=8990 bash install.sh"
  fi
fi

# ── 定位二进制文件 ────────────────────────────────────────────
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
FOUND_BIN=""

echo -e "${GREEN}[1/7]${NC} 查找 DBBridge 二进制文件"

# 优先从脚本目录查找，再从当前目录查找
for search_dir in "$SCRIPT_DIR" "$(pwd)"; do
  for bin_name in "${BINARY_NAMES[@]}"; do
    if [ -f "${search_dir}/${bin_name}" ]; then
      FOUND_BIN="${search_dir}/${bin_name}"
      break 2
    fi
  done
done

if [ -z "$FOUND_BIN" ]; then
  echo -e "${RED}[错误]${NC} 未找到 DBBridge 二进制文件"
  echo -e "  请确保安装脚本和二进制文件在同一目录"
  echo -e "  当前目录: ${SCRIPT_DIR}"
  echo -e "  目录下文件:"
  ls -la "${SCRIPT_DIR}" 2>/dev/null || true
  echo ""
  echo -e "  如果你想从源码编译安装，请使用项目根目录的 install.sh"
  exit 1
fi

echo -e "  ${GREEN}找到二进制: ${FOUND_BIN}${NC}"

# ── 安装目录 ──────────────────────────────────────────────────
echo -e "${GREEN}[2/7]${NC} 安装目录: ${INSTALL_DIR}"
mkdir -p "${INSTALL_DIR}"

# ── 原子替换二进制文件 ────────────────────────────────────────
echo -e "${GREEN}[3/7]${NC} 预检并安装二进制文件"

# Stage on the same filesystem as the live executable so mv is atomic.
# Install a lightweight cleanup trap before creating temporary files or copying
# rollback snapshots. At this point the live binary and unit are untouched, so
# an incomplete snapshot must never enter the full restore path.
STAGED_BIN=""
BACKUP_BIN=""
BACKUP_UNIT=""
UNIT_FILE="/etc/systemd/system/dbbridge.service"
HAD_OLD_BIN=false
HAD_OLD_UNIT=false
OLD_SERVICE_ACTIVE=false
OLD_SERVICE_ENABLED=false
ROLLBACK_ENABLED=true

cleanup_early_install_failure() {
  local status="$1"
  trap - ERR
  set +e
  [ -z "$STAGED_BIN" ] || rm -f -- "$STAGED_BIN"
  [ -z "$BACKUP_BIN" ] || rm -f -- "$BACKUP_BIN"
  [ -z "$BACKUP_UNIT" ] || rm -f -- "$BACKUP_UNIT"
  exit "$status"
}
trap 'cleanup_early_install_failure $?' ERR

STAGED_BIN="$(mktemp "${INSTALL_DIR}/.dbbridge.new.XXXXXX")"
BACKUP_BIN="$(mktemp "${INSTALL_DIR}/.dbbridge.old.XXXXXX")"
BACKUP_UNIT="$(mktemp /etc/systemd/system/.dbbridge.service.old.XXXXXX)"

if [ -f "${INSTALL_DIR}/dbbridge" ]; then
  cp -p "${INSTALL_DIR}/dbbridge" "$BACKUP_BIN"
  HAD_OLD_BIN=true
fi
if [ -f "$UNIT_FILE" ]; then
  cp -p "$UNIT_FILE" "$BACKUP_UNIT"
  HAD_OLD_UNIT=true
fi
if systemctl is-active --quiet dbbridge 2>/dev/null; then
  OLD_SERVICE_ACTIVE=true
fi
if systemctl is-enabled --quiet dbbridge 2>/dev/null; then
  OLD_SERVICE_ENABLED=true
fi

rollback_install() {
  local status="$1"
  local rollback_failed=false
  local restore_tmp=""
  trap - ERR
  set +e

  if [ "$ROLLBACK_ENABLED" = true ]; then
    echo -e "${RED}[ROLLBACK] 安装失败，正在恢复之前的 DBBridge 版本... ${NC}" >&2

    # Stop the failed/new process before replacing its executable or unit.
    # The previous active state is restored after the old files are verified.
    if ! systemctl stop dbbridge; then
      echo -e "${RED}[ROLLBACK] 无法停止当前 DBBridge 服务，保留现场和回滚备份。 ${NC}" >&2
      rollback_failed=true
    fi
    if systemctl is-active --quiet dbbridge; then
      echo -e "${RED}[ROLLBACK] 服务仍在运行，拒绝覆盖正在使用的程序文件。 ${NC}" >&2
      rollback_failed=true
    fi

    if [ "$rollback_failed" = false ] && [ "$HAD_OLD_BIN" = true ]; then
      restore_tmp="$(mktemp "${INSTALL_DIR}/.dbbridge.restore.XXXXXX")"
      if [ -n "$restore_tmp" ] && cp -p "$BACKUP_BIN" "$restore_tmp" && mv -f "$restore_tmp" "${INSTALL_DIR}/dbbridge"; then
        restore_tmp=""
        if ! "${INSTALL_DIR}/dbbridge" --version >/dev/null 2>&1; then
          echo -e "${RED}[ROLLBACK] 旧二进制恢复后预检失败。 ${NC}" >&2
          rollback_failed=true
        fi
      else
        echo -e "${RED}[ROLLBACK] 无法恢复旧二进制。 ${NC}" >&2
        rollback_failed=true
      fi
    elif [ "$rollback_failed" = false ] && [ "$HAD_OLD_BIN" = false ]; then
      if ! rm -f "${INSTALL_DIR}/dbbridge"; then
        echo -e "${RED}[ROLLBACK] 无法移除本次安装的二进制。 ${NC}" >&2
        rollback_failed=true
      fi
    fi

    if [ "$rollback_failed" = false ] && [ "$HAD_OLD_UNIT" = true ]; then
      restore_tmp="$(mktemp /etc/systemd/system/.dbbridge.service.restore.XXXXXX)"
      if [ -n "$restore_tmp" ] && cp -p "$BACKUP_UNIT" "$restore_tmp" && mv -f "$restore_tmp" "$UNIT_FILE"; then
        restore_tmp=""
        if ! cmp -s "$BACKUP_UNIT" "$UNIT_FILE"; then
          echo -e "${RED}[ROLLBACK] systemd 服务配置恢复校验失败。 ${NC}" >&2
          rollback_failed=true
        fi
      else
        echo -e "${RED}[ROLLBACK] 无法恢复 systemd 服务配置。 ${NC}" >&2
        rollback_failed=true
      fi
    elif [ "$rollback_failed" = false ] && [ "$HAD_OLD_UNIT" = false ]; then
      if ! rm -f "$UNIT_FILE"; then
        echo -e "${RED}[ROLLBACK] 无法移除本次生成的 systemd 服务配置。 ${NC}" >&2
        rollback_failed=true
      fi
    fi

    if ! systemctl daemon-reload; then
      echo -e "${RED}[ROLLBACK] systemd daemon-reload 失败。 ${NC}" >&2
      rollback_failed=true
    fi
    if [ "$rollback_failed" = false ] && [ "$HAD_OLD_UNIT" = true ]; then
      if [ "$OLD_SERVICE_ENABLED" = true ]; then
        systemctl enable dbbridge || rollback_failed=true
        systemctl is-enabled --quiet dbbridge || rollback_failed=true
      else
        systemctl disable dbbridge || rollback_failed=true
        if systemctl is-enabled --quiet dbbridge; then rollback_failed=true; fi
      fi
    fi
    if [ "$rollback_failed" = false ] && [ "$HAD_OLD_UNIT" = true ]; then
      if [ "$OLD_SERVICE_ACTIVE" = true ]; then
        systemctl restart dbbridge || rollback_failed=true
        systemctl is-active --quiet dbbridge || rollback_failed=true
      else
        systemctl stop dbbridge || rollback_failed=true
        if systemctl is-active --quiet dbbridge; then rollback_failed=true; fi
      fi
    elif [ "$rollback_failed" = false ] && [ "$HAD_OLD_UNIT" = false ]; then
      # First install: remove any process started by the failed new unit.
      systemctl stop dbbridge 2>/dev/null || true
      if systemctl is-active --quiet dbbridge; then rollback_failed=true; fi
    fi

    if [ "$rollback_failed" = true ]; then
      echo -e "${RED}[ROLLBACK] 恢复未能完整验证。保留备份文件：$BACKUP_BIN 和 $BACKUP_UNIT ${NC}" >&2
    else
      echo -e "${GREEN}[ROLLBACK] 已恢复旧二进制、服务配置及服务状态。 ${NC}" >&2
      rm -f "$BACKUP_BIN" "$BACKUP_UNIT"
    fi
  fi

  [ -z "$STAGED_BIN" ] || rm -f -- "$STAGED_BIN"
  [ -z "$BACKUP_BIN" ] || { [ "$rollback_failed" = true ] || rm -f -- "$BACKUP_BIN"; }
  [ -z "$BACKUP_UNIT" ] || { [ "$rollback_failed" = true ] || rm -f -- "$BACKUP_UNIT"; }
  if [ -n "$restore_tmp" ]; then rm -f -- "$restore_tmp"; fi
  exit "$status"
}
trap 'rollback_install $?' ERR

install -m 0755 "$FOUND_BIN" "$STAGED_BIN"
if ! "$STAGED_BIN" --version >/dev/null 2>&1; then
  echo -e "${RED}新二进制预检失败，拒绝覆盖现有安装。${NC}" >&2
  false
fi
mv -f "$STAGED_BIN" "${INSTALL_DIR}/dbbridge"

# Install the paired uninstaller and shared safety library into the managed
# directory so the documented /opt/dbbridge/uninstall.sh entry point works.
install -m 0755 "${SCRIPT_DIR}/uninstall.sh" "${INSTALL_DIR}/uninstall.sh"
install -m 0644 "${SCRIPT_DIR}/safety.sh" "${INSTALL_DIR}/safety.sh"

# 复制宝塔反向代理脚本
if [ -f "${SCRIPT_DIR}/baota-proxy.sh" ]; then
  cp "${SCRIPT_DIR}/baota-proxy.sh" "${INSTALL_DIR}/"
  chmod +x "${INSTALL_DIR}/baota-proxy.sh"
  echo -e "  ${GREEN}✓${NC} 已安装宝塔反向代理配置脚本"
elif [ -f "baota-proxy.sh" ]; then
  cp "baota-proxy.sh" "${INSTALL_DIR}/"
  chmod +x "${INSTALL_DIR}/baota-proxy.sh"
  echo -e "  ${GREEN}✓${NC} 已安装宝塔反向代理配置脚本"
fi

# 复制 Nginx 配置模板
if [ -f "${SCRIPT_DIR}/baota-nginx.conf" ]; then
  cp "${SCRIPT_DIR}/baota-nginx.conf" "${INSTALL_DIR}/"
elif [ -f "baota-nginx.conf" ]; then
  cp "baota-nginx.conf" "${INSTALL_DIR}/"
fi

# 复制 README
if [ -f "${SCRIPT_DIR}/README.md" ]; then
  cp "${SCRIPT_DIR}/README.md" "${INSTALL_DIR}/"
elif [ -f "README.md" ]; then
  cp "README.md" "${INSTALL_DIR}/"
fi

# ── 创建数据目录 ──────────────────────────────────────────────
echo -e "${GREEN}[4/7]${NC} 创建数据目录"
mkdir -p "$DATA_DIR"
mkdir -p "$LOG_DIR"
if ! id "$APP_USER" >/dev/null 2>&1; then
  useradd --system --home-dir "$DATA_DIR" --create-home --shell /usr/sbin/nologin "$APP_USER"
fi
# Keep executable code and deployment assets owned by root. The service account
# only needs write access to its application data and log directories.
chown -R root:root "$INSTALL_DIR"
chmod 755 "$INSTALL_DIR"
chown root:root "${INSTALL_DIR}/dbbridge"
chmod 755 "${INSTALL_DIR}/dbbridge"
chown -R "$APP_USER:$APP_USER" "$DATA_DIR" "$LOG_DIR"
chmod 750 "$DATA_DIR" "$LOG_DIR"

# ── 安装 systemd 服务 ─────────────────────────────────────────
echo -e "${GREEN}[5/7]${NC} 配置 systemd 服务"

# 自适应内存策略（参考 ServerGuard，按服务器实际配置设定资源上限）
TOTAL_MEM_KB=$(awk '/MemTotal/ {print $2}' /proc/meminfo 2>/dev/null || echo "0")
TOTAL_MEM_MB=$((TOTAL_MEM_KB / 1024))

if [ "$TOTAL_MEM_MB" -le 0 ]; then
  MEM_MAX="256M"
  MEM_HIGH="192M"
  GO_MEM_LIMIT="192MiB"
elif [ "$TOTAL_MEM_MB" -le 1024 ]; then
  MEM_MAX="256M"
  MEM_HIGH="192M"
  GO_MEM_LIMIT="192MiB"
elif [ "$TOTAL_MEM_MB" -le 2048 ]; then
  MEM_MAX="384M"
  MEM_HIGH="256M"
  GO_MEM_LIMIT="256MiB"
else
  MEM_MAX="512M"
  MEM_HIGH="384M"
  GO_MEM_LIMIT="384MiB"
fi

echo -e "  ${CYAN}系统总内存: ${TOTAL_MEM_MB}MB → MemoryMax=${MEM_MAX}, GOMEMLIMIT=${GO_MEM_LIMIT}${NC}"

cat > "$UNIT_FILE" << EOF
[Unit]
Description=DBBridge - 数据库迁移与SQL转换工具
Documentation=https://github.com/suoten/dbbridge
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=${APP_USER}
Group=${APP_USER}
Environment=XDG_CONFIG_HOME=${DATA_DIR}
ExecStart=${INSTALL_DIR}/dbbridge --web --host 127.0.0.1 --port ${LISTEN_PORT}
WorkingDirectory=${INSTALL_DIR}
Restart=on-failure
RestartSec=3

# 资源约束（自适应：按服务器总内存设定）
MemoryMax=${MEM_MAX}
MemoryHigh=${MEM_HIGH}
Environment=GOMEMLIMIT=${GO_MEM_LIMIT}
Environment=GOGC=50

# CPU：低优先级（空闲时可用满，繁忙时让路给数据库）
CPUWeight=50
Environment=GOMAXPROCS=4

# I/O：普通优先级（数据迁移需要读写）
IOWeight=50
LimitNOFILE=65536

# OOM：内存不足时可被杀（会自动重启）
OOMScoreAdjust=100

# 安全加固
NoNewPrivileges=true
ProtectSystem=full
ProtectHome=true
PrivateTmp=true
ReadWritePaths=${DATA_DIR} ${LOG_DIR}

# 日志
StandardOutput=append:${LOG_DIR}/dbbridge.log
StandardError=append:${LOG_DIR}/dbbridge.log
SyslogIdentifier=dbbridge

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload

# ── 网络安全 ────────────────────────────────────────────────
echo -e "${GREEN}[6/7]${NC} 网络安全"
echo -e "  ${YELLOW}后端仅监听 127.0.0.1，不开放公网端口。请使用 Nginx/宝塔反向代理，并启用 Basic Auth + HTTPS。${NC}"

# ── 启动服务 ──────────────────────────────────────────────────
echo -e "${GREEN}[7/7]${NC} 启动服务"

# 先停止旧服务（如果正在运行），避免端口冲突
if systemctl is-active --quiet dbbridge 2>/dev/null; then
  echo -e "  ${YELLOW}停止旧服务...${NC}"
  if ! dbbridge_stop_service_safely dbbridge; then
    echo -e "${RED}无法确认旧版 DBBridge 服务已停止，安装将回滚。 ${NC}" >&2
    false
  fi
fi

systemctl enable dbbridge
systemctl restart dbbridge

# Wait for the local API to become healthy. A running systemd process alone
# does not prove that the HTTP server finished initializing successfully.
HEALTH_URL="http://127.0.0.1:${LISTEN_PORT}/api/health"
HEALTH_CHECK_OK=false
for attempt in $(seq 1 15); do
  if systemctl is-active --quiet dbbridge; then
    if command -v curl >/dev/null 2>&1; then
      HEALTH_BODY="$(curl --fail --silent --show-error --max-time 1 "$HEALTH_URL" 2>/dev/null || true)"
    else
      HEALTH_BODY="$(wget -qO- --timeout=1 "$HEALTH_URL" 2>/dev/null || true)"
    fi
    if [[ "$HEALTH_BODY" =~ "status"[[:space:]]*:[[:space:]]*"ok" ]]; then
      HEALTH_CHECK_OK=true
      break
    fi
  fi
  sleep 1
done

if [ "$HEALTH_CHECK_OK" = true ]; then
  SERVER_IP=$(hostname -I 2>/dev/null | awk '{print $1}')
  if [ -z "$SERVER_IP" ]; then
    SERVER_IP="服务器IP"
  fi

  echo ""
  echo -e "${GREEN}╔════════════════════════════════════════════════════════════╗"
  echo -e "║                    ✅ 安装成功！                            ║"
  echo -e "╠════════════════════════════════════════════════════════════╣"
  echo -e "║                                                            ║"
  echo -e "║  本机访问: http://127.0.0.1:${LISTEN_PORT}                      "
  echo -e "║  安装目录: ${INSTALL_DIR}                       "
  echo -e "║  日志文件: ${LOG_DIR}/dbbridge.log                "
  echo -e "║  服务端口: ${LISTEN_PORT}（仅本机监听）                  "
  echo -e "║                                                            ║"
  echo -e "╚════════════════════════════════════════════════════════════╝${NC}"
  echo ""

  # 宝塔反向代理提示
  if [ "$IS_BAOTA" = true ]; then
    echo -e "${CYAN}${BOLD}─── 宝塔面板反向代理配置 ───${NC}"
    echo -e "  ${GREEN}已检测到宝塔面板！推荐配置反向代理，通过域名访问：${NC}"
    echo ""
    echo -e "  方式一（一键脚本，推荐）:"
    echo -e "    ${CYAN}sudo bash ${INSTALL_DIR}/baota-proxy.sh${NC}"
    echo ""
    echo -e "  方式二（宝塔面板手动操作）:"
    echo -e "    1. 宝塔面板 → 网站 → 添加站点（绑定域名）"
    echo -e "    2. 站点设置 → 反向代理 → 添加反向代理"
    echo -e "    3. 代理名称: DBBridge"
    echo -e "    4. 目标URL:  http://127.0.0.1:${LISTEN_PORT}"
    echo -e "    5. 发送域名: \$host"
    echo ""
  fi

  # 功能说明
  echo -e "${CYAN}${BOLD}─── DBBridge 已就绪，开始你的数据库迁移之旅 ───${NC}"
  echo ""
  echo -e "  ${GREEN}✓${NC} 支持 10 种数据库互转（MySQL/PG/SQLite/OceanBase/TiDB/...）"
  echo -e "  ${GREEN}✓${NC} 迁移前自动备份 + 一键回滚"
  echo -e "  ${GREEN}✓${NC} 实时进度展示 + 详细日志"
  echo -e "  ${GREEN}✓${NC} 迁移历史记录"
  echo ""

  # 常用命令
  echo -e "${CYAN}常用命令:${NC}"
  echo -e "  systemctl status dbbridge      # 查看状态"
  echo -e "  systemctl restart dbbridge     # 重启"
  echo -e "  systemctl stop dbbridge        # 停止"
  echo -e "  journalctl -u dbbridge -f     # 查看日志"
  echo -e "  DBBRIDGE_PORT=8990 bash install.sh  # 指定端口重装"
  echo ""
else
  echo -e "${RED}服务未通过 HTTP 健康检查，安装将回滚。请检查:${NC}"
  echo -e "  ${YELLOW}journalctl -u dbbridge -n 50${NC}"
  echo ""
  echo -e "${CYAN}─── 自动诊断 ───${NC}"
  journalctl -u dbbridge -n 30 --no-pager 2>/dev/null || true
  echo ""
  echo -e "${CYAN}─── 手动测试 ───${NC}"
  echo -e "  ${YELLOW}手动运行查看详细错误:${NC}"
  echo -e "  ${INSTALL_DIR}/dbbridge --web --host 127.0.0.1 --port ${LISTEN_PORT}"
  false
fi

# Only discard rollback copies after the new service has passed its startup check.
ROLLBACK_ENABLED=false
trap - ERR
rm -f "$STAGED_BIN" "$BACKUP_BIN" "$BACKUP_UNIT"
