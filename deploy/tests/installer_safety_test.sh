#!/usr/bin/env bash
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
source "${SCRIPT_DIR}/safety.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
install_dir="${tmp}/install"; data_dir="${tmp}/data"; log_dir="${tmp}/logs"; unit_file="${tmp}/systemd/dbbridge.service"
mkdir -p "$install_dir" "$data_dir" "$log_dir" "$(dirname "$unit_file")" "${tmp}/outside"
dbbridge_validate_managed_paths "$install_dir" "$data_dir" "$log_dir" "$unit_file"
printf 'ok\n' > "${install_dir}/dbbridge"
dbbridge_validate_managed_paths "$install_dir" "$data_dir" "$log_dir" "$unit_file"
rm "${install_dir}/dbbridge"
ln -s "${tmp}/outside" "${install_dir}/dbbridge"
if dbbridge_validate_managed_paths "$install_dir" "$data_dir" "$log_dir" "$unit_file"; then echo "binary symlink accepted" >&2; exit 1; fi
rm "${install_dir}/dbbridge"
mkdir "${install_dir}/dbbridge"
if dbbridge_validate_managed_paths "$install_dir" "$data_dir" "$log_dir" "$unit_file"; then echo "binary directory accepted" >&2; exit 1; fi
rmdir "${install_dir}/dbbridge"
rmdir "$log_dir"
touch "$log_dir"
if dbbridge_validate_managed_paths "$install_dir" "$data_dir" "$log_dir" "$unit_file"; then echo "log path file accepted" >&2; exit 1; fi
rm "$log_dir"
mkdir "$log_dir"
rmdir "$data_dir"
ln -s "${tmp}/outside" "$data_dir"
if dbbridge_validate_managed_paths "$install_dir" "$data_dir" "$log_dir" "$unit_file"; then echo "data symlink accepted" >&2; exit 1; fi
rm "$data_dir"
touch "$unit_file"
dbbridge_validate_managed_paths "$install_dir" "$data_dir" "$log_dir" "$unit_file"
rm "$unit_file"
ln -s "${tmp}/outside" "$unit_file"
if dbbridge_validate_managed_paths "$install_dir" "$data_dir" "$log_dir" "$unit_file"; then echo "unit symlink accepted" >&2; exit 1; fi
# Exercise the shared stop helper against command failures and stale active state.
MOCK_STOP_STATUS=1 MOCK_ACTIVE_STATUS=0 MOCK_ACTIVE_CHECKS=0
systemctl() {
  case "$1" in
    stop) return "$MOCK_STOP_STATUS" ;;
    is-active) MOCK_ACTIVE_CHECKS=$((MOCK_ACTIVE_CHECKS + 1)); return "$MOCK_ACTIVE_STATUS" ;;
    *) return 0 ;;
  esac
}
if dbbridge_stop_service_safely dbbridge; then echo "stop failure was accepted" >&2; exit 1; fi
[ "$MOCK_ACTIVE_CHECKS" -eq 0 ] || { echo "active state checked after stop command failed" >&2; exit 1; }
MOCK_STOP_STATUS=0 MOCK_ACTIVE_STATUS=0 MOCK_ACTIVE_CHECKS=0
if dbbridge_stop_service_safely dbbridge; then echo "still-active service was accepted" >&2; exit 1; fi
[ "$MOCK_ACTIVE_CHECKS" -eq 1 ] || { echo "active state was not checked" >&2; exit 1; }
MOCK_ACTIVE_STATUS=1
dbbridge_stop_service_safely dbbridge
unset -f systemctl
lock_file="${tmp}/operation.lock"
( dbbridge_acquire_operation_lock "$lock_file"; sleep 2 ) &
holder=$!
sleep 0.2
if dbbridge_acquire_operation_lock "$lock_file"; then echo "concurrent lock accepted" >&2; kill "$holder" 2>/dev/null || true; exit 1; fi
wait "$holder"
# A pre-created lock-file symlink must be rejected without touching its target.
secure_dir="${tmp}/secure-lock"
mkdir -m 0700 "$secure_dir"
outside="${tmp}/outside/important"
printf 'preserve-me\n' > "$outside"
ln -s "$outside" "${secure_dir}/install.lock"
if dbbridge_acquire_operation_lock "${secure_dir}/install.lock"; then echo "lock symlink accepted" >&2; exit 1; fi
[ "$(cat "$outside")" = "preserve-me" ] || { echo "lock target was modified" >&2; exit 1; }
# A symlinked lock directory must also be rejected.
ln -s "${tmp}/outside" "${tmp}/linked-lock"
if dbbridge_acquire_operation_lock "${tmp}/linked-lock/install.lock"; then echo "lock directory symlink accepted" >&2; exit 1; fi
if grep -Fq 'chown -R "$APP_USER":"$APP_USER" "$LOG_DIR" "$APP_DIR"' "${SCRIPT_DIR}/../install.sh"; then echo "source installer makes executable directory service-writable" >&2; exit 1; fi
if ! grep -Fq 'chown -R root:root "$APP_DIR"' "${SCRIPT_DIR}/../install.sh"; then echo "source installer does not protect executable directory" >&2; exit 1; fi
if grep -Fq 'ReadWritePaths=${DATA_DIR} ${LOG_DIR} ${APP_DIR}' "${SCRIPT_DIR}/../install.sh"; then echo "source service can write executable directory" >&2; exit 1; fi
if grep -Fq 'nohup "$APP_BIN" --web' "${SCRIPT_DIR}/../install.sh"; then echo "source installer can run DBBridge as root after systemd failure" >&2; exit 1; fi
if ! grep -Fq 'HTTP 健康检查' "${SCRIPT_DIR}/../install.sh"; then echo "source installer lacks a health-check failure path" >&2; exit 1; fi
source_installer="${SCRIPT_DIR}/../install.sh"
if ! grep -Fq 'dbbridge_stop_service_safely dbbridge' "$source_installer"; then echo "source installer does not verify stop after failed health check" >&2; exit 1; fi
if ! grep -Fq '无法禁用 DBBridge 服务' "$source_installer"; then echo "source uninstaller ignores disable failure" >&2; exit 1; fi
release_installer="${SCRIPT_DIR}/install.sh"
if ! grep -Fq 'dbbridge_stop_service_safely dbbridge' "$release_installer"; then echo "release installer does not verify service stop before restarting" >&2; exit 1; fi
if ! grep -Fq '拒绝覆盖正在使用的程序文件' "$release_installer"; then echo "release rollback does not fail closed while service remains active" >&2; exit 1; fi
if ! grep -Fq '服务未通过 HTTP 健康检查，安装将回滚' "$release_installer"; then echo "release installer health failure is not wired to rollback" >&2; exit 1; fi
uninstaller="${SCRIPT_DIR}/uninstall.sh"
if ! grep -Fq 'dbbridge_stop_service_safely dbbridge' "$uninstaller"; then echo "uninstaller does not use verified service stop" >&2; exit 1; fi
if ! grep -Fq 'if ! systemctl disable dbbridge; then' "$uninstaller"; then echo "uninstaller ignores disable failure" >&2; exit 1; fi
echo "installer safety tests passed"
