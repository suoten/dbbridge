<script lang="ts" setup>
import { ref } from 'vue'
import {
  CheckCircle2,
  XCircle,
  Database,
  Clock,
  Hash,
  Layers,
  AlertCircle,
  Table2,
  Archive,
  RotateCcw,
  ShieldCheck,
  Zap,
  Code2,
  FileText,
  FolderOpen,
  Copy,
  Puzzle,
} from '@lucide/vue'
import * as api from '../api'

interface TableReport {
  tableName: string
  rows: number
  status: string
  error?: string
  rollbackError?: string
  duration: string
  backupTable?: string
  rolledBack?: boolean
}

interface BackupInfo {
  originalTable: string
  backupTable: string
  createdAt: string
  restored?: boolean
}

interface MigrationReport {
  startTime: string
  endTime: string
  duration: string
  tablesTotal: number
  tablesSuccess: number
  tablesFailed: number
  tablesCancelled?: number
  totalRows: number
  failedTables?: string[]
  tableDetails: TableReport[]
  backups?: BackupInfo[]
  rollbackCount?: number
  triggersMigrated?: number
  routinesMigrated?: number
  triggerErrors?: string[]
  routineErrors?: string[]
  pluginsMigrated?: number
  pluginErrors?: string[]
  logFile?: string
  cleanupWarnings?: string[]
  warnings?: string[]
  fkErrors?: string[]
  error?: string
}

defineProps<{
  report: MigrationReport | null
}>()

function formatNumber(n: number): string {
  return n.toLocaleString()
}

// 在文件管理器中打开日志文件所在目录（调用后端 OpenInFolder）
async function openLogFile(path: string) {
  try {
    const result = await api.OpenInFolder(path)
    if (result && result.success === false && result.error) {
      // Web 部署模式无法在服务器上打开文件夹，明确提示而不是无声失败
      alert(result.error)
    }
  } catch {
    // 打开失败时用户仍可手动复制路径
  }
}

// 复制日志文件路径
const pathCopied = ref(false)
async function copyLogPath(path: string) {
  try {
    await navigator.clipboard.writeText(path)
    pathCopied.value = true
    setTimeout(() => { pathCopied.value = false }, 2000)
  } catch {
    // 剪贴板权限拒绝时静默失败
  }
}

const statusConfig: Record<string, { label: string; icon: any; color: string; bg: string }> = {
  success: { label: '成功', icon: CheckCircle2, color: 'var(--color-success)', bg: 'var(--color-success-light)' },
  failed: { label: '失败', icon: XCircle, color: 'var(--color-danger)', bg: 'var(--color-danger-light)' },
  cancelled: { label: '已取消', icon: AlertCircle, color: 'var(--color-text-secondary)', bg: 'var(--color-bg)' },
  rolled_back: { label: '已回滚', icon: RotateCcw, color: 'var(--color-warning)', bg: 'var(--color-warning-light)' },
  skipped: { label: '跳过', icon: AlertCircle, color: 'var(--color-text-secondary)', bg: 'var(--color-bg)' },
}

function getStatus(s: string) {
  return statusConfig[s] || statusConfig.skipped
}
</script>

<template>
  <div v-if="report" class="report-panel">
    <div class="details-section" v-if="report.error">
      <div class="details-header">
        <AlertCircle :size="16" />
        <span>迁移未完全完成</span>
      </div>
      <div class="error-list">
        <div class="error-item">
          <AlertCircle :size="12" />
          <span>{{ report.error }}</span>
        </div>
      </div>
    </div>
    <!-- ====== Summary Cards ====== -->
    <div class="summary-grid">
      <div class="summary-card success-card">
        <div class="summary-icon"><CheckCircle2 :size="24" /></div>
        <div class="summary-body">
          <span class="summary-value">{{ report.tablesSuccess }}</span>
          <span class="summary-label">成功表</span>
        </div>
      </div>

      <div class="summary-card" :class="{ 'danger-card': report.tablesFailed > 0 }">
        <div class="summary-icon"><XCircle :size="24" /></div>
        <div class="summary-body">
          <span class="summary-value">{{ report.tablesFailed }}</span>
          <span class="summary-label">失败表</span>
        </div>
      </div>

      <div class="summary-card neutral-card" v-if="report.tablesCancelled && report.tablesCancelled > 0">
        <div class="summary-icon"><AlertCircle :size="24" /></div>
        <div class="summary-body">
          <span class="summary-value">{{ report.tablesCancelled }}</span>
          <span class="summary-label">已取消表</span>
        </div>
      </div>

      <div class="summary-card info-card">
        <div class="summary-icon"><Hash :size="24" /></div>
        <div class="summary-body">
          <span class="summary-value">{{ formatNumber(report.totalRows) }}</span>
          <span class="summary-label">总行数</span>
        </div>
      </div>

      <div class="summary-card neutral-card">
        <div class="summary-icon"><Clock :size="24" /></div>
        <div class="summary-body">
          <span class="summary-value">{{ report.duration }}</span>
          <span class="summary-label">总耗时</span>
        </div>
      </div>

      <div class="summary-card warning-card" v-if="report.rollbackCount && report.rollbackCount > 0">
        <div class="summary-icon"><RotateCcw :size="24" /></div>
        <div class="summary-body">
          <span class="summary-value">{{ report.rollbackCount }}</span>
          <span class="summary-label">已回滚</span>
        </div>
      </div>
      <div class="summary-card info-card" v-else-if="report.backups && report.backups.length > 0">
        <div class="summary-icon"><Archive :size="24" /></div>
        <div class="summary-body">
          <span class="summary-value">{{ report.backups.length }}</span>
          <span class="summary-label">备份表</span>
        </div>
      </div>
    </div>

    <!-- ====== Local Log File ====== -->
    <div class="logfile-bar" v-if="report.logFile">
      <FileText :size="14" />
      <span class="logfile-label">完整日志已保存：</span>
      <span class="logfile-path" :title="report.logFile">{{ report.logFile }}</span>
      <button class="btn btn-ghost btn-sm" @click="openLogFile(report.logFile)" title="打开日志所在文件夹">
        <FolderOpen :size="13" />
        打开位置
      </button>
      <button class="btn btn-ghost btn-sm" @click="copyLogPath(report.logFile)" title="复制日志文件路径">
        <Check :size="13" v-if="pathCopied" />
        <Copy :size="13" v-else />
        {{ pathCopied ? '已复制' : '复制路径' }}
      </button>
    </div>

    <!-- ====== Resource Cleanup Warnings ====== -->
    <div class="details-section" v-if="report.cleanupWarnings && report.cleanupWarnings.length > 0">
      <div class="details-header">
        <AlertCircle :size="16" />
        <span>资源清理警告</span>
      </div>
      <div class="error-list">
        <div class="error-item" v-for="(warning, i) in report.cleanupWarnings" :key="'cleanup-' + i">
          <AlertCircle :size="12" />
          <span>{{ warning }}</span>
        </div>
      </div>
    </div>

    <!-- ====== Migration Warnings ====== -->
    <div class="details-section" v-if="report.warnings && report.warnings.length > 0">
      <div class="details-header">
        <AlertCircle :size="16" />
        <span>迁移警告（需要关注）</span>
      </div>
      <div class="error-list">
        <div class="error-item" v-for="(warning, i) in report.warnings" :key="'warning-' + i">
          <AlertCircle :size="12" />
          <span>{{ warning }}</span>
        </div>
      </div>
    </div>

    <!-- ====== Table Details ====== -->
    <div class="details-section">
      <div class="details-header">
        <Layers :size="16" />
        <span>表迁移详情</span>
      </div>

      <div class="table-card-list">
        <div
          v-for="t in report.tableDetails"
          :key="t.tableName"
          class="table-card"
          :class="t.status"
        >
          <div class="table-card-main">
            <div class="table-card-icon">
              <Table2 :size="16" />
            </div>
            <span class="table-card-name">{{ t.tableName }}</span>
            <span class="table-card-status" :style="{ color: getStatus(t.status).color, background: getStatus(t.status).bg }">
              <component :is="getStatus(t.status).icon" :size="11" />
              {{ getStatus(t.status).label }}
            </span>
          </div>
          <div class="table-card-meta">
            <span class="meta-item">
              <Hash :size="12" />
              {{ formatNumber(t.rows) }} 行
            </span>
            <span class="meta-item">
              <Clock :size="12" />
              {{ t.duration }}
            </span>
            <span class="meta-item backup" v-if="t.backupTable" :class="{ restored: t.rolledBack }">
              <Archive :size="12" />
              {{ t.backupTable }}
            </span>
            <span class="meta-error" v-if="t.error && !t.rolledBack" :title="t.error">
              <AlertCircle :size="12" />
              {{ t.error }}
            </span>
            <span class="meta-rollback-error" v-if="t.rollbackError" :title="t.rollbackError">
              <ShieldCheck :size="12" />
              回滚失败：{{ t.rollbackError }}
            </span>
          </div>
        </div>
      </div>
    </div>

    <!-- ====== Trigger & Routine Migration Results ====== -->
    <div class="details-section" v-if="report.triggersMigrated || report.routinesMigrated || (report.triggerErrors && report.triggerErrors.length > 0) || (report.routineErrors && report.routineErrors.length > 0)">
      <div class="details-header">
        <Zap :size="16" />
        <span>触发器与存储过程迁移</span>
      </div>

      <div class="routine-summary">
        <div class="routine-stat" v-if="report.triggersMigrated !== undefined">
          <Zap :size="14" />
          <span class="routine-stat-label">触发器成功:</span>
          <span class="routine-stat-value success">{{ report.triggersMigrated }}</span>
          <span class="routine-stat-fail" v-if="report.triggerErrors && report.triggerErrors.length > 0">
            失败: {{ report.triggerErrors.length }}
          </span>
        </div>
        <div class="routine-stat" v-if="report.routinesMigrated !== undefined">
          <Code2 :size="14" />
          <span class="routine-stat-label">存储过程成功:</span>
          <span class="routine-stat-value success">{{ report.routinesMigrated }}</span>
          <span class="routine-stat-fail" v-if="report.routineErrors && report.routineErrors.length > 0">
            失败: {{ report.routineErrors.length }}
          </span>
        </div>
      </div>

      <div class="error-list" v-if="report.triggerErrors && report.triggerErrors.length > 0">
        <div class="error-item" v-for="(err, i) in report.triggerErrors" :key="'trig-' + i">
          <AlertCircle :size="12" />
          <span>{{ err }}</span>
        </div>
      </div>
      <div class="error-list" v-if="report.routineErrors && report.routineErrors.length > 0">
        <div class="error-item" v-for="(err, i) in report.routineErrors" :key="'rout-' + i">
          <AlertCircle :size="12" />
          <span>{{ err }}</span>
        </div>
      </div>
    </div>

    <!-- ====== Foreign Key Migration Results ====== -->
    <div class="details-section" v-if="report.fkErrors && report.fkErrors.length > 0">
      <div class="details-header">
        <ShieldCheck :size="16" />
        <span>外键约束补建结果</span>
      </div>
      <div class="error-list">
        <div class="error-item" v-for="(err, i) in report.fkErrors" :key="'fk-' + i">
          <AlertCircle :size="12" />
          <span>{{ err }}</span>
        </div>
      </div>
    </div>

    <!-- ====== 插件（扩展）迁移结果 ====== -->
    <div class="details-section" v-if="report.pluginsMigrated || (report.pluginErrors && report.pluginErrors.length > 0)">
      <div class="details-header">
        <Puzzle :size="16" />
        <span>插件（扩展）迁移</span>
      </div>

      <div class="routine-summary">
        <div class="routine-stat" v-if="report.pluginsMigrated !== undefined">
          <Puzzle :size="14" />
          <span class="routine-stat-label">插件成功:</span>
          <span class="routine-stat-value success">{{ report.pluginsMigrated }}</span>
          <span class="routine-stat-fail" v-if="report.pluginErrors && report.pluginErrors.length > 0">
            失败: {{ report.pluginErrors.length }}
          </span>
        </div>
      </div>

      <div class="error-list" v-if="report.pluginErrors && report.pluginErrors.length > 0">
        <div class="error-item" v-for="(err, i) in report.pluginErrors" :key="'plug-' + i">
          <AlertCircle :size="12" />
          <span>{{ err }}</span>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.report-panel {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

/* ====== Summary Cards ====== */
.summary-grid {
  display: grid;
  grid-template-columns: repeat(4, 1fr);
  gap: 12px;
}

.summary-card {
  display: flex;
  align-items: center;
  gap: 14px;
  padding: 18px 16px;
  border-radius: var(--radius-lg);
  border: 1px solid var(--color-border);
  background: var(--color-surface);
  box-shadow: var(--shadow-sm);
  transition: transform var(--transition-fast);
}

.summary-card:hover {
  transform: translateY(-2px);
  box-shadow: var(--shadow-md);
}

.summary-icon {
  width: 44px;
  height: 44px;
  border-radius: var(--radius-md);
  display: flex;
  align-items: center;
  justify-content: center;
  flex-shrink: 0;
}

.success-card .summary-icon {
  background: var(--color-success-light);
  color: var(--color-success);
}

.danger-card .summary-icon {
  background: var(--color-danger-light);
  color: var(--color-danger);
}

.info-card .summary-icon {
  background: var(--color-info-light);
  color: var(--color-info);
}

.neutral-card .summary-icon {
  background: var(--color-bg);
  color: var(--color-text-secondary);
}

.summary-body {
  display: flex;
  flex-direction: column;
}

.summary-value {
  font-size: 22px;
  font-weight: 700;
  font-family: var(--font-mono);
  color: var(--color-text);
  line-height: 1.2;
}

.success-card .summary-value { color: var(--color-success); }
.danger-card .summary-value { color: var(--color-danger); }

.summary-label {
  font-size: 11px;
  color: var(--color-text-secondary);
  margin-top: 2px;
}

/* ====== Local Log File ====== */
.logfile-bar {
display: flex;
align-items: center;
gap: 8px;
padding: 10px 16px;
background: var(--color-surface);
border-radius: var(--radius-lg);
border: 1px solid var(--color-border);
color: var(--color-text-secondary);
font-size: 13px;
}

.logfile-label {
flex-shrink: 0;
}

.logfile-path {
flex: 1;
min-width: 0;
overflow: hidden;
text-overflow: ellipsis;
white-space: nowrap;
font-family: var(--font-mono);
font-size: 12px;
color: var(--color-text);
}

/* ====== Details ====== */
.details-section {
  background: var(--color-surface);
  border-radius: var(--radius-lg);
  border: 1px solid var(--color-border);
  overflow: hidden;
}

.details-header {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 12px 18px;
  border-bottom: 1px solid var(--color-border);
  font-size: 14px;
  font-weight: 600;
  color: var(--color-text);
}

.table-card-list {
  max-height: 300px;
  overflow-y: auto;
  padding: 8px;
}

.table-card {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 10px 14px;
  border-radius: var(--radius-md);
  margin-bottom: 4px;
  transition: background var(--transition-fast);
}

.table-card:hover {
  background: var(--color-surface-hover);
}

.table-card.failed {
  background: rgba(239, 68, 68, 0.04);
}

.table-card-main {
  display: flex;
  align-items: center;
  gap: 8px;
}

.table-card-icon {
  color: var(--color-text-tertiary);
  display: flex;
}

.table-card.success .table-card-icon {
  color: var(--color-success);
}

.table-card.failed .table-card-icon {
  color: var(--color-danger);
}

.table-card-name {
  font-size: 13px;
  font-weight: 600;
  color: var(--color-text);
  font-family: var(--font-mono);
}

.table-card-status {
  display: inline-flex;
  align-items: center;
  gap: 3px;
  padding: 2px 8px;
  border-radius: 10px;
  font-size: 10px;
  font-weight: 700;
}

.table-card-meta {
  display: flex;
  align-items: center;
  gap: 14px;
}

.meta-item {
  display: flex;
  align-items: center;
  gap: 4px;
  font-size: 12px;
  color: var(--color-text-secondary);
  font-family: var(--font-mono);
}

.meta-error,
.meta-rollback-error {
  display: flex;
  align-items: center;
  gap: 4px;
  font-size: 11px;
  color: var(--color-danger);
  max-width: 240px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.meta-rollback-error { color: var(--color-warning); }

.meta-item.backup {
  color: var(--color-warning);
}

.meta-item.backup.restored {
  color: var(--color-info);
}

/* Warning card (rollback count) */
.warning-card .summary-icon {
  background: var(--color-warning-light);
  color: var(--color-warning);
}

/* ====== Trigger & Routine Results ====== */
.routine-summary {
  display: flex;
  gap: 24px;
  padding: 12px 18px;
}

.routine-stat {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 13px;
  color: var(--color-text-secondary);
}

.routine-stat-label {
  font-weight: 600;
}

.routine-stat-value.success {
  color: var(--color-success);
  font-weight: 700;
  font-family: var(--font-mono);
}

.routine-stat-fail {
  color: var(--color-danger);
  font-size: 12px;
}

.error-list {
  padding: 0 18px 12px;
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.error-item {
  display: flex;
  align-items: flex-start;
  gap: 6px;
  font-size: 12px;
  color: var(--color-danger);
  padding: 6px 10px;
  background: rgba(239, 68, 68, 0.04);
  border-radius: var(--radius-sm);
}

/* ====== 响应式 ====== */

/* ≤1024px：统计卡片降为 2 列 */
@media (max-width: 1024px) {
  .summary-grid {
    grid-template-columns: repeat(2, 1fr);
  }
}

/* ≤560px：明细行允许换行，避免横向溢出 */
@media (max-width: 560px) {
  .table-card {
    flex-wrap: wrap;
    gap: 6px;
  }

  .table-card-meta {
    flex-basis: 100%;
    flex-wrap: wrap;
    gap: 8px;
  }

  .meta-error,
  .meta-rollback-error {
    max-width: 100%;
    white-space: normal;
  }
}

.warning-card .summary-value {
  color: var(--color-warning);
}
</style>
