package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	// 导入适配器包，触发 init() 自动注册
	// 第一阶段：开源主流
	_ "dbbridge/internal/adapter/mariadb"
	_ "dbbridge/internal/adapter/mysql"
	_ "dbbridge/internal/adapter/oceanbase"
	_ "dbbridge/internal/adapter/postgres"
	_ "dbbridge/internal/adapter/sqlite"
	"dbbridge/internal/incremental"
	// 第二阶段：云原生与国产化
	_ "dbbridge/internal/adapter/aurora"
	_ "dbbridge/internal/adapter/cockroachdb"
	_ "dbbridge/internal/adapter/dameng"
	_ "dbbridge/internal/adapter/kingbase"
	_ "dbbridge/internal/adapter/opengauss"
	_ "dbbridge/internal/adapter/polardb"
	_ "dbbridge/internal/adapter/tidb"
	// 第三阶段：主流商业与 NoSQL
	_ "dbbridge/internal/adapter/cassandra"
	_ "dbbridge/internal/adapter/db2"
	_ "dbbridge/internal/adapter/influxdb"
	_ "dbbridge/internal/adapter/iotdb"
	_ "dbbridge/internal/adapter/mongodb"
	_ "dbbridge/internal/adapter/mssql"
	_ "dbbridge/internal/adapter/oracle"
	_ "dbbridge/internal/adapter/redis"
	_ "dbbridge/internal/adapter/scylladb"
	_ "dbbridge/internal/adapter/tdengine"
	_ "dbbridge/internal/adapter/timescaledb"
	// 第四阶段：桌面/文件型数据库
	_ "dbbridge/internal/adapter/access"
	"dbbridge/internal/history"
	"dbbridge/internal/service"
	"dbbridge/internal/sqllint"
	types "dbbridge/pkg"

	wailsRuntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// ====================================================================
// DTO：前端请求/响应结构（仅做 Wails 绑定层的数据搬运，无业务逻辑）
// ====================================================================

// ConnectionRequest 连接请求（前端统一使用）
type ConnectionRequest struct {
	Type     string `json:"type"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
	Database string `json:"database"`
	SSLMode  string `json:"sslMode"`
	Charset  string `json:"charset"`
	Instance string `json:"instance"` // MSSQL 实例名
}

// TestConnectionResult 测试连接结果
type TestConnectionResult struct {
	Success bool   `json:"success"`
	Version string `json:"version"`
	Error   string `json:"error,omitempty"`
}

// GetTablesResult 获取表列表结果
type GetTablesResult struct {
	Success bool              `json:"success"`
	Tables  []types.TableMeta `json:"tables,omitempty"`
	Error   string            `json:"error,omitempty"`
}

// GetTableSchemaResult 获取表结构结果
type GetTableSchemaResult struct {
	Success bool               `json:"success"`
	Schema  *types.TableSchema `json:"schema,omitempty"`
	Error   string             `json:"error,omitempty"`
}

// StartMigrationRequest 开始迁移请求
type StartMigrationRequest struct {
	Source          ConnectionRequest `json:"source"`
	Target          ConnectionRequest `json:"target"`
	Tables          []string          `json:"tables,omitempty"`
	StructureOnly   bool              `json:"structureOnly"`
	DataOnly        bool              `json:"dataOnly"`
	BatchSize       int               `json:"batchSize"`
	LobBatchSize    int               `json:"lobBatchSize,omitempty"`
	DeferIndexes    bool              `json:"deferIndexes,omitempty"`
	TableFilters    map[string]string `json:"tableFilters,omitempty"`
	Concurrency     int               `json:"concurrency"`
	DropIfExists    bool              `json:"dropIfExists"`
	IgnoreErrors    bool              `json:"ignoreErrors"`
	BackupBefore    bool              `json:"backupBefore"`
	AutoRollback    bool              `json:"autoRollback"`
	MigrateTriggers bool              `json:"migrateTriggers"`
	MigrateRoutines bool              `json:"migrateRoutines"`
	MigratePlugins  bool              `json:"migratePlugins"` // 迁移插件/扩展（如 PostGIS，仅 PG 系生效）
	// Schema 映射与表空间（不传/留空时行为与既往版本完全一致）
	SchemaDefault string            `json:"schemaDefault,omitempty"`
	SchemaTables  map[string]string `json:"schemaTables,omitempty"`
	Tablespace    string            `json:"tablespace,omitempty"`
	// 增量同步（水位线轮询，仅 PG 系 → PG 系生效）
	SyncMode         string            `json:"syncMode,omitempty"`
	IncrementColumns map[string]string `json:"incrementColumns,omitempty"`
	SyncIntervalSec  int               `json:"syncIntervalSec,omitempty"`
}

// SimpleResult 通用操作结果
type SimpleResult struct {
	Success bool   `json:"success"`
	Error   string `json:"error,omitempty"`
}

// ====================================================================
// App：Wails 绑定层
// ====================================================================

// App 主应用结构
type App struct {
	ctx               context.Context
	store             *history.Store
	connectionService *service.ConnectionService
	migrationService  *service.MigrationService
	backupService     *service.BackupService
	sqlService        *service.SQLService
}

// NewApp 创建应用实例
func NewApp() *App {
	return &App{
		connectionService: service.NewConnectionService(),
		migrationService:  service.NewMigrationService(),
		backupService:     service.NewBackupService(),
		sqlService:        service.NewSQLService(),
	}
}

// startup 应用启动时调用
func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	// 初始化历史记录存储
	store, err := history.NewStore()
	if err != nil {
		wailsRuntime.LogErrorf(ctx, "初始化历史记录存储失败: %v", err)
	} else {
		a.store = store
	}
}

// toConfig DTO → 连接配置
func toConfig(req ConnectionRequest) types.ConnectionConfig {
	return types.ConnectionConfig{
		Type:     types.DatabaseType(req.Type),
		Host:     req.Host,
		Port:     req.Port,
		Username: req.Username,
		Password: req.Password,
		Database: req.Database,
		SSLMode:  req.SSLMode,
		Charset:  req.Charset,
		Instance: req.Instance,
	}
}

// ====================================================================
// 连接与元数据
// ====================================================================

// TestConnection 测试数据库连接
func (a *App) TestConnection(req ConnectionRequest) TestConnectionResult {
	// 连接探测加超时，避免目标库网络黑洞时 UI 永久等待
	ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
	defer cancel()
	version, err := a.connectionService.TestConnection(ctx, toConfig(req))
	if err != nil {
		return TestConnectionResult{Success: false, Error: err.Error()}
	}
	return TestConnectionResult{Success: true, Version: version}
}

// GetTables 获取数据库的表列表
func (a *App) GetTables(req ConnectionRequest) GetTablesResult {
	ctx, cancel := context.WithTimeout(a.ctx, 60*time.Second)
	defer cancel()
	tables, err := a.connectionService.GetTables(ctx, toConfig(req))
	if err != nil {
		return GetTablesResult{Success: false, Error: err.Error()}
	}
	return GetTablesResult{Success: true, Tables: tables}
}

// GetTableSchema 获取单个表的结构
func (a *App) GetTableSchema(req ConnectionRequest, tableName string) GetTableSchemaResult {
	ctx, cancel := context.WithTimeout(a.ctx, 60*time.Second)
	defer cancel()
	schema, err := a.connectionService.GetTableSchema(ctx, toConfig(req), tableName)
	if err != nil {
		return GetTableSchemaResult{Success: false, Error: err.Error()}
	}
	return GetTableSchemaResult{Success: true, Schema: schema}
}

// GetSupportedDatabases 获取已支持的数据库类型列表
func (a *App) GetSupportedDatabases() []string {
	return a.connectionService.GetSupportedDatabases()
}

// GetVersion 返回软件版本号（构建时由 ldflags 注入；开发模式为 "dev"）。
// 侧边栏软件信息区展示用；Web 部署模式走 /api/version 端点（webserver.go）。
func (a *App) GetVersion() string {
	return Version
}

// CheckUpdate 检查更新：查询 Gitee/GitHub 最新 Release 并与当前版本比较。
// 网络失败不报错，错误信息在返回值的 Error 字段中（前端仅展示不阻塞）。
func (a *App) CheckUpdate() *service.UpdateCheckResult {
	result := service.CheckUpdate(Version)
	return &result
}

// ====================================================================
// 迁移
// ====================================================================

// StartMigration 开始迁移（阻塞执行，进度通过事件推送）
func (a *App) StartMigration(req StartMigrationRequest) *types.MigrationReport {
	config := types.MigrationConfig{
		Source:           toConfig(req.Source),
		Target:           toConfig(req.Target),
		Tables:           req.Tables,
		StructureOnly:    req.StructureOnly,
		DataOnly:         req.DataOnly,
		BatchSize:        req.BatchSize,
		LobBatchSize:     req.LobBatchSize,
		DeferIndexes:     req.DeferIndexes,
		Concurrency:      req.Concurrency,
		DropIfExists:     req.DropIfExists,
		IgnoreErrors:     req.IgnoreErrors,
		BackupBefore:     req.BackupBefore,
		AutoRollback:     req.AutoRollback,
		MigrateTriggers:  req.MigrateTriggers,
		MigrateRoutines:  req.MigrateRoutines,
		MigratePlugins:   req.MigratePlugins,
		SchemaDefault:    req.SchemaDefault,
		SchemaTables:     req.SchemaTables,
		Tablespace:       req.Tablespace,
		SyncMode:         req.SyncMode,
		IncrementColumns: req.IncrementColumns,
		SyncIntervalSec:  req.SyncIntervalSec,
	}

	report, err := a.migrationService.Run(config,
		func(info types.ProgressInfo) {
			wailsRuntime.EventsEmit(a.ctx, "migration:progress", info)
		},
		func(entry types.LogEntry) {
			wailsRuntime.EventsEmit(a.ctx, "migration:log", entry)
		},
	)

	if err != nil {
		if report == nil {
			report = &types.MigrationReport{Error: err.Error()}
		}
		wailsRuntime.LogErrorf(a.ctx, "迁移失败: %v", err)
	}

	// 保存迁移历史记录
	a.saveHistory(req, report, err)

	return report
}

// CancelMigration 取消当前迁移任务
func (a *App) CancelMigration() bool {
	cancelled := a.migrationService.Cancel()
	if cancelled {
		wailsRuntime.LogInfo(a.ctx, "用户取消了迁移任务")
	}
	return cancelled
}

// IsMigrating 当前是否有迁移任务在跑（前端取消反馈轮询用）
func (a *App) IsMigrating() bool {
	return a.migrationService.IsRunning()
}

// IncrementalPreflight 增量同步预检：探测勾选表的增量能力（只读，不发起同步）
func (a *App) IncrementalPreflight(source ConnectionRequest, config types.MigrationConfig, tables []string) types.PreflightResult {
	srcCfg := types.ConnectionConfig{
		Type: types.DatabaseType(source.Type), Host: source.Host, Port: source.Port,
		Username: source.Username, Password: source.Password,
		Database: source.Database, SSLMode: source.SSLMode, Charset: source.Charset,
	}
	config.Source = srcCfg
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	result := types.PreflightResult{}
	source2 := types.NewAdapter(srcCfg.Type)
	if source2 == nil {
		result.Error = "不支持的源数据库类型"
		return result
	}
	if err := source2.Connect(ctx, srcCfg); err != nil {
		result.Error = "连接源库失败: " + err.Error()
		return result
	}
	defer source2.Close()
	result.Preflight = incremental.PreflightTables(ctx, source2, config, tables)
	return result
}

// OpenInFolder 在系统文件管理器中打开并选中指定文件（用于跳转迁移日志文件）。
// 支持跨平台；打开失败返回 SimpleResult{Success:false, Error:...}。
func (a *App) OpenInFolder(path string) SimpleResult {
	if path == "" {
		return SimpleResult{Success: false, Error: "路径为空"}
	}
	if _, err := os.Stat(path); err != nil {
		return SimpleResult{Success: false, Error: "文件不存在: " + path}
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("explorer", "/select,", path)
	case "darwin":
		cmd = exec.Command("open", "-R", path)
	default:
		// Linux 无统一"选中"机制，退化为打开所在目录
		cmd = exec.Command("xdg-open", filepath.Dir(path))
	}
	if err := cmd.Start(); err != nil {
		return SimpleResult{Success: false, Error: err.Error()}
	}
	return SimpleResult{Success: true}
}

// saveHistory 保存迁移历史到本地
func (a *App) saveHistory(req StartMigrationRequest, report *types.MigrationReport, migErr error) {
	if a.store == nil || report == nil {
		return
	}

	// 记录构建逻辑与 Web 模式共用（internal/history.BuildRecord）
	record := history.BuildRecord(toConfig(req.Source), toConfig(req.Target), report, migErr)
	if err := a.store.SaveRecord(record); err != nil {
		wailsRuntime.LogErrorf(a.ctx, "保存迁移历史失败: %v", err)
	}
}

// GetMigrationHistory 获取所有迁移历史记录
func (a *App) GetMigrationHistory() []history.MigrationRecord {
	if a.store == nil {
		return []history.MigrationRecord{}
	}
	records, err := a.store.GetRecords()
	if err != nil {
		return []history.MigrationRecord{}
	}
	return records
}

// DeleteMigrationHistory 删除一条迁移历史记录
func (a *App) DeleteMigrationHistory(id int64) SimpleResult {
	if a.store == nil {
		return SimpleResult{Success: false, Error: "历史存储未初始化"}
	}
	if err := a.store.DeleteRecord(id); err != nil {
		return SimpleResult{Success: false, Error: err.Error()}
	}
	return SimpleResult{Success: true}
}

// ====================================================================
// 备份管理与回滚
// ====================================================================

// GetBackupTablesResult 获取备份表列表结果
type GetBackupTablesResult struct {
	Success bool                      `json:"success"`
	Tables  []service.BackupTableItem `json:"tables,omitempty"`
	Error   string                    `json:"error,omitempty"`
}

// GetBackupTables 获取目标库中所有备份表（以 _bak_ 开头的表）
func (a *App) GetBackupTables(req ConnectionRequest) GetBackupTablesResult {
	ctx, cancel := context.WithTimeout(a.ctx, 60*time.Second)
	defer cancel()
	backups, err := a.backupService.GetBackupTables(ctx, toConfig(req))
	if err != nil {
		return GetBackupTablesResult{Success: false, Error: err.Error()}
	}
	return GetBackupTablesResult{Success: true, Tables: backups}
}

// RestoreTableResult 回滚结果
type RestoreTableResult struct {
	Success    bool   `json:"success"`
	BackupName string `json:"backupName"`
	Original   string `json:"original,omitempty"`
	Error      string `json:"error,omitempty"`
	Warning    string `json:"warning,omitempty"`
}

// RestoreRequest 回滚/删除备份请求（前端统一传单个对象）
type RestoreRequest struct {
	Connection  ConnectionRequest `json:"connection"`
	BackupName  string            `json:"backupName,omitempty"`
	BackupNames []string          `json:"backupNames,omitempty"`
}

// saveBackupAudit records backup operations while deliberately excluding credentials.
func (a *App) saveBackupAudit(config types.ConnectionConfig, action, backupName, status, details string) {
	if a.store == nil {
		return
	}
	host := config.Host
	if config.Type == "sqlite" || config.Type == "access" {
		host = "(file)"
	}
	record := history.BackupAuditRecord{
		Action: action, DatabaseType: string(config.Type), Host: host,
		Database: config.Database, BackupName: backupName, Status: status, Details: details,
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := a.store.SaveBackupAudit(record); err != nil && a.ctx != nil {
		wailsRuntime.LogErrorf(a.ctx, "保存备份操作审计失败: %v", err)
	}
}

// GetBackupAudit returns recent backup operation history.
func (a *App) GetBackupAudit() []history.BackupAuditRecord {
	return a.GetBackupAuditFiltered("", "")
}

// GetBackupAuditFiltered returns backup audit records filtered by operation and result.
func (a *App) GetBackupAuditFiltered(action, status string) []history.BackupAuditRecord {
	if a.store == nil {
		return []history.BackupAuditRecord{}
	}
	records, err := a.store.QueryBackupAudit(action, status, 100)
	if err != nil {
		if a.ctx != nil {
			wailsRuntime.LogErrorf(a.ctx, "读取备份操作审计失败: %v", err)
		}
		return []history.BackupAuditRecord{}
	}
	return records
}

// ClearBackupAudit deletes audit history after the UI's explicit confirmation.
func (a *App) ClearBackupAudit() SimpleResult {
	if a.store == nil {
		return SimpleResult{Success: false, Error: "备份审计存储不可用"}
	}
	if err := a.store.DeleteAllBackupAudit(); err != nil {
		return SimpleResult{Success: false, Error: err.Error()}
	}
	return SimpleResult{Success: true}
}

// RestoreTable 从备份恢复单张表
// 注意：会删除当前同名表并将备份表重命名回原表名（丢弃迁移写入的新数据）
func (a *App) RestoreTable(req RestoreRequest) RestoreTableResult {
	ctx, cancel := context.WithTimeout(a.ctx, 120*time.Second)
	defer cancel()
	config := toConfig(req.Connection)
	originalName, err := a.backupService.RestoreTable(ctx, config, req.BackupName)
	if err != nil {
		var committedErr *types.RestoreCommittedError
		if errors.As(err, &committedErr) {
			a.saveBackupAudit(config, "restore", req.BackupName, "warning", err.Error())
			return RestoreTableResult{Success: true, BackupName: req.BackupName, Original: originalName, Warning: err.Error()}
		}
		a.saveBackupAudit(config, "restore", req.BackupName, "failed", err.Error())
		return RestoreTableResult{Success: false, BackupName: req.BackupName, Error: err.Error()}
	}
	a.saveBackupAudit(config, "restore", req.BackupName, "success", "恢复完成")
	return RestoreTableResult{Success: true, BackupName: req.BackupName, Original: originalName}
}

// RestoreAllResult 批量回滚结果
type RestoreAllResult struct {
	SuccessCount   int      `json:"successCount"`
	FailedCount    int      `json:"failedCount"`
	CancelledCount int      `json:"cancelledCount"`
	RestoredItems  []string `json:"restoredItems,omitempty"`
	FailedItems    []string `json:"failedItems,omitempty"`
	CancelledItems []string `json:"cancelledItems,omitempty"`
	Warnings       []string `json:"warnings,omitempty"`
}

// RestoreAllTables 批量从备份恢复多张表
func (a *App) RestoreAllTables(req RestoreRequest) RestoreAllResult {
	ctx, cancel := context.WithTimeout(a.ctx, 300*time.Second)
	defer cancel()
	config := toConfig(req.Connection)
	r := a.backupService.RestoreAllTables(ctx, config, req.BackupNames)
	status := "success"
	if r.FailedCount > 0 || r.CancelledCount > 0 { status = "partial" }
	if r.SuccessCount == 0 && r.FailedCount > 0 { status = "failed" }
	if len(r.Warnings) > 0 && r.FailedCount == 0 && r.CancelledCount == 0 { status = "warning" }
	details := fmt.Sprintf("成功 %d，失败 %d，取消 %d", r.SuccessCount, r.FailedCount, r.CancelledCount)
	if len(r.Warnings) > 0 { details += "；警告: " + strings.Join(r.Warnings, "；") }
	if len(r.FailedItems) > 0 { details += "；失败明细: " + strings.Join(r.FailedItems, "；") }
	a.saveBackupAudit(config, "restore_batch", strings.Join(req.BackupNames, ", "), status, details)
	return RestoreAllResult{
		SuccessCount: r.SuccessCount, FailedCount: r.FailedCount,
		CancelledCount: r.CancelledCount, RestoredItems: r.RestoredItems,
		FailedItems: r.FailedItems, CancelledItems: r.CancelledItems, Warnings: r.Warnings,
	}
}

// DeleteBackup 删除一个备份表（确认迁移无误后清理）
func (a *App) DeleteBackup(req RestoreRequest) SimpleResult {
	ctx, cancel := context.WithTimeout(a.ctx, 120*time.Second)
	defer cancel()
	config := toConfig(req.Connection)
	if err := a.backupService.DeleteBackup(ctx, config, req.BackupName); err != nil {
		a.saveBackupAudit(config, "delete_backup", req.BackupName, "failed", err.Error())
		return SimpleResult{Success: false, Error: err.Error()}
	}
	a.saveBackupAudit(config, "delete_backup", req.BackupName, "success", "备份已删除")
	return SimpleResult{Success: true}
}

// ====================================================================
// SQL 工具（脚本转换 / 方言体检 / 切换前数据校验）
// ====================================================================

// LintSQLRequest SQL 方言体检请求
type LintSQLRequest struct {
	SourceDialect string `json:"sourceDialect"`
	TargetDialect string `json:"targetDialect"`
	SQL           string `json:"sql"`
}

// ConvertSQL 把 SQL 脚本从源方言转换为目标方言（转换后自动附目标方言体检提示）
func (a *App) ConvertSQL(req service.ConvertSQLRequest) *service.ConvertSQLResult {
	return a.sqlService.ConvertSQL(req)
}

// LintSQL 对 SQL 脚本做源→目标方言兼容性体检（不改写内容，只报告问题）
func (a *App) LintSQL(req LintSQLRequest) *sqllint.Report {
	source, err := service.ParseDialect(req.SourceDialect)
	if err != nil {
		return &sqllint.Report{SourceDialect: req.SourceDialect, TargetDialect: req.TargetDialect}
	}
	target, err := service.ParseDialect(req.TargetDialect)
	if err != nil {
		return &sqllint.Report{SourceDialect: req.SourceDialect, TargetDialect: req.TargetDialect}
	}
	return sqllint.Lint(source, target, req.SQL)
}

// ValidateData 切换前数据校验（行数对比 + 抽样逐字段比对，只读不动数据）
func (a *App) ValidateData(req service.ValidateRequest) *service.ValidateReport {
	// 全库行数统计+抽样比对可能较慢，给足超时
	ctx, cancel := context.WithTimeout(a.ctx, 30*time.Minute)
	defer cancel()
	return a.sqlService.ValidateData(ctx, req)
}

// GenerateMigrationGuide 生成迁移适配指南（只读源库元数据 + 转换预演，不动数据）
func (a *App) GenerateMigrationGuide(source ConnectionRequest, targetDialect string, tables []string) *service.GuideReport {
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Minute)
	defer cancel()
	return a.sqlService.GenerateMigrationGuide(ctx, toConfig(source), targetDialect, tables)
}

// CheckCompatibilityRequest 兼容性检查请求
type CheckCompatibilityRequest struct {
	Source ConnectionRequest `json:"source"`
	Target ConnectionRequest `json:"target"`
	Tables []string          `json:"tables,omitempty"`
}

// CheckCompatibility 迁移后扫描目标库结构，与源库逐项对比（只读）
func (a *App) CheckCompatibility(req CheckCompatibilityRequest) *service.CompatReport {
	ctx, cancel := context.WithTimeout(a.ctx, 30*time.Minute)
	defer cancel()
	return a.sqlService.CheckCompatibility(ctx, service.CheckCompatParams{
		Source: toConfig(req.Source),
		Target: toConfig(req.Target),
		Tables: req.Tables,
	})
}

// GenerateConnStrings 生成各语言连接字符串模板（纯函数不触库）
func (a *App) GenerateConnStrings(req ConnectionRequest) *service.ConnStrResult {
	return a.sqlService.GenerateConnStrings(toConfig(req))
}

// ListWatermarks 列出目标库水位线记录
func (a *App) ListWatermarks(target ConnectionRequest) types.WatermarkResult {
	tgtCfg := toConfig(target)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	result := types.WatermarkResult{}
	tgt := types.NewAdapter(tgtCfg.Type)
	if tgt == nil {
		result.Error = "不支持的目标数据库类型"
		return result
	}
	if err := tgt.Connect(ctx, tgtCfg); err != nil {
		result.Error = "连接目标库失败: " + err.Error()
		return result
	}
	defer tgt.Close()
	wm, ok := tgt.(types.WatermarkManager)
	if !ok {
		result.Error = "目标库不支持水位线管理（仅 PG 系）"
		return result
	}
	records, err := wm.ListWatermarks(ctx)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	result.Records = records
	return result
}

// SetWatermark 手工设置基线（列名+值）
func (a *App) SetWatermark(target ConnectionRequest, tableName, incrColumn, watermark string) types.SimpleResult {
	tgtCfg := toConfig(target)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	result := types.SimpleResult{}
	tgt := types.NewAdapter(tgtCfg.Type)
	if tgt == nil {
		result.Error = "不支持的目标数据库类型"
		return result
	}
	if err := tgt.Connect(ctx, tgtCfg); err != nil {
		result.Error = "连接目标库失败: " + err.Error()
		return result
	}
	defer tgt.Close()
	wm, ok := tgt.(types.WatermarkManager)
	if !ok {
		result.Error = "目标库不支持水位线管理（仅 PG 系）"
		return result
	}
	if err := wm.SetWatermark(ctx, tableName, incrColumn, watermark); err != nil {
		result.Error = err.Error()
	}
	return result
}

// DeleteWatermark 删除水位线记录（下次增量重新做基线）
func (a *App) DeleteWatermark(target ConnectionRequest, tableName string) types.SimpleResult {
	tgtCfg := toConfig(target)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	result := types.SimpleResult{}
	tgt := types.NewAdapter(tgtCfg.Type)
	if tgt == nil {
		result.Error = "不支持的目标数据库类型"
		return result
	}
	if err := tgt.Connect(ctx, tgtCfg); err != nil {
		result.Error = "连接目标库失败: " + err.Error()
		return result
	}
	defer tgt.Close()
	wm, ok := tgt.(types.WatermarkManager)
	if !ok {
		result.Error = "目标库不支持水位线管理（仅 PG 系）"
		return result
	}
	if err := wm.DeleteWatermark(ctx, tableName); err != nil {
		result.Error = err.Error()
	}
	return result
}
