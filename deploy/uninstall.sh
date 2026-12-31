#!/bin/bash
# ============================================================================
#  DBBridge 卸载脚本
#  数据库迁移与SQL转换工具
# ============================================================================
set -e

# 颜色输出
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
NC='\033[0m'

if [ "$EUID" -ne 0 ]; then
  echo -e "${RED}请使用 root 用户运行: sudo bash uninstall.sh${NC}"
  exit 1
fi

# Serialize install and uninstall operations with the same system-wide lock.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "${SCRIPT_DIR}/safety.sh"
if ! dbbridge_acquire_operation_lock /run/dbbridge/install.lock; then exit 1; fi

# Refuse to operate through replaced managed paths.
if ! dbbridge_validate_managed_paths "/opt/dbbridge" "/var/lib/dbbridge" "/var/log/dbbridge" "/etc/systemd/system/dbbridge.service"; then exit 1; fi

# Refuse an unconfirmed destructive request before stopping the service or
# removing any installed program files.
if [[ "${PURGE_DATA:-0}" == "1" && "${CONFIRM_PURGE:-}" != "YES" ]]; then
  echo -e "${RED}拒绝执行：永久删除数据需要同时设置 PURGE_DATA=1 和 CONFIRM_PURGE=YES。${NC}" >&2
  exit 1
fi

# ── 宝塔环境检测 ──────────────────────────────────────────────
IS_BAOTA=false
if [ -d "/www/server/panel" ]; then
  IS_BAOTA=true
  echo -e "${YELLOW}[INFO]${NC} 检测到宝塔面板环境，卸载将保留所有宝塔相关配置"
fi

# ── 停止并禁用服务 ────────────────────────────────────────────
echo -e "${GREEN}[1/4]${NC} 停止服务..."
if ! systemctl stop dbbridge; then
  echo -e "${RED}无法确认 DBBridge 服务已停止，拒绝删除程序文件。${NC}" >&2
  exit 1
fi
if systemctl is-active --quiet dbbridge; then
  echo -e "${RED}DBBridge 服务仍在运行，拒绝删除程序文件。${NC}" >&2
  exit 1
fi
if ! systemctl disable dbbridge; then
  echo -e "${RED}无法禁用 DBBridge 服务，拒绝继续卸载。${NC}" >&2
  exit 1
fi

# ── 删除 systemd 服务文件 ─────────────────────────────────────
echo -e "${GREEN}[2/4]${NC} 删除 systemd 服务..."
rm -f /etc/systemd/system/dbbridge.service
if ! systemctl daemon-reload; then
  echo -e "${RED}systemd daemon-reload 失败。程序文件和数据目录暂时保留，请手动检查。${NC}" >&2
  exit 1
fi

# ── 删除程序文件 ──────────────────────────────────────────────
echo -e "${GREEN}[3/4]${NC} 删除程序文件..."
rm -rf /opt/dbbridge

# ── 数据与日志保留策略 ────────────────────────────────────────
echo -e "${GREEN}[4/4]${NC} 处理数据与日志..."

# The data directory also contains the application configuration. Never
# remove it as a side effect of a routine uninstall.
if [[ "${PURGE_DATA:-0}" == "1" ]]; then
  rm -rf -- /var/lib/dbbridge /var/log/dbbridge
  echo -e "${YELLOW}已按显式确认删除 /var/lib/dbbridge 和 /var/log/dbbridge。${NC}"
else
  echo -e "${GREEN}已保留应用数据、配置和日志：/var/lib/dbbridge、/var/log/dbbridge${NC}"
  echo -e "${YELLOW}如确实需要永久删除，请阅读 README 中的显式清理说明。${NC}"
fi

# ── 完成 ──────────────────────────────────────────────────────
echo ""
if [ "$IS_BAOTA" = true ]; then
  echo -e "${GREEN}DBBridge 已卸载完成${NC}"
  echo -e "${YELLOW}宝塔面板不受影响，所有宝塔配置均已保留${NC}"
else
  echo -e "${GREEN}DBBridge 已卸载完成${NC}"
fi
echo ""