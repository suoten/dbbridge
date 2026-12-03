<script lang="ts" setup>
import { ref, onMounted, onUnmounted, nextTick, computed } from 'vue'
import {
  Activity,
  CheckCircle2,
  Clock,
  Database,
  Hash,
  Loader2,
  Trash2,
  Terminal,
  Info,
  AlertTriangle,
  XCircle,
  Ban,
  Copy,
  Check,
} from '@lucide/vue'
import * as api from '../api'

interface ProgressInfo {
  phase: string
  currentTable: string
  processedRows: number
  totalRows: number
  tablesCompleted: number
  tablesTotal: number
  percent: number
  elapsed: string
  remaining?: string
}

interface LogEntry {
  time: string
  level: string
  table?: string
  message: string
}

const progress = ref<ProgressInfo | null>(null)
const logs = ref<LogEntry[]>([])
const logContainer = ref<HTMLElement | null>(null)
const cancelling = ref(false)

let unlistenProgress: (() => void) | null = null
let unlistenLog: (() => void) | null = null

const isDone = computed(() => progress.value?.phase === 'done' || progress.value?.phase === 'cancelled')
const isRunning = computed(() => progress.value && !isDone.value)

// 环形进度 SVG 计算
const circumference = 2 * Math.PI * 42
const strokeDashoffset = computed(() => {
  if (!progress.value) return circumference
  return circumference - (progress.value.percent / 100) * circumference
})

// 日志条数上限：大数据量迁移的行级日志会持续增长，封顶防止内存无限膨胀
const MAX_LOGS = 500

onMounted(async () => {
  // 事件桥接：桌面模式走 Wails 事件推送，Web 模式内部轮询 /api/progress
  unlistenProgress = api.onMigrationProgress((info: ProgressInfo) => {
    progress.value = info
    // 迁移结束（done 或中断后停止推送）时复位取消按钮状态
    if (info.phase === 'done') {
      cancelling.value = false
    }
  })
  unlistenLog = api.onMigrationLog((entry: LogEntry) => {
    logs.value.push(entry)
    if (logs.value.length > MAX_LOGS) {
      logs.value.splice(0, logs.value.length - MAX_LOGS)
    }
    nextTick(() => {
      if (logContainer.value) {
        logContainer.value.scrollTop = logContainer.value.scrollHeight
      }
    })
  })
})

onUnmounted(() => {
  if (unlistenProgress) unlistenProgress()
  if (unlistenLog) unlistenLog()
})

function clearLogs() {
  logs.value = []
  progress.value = null
  cancelling.value = false
}

// 复制状态提示：copiedKey 为 'all'（复制全部）或日志条目索引，2 秒后自动复位
const copiedKey = ref<string | number | null>(null)
let copiedTimer: ReturnType<typeof setTimeout> | null = null

function markCopied(key: string | number) {
  copiedKey.value = key
  if (copiedTimer) clearTimeout(copiedTimer)
  copiedTimer = setTimeout(() => { copiedKey.value = null }, 2000)
}

function formatEntry(entry: LogEntry): string {
  const table = entry.table ? `[${entry.table}] ` : ''
  return `${entry.time} [${entry.level}] ${table}${entry.message}`
}

// 复制单条日志（长错误信息不再依赖悬停，点击即可复制到剪贴板）
async function copyEntry(entry: LogEntry, i: number) {
  try {
    await navigator.clipboard.writeText(formatEntry(entry))
    markCopied(i)
  } catch {
    // 剪贴板权限拒绝时静默失败，不影响主流程
  }
}

// 复制全部日志（含被界面 MAX_LOGS 截断前的所有已接收条目）
async function copyAllLogs() {
  try {
    const text = logs.value.map(formatEntry).join('\n')
    await navigator.clipboard.writeText(text)
    markCopied('all')
  } catch {
    // 同上
  }
}

// 取消当前迁移任务（后端通过 context 中断所有进行中的查询）
async function cancelMigration() {
  if (cancelling.value) return
  cancelling.value = true
  // 立即给用户反馈：取消已受理，正在中断当前批次（大表单批可能耗时较长）
  logs.value.push({
    time: new Date().toLocaleTimeString('zh-CN', { hour12: false }),
    level: 'WARN',
    table: '',
    message: '已发送取消请求，正在中断当前批次；已迁移的数据会被保留，稍后可在历史记录中查看结果',
  })
  logsScrollToBottom()
  // 取消受理轮询：迁移真正停止（后端不再 running）时立即切换 UI 到完成态，
  // 不必等迁移 HTTP 请求返回（中断长查询可能需要数十秒）
  pollCancelDone()
  try {
    await api.CancelMigration()
  } catch {
    // 取消失败也复位按钮，允许用户重试
    cancelling.value = false
  }
  // 正常情况下由 done 进度事件复位；若后端已停止推送事件（如无进行中任务），
  // 兜底复位避免按钮永久禁用
  setTimeout(() => { cancelling.value = false }, 3000)
}

// pollCancelDone 取消受理后轮询迁移状态：停止时插入完成日志并复位按钮
function pollCancelDone() {
  const timer = setInterval(async () => {
    try {
      const running = await api.GetMigrationRunning()
      if (!running) {
        clearInterval(timer)
        cancelling.value = false
        logs.value.push({
          time: new Date().toLocaleTimeString('zh-CN', { hour12: false }),
          level: 'INFO',
          table: '',
          message: '迁移已取消。可在「历史记录」中查看每张表的实际迁移行数；已迁移数据保留在目标库（下次重跑由先删后建/备份机制接管）',
        })
        logsScrollToBottom()
        if (progress.value) progress.value = { ...progress.value, phase: 'cancelled' }
      }
    } catch {
      // 状态查询失败静默跳过，下个周期重试
    }
  }, 2000)
  // 最长轮询 10 分钟自动停止（防泄漏：极端情况下取消永不完成也停止轮询）
  setTimeout(() => clearInterval(timer), 10 * 60 * 1000)
}

// logsScrollBottom 日志区滚动到底部（复用日志推送的滚动逻辑）
function logsScrollToBottom() {
  nextTick(() => {
    if (logContainer.value) {
      logContainer.value.scrollTop = logContainer.value.scrollHeight
    }
  })
}

const phaseConfig: Record<string, { label: string; color: string; icon: any }> = {
  parsing: { label: '解析中', color: '#f59e0b', icon: Activity },
  structure: { label: '迁移结构', color: '#3b82f6', icon: Database },
  data: { label: '迁移数据', color: '#8b5cf6', icon: Database },
  verifying: { label: '校验中', color: '#06b6d4', icon: CheckCircle2 },
  done: { label: '完成', color: '#10b981', icon: CheckCircle2 },
  cancelled: { label: '已取消', color: '#64748b', icon: XCircle },
}

function getPhaseInfo(phase: string) {
  return phaseConfig[phase] || { label: phase, color: '#64748b', icon: Info }
}

function formatNumber(n: number): string {
  return n.toLocaleString()
}

function logIcon(level: string) {
  switch (level.toLowerCase()) {
    case 'error': return XCircle
    case 'warn': return AlertTriangle
    default: return Info
  }
}

function logColor(level: string): string {
  switch (level.toLowerCase()) {
    case 'error': return 'var(--color-danger)'
    case 'warn': return 'var(--color-warning)'
    default: return 'var(--color-info)'
  }
}
</script>

<template>
  <div class="progress-panel">
    <!-- ====== Progress Section ====== -->
    <div class="progress-section card" v-if="progress">
      <div class="progress-layout">
        <!-- Circular Progress -->
        <div class="circular-progress">
          <svg width="100" height="100" viewBox="0 0 100 100">
            <!-- Track -->
            <circle
              cx="50" cy="50" r="42"
              fill="none"
              stroke="var(--color-border)"
              stroke-width="6"
            />
            <!-- Progress arc -->
            <circle
              cx="50" cy="50" r="42"
              fill="none"
              :stroke="isDone ? 'var(--color-success)' : 'var(--color-primary)'"
              stroke-width="6"
              stroke-linecap="round"
              :stroke-dasharray="circumference"
              :stroke-dashoffset="strokeDashoffset"
              transform="rotate(-90 50 50)"
              class="progress-arc"
            />
          </svg>
          <div class="circular-center">
            <!-- 保留两位小数：99.7% 四舍五入成 100% 会让用户误以为迁移已完成；
                 总行数未知（0）时无法计算百分比，显示已处理行数避免误导性的 0.00% -->
            <span v-if="progress.totalRows > 0" class="circular-percent">{{ progress.percent.toFixed(2) }}<small>%</small></span>
            <span v-else class="circular-percent">{{ formatNumber(progress.processedRows) }}<small> 行</small></span>
            <span class="circular-phase">{{ getPhaseInfo(progress.phase).label }}</span>
          </div>
        </div>

        <!-- Stats Grid -->
        <!-- 当前表横幅：全宽完整显示长表名（雷诺反馈截断不明确） -->
        <div class="current-table-banner" v-if="progress.currentTable" :title="progress.currentTable">
          <Activity :size="14" class="banner-icon" />
          <span class="banner-label">当前表</span>
          <span class="banner-name">{{ progress.currentTable }}</span>
        </div>
        <div class="progress-stats-grid">
          <div class="stat-item">
            <div class="stat-icon table"><Database :size="16" /></div>
            <div class="stat-body">
              <span class="stat-value">{{ progress.tablesCompleted }} / {{ progress.tablesTotal }}</span>
              <span class="stat-label">表进度</span>
            </div>
          </div>
          <div class="stat-item">
            <div class="stat-icon row"><Hash :size="16" /></div>
            <div class="stat-body">
              <span class="stat-value">{{ formatNumber(progress.processedRows) }}</span>
              <span class="stat-label">已处理行</span>
            </div>
          </div>
          <div class="stat-item">
            <div class="stat-icon time"><Clock :size="16" /></div>
            <div class="stat-body">
              <span class="stat-value">{{ progress.elapsed }}</span>
              <span class="stat-label">耗时</span>
            </div>
          </div>
        </div>
      </div>

      <!-- Remaining time bar / Cancel -->
      <div class="remaining-bar" v-if="isRunning">
        <template v-if="progress.remaining">
          <Loader2 :size="13" class="animate-spin" />
          <span>预计剩余 {{ progress.remaining }}</span>
        </template>
        <!-- 增量基线等无总行数场景：没有剩余时间预估，但取消按钮必须始终可见 -->
        <span v-else class="remaining-unknown">任务运行中...</span>
        <button
          class="btn btn-danger btn-sm cancel-btn"
          :disabled="cancelling"
          @click="cancelMigration"
          title="中断当前迁移任务"
        >
          <Ban :size="13" />
          {{ cancelling ? '正在取消...' : '取消迁移' }}
        </button>
      </div>
      <div class="done-bar" v-if="isDone">
        <CheckCircle2 :size="16" />
        <span>迁移完成</span>
      </div>
    </div>

    <!-- Waiting State -->
    <div class="waiting-state card" v-if="!progress">
      <Terminal :size="40" class="waiting-icon" />
      <p>等待开始迁移...</p>
      <span class="waiting-hint">切换到"选择表"页面配置并启动迁移</span>
    </div>

    <!-- ====== Log Section ====== -->
    <div class="log-section card">
      <div class="log-header">
<div class="log-title">
<Terminal :size="16" />
<span>迁移日志</span>
<span class="log-count" v-if="logs.length > 0">{{ logs.length }} 条</span>
</div>
<div class="log-actions">
<button class="btn btn-ghost btn-sm" @click="copyAllLogs" v-if="logs.length > 0" :title="'复制全部日志到剪贴板'">
<Check :size="13" v-if="copiedKey === 'all'" />
<Copy :size="13" v-else />
{{ copiedKey === 'all' ? '已复制' : '复制全部' }}
</button>
<button class="btn btn-ghost btn-sm" @click="clearLogs" v-if="logs.length > 0">
<Trash2 :size="13" />
清空
</button>
</div>
      </div>
      <div class="log-container" ref="logContainer">
<div
v-for="(entry, i) in logs"
:key="i"
class="log-entry"
:class="entry.level.toLowerCase()"
:title="'点击复制这条日志'"
@click="copyEntry(entry, i)"
>
<component :is="logIcon(entry.level)" :size="13" class="log-icon" :style="{ color: logColor(entry.level) }" />
<span class="log-time">{{ entry.time }}</span>
<span v-if="entry.table" class="log-table">[{{ entry.table }}]</span>
<span class="log-message">{{ entry.message }}</span>
<Check :size="13" v-if="copiedKey === i" class="log-copied" />
</div>
        <div v-if="logs.length === 0" class="log-empty">
          <Terminal :size="28" class="empty-icon" />
          <p>暂无日志</p>
          <span>开始迁移后将显示实时日志</span>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.progress-panel {
  display: flex;
  flex-direction: column;
  gap: 16px;
  height: 100%;
  min-height: 0;
}

/* ====== Progress Section ====== */
.progress-section {
  padding: 20px;
  flex-shrink: 0;
}

.progress-layout {
  display: flex;
  gap: 24px;
  align-items: center;
}

.circular-progress {
  position: relative;
  width: 100px;
  height: 100px;
  flex-shrink: 0;
}

.progress-arc {
  transition: stroke-dashoffset 0.4s ease, stroke 0.3s ease;
}

.circular-center {
  position: absolute;
  top: 0; left: 0; right: 0; bottom: 0;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
}

.circular-percent {
  font-size: 22px;
  font-weight: 700;
  color: var(--color-text);
  font-family: var(--font-mono);
  line-height: 1;
}

.circular-percent small {
  font-size: 12px;
  color: var(--color-text-secondary);
  font-weight: 500;
}

.circular-phase {
  font-size: 10px;
  color: var(--color-text-secondary);
  margin-top: 4px;
}

.progress-stats-grid {
  display: grid;
  grid-template-columns: repeat(2, 1fr);
  gap: 12px;
  flex: 1;
}

.stat-item {
  display: flex;
  align-items: center;
  gap: 10px;
}

.stat-icon {
  width: 32px;
  height: 32px;
  border-radius: var(--radius-sm);
  display: flex;
  align-items: center;
  justify-content: center;
  flex-shrink: 0;
}

.stat-icon.current { background: var(--color-primary-light); color: var(--color-primary); }
.stat-icon.table { background: var(--color-info-light); color: var(--color-info); }
.stat-icon.row { background: var(--color-warning-light); color: var(--color-warning); }
.stat-icon.time { background: var(--color-success-light); color: var(--color-success); }

.stat-body {
  display: flex;
  flex-direction: column;
  overflow: hidden;
}

.stat-value {
  font-size: 14px;
  font-weight: 600;
  color: var(--color-text);
  font-family: var(--font-mono);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

/* 当前表横幅：全宽完整显示，不截断 */
.current-table-banner {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 8px 14px;
  margin-bottom: 12px;
  background: var(--color-primary-light);
  border: 1px solid var(--color-border);
  border-radius: var(--radius-md);
  overflow: hidden;
}

.banner-icon {
  color: var(--color-primary);
  flex-shrink: 0;
}

.banner-label {
  font-size: 12px;
  color: var(--color-text-secondary);
  flex-shrink: 0;
}

.banner-name {
  font-family: var(--font-mono);
  font-size: 13px;
  font-weight: 600;
  color: var(--color-text);
  word-break: break-all;
  line-height: 1.4;
}

.stat-label {
  font-size: 11px;
  color: var(--color-text-secondary);
}

/* Remaining / Done bar */
.remaining-unknown {
  font-size: 12px;
  color: var(--color-text-tertiary);
}

.remaining-bar {
  display: flex;
  align-items: center;
  gap: 6px;
  margin-top: 14px;
  padding: 8px 14px;
  background: var(--color-primary-light);
  color: var(--color-primary);
  border-radius: var(--radius-sm);
  font-size: 12px;
  font-weight: 500;
}

.cancel-btn {
  margin-left: auto;
  flex-shrink: 0;
}

.done-bar {
  display: flex;
  align-items: center;
  gap: 6px;
  margin-top: 14px;
  padding: 8px 14px;
  background: var(--color-success-light);
  color: var(--color-success);
  border-radius: var(--radius-sm);
  font-size: 13px;
  font-weight: 600;
}

/* ====== Waiting State ====== */
.waiting-state {
  padding: 40px 20px;
  text-align: center;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 10px;
  flex-shrink: 0;
}

.waiting-icon {
  color: var(--color-border);
}

.waiting-state p {
  font-size: 15px;
  font-weight: 600;
  color: var(--color-text-secondary);
}

.waiting-hint {
  font-size: 12px;
  color: var(--color-text-tertiary);
}

/* ====== Log Section ====== */
.log-section {
  flex: 1;
  display: flex;
  flex-direction: column;
  min-height: 220px; /* 报告出现时保底高度，避免日志区被压缩到不可见 */
  overflow: hidden;
}

.log-header {
display: flex;
justify-content: space-between;
align-items: center;
padding: 10px 16px;
border-bottom: 1px solid var(--color-border);
flex-shrink: 0;
}

.log-actions {
display: flex;
gap: 6px;
align-items: center;
}

.log-title {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 13px;
  font-weight: 600;
  color: var(--color-text);
}

.log-count {
  font-size: 11px;
  color: var(--color-text-tertiary);
  background: var(--color-bg);
  padding: 1px 8px;
  border-radius: 10px;
}

.log-container {
  flex: 1;
  overflow-y: auto;
  padding: 8px 16px;
  font-family: var(--font-mono);
  font-size: 12px;
  line-height: 1.9;
}

.log-entry {
display: flex;
align-items: flex-start;
gap: 6px;
white-space: pre-wrap; /* 长错误信息换行完整显示，不再依赖悬停 */
word-break: break-all;
padding: 1px 0;
cursor: pointer;
border-radius: 3px;
}

.log-entry:hover {
background: var(--color-bg-hover, rgba(128, 128, 128, 0.1));
}

.log-copied {
color: var(--color-success, #10b981);
flex-shrink: 0;
align-self: center;
}

.log-icon {
  flex-shrink: 0;
  margin-top: 3px;
}

.log-time {
  color: var(--color-text-tertiary);
  flex-shrink: 0;
}

.log-table {
  color: var(--color-text-secondary);
  flex-shrink: 0;
}

.log-message {
color: var(--color-text);
overflow-wrap: anywhere; /* 长错误信息换行完整显示，不再依赖悬停 */
}

.log-entry.error .log-message {
  color: var(--color-danger);
}

.log-entry.warn .log-message {
  color: var(--color-warning);
}

.log-empty {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 6px;
  padding: 32px;
  color: var(--color-text-tertiary);
}

.empty-icon {
  color: var(--color-border);
}

.log-empty p {
  font-size: 13px;
  font-weight: 500;
}

.log-empty span {
  font-size: 11px;
}

/* Animations */
.animate-spin {
  animation: spin 1s linear infinite;
}

/* ====== 响应式 ====== */

/* ≤560px：进度区纵向堆叠，日志允许横向滚动 */
@media (max-width: 560px) {
  .progress-layout {
    flex-direction: column;
    align-items: stretch;
  }

  .circular-progress {
    margin: 0 auto;
  }

  .log-container {
    overflow-x: auto;
  }
}
</style>
