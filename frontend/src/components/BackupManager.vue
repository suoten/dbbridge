<script lang="ts" setup>
import { ref, computed, onMounted } from 'vue'
import {
  Archive,
  History,
  RotateCcw,
  Trash2,
  RefreshCw,
  CheckCircle2,
  XCircle,
  Loader2,
  Database,
  AlertTriangle,
} from '@lucide/vue'
import type { ConnectionConfig } from './ConnectionForm.vue'
import * as api from '../api'

const props = defineProps<{
  targetConfig: ConnectionConfig
  initialBackups?: { backupTable: string; originalTable: string }[]
}>()

const emit = defineEmits<{
  'restored': [table: string]
}>()

interface BackupItem {
  backupName: string
  originalName: string
  selected: boolean
}

const backups = ref<BackupItem[]>([])
const auditRecords = ref<api.BackupAuditRecord[]>([])
const auditAction = ref('')
const auditStatus = ref('')
const auditLoading = ref(false)
const auditMessage = ref('')
const loading = ref(false)
const actionLoading = ref<string | null>(null) // 正在操作的备份表名
const message = ref<{ type: 'success' | 'error' | 'info'; text: string } | null>(null)

const hasBackups = computed(() => backups.value.length > 0)
const selectedBackups = computed(() => backups.value.filter(b => b.selected))

async function loadBackups(keepMsg = false) {
  loading.value = true
  // keepMsg：回滚/删除后刷新列表时保留操作结果提示，否则成功提示会被清空
  if (!keepMsg) message.value = null
  try {
    const result = await api.GetBackupTables(props.targetConfig)
    if (result.success) {
      backups.value = (result.tables || []).map((t: any) => ({
        backupName: t.backupName,
        originalName: t.originalName,
        selected: false,
      }))
      if (result.warning) {
        message.value = { type: 'info', text: `备份列表已读取，但后续清理出现警告: ${result.warning}` }
      }
    } else {
      message.value = { type: 'error', text: result.error || '加载备份列表失败' }
    }
  } catch (e: any) {
    message.value = { type: 'error', text: e?.message || String(e) }
  } finally {
    loading.value = false
  }
}

async function loadAudit() {
  auditLoading.value = true
  auditMessage.value = ''
  try {
    auditRecords.value = await api.GetBackupAudit(auditAction.value, auditStatus.value)
  } catch (e: any) {
    auditMessage.value = e?.message || '读取审计记录失败'
  } finally {
    auditLoading.value = false
  }
}

async function clearAudit() {
  if (!auditRecords.value.length) return
  if (!window.confirm('确定清空全部备份操作审计记录吗？此操作不可撤销。')) return
  auditLoading.value = true
  auditMessage.value = ''
  try {
    const result = await api.ClearBackupAudit()
    if (!result.success) throw new Error(result.error || '清空审计记录失败')
    auditRecords.value = []
    auditAction.value = ''
    auditStatus.value = ''
    auditMessage.value = '审计记录已清空'
  } catch (e: any) {
    auditMessage.value = e?.message || '清空审计记录失败'
  } finally {
    auditLoading.value = false
  }
}

function selectAll() {
  backups.value.forEach(b => (b.selected = true))
}

function deselectAll() {
  backups.value.forEach(b => (b.selected = false))
}

async function restoreOne(backup: BackupItem) {
  actionLoading.value = backup.backupName
  message.value = null
  try {
    const req = {
      connection: props.targetConfig,
      backupName: backup.backupName,
    }
    const result = await api.RestoreTable(req)
    if (result.success) {
      message.value = result.warning
        ? { type: 'info', text: `数据已恢复: ${backup.originalName}。但后续清理出现警告: ${result.warning}` }
        : { type: 'success', text: `已回滚: ${backup.originalName}（从 ${backup.backupName} 恢复）` }
      emit('restored', backup.originalName)
      await loadBackups(true)
    } else {
      message.value = { type: 'error', text: result.error || '回滚失败' }
    }
  } catch (e: any) {
    message.value = { type: 'error', text: e?.message || String(e) }
  } finally {
    actionLoading.value = null
    await loadAudit()
  }
}

async function restoreSelected() {
  if (selectedBackups.value.length === 0) return
  actionLoading.value = '__batch__'
  message.value = null
  try {
    const req = {
      connection: props.targetConfig,
      backupNames: selectedBackups.value.map(b => b.backupName),
    }
    const result = await api.RestoreAllTables(req)
    const total = selectedBackups.value.length
    const cancelledCount = result.cancelledCount ?? 0
    const details = [
      result.failedItems?.length ? `失败: ${result.failedItems.join(', ')}` : '',
      result.cancelledItems?.length ? `已取消: ${result.cancelledItems.join(', ')}` : '',
      result.warnings?.length ? `已恢复但清理警告: ${result.warnings.join(', ')}` : '',
    ].filter(Boolean).join('；')
    if (result.failedCount === 0 && cancelledCount === 0 && !result.warnings?.length) {
      message.value = { type: 'success', text: `全部回滚成功: ${result.successCount} 张表已恢复` }
    } else {
      message.value = {
        // 仅取消或清理警告不代表数据恢复失败；只有实际失败项才使用错误态。
        type: result.failedCount > 0 ? 'error' : 'info',
        text: `回滚完成 ${result.successCount}/${total} 张，失败 ${result.failedCount} 张，取消 ${cancelledCount} 张。 ${details}`,
      }
    }
    for (const originalName of result.restoredItems ?? []) {
      emit('restored', originalName)
    }
    await loadBackups(true)
  } catch (e: any) {
    message.value = { type: 'error', text: e?.message || String(e) }
  } finally {
    actionLoading.value = null
    await loadAudit()
  }
}

async function deleteOne(backup: BackupItem) {
  actionLoading.value = backup.backupName
  message.value = null
  try {
    const req = {
      connection: props.targetConfig,
      backupName: backup.backupName,
    }
    const result = await api.DeleteBackup(req)
    if (result.success) {
      message.value = result.warning
        ? {
            type: 'info',
            text: `已删除备份表: ${backup.backupName}。但后续清理出现警告: ${result.warning}`,
          }
        : {
            type: 'success',
            text: `已删除备份表: ${backup.backupName}`,
          }
      await loadBackups(true)
    } else {
      message.value = { type: 'error', text: result.error || '删除失败' }
    }
  } catch (e: any) {
    message.value = { type: 'error', text: e?.message || String(e) }
  } finally {
    actionLoading.value = null
    await loadAudit()
  }
}

onMounted(() => {
  void loadAudit()
  // 如果有初始备份数据（来自迁移报告），直接展示
  if (props.initialBackups && props.initialBackups.length > 0) {
    backups.value = props.initialBackups.map(b => ({
      backupName: b.backupTable,
      originalName: b.originalTable,
      selected: false,
    }))
  } else {
    // 没有初始备份时自动加载
    loadBackups()
  }
})
</script>

<template>
  <div class="backup-manager">
    <div class="bm-header">
      <div class="bm-title">
        <Archive :size="18" />
        <span>备份与回滚</span>
        <span class="bm-count" v-if="backups.length > 0">{{ backups.length }} 个备份</span>
      </div>
      <button class="btn btn-ghost btn-sm" @click="loadBackups()" :disabled="loading">
        <Loader2 v-if="loading" :size="14" class="animate-spin" />
        <RefreshCw v-else :size="14" />
        刷新
      </button>
    </div>

    <!-- 消息提示 -->
    <Transition name="fade">
      <div v-if="message" class="bm-message" :class="message.type">
        <component
          :is="message.type === 'success' ? CheckCircle2 : message.type === 'error' ? XCircle : AlertTriangle"
          :size="15"
        />
        <span>{{ message.text }}</span>
      </div>
    </Transition>

    <!-- 备份列表 -->
    <div class="bm-list" v-if="hasBackups">
      <div class="bm-toolbar">
        <button class="btn btn-ghost btn-sm" @click="selectAll">全选</button>
        <button class="btn btn-ghost btn-sm" @click="deselectAll">取消</button>
        <span class="bm-selected-count" v-if="selectedBackups.length > 0">
          已选 {{ selectedBackups.length }} 个
        </span>
        <button
          class="btn btn-secondary btn-sm bm-batch-btn"
          @click="restoreSelected"
          :disabled="selectedBackups.length === 0 || actionLoading === '__batch__'"
        >
          <Loader2 v-if="actionLoading === '__batch__'" :size="14" class="animate-spin" />
          <RotateCcw v-else :size="14" />
          批量回滚
        </button>
      </div>

      <div class="bm-items">
        <div
          v-for="b in backups"
          :key="b.backupName"
          class="bm-item"
          :class="{ selected: b.selected }"
        >
          <label class="bm-item-check">
            <input type="checkbox" v-model="b.selected" />
          </label>
          <div class="bm-item-icon"><Database :size="15" /></div>
          <div class="bm-item-body">
            <span class="bm-item-original">{{ b.originalName }}</span>
            <span class="bm-item-backup">← {{ b.backupName }}</span>
          </div>
          <div class="bm-item-actions">
            <button
              class="btn btn-secondary btn-sm"
              @click="restoreOne(b)"
              :disabled="actionLoading !== null"
            >
              <Loader2 v-if="actionLoading === b.backupName" :size="13" class="animate-spin" />
              <RotateCcw v-else :size="13" />
              回滚
            </button>
            <button
              class="btn btn-ghost btn-sm bm-delete-btn"
              @click="deleteOne(b)"
              :disabled="actionLoading !== null"
            >
              <Trash2 :size="13" />
            </button>
          </div>
        </div>
      </div>
    </div>

    <!-- 备份操作审计 -->
    <section class="bm-audit">
      <div class="bm-audit-heading">
        <div class="bm-title"><History :size="16" /><span>备份操作记录</span><span class="bm-count">{{ auditRecords.length }} 条</span></div>
        <div class="bm-audit-actions">
          <button class="btn btn-ghost btn-sm" @click="loadAudit" :disabled="auditLoading">
            <Loader2 v-if="auditLoading" :size="13" class="animate-spin" />
            <RefreshCw v-else :size="13" />刷新
          </button>
          <button class="btn btn-ghost btn-sm bm-delete-btn" @click="clearAudit" :disabled="auditLoading || !auditRecords.length">
            <Trash2 :size="13" />清空
          </button>
        </div>
      </div>
      <div class="bm-audit-filters">
        <select v-model="auditAction" @change="loadAudit" aria-label="按操作类型筛选">
          <option value="">全部操作</option>
          <option value="restore">恢复备份</option>
          <option value="restore_batch">批量恢复</option>
          <option value="delete_backup">删除备份</option>
        </select>
        <select v-model="auditStatus" @change="loadAudit" aria-label="按操作结果筛选">
          <option value="">全部结果</option>
          <option value="success">成功</option>
          <option value="warning">成功（有警告）</option>
          <option value="partial">部分完成</option>
          <option value="failed">失败</option>
        </select>
      </div>
      <p v-if="auditMessage" class="bm-audit-message">{{ auditMessage }}</p>
      <div v-if="auditLoading && !auditRecords.length" class="bm-audit-empty">正在加载操作记录…</div>
      <div v-else-if="!auditRecords.length" class="bm-audit-empty">没有符合条件的操作记录</div>
      <div v-for="record in auditRecords" :key="record.id" class="bm-audit-item">
        <div class="bm-audit-main">
          <strong>{{ record.action === 'delete_backup' ? '删除备份' : record.action === 'restore_batch' ? '批量恢复' : '恢复备份' }}</strong>
          <span>{{ record.backupName }}</span>
        </div>
        <div class="bm-audit-meta">
          <span>{{ record.databaseType }} · {{ record.host }} · {{ record.database }}</span>
          <span>{{ new Date(record.createdAt).toLocaleString() }}</span>
        </div>
        <div class="bm-audit-result" :class="record.status">{{ record.status === 'success' ? '成功' : record.status === 'warning' ? '成功（有警告）' : record.status === 'partial' ? '部分完成' : '失败' }}<span v-if="record.details"> · {{ record.details }}</span></div>
      </div>
    </section>

    <!-- 空状态 -->
    <div class="bm-empty" v-if="!hasBackups && !loading">
      <Archive :size="36" class="bm-empty-icon" />
      <p>暂无备份表</p>
      <span>迁移时开启备份后，备份的表会显示在这里</span>
    </div>
  </div>
</template>

<style scoped>
.backup-manager {
  background: var(--color-surface);
  border-radius: var(--radius-lg);
  border: 1px solid var(--color-border);
  overflow: hidden;
}

.bm-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 12px 18px;
  border-bottom: 1px solid var(--color-border);
}

.bm-title {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 14px;
  font-weight: 600;
  color: var(--color-text);
}

.bm-count {
  font-size: 11px;
  color: var(--color-text-tertiary);
  background: var(--color-bg);
  padding: 2px 8px;
  border-radius: 10px;
}

/* Message */
.bm-message {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 10px 18px;
  font-size: 13px;
}

.bm-message.success {
  background: var(--color-success-light);
  color: var(--color-success);
}

.bm-message.error {
  background: var(--color-danger-light);
  color: var(--color-danger);
}

.bm-message.info {
  background: var(--color-info-light);
  color: var(--color-info);
}

/* List */
.bm-list {
  padding: 0;
}

.bm-toolbar {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 8px 18px;
  border-bottom: 1px solid var(--color-border-light);
  background: var(--color-bg);
}

.bm-selected-count {
  font-size: 12px;
  color: var(--color-primary);
  font-weight: 600;
}

.bm-batch-btn {
  margin-left: auto;
}

.bm-items {
  max-height: 320px;
  overflow-y: auto;
}

.bm-item {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 10px 18px;
  border-bottom: 1px solid var(--color-border-light);
  transition: background var(--transition-fast);
}

.bm-item:hover {
  background: var(--color-surface-hover);
}

.bm-item.selected {
  background: var(--color-primary-light);
}

.bm-item-check input {
  width: 16px;
  height: 16px;
  cursor: pointer;
  accent-color: var(--color-primary);
}

.bm-item-icon {
  color: var(--color-text-tertiary);
  display: flex;
  flex-shrink: 0;
}

.bm-item.selected .bm-item-icon {
  color: var(--color-primary);
}

.bm-item-body {
  display: flex;
  flex-direction: column;
  flex: 1;
  min-width: 0;
}

.bm-item-original {
  font-size: 13px;
  font-weight: 600;
  color: var(--color-text);
  font-family: var(--font-mono);
}

.bm-item-backup {
  font-size: 11px;
  color: var(--color-text-tertiary);
  font-family: var(--font-mono);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.bm-item-actions {
  display: flex;
  gap: 4px;
  flex-shrink: 0;
}

.bm-delete-btn {
  color: var(--color-danger);
}

.bm-delete-btn:hover {
  background: var(--color-danger-light);
}

.bm-audit {
  border-top: 1px solid var(--color-border);
  padding: 14px 18px 16px;
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.bm-audit-heading,
.bm-audit-actions,
.bm-audit-filters {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  flex-wrap: wrap;
}

.bm-audit-filters select {
  min-width: 130px;
  padding: 6px 9px;
  border: 1px solid var(--color-border);
  border-radius: var(--radius-md);
  background: var(--color-surface);
  color: var(--color-text);
  font-size: 12px;
}

.bm-audit-empty,
.bm-audit-message {
  padding: 8px 2px;
  font-size: 12px;
  color: var(--color-text-tertiary);
}

.bm-audit-message { color: var(--color-info); }

.bm-audit-item {
  padding: 9px 10px;
  border: 1px solid var(--color-border-light);
  border-radius: var(--radius-md);
  background: var(--color-bg);
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.bm-audit-main,
.bm-audit-meta {
  display: flex;
  justify-content: space-between;
  align-items: baseline;
  gap: 12px;
  min-width: 0;
}

.bm-audit-main strong {
  font-size: 12px;
  color: var(--color-text);
  flex-shrink: 0;
}

.bm-audit-main span,
.bm-audit-meta {
  font-size: 11px;
  color: var(--color-text-tertiary);
  overflow-wrap: anywhere;
}

.bm-audit-result {
  font-size: 11px;
  color: var(--color-text-secondary);
  overflow-wrap: anywhere;
}

.bm-audit-result.success { color: var(--color-success); }
.bm-audit-result.warning,
.bm-audit-result.partial { color: var(--color-warning); }
.bm-audit-result.failed { color: var(--color-danger); }

/* Empty */
.bm-empty {
  padding: 36px 20px;
  text-align: center;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 6px;
}

.bm-empty-icon {
  color: var(--color-border);
}

.bm-empty p {
  font-size: 14px;
  font-weight: 600;
  color: var(--color-text-secondary);
}

.bm-empty span {
  font-size: 12px;
  color: var(--color-text-tertiary);
}

/* Animations */
.animate-spin {
  animation: spin 1s linear infinite;
}
</style>
