#!/usr/bin/env bash
dbbridge_validate_managed_paths() {
  [ "$#" -eq 4 ] || return 2
  local install_dir="$1" data_dir="$2" log_dir="$3" unit_file="$4" managed_path
  for managed_path in "$install_dir" "$data_dir" "$log_dir" "$unit_file"; do
    if [ -L "$managed_path" ]; then echo "拒绝操作：受管理路径是符号链接: $managed_path" >&2; return 1; fi
  done
  for managed_path in "$install_dir" "$data_dir" "$log_dir"; do
    if [ -e "$managed_path" ] && [ ! -d "$managed_path" ]; then echo "拒绝操作：受管理目录不是目录: $managed_path" >&2; return 1; fi
  done
  if [ -e "$unit_file" ] && [ ! -f "$unit_file" ]; then echo "拒绝操作：systemd unit 不是普通文件: $unit_file" >&2; return 1; fi
  if [ -L "${install_dir}/dbbridge" ]; then echo "拒绝操作：程序文件不能是符号链接" >&2; return 1; fi
  if [ -e "${install_dir}/dbbridge" ] && [ ! -f "${install_dir}/dbbridge" ]; then echo "拒绝操作：程序路径不是普通文件" >&2; return 1; fi
}
dbbridge_acquire_operation_lock() {
  [ "$#" -eq 1 ] || return 2
  local lock_file="$1"
  local lock_dir
  lock_dir="$(dirname "$lock_file")"
  command -v flock >/dev/null 2>&1 || { echo "缺少 flock 命令" >&2; return 1; }
  # Keep the lock in a private directory. Never open a path below a shared,
  # world-writable directory such as /run/lock as root.
  if [ -L "$lock_dir" ]; then echo "拒绝操作：锁目录是符号链接: $lock_dir" >&2; return 1; fi
  if [ -e "$lock_dir" ] && [ ! -d "$lock_dir" ]; then echo "拒绝操作：锁目录不是目录: $lock_dir" >&2; return 1; fi
  mkdir -p -- "$lock_dir" || return 1
  local dir_owner
  dir_owner="$(stat -c %u "$lock_dir")" || return 1
  if [ "$dir_owner" != "$EUID" ]; then echo "拒绝操作：锁目录所有者不正确: $lock_dir" >&2; return 1; fi
  chmod 0700 "$lock_dir" || return 1
  if [ -L "$lock_file" ]; then echo "拒绝操作：锁文件是符号链接: $lock_file" >&2; return 1; fi
  if [ -e "$lock_file" ] && [ ! -f "$lock_file" ]; then echo "拒绝操作：锁文件不是普通文件: $lock_file" >&2; return 1; fi
  if [ -e "$lock_file" ]; then
    local file_owner
    file_owner="$(stat -c %u "$lock_file")" || return 1
    if [ "$file_owner" != "$EUID" ]; then echo "拒绝操作：锁文件所有者不正确: $lock_file" >&2; return 1; fi
  fi
  exec 9>>"$lock_file" || return 1
  flock -n 9 || { echo "另一个 DBBridge 安装/卸载任务正在执行" >&2; return 1; }
}
# Stop a service and verify that systemd no longer reports it active. Callers
# must not remove or replace managed executable files unless this succeeds.
dbbridge_stop_service_safely() {
  [ "$#" -eq 1 ] || return 2
  local service="$1"
  if ! systemctl stop "$service"; then
    echo "无法停止服务: $service" >&2
    return 1
  fi
  if systemctl is-active --quiet "$service"; then
    echo "服务停止命令返回成功，但服务仍处于 active: $service" >&2
    return 1
  fi
}
