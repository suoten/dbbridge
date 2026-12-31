#!/usr/bin/env bash
dbbridge_validate_managed_paths() {
  [ "$#" -eq 4 ] || return 2
  local install_dir="$1" data_dir="$2" log_dir="$3" unit_file="$4" managed_path
  for managed_path in "$install_dir" "$data_dir" "$log_dir" "$unit_file"; do
    if [ -L "$managed_path" ]; then echo "拒绝操作：受管理路径是符号链接: $managed_path" >&2; return 1; fi
  done
  if [ -L "${install_dir}/dbbridge" ]; then echo "拒绝操作：程序文件不能是符号链接" >&2; return 1; fi
  if [ -e "${install_dir}/dbbridge" ] && [ ! -f "${install_dir}/dbbridge" ]; then echo "拒绝操作：程序路径不是普通文件" >&2; return 1; fi
}
dbbridge_acquire_operation_lock() {
  [ "$#" -eq 1 ] || return 2
  local lock_file="$1"
  command -v flock >/dev/null 2>&1 || { echo "缺少 flock 命令" >&2; return 1; }
  exec 9>"$lock_file"
  flock -n 9 || { echo "另一个 DBBridge 安装/卸载任务正在执行" >&2; return 1; }
}
