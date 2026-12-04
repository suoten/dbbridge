<script lang="ts" setup>
import { ref, computed, watch, onMounted } from 'vue'
import {
  Database,
  Plug,
  Table2,
  Rocket,
  CheckCircle2,
  ArrowRight,
  ArrowLeft,
  Search,
  CheckSquare,
  Square,
  Trash2,
  FileWarning,
  Settings2,
  Loader2,
  Building2,
  ShieldCheck,
  RotateCcw,
  Archive,
  History,
  Zap,
  Code2,
  Wand2,
  ClipboardCheck,
  Compass,
  Link2,
  FolderInput,
  HardDrive,
  Puzzle,
  Layers,
  RefreshCw,
  Sparkles,
  Timer,
  ArrowUpCircle,
  Download,
  Briefcase,
} from '@lucide/vue'
import ConnectionForm, { type ConnectionConfig } from './components/ConnectionForm.vue'
import ProgressPanel from './components/ProgressPanel.vue'
import MigrationReport from './components/MigrationReport.vue'
import BackupManager from './components/BackupManager.vue'
import MigrationHistory from './components/MigrationHistory.vue'
import SqlTools from './components/SqlTools.vue'
import DataValidator from './components/DataValidator.vue'
import MigrationGuide from './components/MigrationGuide.vue'
import ConnStrings from './components/ConnStrings.vue'
import ServicePanel from './components/ServicePanel.vue'
import * as api from './api'

type Tab = 'source' | 'tables' | 'migrate' | 'backup' | 'sqltools' | 'validate' | 'guide' | 'connstr' | 'service'

const activeTab = ref<Tab>('source')

const sourceConfig = ref<ConnectionConfig>({
  type: 'mysql',
  host: '127.0.0.1',
  port: 3306,
  username: 'root',
  password: '',
  database: '',
  charset: 'utf8mb4',
})

const targetConfig = ref<ConnectionConfig>({
  type: 'sqlite',
  host: '',
  port: 0,
  username: '',
  password: '',
  database: ':memory:',
})

const sourceTested = ref(false)
const targetTested = ref(false)

const tables = ref<{ name: string; comment?: string; selected: boolean }[]>([])
const loadingTables = ref(false)
const tablesError = ref('')
const tableSearch = ref('')

const filteredTables = computed(() => {
  if (!tableSearch.value) return tables.value
  const q = tableSearch.value.toLowerCase()
  return tables.value.filter(t => t.name.toLowerCase().includes(q) || (t.comment || '').toLowerCase().includes(q))
})

const migrationConfig = ref({
  structureOnly: false,
  dataOnly: false,
  deferIndexes: false, // 数据迁完再建索引：bulk load 提速（多索引大表推荐）
  batchSize: 5000,
  lobBatchSize: 200, // 大字段(LOB)表批量：检测到 LOB 列时生效（默认 200，COPY 流式写入可调大）
  concurrency: 4, // 并发表数：同时迁移几张表（后端上限 8）
  dropIfExists: true,
  ignoreErrors: false,
  backupBefore: true,
  autoRollback: true,
  migrateTriggers: false,
  migrateRoutines: false,
  migratePlugins: false,
  // Schema 映射与表空间（留空时行为与既往版本完全一致）
  schemaDefault: '',
  tablespace: '',
  schemaTables: {} as Record<string, string>,
  // 增量同步（水位线轮询，仅 PG 系 → PG 系生效；''=一次性全量迁移）
  syncMode: '' as '' | 'increment',
  syncOnce: false, // 同步方式：false=持续同步（推荐，每 30 秒一轮）；true=仅同步一轮后停止
  syncIntervalSec: 30, // 持续同步的轮询间隔（秒）；「仅同步一轮」时后端按 0 处理
  incrementColumns: {} as Record<string, string>, // 按表指定增量列；未指定的自动探测
  tableFilters: {} as Record<string, string>, // 按表 WHERE 过滤（源表名 → 条件，如 "created_at >= '2025-01-01'"）
})

// ====== 按表 WHERE 过滤编辑器 ======
const filterTableName = ref('')
const filterExpr = ref('')
const tableFilterList = computed(() => Object.entries(migrationConfig.value.tableFilters))
function addTableFilter() {
  const t = filterTableName.value.trim()
  const f = filterExpr.value.trim()
  if (!t || !f) return
  migrationConfig.value.tableFilters = { ...migrationConfig.value.tableFilters, [t]: f }
  filterTableName.value = ''
  filterExpr.value = ''
}
function removeTableFilter(table: string) {
  const next = { ...migrationConfig.value.tableFilters }
  delete next[table]
  migrationConfig.value.tableFilters = next
}

// PG 系数据库类型（增量同步仅在此组合下可用）
const PG_FAMILY = ['postgres', 'opengauss', 'kingbase', 'cockroachdb', 'timescaledb', 'aurora']
const pgFamilyBoth = computed(
  () => PG_FAMILY.includes(sourceConfig.value.type) && PG_FAMILY.includes(targetConfig.value.type)
)
const incrementEnabled = computed(() => pgFamilyBoth.value && migrationConfig.value.syncMode === 'increment')
const showSyncAdvanced = ref(false) // 增量同步高级选项折叠（按表增量列/轮询间隔）
// ====== 水位线管理（查看/手工设置基线/删除）——雷诺建议"基线属性自定义" ======
const showWatermarkPanel = ref(false)
const wmLoading = ref(false)
const wmRecords = ref<api.WatermarkRecord[]>([])
const wmError = ref('')
const wmTargetTable = ref('')
const wmIncrColumn = ref('last_modified_date')
const wmValue = ref('')
const wmSaving = ref(false)

async function loadWatermarks() {
  if (wmLoading.value) return
  wmLoading.value = true
  wmError.value = ''
  try {
    const res = await api.ListWatermarks(targetConfig.value)
    if (res.error) {
      wmError.value = res.error
      wmRecords.value = []
    } else {
      wmRecords.value = res.records || []
    }
  } catch (e: any) {
    wmError.value = e?.message || String(e)
  } finally {
    wmLoading.value = false
  }
}

async function saveWatermark() {
  const t = wmTargetTable.value.trim()
  const c = wmIncrColumn.value.trim()
  const v = wmValue.value.trim()
  if (!t || !c || !v) return
  if (!confirm(`确认为 ${t} 设置基线？\n\n前提：目标端该表数据已完整（请先用数据校验确认），\n否则缺失数据将被永久跳过！`)) return
  wmSaving.value = true
  wmError.value = ''
  try {
    const res = await api.SetWatermark(targetConfig.value, t, c, v)
    if (res.error) {
      wmError.value = res.error
    } else {
      await loadWatermarks()
    }
  } catch (e: any) {
    wmError.value = e?.message || String(e)
  } finally {
    wmSaving.value = false
  }
}

async function removeWatermark(tableName: string) {
  if (!confirm(`删除 ${tableName} 的水位线？下次增量同步将重新做全量基线。`)) return
  wmError.value = ''
  try {
    const res = await api.DeleteWatermark(targetConfig.value, tableName)
    if (res.error) {
      wmError.value = res.error
    } else {
      await loadWatermarks()
    }
  } catch (e: any) {
    wmError.value = e?.message || String(e)
  }
}
const preflightLoading = ref(false)
const preflightResult = ref<api.TablePreflight[]>([])
const preflightError = ref('')

// runIncrementalPreflight 增量预检：探测勾选表的增量能力并展示推荐
async function runIncrementalPreflight() {
  if (preflightLoading.value || selectedTables.value.length === 0) return
  preflightLoading.value = true
  preflightError.value = ''
  preflightResult.value = []
  try {
    const res = await api.IncrementalPreflight(sourceConfig.value, {
      ...migrationConfig.value,
      tables: selectedTables.value,
    }, selectedTables.value)
    if (res.error) {
      preflightError.value = res.error
    } else {
      preflightResult.value = res.preflight || []
    }
  } catch (e: any) {
    preflightError.value = e?.message || String(e)
  } finally {
    preflightLoading.value = false
  }
}

// 按表增量列覆盖编辑器状态
const incrTableName = ref('')
const incrColumnName = ref('')

function addIncrementColumn() {
  const table = incrTableName.value.trim()
  const col = incrColumnName.value.trim()
  if (!table || !col) return
  migrationConfig.value.incrementColumns[table] = col
  incrTableName.value = ''
  incrColumnName.value = ''
}

function removeIncrementColumn(table: string) {
  delete migrationConfig.value.incrementColumns[table]
}

const incrementColumnOverrides = computed(() => Object.entries(migrationConfig.value.incrementColumns))

// 增量模式下不兼容的选项自动关闭（后端会拒绝，这里从交互层防呆）
watch(incrementEnabled, (on) => {
  if (on) {
    migrationConfig.value.dropIfExists = false
    migrationConfig.value.backupBefore = false
    migrationConfig.value.autoRollback = false
    migrationConfig.value.structureOnly = false
  }
})

// 按表覆盖编辑器状态
const overrideTableName = ref('')
const overrideSchema = ref('')

function addSchemaOverride() {
  const table = overrideTableName.value.trim()
  const schema = overrideSchema.value.trim()
  if (!table || !schema) return
  migrationConfig.value.schemaTables[table] = schema
  overrideTableName.value = ''
  overrideSchema.value = ''
}

function removeSchemaOverride(table: string) {
  delete migrationConfig.value.schemaTables[table]
}

const schemaOverrides = computed(() => Object.entries(migrationConfig.value.schemaTables))

// ====================================================================
// 软件信息与新版本检查
// ====================================================================

const appVersion = ref('') // 当前版本（构建时 ldflags 注入，dev 模式显示 dev）
const updateInfo = ref<api.UpdateCheckResult | null>(null)
const checkingUpdate = ref(false)

const releasePageURL = 'https://github.com/suoten/dbbridge/releases'
const giteePageURL = 'https://gitee.com/suoten/dbbridge/releases'

// checkUpdate 检查更新：启动时静默调用；手动检查时带 loading 状态。
// 失败不弹错（网络受限环境很常见），仅在结果里保留 error 供 tooltip 提示。
async function checkUpdate(manual = false) {
  if (checkingUpdate.value) return
  checkingUpdate.value = true
  try {
    updateInfo.value = await api.CheckUpdate()
  } catch (e: any) {
    if (manual) {
      updateInfo.value = { hasUpdate: false, currentVersion: appVersion.value, error: e?.message || String(e) }
    }
  } finally {
    checkingUpdate.value = false
  }
}

// openDownloadPage 打开下载页：桌面端 window.open 会唤起系统浏览器
function openDownloadPage(url: string) {
  window.open(url, '_blank')
}

onMounted(async () => {
  appVersion.value = await api.GetVersion()
  checkUpdate()
})

const migrating = ref(false)
const report = ref<any>(null)
const migrationError = ref('')

const selectedTables = computed(() => tables.value.filter(t => t.selected).map(t => t.name))

async function loadTables() {
  loadingTables.value = true
  tablesError.value = ''
  try {
    const result = await api.GetTables(sourceConfig.value)
    if (result.success) {
      tables.value = (result.tables || []).map((t: any) => ({
        name: t.name,
        comment: t.comment,
        selected: true,
      }))
    } else {
      // 静默失败会让用户误以为库里没有表，必须展示错误
      tablesError.value = result.error || '加载表列表失败，请检查源库连接'
      tables.value = []
    }
  } catch (e: any) {
    tablesError.value = e?.message || String(e)
    tables.value = []
  } finally {
    loadingTables.value = false
  }
}

function selectAll() {
  filteredTables.value.forEach(t => (t.selected = true))
}

function deselectAll() {
  filteredTables.value.forEach(t => (t.selected = false))
}

function onHistorySelectTarget(config: ConnectionConfig) {
  targetConfig.value = { ...config }
  targetTested.value = false
}

function goToTables() {
  activeTab.value = 'tables'
  if (tables.value.length === 0) {
    loadTables()
  }
}

// positiveInt 取正整数；空串/非数字/非正数返回 undefined（调用方不传该字段）
function positiveInt(v: unknown): number | undefined {
  const n = typeof v === 'number' ? v : Number(v)
  return Number.isFinite(n) && n > 0 ? Math.floor(n) : undefined
}

async function startMigration() {
  migrating.value = true
  report.value = null
  migrationError.value = ''
  activeTab.value = 'migrate'
  try {
    const req = {
      source: sourceConfig.value,
      target: targetConfig.value,
      tables: selectedTables.value,
      ...migrationConfig.value,
      // 数值参数：输入框清空或填了非法值时不传，由后端取默认值（批量 5000、并发 4）。
      // v-model.number 在输入框清空时得到空串，原样传出去会让后端 JSON 解析整数失败
      batchSize: positiveInt(migrationConfig.value.batchSize),
      lobBatchSize: positiveInt(migrationConfig.value.lobBatchSize),
      deferIndexes: migrationConfig.value.deferIndexes,
      concurrency: positiveInt(migrationConfig.value.concurrency),
      // 过滤空值，避免向后端传递无效覆盖项
      schemaTables: Object.fromEntries(
        Object.entries(migrationConfig.value.schemaTables).filter(([, s]) => s && s.trim() !== '')
      ),
      schemaDefault: migrationConfig.value.schemaDefault.trim(),
      tablespace: migrationConfig.value.tablespace.trim(),
      // 增量同步：仅 PG→PG 且勾选时生效；同步方式映射——持续同步传轮询间隔
      //（默认 30），仅一轮传 0（后端语义：0=跑一轮后结束）；增量列覆盖过滤空值
      syncMode: incrementEnabled.value ? 'increment' : undefined,
      syncIntervalSec: incrementEnabled.value
        ? (migrationConfig.value.syncOnce ? 0 : (positiveInt(migrationConfig.value.syncIntervalSec) ?? 30))
        : undefined,
      incrementColumns: incrementEnabled.value
        ? Object.fromEntries(
            Object.entries(migrationConfig.value.incrementColumns).filter(([, c]) => c && c.trim() !== '')
          )
        : undefined,
      // 按表 WHERE 过滤：过滤空值后透传
      tableFilters: Object.fromEntries(
        Object.entries(migrationConfig.value.tableFilters).filter(([, f]) => f && f.trim() !== '')
      ),
    }
    report.value = await api.StartMigration(req)
  } catch (e: any) {
    // 迁移启动失败必须让用户看到，不能只留在控制台
    migrationError.value = e?.message || String(e)
  } finally {
    migrating.value = false
  }
}

const canStartMigration = computed(() => {
  return sourceTested.value && targetTested.value && selectedTables.value.length > 0 && !migrating.value
})

const steps = [
  { id: 'source' as Tab, label: '配置连接', desc: '设置源库与目标库', icon: Plug },
  { id: 'tables' as Tab, label: '选择表', desc: '选择迁移范围与选项', icon: Table2 },
  { id: 'migrate' as Tab, label: '执行迁移', desc: '启动并监控进度', icon: Rocket },
]

const currentStepIndex = computed(() => steps.findIndex(s => s.id === activeTab.value))

// 判断当前是否在迁移流程中（非备份页面）
const isMigrationFlow = computed(() => activeTab.value !== 'backup')
</script>

<template>
  <div class="app">
    <!-- ====== 侧边栏 ====== -->
    <aside class="sidebar">
      <!-- Brand -->
      <div class="sidebar-brand">
        <div class="brand-icon">
          <Building2 :size="22" />
        </div>
        <div class="brand-text">
          <span class="brand-name">DBBridge</span>
          <span class="brand-sub">数据库迁移工具</span>
        </div>
      </div>

      <!-- Step Navigation -->
      <nav class="sidebar-nav">
        <button
          v-for="(step, i) in steps"
          :key="step.id"
          class="nav-item"
          :class="{
            active: activeTab === step.id,
            done: currentStepIndex > i && isMigrationFlow,
            // 迁移中仅锁定连接/选表步骤防误操作；「执行迁移」始终可点——
            // 用户切到工具页后必须能回到迁移页看进度（否则只能刷新页面）
            disabled: migrating && activeTab !== step.id && step.id !== 'migrate',
          }"
          @click="!migrating || activeTab === step.id || step.id === 'migrate' ? (activeTab = step.id) : null"
        >
          <div class="nav-indicator" v-if="activeTab === step.id"></div>
          <div class="nav-icon-wrapper">
            <component
              v-if="currentStepIndex > i && isMigrationFlow"
              :is="CheckCircle2"
              :size="18"
              class="nav-icon done"
            />
            <component v-else :is="step.icon" :size="18" class="nav-icon" />
          </div>
          <div class="nav-content">
            <span class="nav-label">{{ step.label }}</span>
            <span class="nav-desc">{{ step.desc }}</span>
          </div>
        </button>

        <!-- 分隔线 -->
        <div class="nav-divider"></div>

        <!-- 备份与回滚（独立菜单） -->
        <button
          class="nav-item"
          :class="{ active: activeTab === 'backup' }"
          @click="activeTab = 'backup'"
        >
          <div class="nav-indicator" v-if="activeTab === 'backup'"></div>
          <div class="nav-icon-wrapper">
            <RotateCcw :size="18" class="nav-icon" />
          </div>
          <div class="nav-content">
            <span class="nav-label">备份与回滚</span>
            <span class="nav-desc">随时恢复备份数据</span>
          </div>
        </button>

        <!-- SQL 工具（独立菜单） -->
        <button
          class="nav-item"
          :class="{ active: activeTab === 'sqltools' }"
          @click="activeTab = 'sqltools'"
        >
          <div class="nav-indicator" v-if="activeTab === 'sqltools'"></div>
          <div class="nav-icon-wrapper">
            <Wand2 :size="18" class="nav-icon" />
          </div>
          <div class="nav-content">
            <span class="nav-label">SQL 工具</span>
            <span class="nav-desc">脚本转换与方言体检</span>
          </div>
        </button>

        <!-- 数据校验（独立菜单） -->
        <button
          class="nav-item"
          :class="{ active: activeTab === 'validate' }"
          @click="activeTab = 'validate'"
        >
          <div class="nav-indicator" v-if="activeTab === 'validate'"></div>
          <div class="nav-icon-wrapper">
            <ClipboardCheck :size="18" class="nav-icon" />
          </div>
          <div class="nav-content">
            <span class="nav-label">数据校验</span>
            <span class="nav-desc">切换前核对迁移数据</span>
          </div>
        </button>

        <!-- 迁移指南（独立菜单） -->
        <button
          class="nav-item"
          :class="{ active: activeTab === 'guide' }"
          @click="activeTab = 'guide'"
        >
          <div class="nav-indicator" v-if="activeTab === 'guide'"></div>
          <div class="nav-icon-wrapper">
            <Compass :size="18" class="nav-icon" />
          </div>
          <div class="nav-content">
            <span class="nav-label">迁移指南</span>
            <span class="nav-desc">评估业务代码适配工作</span>
          </div>
        </button>

        <!-- 连接串（独立菜单） -->
        <button
          class="nav-item"
          :class="{ active: activeTab === 'connstr' }"
          @click="activeTab = 'connstr'"
        >
          <div class="nav-indicator" v-if="activeTab === 'connstr'"></div>
          <div class="nav-icon-wrapper">
            <Link2 :size="18" class="nav-icon" />
          </div>
          <div class="nav-content">
            <span class="nav-label">连接串</span>
            <span class="nav-desc">生成各语言连接模板</span>
          </div>
        </button>

        <!-- 专业服务（独立菜单，工具免费、复杂场景人工服务） -->
        <button
          class="nav-item"
          :class="{ active: activeTab === 'service' }"
          @click="activeTab = 'service'"
        >
          <div class="nav-indicator" v-if="activeTab === 'service'"></div>
          <div class="nav-icon-wrapper">
            <Briefcase :size="18" class="nav-icon" />
          </div>
          <div class="nav-content">
            <span class="nav-label">专业服务</span>
            <span class="nav-desc">复杂迁移人工实施</span>
          </div>
        </button>
      </nav>

      <!-- Sidebar Footer -->
      <div class="sidebar-footer">
        <div class="status-pill" v-if="sourceTested">
          <Database :size="12" />
          <span>源库已连接</span>
        </div>
        <div class="status-pill" v-if="targetTested">
          <Database :size="12" />
          <span>目标库已连接</span>
        </div>

        <!-- 软件信息：版本、新版本提示、下载地址 -->
        <div class="app-info">
          <div class="app-info-version">
            <span class="app-info-tag">v{{ appVersion || 'dev' }}</span>
            <button class="app-info-check" @click="checkUpdate(true)"
              :title="updateInfo?.error || '检查更新'" :disabled="checkingUpdate">
              <Loader2 v-if="checkingUpdate" :size="11" class="animate-spin" />
              <RefreshCw v-else :size="11" />
              <span>检查更新</span>
            </button>
          </div>

          <!-- 新版本提示：点击直达下载页 -->
          <button v-if="updateInfo?.hasUpdate" class="app-info-update" @click="openDownloadPage(updateInfo.downloadUrl || releasePageURL)"
            :title="`当前 v${updateInfo.currentVersion}，最新 v${updateInfo.latestVersion}，点击前往下载`">
            <ArrowUpCircle :size="12" />
            <span>发现新版本 v{{ updateInfo.latestVersion }}</span>
            <Download :size="11" />
          </button>
          <span v-else-if="updateInfo && !updateInfo.hasUpdate && !updateInfo.error" class="app-info-latest">
            已是最新版本
          </span>

          <div class="app-info-links">
            <a :href="releasePageURL" target="_blank" rel="noopener" title="GitHub Releases 下载">
              GitHub
            </a>
            <span class="app-info-sep">·</span>
            <a :href="giteePageURL" target="_blank" rel="noopener" title="Gitee Releases 下载（国内更快）">
              Gitee
            </a>
          </div>
        </div>
      </div>
    </aside>

    <!-- ====== 主内容区 ====== -->
    <main class="main-content">
      <!-- Top Bar -->
      <header class="top-bar">
        <h1 class="top-title">{{
          activeTab === 'backup' ? '备份与回滚'
          : activeTab === 'sqltools' ? 'SQL 工具'
          : activeTab === 'service' ? '专业服务'
          : activeTab === 'validate' ? '数据校验'
          : activeTab === 'guide' ? '迁移指南'
          : activeTab === 'connstr' ? '连接串生成'
          : steps.find(s => s.id === activeTab)?.label
        }}</h1>
        <div class="top-actions">
          <span v-if="migrating" class="migrating-badge">
            <Loader2 :size="14" class="animate-spin" />
            迁移中...
          </span>
        </div>
      </header>

      <!-- Content Area -->
      <div class="content-area">
        <!-- ====== 备份与回滚页面（独立） ====== -->
        <Transition name="slide-up" mode="out-in">
          <div v-if="activeTab === 'backup'" key="backup" class="step-content backup-step">
            <div class="backup-hint card">
              <ShieldCheck :size="16" />
              <span>从目标数据库中查找备份表（以 _bak_ 开头），可随时回滚或清理。请确保下方目标库连接信息正确。</span>
            </div>
            <ConnectionForm
              title="目标数据库"
              role="target"
              v-model="targetConfig"
              @test="targetTested = true"
            />
<div class="backup-section">
<h3 class="backup-section-title">
<Archive :size="16" />
目标库备份表
</h3>
<BackupManager
:target-config="targetConfig"
/>
</div>
<div class="backup-section">
<h3 class="backup-section-title">
<History :size="16" />
迁移历史
</h3>
<MigrationHistory
@select-target="onHistorySelectTarget"
/>
</div>
</div>

        <!-- ====== SQL 工具页面（独立） ====== -->
        <div v-else-if="activeTab === 'sqltools'" key="sqltools" class="step-content tool-step">
          <SqlTools />
        </div>

        <!-- ====== 数据校验页面（独立） ====== -->
        <div v-else-if="activeTab === 'validate'" key="validate" class="step-content tool-step">
          <DataValidator :source-config="sourceConfig" :target-config="targetConfig" />
        </div>

        <!-- ====== 迁移指南页面（独立） ====== -->
        <div v-else-if="activeTab === 'guide'" key="guide" class="step-content tool-step">
          <MigrationGuide :source-config="sourceConfig" />
        </div>

        <!-- ====== 连接串页面（独立） ====== -->
        <div v-else-if="activeTab === 'connstr'" key="connstr" class="step-content tool-step">
          <ConnStrings :source-config="sourceConfig" />
        </div>

        <!-- ====== 专业服务页面（独立） ====== -->
        <div v-else-if="activeTab === 'service'" key="service" class="step-content tool-step">
          <ServicePanel />
        </div>

          <!-- ====== Step 1: 配置连接 ====== -->
          <div v-else-if="activeTab === 'source'" key="source" class="step-content">
            <div class="connection-layout">
              <ConnectionForm
                title="源数据库"
                role="source"
                v-model="sourceConfig"
                @test="sourceTested = true"
              />
              <div class="connection-arrow">
                <div class="arrow-line"></div>
                <div class="arrow-circle">
                  <ArrowRight :size="20" />
                </div>
                <div class="arrow-line"></div>
              </div>
              <ConnectionForm
                title="目标数据库"
                role="target"
                v-model="targetConfig"
                @test="targetTested = true"
              />
            </div>

            <div class="step-footer">
              <div class="footer-hint">
                <CheckCircle2 v-if="sourceTested && targetTested" :size="16" class="text-success" />
                <span v-if="sourceTested && targetTested">两端连接正常，可以继续下一步</span>
                <span v-else>请测试两端连接后继续</span>
              </div>
              <button
                class="btn btn-primary"
                @click="goToTables"
                :disabled="!sourceTested || !targetTested"
              >
                下一步
                <ArrowRight :size="16" />
              </button>
            </div>
          </div>

          <!-- ====== Step 2: 选择表 ====== -->
          <div v-else-if="activeTab === 'tables'" key="tables" class="step-content">
            <div class="tables-card card">
              <!-- Toolbar -->
              <div class="tables-toolbar">
                <div class="search-box">
                  <Search :size="15" class="search-icon" />
                  <input
                    v-model="tableSearch"
                    class="search-input"
                    placeholder="搜索表名..."
                  />
                </div>
                <div class="toolbar-actions">
                  <button class="btn btn-secondary btn-sm" @click="loadTables" :disabled="loadingTables">
                    <Loader2 v-if="loadingTables" :size="14" class="animate-spin" />
                    <Database v-else :size="14" />
                    {{ loadingTables ? '加载中' : '刷新' }}
                  </button>
                  <button class="btn btn-ghost btn-sm" @click="selectAll" :disabled="tables.length === 0">
                    <CheckSquare :size="14" />
                    全选
                  </button>
                  <button class="btn btn-ghost btn-sm" @click="deselectAll" :disabled="tables.length === 0">
                    <Square :size="14" />
                    清空
                  </button>
                  <span class="tables-count">
                    <strong>{{ selectedTables.length }}</strong> / {{ tables.length }} 张表
                  </span>
                </div>
              </div>

              <!-- Table List -->
              <div class="table-list" v-if="filteredTables.length > 0">
                <label
                  v-for="t in filteredTables"
                  :key="t.name"
                  class="table-row"
                  :class="{ selected: t.selected }"
                >
                  <input type="checkbox" v-model="t.selected" class="table-checkbox" />
                  <span class="table-icon"><Table2 :size="15" /></span>
                  <span class="table-name">{{ t.name }}</span>
                  <span class="table-comment" v-if="t.comment">{{ t.comment }}</span>
                </label>
              </div>
              <div v-else class="empty-state">
                <Database :size="40" class="empty-icon" />
                <p v-if="tablesError" class="empty-error">{{ tablesError }}</p>
                <p v-else-if="tables.length === 0">点击"刷新"加载源数据库的表</p>
                <p v-else>没有匹配 "{{ tableSearch }}" 的表</p>
              </div>
            </div>

            <!-- Options -->
            <div class="options-card card">
              <div class="options-header">
                <Settings2 :size="16" />
                <span>迁移选项</span>
              </div>
              <div class="options-grid">
                <label class="option-item" :class="{ checked: migrationConfig.dropIfExists, disabled: incrementEnabled }">
                  <input type="checkbox" v-model="migrationConfig.dropIfExists" :disabled="incrementEnabled" />
                  <div class="option-content">
                    <Trash2 :size="16" class="option-icon" />
                    <div>
                      <span class="option-label">先删后建</span>
                      <span class="option-hint">{{ incrementEnabled ? '增量模式下不可用' : '目标表存在时先删除' }}</span>
                    </div>
                  </div>
                </label>

                <label class="option-item" :class="{ checked: migrationConfig.structureOnly, disabled: incrementEnabled }">
                  <input type="checkbox" v-model="migrationConfig.structureOnly" :disabled="incrementEnabled" />
                  <div class="option-content">
                    <FileWarning :size="16" class="option-icon" />
                    <div>
                      <span class="option-label">仅结构</span>
                      <span class="option-hint">{{ incrementEnabled ? '增量模式下不可用' : '只迁移表结构不迁数据' }}</span>
                    </div>
                  </div>
                </label>

                <label class="option-item" :class="{ checked: migrationConfig.dataOnly }">
                  <input type="checkbox" v-model="migrationConfig.dataOnly" />
                  <div class="option-content">
                    <Database :size="16" class="option-icon" />
                    <div>
                      <span class="option-label">仅数据</span>
                      <span class="option-hint">只迁数据不建表</span>
                    </div>
                  </div>
                </label>

                <label class="option-item" :class="{ checked: migrationConfig.ignoreErrors }">
                  <input type="checkbox" v-model="migrationConfig.ignoreErrors" />
                  <div class="option-content">
                    <FileWarning :size="16" class="option-icon" />
                    <div>
                      <span class="option-label">容错模式</span>
                      <span class="option-hint">单表失败不中断</span>
                    </div>
                  </div>
                </label>

                <label class="option-item" :class="{ checked: migrationConfig.backupBefore, disabled: incrementEnabled }">
                  <input type="checkbox" v-model="migrationConfig.backupBefore" :disabled="incrementEnabled" />
                  <div class="option-content">
                    <Archive :size="16" class="option-icon" />
                    <div>
                      <span class="option-label">迁移前备份</span>
                      <span class="option-hint">{{ incrementEnabled ? '增量模式下不可用' : '目标同名表自动重命名' }}</span>
                    </div>
                  </div>
                </label>

                <label class="option-item" :class="{ checked: migrationConfig.autoRollback, disabled: !migrationConfig.backupBefore || incrementEnabled }">
                  <input type="checkbox" v-model="migrationConfig.autoRollback" :disabled="!migrationConfig.backupBefore || incrementEnabled" />
                  <div class="option-content">
                    <RotateCcw :size="16" class="option-icon" />
                    <div>
                      <span class="option-label">失败自动回滚</span>
                      <span class="option-hint">迁移失败恢复备份</span>
                    </div>
                  </div>
                </label>

                <label class="option-item" :class="{ checked: migrationConfig.migrateTriggers }">
                  <input type="checkbox" v-model="migrationConfig.migrateTriggers" />
                  <div class="option-content">
                    <Zap :size="16" class="option-icon" />
                    <div>
                      <span class="option-label">迁移触发器</span>
                      <span class="option-hint">自动转换触发器语法</span>
                    </div>
                  </div>
                </label>

                <label class="option-item" :class="{ checked: migrationConfig.migrateRoutines }">
                  <input type="checkbox" v-model="migrationConfig.migrateRoutines" />
                  <div class="option-content">
                    <Code2 :size="16" class="option-icon" />
                    <div>
                      <span class="option-label">迁移存储过程</span>
                      <span class="option-hint">转换函数/过程语法</span>
                    </div>
                  </div>
                </label>

                <label class="option-item" :class="{ checked: migrationConfig.deferIndexes }">
                  <input type="checkbox" v-model="migrationConfig.deferIndexes" />
                  <div class="option-content">
                    <Rocket :size="16" class="option-icon" />
                    <div>
                      <span class="option-label">数据迁完再建索引</span>
                      <span class="option-hint">写入提速，多索引大表推荐</span>
                    </div>
                  </div>
                </label>

                <div class="option-item option-input">
                  <div class="option-content">
                    <Settings2 :size="16" class="option-icon" />
                    <div>
                      <span class="option-label">批量大小</span>
                      <span class="option-hint">每次写入行数</span>
                    </div>
                  </div>
                  <input class="input batch-input" type="number" min="1" step="1" v-model.number="migrationConfig.batchSize" />
                </div>

                <div class="option-item option-input">
                  <div class="option-content">
                    <FileWarning :size="16" class="option-icon" />
                    <div>
                      <span class="option-label">大字段批量</span>
                      <span class="option-hint">含 TEXT/BLOB 列的表生效</span>
                    </div>
                  </div>
                  <input class="input batch-input" type="number" min="1" step="1" v-model.number="migrationConfig.lobBatchSize" />
                </div>

                <div class="option-item option-input">
                  <div class="option-content">
                    <Layers :size="16" class="option-icon" />
                    <div>
                      <span class="option-label">并发表数</span>
                      <span class="option-hint">同时迁移几张表（最多 8）</span>
                    </div>
                  </div>
                  <input class="input batch-input" type="number" min="1" max="8" step="1" v-model.number="migrationConfig.concurrency" />
                </div>

                <div class="option-item option-input">
                  <div class="option-content">
                    <FolderInput :size="16" class="option-icon" />
                    <div>
                      <span class="option-label">目标 Schema</span>
                      <span class="option-hint">留空用目标库默认模式</span>
                    </div>
                  </div>
                  <input class="input batch-input" type="text" v-model="migrationConfig.schemaDefault" placeholder="可选" />
                </div>

                <div class="option-item option-input">
                  <div class="option-content">
                    <HardDrive :size="16" class="option-icon" />
                    <div>
                      <span class="option-label">目标表空间</span>
                      <span class="option-hint">仅 Oracle/PG/MSSQL/Db2 生效</span>
                    </div>
                  </div>
                  <input class="input batch-input" type="text" v-model="migrationConfig.tablespace" placeholder="可选" />
                </div>

                <label class="option-item" :class="{ checked: migrationConfig.migratePlugins }">
                  <input type="checkbox" v-model="migrationConfig.migratePlugins" />
                  <div class="option-content">
                    <Puzzle :size="16" class="option-icon" />
                    <div>
                      <span class="option-label">插件迁移</span>
                      <span class="option-hint">迁移数据库扩展（如 PostGIS）</span>
                    </div>
                  </div>
                </label>
              </div>

              <!-- 增量同步（仅 PG 系 → PG 系） -->
              <div class="schema-override" v-if="pgFamilyBoth">
                <div class="schema-override-title">
                  <RefreshCw :size="14" />
                  <span>增量同步（水位线轮询）</span>
                </div>
                <label class="option-item" :class="{ checked: migrationConfig.syncMode === 'increment' }">
                  <input type="checkbox" :checked="migrationConfig.syncMode === 'increment'"
                    @change="migrationConfig.syncMode = ($event.target as HTMLInputElement).checked ? 'increment' : ''" />
                  <div class="option-content">
                    <RefreshCw :size="16" class="option-icon" />
                    <div>
                      <span class="option-label">启用增量同步</span>
                      <span class="option-hint">按增量列轮询变更，首次运行自动全量基线</span>
                    </div>
                  </div>
                </label>

                <template v-if="incrementEnabled">
                  <!-- 同步方式：两个明确选项，替代裸的轮询间隔数字（0/30 语义坑） -->
                  <div class="sync-mode-radio" style="margin-top: 8px;">
                    <label class="sync-mode-option" :class="{ checked: !migrationConfig.syncOnce }">
                      <input type="radio" :checked="!migrationConfig.syncOnce"
                        @change="migrationConfig.syncOnce = false" name="syncMode" />
                      <div class="option-content">
                        <div>
                          <span class="option-label">持续同步（推荐）</span>
                          <span class="option-hint">每轮自动同步新增/更新的数据，保持两端一致</span>
                        </div>
                      </div>
                    </label>
                    <label class="sync-mode-option" :class="{ checked: migrationConfig.syncOnce }">
                      <input type="radio" :checked="migrationConfig.syncOnce"
                        @change="migrationConfig.syncOnce = true" name="syncMode" />
                      <div class="option-content">
                        <div>
                          <span class="option-label">仅同步一轮</span>
                          <span class="option-hint">完成基线/一轮同步后自动停止</span>
                        </div>
                      </div>
                    </label>
                  </div>

                  <!-- 预检：探测勾选表的增量能力，发起前确认（避免跑到一半才发现无法增量） -->
                  <button class="btn btn-secondary btn-sm" style="margin-top: 8px;"
                    @click="runIncrementalPreflight" :disabled="preflightLoading || selectedTables.length === 0">
                    <Loader2 v-if="preflightLoading" :size="13" class="animate-spin" />
                    <Sparkles v-else :size="13" />
                    探测增量能力（{{ selectedTables.length }} 张表）
                  </button>
                  <div v-if="preflightError" class="option-hint" style="color: var(--color-danger); margin-top: 6px;">
                    {{ preflightError }}
                  </div>
                  <div v-if="preflightResult.length > 0" class="preflight-list">
                    <div v-for="p in preflightResult" :key="p.tableName" class="preflight-item"
                      :class="'pf-' + p.mode">
                      <div class="pf-head">
                        <span class="pf-table">{{ p.tableName }}</span>
                        <span class="pf-badge" :class="'pf-badge-' + p.mode">
                          {{ p.mode === 'watermark' ? '水位线' : p.mode === 'chunkhash' ? '块 hash 修复' : '无法增量' }}
                        </span>
                      </div>
                      <div class="pf-body">{{ p.suggestion }}</div>
                    </div>
                  </div>

                  <!-- 高级选项折叠：按表增量列 + 轮询间隔微调 -->
                  <button class="btn btn-ghost sync-advanced-toggle" style="margin-top: 8px;"
                    @click="showSyncAdvanced = !showSyncAdvanced">
                    {{ showSyncAdvanced ? '▾ 收起高级选项' : '▸ 高级选项（按表指定增量列、轮询间隔）' }}
                  </button>
                  <template v-if="showSyncAdvanced">
                    <div class="schema-override-editor" style="margin-top: 8px;">
                      <div class="option-item option-input" style="flex: 1;">
                        <div class="option-content">
                          <Timer :size="16" class="option-icon" />
                          <div>
                            <span class="option-label">轮询间隔（秒）</span>
                            <span class="option-hint">持续同步模式下每轮的间隔，默认 30</span>
                          </div>
                        </div>
                        <input class="input batch-input" type="number" min="1" step="1"
                          v-model.number="migrationConfig.syncIntervalSec" />
                      </div>
                    </div>
                    <div class="schema-override-editor" style="margin-top: 8px;">
                      <select class="input schema-override-table" v-model="incrTableName">
                        <option value="" disabled>选择表（可选）</option>
                        <option v-for="t in tables" :key="t.name" :value="t.name">{{ t.name }}</option>
                      </select>
                      <input
                        class="input schema-override-schema"
                        type="text"
                        v-model="incrColumnName"
                        placeholder="增量列名"
                        @keyup.enter="addIncrementColumn"
                      />
                      <button class="btn btn-ghost schema-override-add" @click="addIncrementColumn" :disabled="!incrTableName || !incrColumnName.trim()">
                        添加
                      </button>
                    </div>
                    <div v-if="incrementColumnOverrides.length > 0" class="schema-override-list">
                      <div v-for="[table, col] in incrementColumnOverrides" :key="table" class="schema-override-item">
                        <span class="schema-override-mapping">{{ table }} → {{ col }}</span>
                        <button class="schema-override-remove" @click="removeIncrementColumn(table)" title="移除">×</button>
                      </div>
                    </div>
                  </template>
                  <!-- 水位线管理：查看/手工设置基线/删除（雷诺建议"基线属性自定义"） -->
                  <button class="btn btn-ghost btn-sm" style="margin-top: 8px;"
                    @click="showWatermarkPanel = !showWatermarkPanel; if (showWatermarkPanel) loadWatermarks()">
                    <Database :size="13" />
                    水位线管理（手工设置基线 / 清理记录）
                  </button>
                  <div v-if="showWatermarkPanel" class="watermark-panel">
                    <p class="option-hint" style="margin: 0 0 8px;">
                      手工设置基线 = 跳过基线直接进入增量。⚠️ 设置前必须确认目标端该表数据完整
                      （用「数据校验」验证），否则缺失数据将被永久跳过。
                    </p>
                    <div v-if="wmError" class="option-hint" style="color: var(--color-danger); margin-bottom: 6px;">{{ wmError }}</div>
                    <div class="wm-editor">
                      <select class="input schema-override-table" v-model="wmTargetTable">
                        <option value="" disabled>选择表</option>
                        <option v-for="t in tables" :key="t.name" :value="t.name">{{ t.name }}</option>
                      </select>
                      <input class="input schema-override-schema" type="text" v-model="wmIncrColumn" placeholder="增量列名" />
                      <input class="input schema-override-schema" type="text" v-model="wmValue" placeholder="基线值（如 2026-12-04 00:00:00）" />
                      <button class="btn btn-ghost schema-override-add" @click="saveWatermark"
                        :disabled="!wmTargetTable || !wmIncrColumn.trim() || !wmValue.trim() || wmSaving">
                        {{ wmSaving ? '保存中...' : '设置基线' }}
                      </button>
                    </div>
                    <div class="wm-list" v-if="wmRecords.length > 0">
                      <div class="wm-row wm-head">
                        <span>表名</span><span>增量列</span><span>水位线</span><span>更新时间</span><span>行数</span><span></span>
                      </div>
                      <div v-for="r in wmRecords" :key="r.tableName" class="wm-row">
                        <span class="wm-table">{{ r.tableName }}</span>
                        <span>{{ r.incrColumn }}</span>
                        <span>{{ r.watermark || '（未基线）' }}</span>
                        <span>{{ r.updatedAt }}</span>
                        <span>{{ r.syncedRows }}</span>
                        <button class="schema-override-remove" @click="removeWatermark(r.tableName)" title="删除（下次增量重新基线）">×</button>
                      </div>
                    </div>
                    <p v-else-if="!wmLoading" class="option-hint" style="margin: 6px 0 0;">暂无水位线记录</p>
                  </div>

                  <p class="option-hint" style="margin: 6px 0 0;">
                    增量列自动探测：优先 updated_at/modify_time 等时间戳列（能捕获更新），其次自增主键（仅新增）。
                    源端 DELETE 不会同步；首次运行自动完成全量基线。
                  </p>
                </template>
              </div>

              <!-- 按表 WHERE 过滤 -->
              <div class="schema-override">
                <div class="schema-override-title">
                  <span>按表过滤条件（WHERE，只迁满足条件的行）</span>
                </div>
                <p class="option-hint" style="margin: 0 0 6px;">
                  例：created_at &gt;= '2025-01-01'——大表只迁活跃数据的常用手段；
                  结构仍全量迁移；数据校验请使用相同条件比对
                </p>
                <div class="schema-override-editor">
                  <select class="input schema-override-table" v-model="filterTableName">
                    <option value="" disabled>选择表（可选）</option>
                    <option v-for="t in tables" :key="t.name" :value="t.name">{{ t.name }}</option>
                  </select>
                  <input
                    class="input schema-override-schema"
                    type="text"
                    v-model="filterExpr"
                    placeholder="WHERE 条件表达式"
                    @keyup.enter="addTableFilter"
                  />
                  <button class="btn btn-ghost schema-override-add" @click="addTableFilter" :disabled="!filterTableName || !filterExpr.trim()">
                    添加
                  </button>
                </div>
                <div v-if="tableFilterList.length > 0" class="schema-override-list">
                  <div v-for="[table, expr] in tableFilterList" :key="table" class="schema-override-item">
                    <span class="schema-override-mapping">{{ table }} → WHERE {{ expr }}</span>
                    <button class="schema-override-remove" @click="removeTableFilter(table)" title="移除">×</button>
                  </div>
                </div>
              </div>

              <!-- 按表 Schema 覆盖 -->
              <div class="schema-override">
                <div class="schema-override-title">
                  <span>按表 Schema 覆盖（优先于全局 Schema）</span>
                </div>
                <div class="schema-override-editor">
                  <select class="input schema-override-table" v-model="overrideTableName">
                    <option value="" disabled>选择表</option>
                    <option v-for="t in tables" :key="t.name" :value="t.name">{{ t.name }}</option>
                  </select>
                  <input
                    class="input schema-override-schema"
                    type="text"
                    v-model="overrideSchema"
                    placeholder="目标 Schema"
                    @keyup.enter="addSchemaOverride"
                  />
                  <button class="btn btn-ghost schema-override-add" @click="addSchemaOverride" :disabled="!overrideTableName || !overrideSchema.trim()">
                    添加
                  </button>
                </div>
                <div v-if="schemaOverrides.length > 0" class="schema-override-list">
                  <div v-for="[table, schema] in schemaOverrides" :key="table" class="schema-override-item">
                    <span class="schema-override-mapping">{{ table }} → {{ schema }}</span>
                    <button class="schema-override-remove" @click="removeSchemaOverride(table)" title="移除">×</button>
                  </div>
                </div>
              </div>
            </div>

            <!-- Footer -->
            <div class="step-footer">
              <button class="btn btn-ghost" @click="activeTab = 'source'">
                <ArrowLeft :size="16" />
                上一步
              </button>
              <button
                class="btn btn-primary"
                @click="startMigration"
                :disabled="!canStartMigration"
              >
                <Rocket :size="16" />
                开始迁移
              </button>
            </div>
          </div>

          <!-- ====== Step 3: 执行迁移 ====== -->
          <div v-else key="migrate" class="step-content migrate-step">
            <div v-if="migrationError && !migrating" class="migration-error card">
              <FileWarning :size="16" />
              <span>迁移启动失败：{{ migrationError }}</span>
            </div>
            <ProgressPanel />
            <div v-if="report && !migrating" class="report-wrapper">
              <MigrationReport :report="report" />
            </div>
          </div>
        </Transition>
      </div>
    </main>
  </div>
</template>

<style scoped>
.app {
  display: flex;
  /* #app 是 flex 容器，根节点必须占满宽度，否则收缩为内容宽导致右侧留白 */
  width: 100%;
  height: 100vh;
  height: 100dvh;
  overflow: hidden;
}

/* ====== Sidebar ====== */
.sidebar {
  width: 260px;
  flex-shrink: 0;
  background: var(--color-sidebar);
  display: flex;
  flex-direction: column;
  overflow: hidden;
}

.sidebar-brand {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 20px 20px 24px;
}

.brand-icon {
  width: 38px;
  height: 38px;
  background: linear-gradient(135deg, var(--color-primary), #8b5cf6);
  border-radius: var(--radius-md);
  display: flex;
  align-items: center;
  justify-content: center;
  color: white;
  flex-shrink: 0;
  box-shadow: 0 2px 8px rgba(59, 130, 246, 0.3);
}

.brand-text {
  display: flex;
  flex-direction: column;
}

.brand-name {
  font-size: 17px;
  font-weight: 700;
  color: var(--color-text-on-dark);
  letter-spacing: -0.02em;
}

.brand-sub {
  font-size: 11px;
  color: var(--color-text-on-dark-secondary);
  margin-top: 1px;
}

.sidebar-nav {
  flex: 1;
  padding: 8px 12px;
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.nav-item {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 12px 14px;
  border: none;
  background: transparent;
  cursor: pointer;
  border-radius: var(--radius-md);
  transition: all var(--transition-fast);
  position: relative;
  font-family: var(--font-sans);
  text-align: left;
  width: 100%;
}

.nav-item:hover:not(.disabled) {
  background: var(--color-sidebar-hover);
}

.nav-item.active {
  background: var(--color-sidebar-hover);
}

.nav-item.disabled {
  opacity: 0.4;
  cursor: not-allowed;
}

.nav-indicator {
  position: absolute;
  left: 0;
  top: 50%;
  transform: translateY(-50%);
  width: 3px;
  height: 24px;
  background: var(--color-primary);
  border-radius: 0 2px 2px 0;
}

.nav-icon-wrapper {
  width: 28px;
  height: 28px;
  display: flex;
  align-items: center;
  justify-content: center;
  flex-shrink: 0;
  border-radius: var(--radius-sm);
  background: rgba(255, 255, 255, 0.06);
  transition: all var(--transition-fast);
}

.nav-item.active .nav-icon-wrapper {
  background: rgba(59, 130, 246, 0.15);
}

.nav-item.done .nav-icon-wrapper {
  background: rgba(16, 185, 129, 0.15);
}

.nav-icon {
  color: var(--color-text-on-dark-secondary);
  transition: color var(--transition-fast);
}

.nav-item.active .nav-icon {
  color: var(--color-primary);
}

.nav-icon.done {
  color: var(--color-success);
}

.nav-content {
  display: flex;
  flex-direction: column;
}

.nav-label {
  font-size: 13px;
  font-weight: 600;
  color: var(--color-text-on-dark);
}

.nav-desc {
  font-size: 11px;
  color: var(--color-text-on-dark-secondary);
  margin-top: 1px;
}

.nav-divider {
  height: 1px;
  background: rgba(255, 255, 255, 0.06);
  margin: 8px 12px;
}

.sidebar-footer {
  padding: 16px 20px;
  border-top: 1px solid rgba(255, 255, 255, 0.06);
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.status-pill {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 3px 10px;
  background: rgba(16, 185, 129, 0.12);
  color: var(--color-success);
  border-radius: 20px;
  font-size: 11px;
  font-weight: 500;
  width: fit-content;
}

/* ====== 侧边栏软件信息区 ====== */
.app-info {
  margin-top: 6px;
  padding-top: 10px;
  border-top: 1px solid rgba(255, 255, 255, 0.06);
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.app-info-version {
  display: flex;
  align-items: center;
  gap: 6px;
}

.app-info-tag {
  font-size: 11px;
  font-weight: 600;
  color: rgba(255, 255, 255, 0.55);
  letter-spacing: 0.3px;
}

.app-info-check {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 2px 7px;
  background: transparent;
  border: 1px solid rgba(255, 255, 255, 0.12);
  border-radius: 12px;
  color: rgba(255, 255, 255, 0.45);
  font-size: 10px;
  cursor: pointer;
  transition: all 0.15s ease;
}

.app-info-check:hover:not(:disabled) {
  color: rgba(255, 255, 255, 0.8);
  border-color: rgba(255, 255, 255, 0.25);
}

.app-info-check:disabled {
  opacity: 0.5;
  cursor: wait;
}

/* 新版本提示 pill：醒目的蓝色，点击直达下载页 */
.app-info-update {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 4px 10px;
  background: rgba(59, 130, 246, 0.16);
  color: #60a5fa;
  border: 1px solid rgba(59, 130, 246, 0.3);
  border-radius: 8px;
  font-size: 11px;
  font-weight: 600;
  cursor: pointer;
  transition: all 0.15s ease;
  width: fit-content;
}

.app-info-update:hover {
  background: rgba(59, 130, 246, 0.28);
  color: #93c5fd;
}

.app-info-latest {
  font-size: 10px;
  color: rgba(255, 255, 255, 0.3);
}

.app-info-links {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 10px;
}

.app-info-links a {
  color: rgba(255, 255, 255, 0.4);
  text-decoration: none;
  transition: color 0.15s ease;
}

.app-info-links a:hover {
  color: rgba(255, 255, 255, 0.8);
  text-decoration: underline;
}

.app-info-sep {
  color: rgba(255, 255, 255, 0.2);
}

/* ====== Main Content ====== */
.main-content {
  flex: 1;
  display: flex;
  flex-direction: column;
  overflow: hidden;
}

.top-bar {
  height: 56px;
  flex-shrink: 0;
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 0 24px;
  background: var(--color-surface);
  border-bottom: 1px solid var(--color-border);
}

.top-title {
  font-size: 16px;
  font-weight: 700;
  color: var(--color-text);
}

.migrating-badge {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 4px 12px;
  background: var(--color-primary-light);
  color: var(--color-primary);
  border-radius: 20px;
  font-size: 12px;
  font-weight: 600;
}

.content-area {
  flex: 1;
  overflow-y: auto;
  overflow-x: hidden;
  padding: 24px;
  display: flex;
  justify-content: center;
}

.step-content {
  width: 100%;
  max-width: 1280px;
  display: flex;
  flex-direction: column;
  gap: 16px;
}

/* ====== Backup Page ====== */
.backup-step {
max-width: 860px;
}

/* ====== 独立工具页 ====== */
.tool-step {
  max-width: 960px;
}

.backup-section {
display: flex;
flex-direction: column;
gap: 8px;
}

.backup-section-title {
display: flex;
align-items: center;
gap: 6px;
font-size: 13px;
font-weight: 600;
color: var(--color-text-secondary);
text-transform: uppercase;
letter-spacing: 0.04em;
padding: 8px 4px 4px;
}

.backup-hint {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 12px 18px;
  font-size: 13px;
  color: var(--color-text-secondary);
  background: var(--color-info-light);
  border-color: var(--color-info);
}

/* ====== Connection Layout ====== */
.connection-layout {
  display: flex;
  align-items: stretch;
  gap: 0;
}

.connection-layout > :first-child,
.connection-layout > :last-child {
  flex: 1;
}

.connection-arrow {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  padding: 0 8px;
  flex-shrink: 0;
}

.arrow-line {
  width: 2px;
  flex: 1;
  background: linear-gradient(to bottom, transparent, var(--color-border), transparent);
}

.arrow-circle {
  width: 36px;
  height: 36px;
  border-radius: 50%;
  background: var(--color-surface);
  border: 2px solid var(--color-border);
  display: flex;
  align-items: center;
  justify-content: center;
  color: var(--color-text-secondary);
  flex-shrink: 0;
}

/* ====== Step Footer ====== */
.step-footer {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding-top: 16px;
  margin-top: 8px;
  border-top: 1px solid var(--color-border);
}

.footer-hint {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 13px;
  color: var(--color-text-secondary);
}

.text-success {
  color: var(--color-success);
}

/* ====== Tables Card ====== */
.tables-card {
  overflow: hidden;
}

.tables-toolbar {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 12px 16px;
  border-bottom: 1px solid var(--color-border);
}

.search-box {
  position: relative;
  flex: 1;
  max-width: 280px;
}

.search-icon {
  position: absolute;
  left: 10px;
  top: 50%;
  transform: translateY(-50%);
  color: var(--color-text-tertiary);
}

.search-input {
  width: 100%;
  padding: 7px 12px 7px 34px;
  border: 1px solid var(--color-border);
  border-radius: var(--radius-sm);
  font-size: 13px;
  background: var(--color-bg);
  outline: none;
  transition: all var(--transition-fast);
  font-family: var(--font-sans);
}

.search-input:focus {
  border-color: var(--color-primary);
  background: var(--color-surface);
  box-shadow: 0 0 0 3px rgba(59, 130, 246, 0.12);
}

.toolbar-actions {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-left: auto;
}

.tables-count {
  font-size: 12px;
  color: var(--color-text-secondary);
}

.tables-count strong {
  color: var(--color-primary);
  font-weight: 700;
}

.table-list {
  max-height: 360px;
  overflow-y: auto;
}

.table-row {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 9px 16px;
  cursor: pointer;
  border-bottom: 1px solid var(--color-border-light);
  transition: all var(--transition-fast);
}

.table-row:hover {
  background: var(--color-surface-hover);
}

.table-row.selected {
  background: var(--color-primary-light);
}

.table-checkbox {
  width: 16px;
  height: 16px;
  cursor: pointer;
  accent-color: var(--color-primary);
}

.table-icon {
  color: var(--color-text-tertiary);
  display: flex;
}

.table-row.selected .table-icon {
  color: var(--color-primary);
}

.table-name {
  font-size: 13px;
  font-weight: 500;
  color: var(--color-text);
}

.table-comment {
  font-size: 12px;
  color: var(--color-text-tertiary);
  margin-left: auto;
}

.empty-state {
  padding: 48px 20px;
  text-align: center;
  color: var(--color-text-tertiary);
}

.empty-icon {
  color: var(--color-border);
  margin-bottom: 12px;
}

.empty-error {
  color: var(--color-danger);
  font-size: 13px;
  max-width: 480px;
  margin: 0 auto;
  word-break: break-all;
}

/* ====== Options Card ====== */
.options-card {
  padding: 16px 20px;
}

.options-header {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 14px;
  font-weight: 600;
  margin-bottom: 14px;
  color: var(--color-text);
}

.options-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(200px, 1fr));
  gap: 10px;
}

.option-item {
  display: block;
  padding: 12px;
  border: 1px solid var(--color-border);
  border-radius: var(--radius-md);
  cursor: pointer;
  transition: all var(--transition-fast);
  background: var(--color-surface);
}

.option-item:hover {
  border-color: #cbd5e1;
  background: var(--color-surface-hover);
}

.option-item.checked {
  border-color: var(--color-primary);
  background: var(--color-primary-light);
}

.option-item.disabled {
  opacity: 0.45;
  cursor: not-allowed;
  pointer-events: none;
}

/* 仅隐藏开关卡片的 checkbox（点击整张卡片即切换）。
   不能写成 .option-item input —— 那会连「批量大小 / 目标 Schema / 目标表空间」
   卡片里的文本输入框一起隐藏，导致这些选项无法编辑 */
.option-item > input[type="checkbox"] {
  display: none;
}

.option-content {
  display: flex;
  align-items: flex-start;
  gap: 10px;
}

.option-icon {
  color: var(--color-text-tertiary);
  flex-shrink: 0;
  margin-top: 1px;
}

.option-item.checked .option-icon {
  color: var(--color-primary);
}

.option-label {
  display: block;
  font-size: 13px;
  font-weight: 600;
  color: var(--color-text);
}

.option-hint {
  display: block;
  font-size: 11px;
  color: var(--color-text-tertiary);
  margin-top: 1px;
}

/* 输入型卡片：标签在上、输入框整行在下。卡片宽度有限（窄屏约 190px），
   与标签并排放不下 Schema/表空间名 */
.option-input {
  display: flex;
  flex-direction: column;
  align-items: stretch;
  gap: 8px;
  cursor: default;
}

.batch-input {
  width: 100%;
  padding: 6px 8px;
  font-size: 12px;
}

/* ====== Migrate Step ====== */
.migrate-step {
  display: flex;
  flex-direction: column;
  gap: 16px;
  /* content-area 是 row flex，默认 align-items:stretch 会把本容器锁死为一屏固定高度，
     报告出现后进度面板会被 flex 压缩（日志归零、完成横条被报告盖住）。
     改为脱离拉伸按内容增高，min-height 保底占满一屏，超出由 content-area 滚动 */
  align-self: flex-start;
  min-height: 100%;
}

.migration-error {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 12px 18px;
  font-size: 13px;
  color: var(--color-danger);
  background: rgba(239, 68, 68, 0.08);
  border-color: var(--color-danger);
  word-break: break-all;
}

.report-wrapper {
  flex-shrink: 0;
}

/* ====== Animations ====== */
.animate-spin {
  animation: spin 1s linear infinite;
}

/* ====== 响应式：宽屏 → 平板 → 手机 ====== */

/* ≤1280px：内容区跟随窗口收缩，保持两侧留白均匀 */
@media (max-width: 1280px) {
  .content-area {
    padding: 20px;
  }

  .step-content {
    max-width: 100%;
  }
}

/* ≤1100px：双栏连接表单改为上下堆叠，箭头转为水平 */
@media (max-width: 1100px) {
  .connection-layout {
    flex-direction: column;
    gap: 12px;
  }

  .connection-arrow {
    flex-direction: row;
    padding: 4px 0;
  }

  .arrow-line {
    width: auto;
    height: 2px;
    flex: 1;
    background: linear-gradient(to right, transparent, var(--color-border), transparent);
  }
}

/* ≤1024px：侧边栏收窄为图标栏 */
@media (max-width: 1024px) {
  .sidebar {
    width: 68px;
  }

  .sidebar-brand {
    padding: 16px 0 20px;
    justify-content: center;
  }

  .brand-text {
    display: none;
  }

  .sidebar-nav {
    padding: 8px;
  }

  .nav-item {
    padding: 10px;
    justify-content: center;
  }

  .nav-content {
    display: none;
  }

  .sidebar-footer {
    padding: 12px 8px;
    align-items: center;
  }

  .status-pill span {
    display: none;
  }

  /* 图标栏模式：软件信息只留版本号，其余隐藏 */
  .app-info {
    align-items: center;
  }

  .app-info-check,
  .app-info-links,
  .app-info-latest {
    display: none;
  }

  .app-info-update {
    font-size: 10px;
    padding: 4px 6px;
  }

  .app-info-update span:last-of-type,
  .app-info-update > span:not(:first-child) {
    display: none;
  }
}

/* ≤768px：侧边栏变为顶部导航栏，主内容占满剩余空间 */
@media (max-width: 768px) {
  .app {
    flex-direction: column;
  }

  .sidebar {
    width: 100%;
    flex-direction: row;
    align-items: center;
    min-height: 54px;
    padding: 0 12px;
    border-bottom: 1px solid rgba(255, 255, 255, 0.08);
    flex-shrink: 0;
  }

  .sidebar-brand {
    padding: 8px 0;
  }

  .brand-icon {
    width: 32px;
    height: 32px;
  }

  .brand-sub {
    display: none;
  }

  .sidebar-nav {
    flex-direction: row;
    align-items: center;
    padding: 0 0 0 8px;
    gap: 2px;
    overflow-x: auto;
  }

  .nav-item {
    padding: 8px 10px;
    width: auto;
    flex-shrink: 0;
  }

  .nav-content {
    display: none;
  }

  .nav-indicator {
    left: 50%;
    top: auto;
    bottom: 2px;
    transform: translateX(-50%);
    width: 18px;
    height: 3px;
    border-radius: 2px;
  }

  .nav-divider {
    width: 1px;
    height: 20px;
    margin: 0 6px;
    background: rgba(255, 255, 255, 0.12);
  }

  .sidebar-footer {
    display: none;
  }

  .main-content {
    min-height: 0;
  }

  .top-bar {
    padding: 0 14px;
  }

  .content-area {
    padding: 14px;
  }

  .tables-toolbar {
    flex-wrap: wrap;
  }

  .search-box {
    max-width: 100%;
    flex-basis: 100%;
  }

  .toolbar-actions {
    margin-left: 0;
  }

  .migrate-step {
    min-height: 0;
  }

  .table-list {
    max-height: 45vh;
  }
}

/* ≤560px：手机竖屏，进一步压缩密度 */
@media (max-width: 560px) {
  .options-grid {
    grid-template-columns: 1fr;
  }

  .step-footer {
    flex-wrap: wrap;
    gap: 10px;
  }

  .step-footer .btn {
    flex: 1;
  }

  .footer-hint {
    flex-basis: 100%;
  }
}
/* ====== 按表 Schema 覆盖 ====== */
.schema-override {
  margin-top: 14px;
  padding-top: 14px;
  border-top: 1px dashed var(--color-border, #e5e7eb);
}

.schema-override-title {
  font-size: 12px;
  color: var(--color-text-secondary, #6b7280);
  margin-bottom: 8px;
  font-weight: 500;
}

.schema-override-editor {
  display: flex;
  gap: 8px;
  align-items: center;
}

.schema-override-table {
  flex: 1;
  min-width: 0;
}

.schema-override-schema {
  flex: 1;
  min-width: 0;
}

.schema-override-add {
  flex-shrink: 0;
}

.schema-override-list {
  margin-top: 8px;
  display: flex;
  flex-direction: column;
  gap: 4px;
  max-height: 140px;
  overflow-y: auto;
}

.schema-override-item {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  padding: 4px 8px;
  border-radius: 6px;
  background: var(--color-bg-secondary, #f3f4f6);
  font-size: 12px;
}

.schema-override-mapping {
  font-family: var(--font-mono, monospace);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.schema-override-remove {
  border: none;
  background: transparent;
  color: var(--color-text-secondary, #6b7280);
  font-size: 14px;
  cursor: pointer;
  padding: 0 4px;
  line-height: 1;
  flex-shrink: 0;
}

.schema-override-remove:hover {
  color: var(--color-danger, #ef4444);
}
/* ====== 水位线管理面板 ====== */
.watermark-panel {
  margin-top: 8px;
  padding: 10px 12px;
  border: 1px solid var(--color-border);
  border-radius: var(--radius-md);
  background: var(--color-bg);
}

.wm-editor {
  display: flex;
  gap: 8px;
  flex-wrap: wrap;
  align-items: center;
  margin-bottom: 10px;
}

.wm-list {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.wm-row {
  display: grid;
  grid-template-columns: 2fr 1.2fr 1.6fr 1.6fr 0.8fr 30px;
  gap: 8px;
  align-items: center;
  font-size: 12px;
  padding: 4px 8px;
}

.wm-row.wm-head {
  font-weight: 600;
  color: var(--color-text-secondary);
  border-bottom: 1px solid var(--color-border-light);
}

.wm-table {
  font-family: var(--font-mono);
  word-break: break-all;
}

/* ====== 增量预检结果 ====== */
.preflight-list {
  margin-top: 8px;
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.preflight-item {
  border: 1px solid var(--color-border);
  border-radius: var(--radius-md);
  padding: 8px 12px;
  background: var(--color-bg);
}

.preflight-item.pf-unsupported {
  border-color: var(--color-danger);
}

.preflight-item.pf-chunkhash {
  border-color: var(--color-warning);
}

.preflight-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.pf-table {
  font-family: var(--font-mono);
  font-size: 12px;
  font-weight: 600;
  color: var(--color-text);
}

.pf-badge {
  font-size: 10px;
  font-weight: 600;
  padding: 2px 8px;
  border-radius: 10px;
  white-space: nowrap;
}

.pf-badge-watermark {
  color: var(--color-success);
  background: var(--color-success-light);
}

.pf-badge-chunkhash {
  color: var(--color-warning);
  background: var(--color-warning-light);
}

.pf-badge-unsupported {
  color: var(--color-danger);
  background: var(--color-danger-light);
}

.pf-body {
  margin-top: 4px;
  font-size: 11px;
  color: var(--color-text-secondary);
  line-height: 1.6;
}

/* ====== 增量同步方式选择（持续/仅一轮） ====== */
.sync-mode-radio {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.sync-mode-option {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 10px 14px;
  border: 1px solid var(--color-border);
  border-radius: var(--radius-md);
  cursor: pointer;
  transition: border-color var(--transition-fast), background var(--transition-fast);
}

.sync-mode-option:hover {
  border-color: var(--color-primary);
}

.sync-mode-option.checked {
  border-color: var(--color-primary);
  background: var(--color-primary-light);
}

.sync-mode-option .option-content {
  display: flex;
  align-items: center;
}

.sync-mode-option .option-label {
  font-size: 13px;
  font-weight: 600;
  color: var(--color-text);
  margin-right: 8px;
}

.sync-mode-option .option-hint {
  font-size: 11px;
  color: var(--color-text-tertiary);
}

.sync-advanced-toggle {
  font-size: 12px;
}
</style>
