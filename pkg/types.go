package types

import (
	"context"
	"fmt"
	"strings"
)

// DatabaseType 数据库类型枚举
type DatabaseType string

const (
	// 第一阶段：开源主流
	MySQL      DatabaseType = "mysql"
	PostgreSQL DatabaseType = "postgres"
	SQLite     DatabaseType = "sqlite"
	MariaDB    DatabaseType = "mariadb"
	OceanBase  DatabaseType = "oceanbase"

	// 第二阶段：云原生与国产化
	TiDB        DatabaseType = "tidb"
	PolarDB     DatabaseType = "polardb"
	OpenGauss   DatabaseType = "opengauss"
	Dameng      DatabaseType = "dameng"
	KingbaseES  DatabaseType = "kingbase"
	Aurora      DatabaseType = "aurora"
	CockroachDB DatabaseType = "cockroachdb"

	// 第三阶段：主流商业与 NoSQL
	Oracle      DatabaseType = "oracle"
	MSSQL       DatabaseType = "mssql"
	Db2         DatabaseType = "db2"
	MongoDB     DatabaseType = "mongodb"
	Redis       DatabaseType = "redis"
	Cassandra   DatabaseType = "cassandra"
	ScyllaDB    DatabaseType = "scylladb"
	InfluxDB    DatabaseType = "influxdb"
	TimescaleDB DatabaseType = "timescaledb"
	TDengine    DatabaseType = "tdengine"

	// 第四阶段：桌面/文件型数据库
	Access DatabaseType = "access"
)

// ConnectionConfig 数据库连接配置
type ConnectionConfig struct {
	Type     DatabaseType `json:"type"`
	Host     string       `json:"host"`
	Port     int          `json:"port"`
	Username string       `json:"username"`
	Password string       `json:"password"`
	Database string       `json:"database"`
	SSLMode  string       `json:"sslMode,omitempty"`  // PostgreSQL 专用
	Charset  string       `json:"charset,omitempty"`  // MySQL 专用
	Instance string       `json:"instance,omitempty"` // MSSQL 实例名（可选）
}

// TableMeta 表的元数据
type TableMeta struct {
	Name    string `json:"name"`
	Comment string `json:"comment,omitempty"`
}

// ColumnMeta 列的元数据
type ColumnMeta struct {
	Name          string  `json:"name"`
	DataType      string  `json:"dataType"`            // 原始数据类型，如 VARCHAR(255)
	BaseType      string  `json:"baseType"`            // 基础类型，如 VARCHAR
	Length        *int    `json:"length,omitempty"`    // 字段长度
	Precision     *int    `json:"precision,omitempty"` // 精度（DECIMAL）
	Scale         *int    `json:"scale,omitempty"`     // 小数位数（DECIMAL）
	Nullable      bool    `json:"nullable"`
	DefaultValue  *string `json:"defaultValue,omitempty"`
	AutoIncrement bool    `json:"autoIncrement"`
	Unsigned      bool    `json:"unsigned,omitempty"` // MySQL 无符号
	Comment       string  `json:"comment,omitempty"`
	IsPrimaryKey  bool    `json:"isPrimaryKey"`
	Generated     bool    `json:"generated,omitempty"` // 生成列（GENERATED ALWAYS AS / COMPUTED），不可显式 INSERT
	// ExactType 表示 DataType 是源库的精确类型名，中立类型体系无法表达
	// （PG 扩展类型 geometry、枚举、复合类型、数组 text[] 等）。
	// PG 系目标原样使用该类型；其他目标库退回通用类型（值按文本迁移）。
	ExactType bool `json:"exactType,omitempty"`
}

// IndexMeta 索引的元数据
type IndexMeta struct {
	Name      string   `json:"name"`
	Columns   []string `json:"columns"`
	IsUnique  bool     `json:"isUnique"`
	IsPrimary bool     `json:"isPrimary"`      // 主键索引
	Type      string   `json:"type,omitempty"` // BTREE, HASH 等
	// Definition 完整索引定义（PG 系 pg_get_indexdef，含 USING 方法/表达式列/
	// 操作符类/部分索引谓词）。提供时按定义重建以保真；空则按 Columns 重建 btree。
	Definition string `json:"definition,omitempty"`
}

// ForeignKeyMeta 外键的元数据
type ForeignKeyMeta struct {
	Name       string   `json:"name"`
	Columns    []string `json:"columns"`
	RefTable   string   `json:"refTable"`
	RefColumns []string `json:"refColumns"`
	OnDelete   string   `json:"onDelete,omitempty"` // CASCADE, SET NULL, RESTRICT 等
	OnUpdate   string   `json:"onUpdate,omitempty"`
}

// TableSchema 表的完整结构定义
type TableSchema struct {
	Name        string           `json:"name"`
	Comment     string           `json:"comment,omitempty"`
	Columns     []ColumnMeta     `json:"columns"`
	Indexes     []IndexMeta      `json:"indexes,omitempty"`
	ForeignKeys []ForeignKeyMeta `json:"foreignKeys,omitempty"`
	Engine      string           `json:"engine,omitempty"`    // MySQL 专用
	Charset     string           `json:"charset,omitempty"`   // MySQL 专用
	Collation   string           `json:"collation,omitempty"` // MySQL 专用
	Checks      []CheckMeta      `json:"checks,omitempty"`    // CHECK 约束
	Triggers    []TriggerMeta    `json:"triggers,omitempty"`  // 触发器
	// PartitionBy 分区键定义（PG 声明式分区，如 "RANGE (year)"；空=非分区表）
	PartitionBy string `json:"partitionBy,omitempty"`
	// Partitions 分区后代列表（深度升序、父先于子；仅分区父表非空）
	Partitions []PartitionMeta `json:"partitions,omitempty"`
}

// CheckMeta CHECK 约束元数据
type CheckMeta struct {
	Name       string `json:"name"`
	Definition string `json:"definition"` // 约束表达式，如 (age > 0)
}

// TriggerMeta 触发器元数据
type TriggerMeta struct {
	Name       string   `json:"name"`
	Event      string   `json:"event"`             // INSERT, UPDATE, DELETE
	Timing     string   `json:"timing"`            // BEFORE, AFTER, INSTEAD OF
	Table      string   `json:"table"`             // 关联的表
	Body       string   `json:"body"`              // 触发器主体代码（源方言）
	ForEachRow bool     `json:"forEachRow"`        // 是否行级触发
	Columns    []string `json:"columns,omitempty"` // UPDATE 触发器的列列表
}

// RoutineMeta 存储过程/函数元数据
type RoutineMeta struct {
	Name       string         `json:"name"`
	Type       string         `json:"type"` // "procedure" 或 "function"
	Body       string         `json:"body"` // 主体代码（源方言）
	Parameters []RoutineParam `json:"parameters,omitempty"`
	Returns    string         `json:"returns,omitempty"` // 函数返回类型
	Language   string         `json:"language,omitempty"`
}

// RoutineParam 存储过程/函数参数
type RoutineParam struct {
	Name     string `json:"name"`
	DataType string `json:"dataType"`
	Mode     string `json:"mode"` // IN, OUT, INOUT
}

// Row 一行数据，使用 map 表示列名到值的映射
type Row map[string]any

// TablespaceAware 支持表空间/文件组配置的目标适配器。
// 表空间是全局配置（对所有表一致），在连接建立后设置一次即可，
// 与并发表迁移无竞争；Schema 映射因逐表不同，走无状态的限定名传递
// （orchestrator 把表名解析为 "schema.table" 传入适配器），不走接口状态。
type TablespaceAware interface {
	SetTablespace(tablespace string) error
}

// RunSuffixAware 支持注入本次迁移运行唯一后缀的适配器接口。
// 背景：MSSQL 约束/索引对象名在 schema 级唯一，先删后建/备份模式的
// 备份表（RENAME 而来）会携带旧约束名存活，重跑迁移建同名约束必然
// 冲突（真实库实测 Error 2714）。orchestrator 在备份/先删后建模式下
// 注入每次运行唯一的后缀，建表时 PK/CHECK/索引命名追加该后缀去重。
type RunSuffixAware interface {
	SetRunSuffix(suffix string)
}

// PluginMeta 数据库插件/扩展元数据（如 PostGIS、pg_trgm）
type PluginMeta struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// PartitionMeta PG 分区子表元数据（声明式分区的后代）
type PartitionMeta struct {
	Name          string `json:"name"`                    // 分区表名（裸名，不带 schema）
	Parent        string `json:"parent,omitempty"`        // 直接父表名（裸名；根表或上级分区）
	Bound         string `json:"bound,omitempty"`         // pg_get_expr(relpartbound)，如 FOR VALUES FROM ('2018') TO ('2019')
	IsPartitioned bool   `json:"isPartitioned,omitempty"` // 该分区自身再分区（多级分区）
	PartitionBy   string `json:"partitionBy,omitempty"`   // 该分区的 PARTITION BY 定义（IsPartitioned 时非空）
}

// PluginAware 支持数据库插件（扩展）读取与创建的适配器。
// 仅 PG 系数据库实现（扩展是 PG 生态概念）；非 PG 系适配器不实现，
// orchestrator 按能力断言降级跳过。
type PluginAware interface {
	// ListPlugins 列出库中已安装的插件（不含过程语言等系统内置）
	ListPlugins(ctx context.Context) ([]PluginMeta, error)
	// CreatePluginDDL 生成在目标库创建该插件的 DDL（要求幂等）
	CreatePluginDDL(plugin PluginMeta) (string, error)
}

// TableHierarchyAware 支持表继承/分区层级查询的适配器（PG 系声明式分区）。
// orchestrator 用它做存量游离子表清理与层级感知的备份/恢复。
type TableHierarchyAware interface {
	// PartitionChildren 返回表的分区后代（含多级，按深度升序、父先于子）。
	// 非分区表或无后代时返回空切片而非错误。
	PartitionChildren(ctx context.Context, tableName string) ([]PartitionMeta, error)
}

// EnumTypeMeta 枚举类型定义
type EnumTypeMeta struct {
	Name   string   `json:"name"`   // 类型名（裸名，不带 schema）
	Labels []string `json:"labels"` // 枚举标签，按源库定义顺序
}

// EnumTypeAware 支持枚举类型读取与创建的适配器（PG 系）。
// 表列引用的枚举类型必须先于建表存在，否则建表报 type "xxx" does not exist。
type EnumTypeAware interface {
	// EnumTypes 返回给定表的列所引用的枚举类型（去重）；无则返回空切片
	EnumTypes(ctx context.Context, tables []string) ([]EnumTypeMeta, error)
	// EnsureEnumType 确保枚举类型存在：缺失则创建；已存在则补齐目标库缺少的标签。
	// created 表示是否为本次新建，added 为补齐的标签数。
	EnsureEnumType(ctx context.Context, enum EnumTypeMeta) (created bool, added int, err error)
}

// SplitQualified 将可能带 Schema 限定的表名拆分为 (schema, table)。
// "a.b" -> ("a", "b")；"b" -> ("", "b")。
// 约定：orchestrator 仅在配置了 Schema 映射时才生成限定名；
// 未配置映射时表名原样传递，不会引入点号。
func SplitQualified(name string) (schema, table string) {
	if i := strings.IndexByte(name, '.'); i >= 0 {
		return name[:i], name[i+1:]
	}
	return "", name
}

// MigrationConfig 迁移配置
type MigrationConfig struct {
	Source          ConnectionConfig  `json:"source"`
	Target          ConnectionConfig  `json:"target"`
	SQLFilePath     string            `json:"sqlFilePath,omitempty"`   // SQL 文件模式
	SourceDialect   string            `json:"sourceDialect,omitempty"` // SQL 文件的源方言
	Tables          []string          `json:"tables,omitempty"`        // 指定迁移的表，空表示全部
	StructureOnly   bool              `json:"structureOnly"`           // 仅迁移结构
	DataOnly        bool              `json:"dataOnly"`                // 仅迁移数据
	BatchSize       int               `json:"batchSize"`               // 批量写入大小
	LobBatchSize    int              `json:"lobBatchSize,omitempty"`  // 大字段(LOB)表批量大小（0=默认 200；COPY 流式写入下可适当调大）
	TableFilters    map[string]string `json:"tableFilters,omitempty"` // 按表 WHERE 过滤（源表名 → 条件，如 "created_at >= '2025-01-01'"；仅迁移满足条件的行）
	DeferIndexes    bool             `json:"deferIndexes,omitempty"`  // 延后二级索引：数据迁移完成后再建索引（bulk load 提速，多索引大表收益明显）
	Concurrency     int               `json:"concurrency"`             // 并发表迁移数
	IgnoreErrors    bool              `json:"ignoreErrors"`            // 单表失败是否跳过
	DropIfExists    bool              `json:"dropIfExists"`            // 目标表存在时是否先删除
	BackupBefore    bool              `json:"backupBefore"`            // 迁移前备份目标库同名表
	AutoRollback    bool              `json:"autoRollback"`            // 迁移失败时自动回滚到备份
	MigrateTriggers bool              `json:"migrateTriggers"`         // 迁移触发器
	MigrateRoutines bool              `json:"migrateRoutines"`         // 迁移存储过程/函数
	MigratePlugins  bool              `json:"migratePlugins"`          // 迁移插件/扩展（如 PostGIS，仅 PG 系生效；先于建表执行）

	// Schema 映射与表空间（不配置时行为与既往版本完全一致）
	SchemaDefault string            `json:"schemaDefault,omitempty"` // 全局默认目标 Schema（空=目标连接默认库）
	SchemaTables  map[string]string `json:"schemaTables,omitempty"`  // 按表覆盖：源表名 -> 目标 Schema
	SchemaRegex   []SchemaRule      `json:"schemaRegex,omitempty"`   // 正则规则（按顺序匹配，首个命中生效）
	Tablespace    string            `json:"tablespace,omitempty"`    // 目标表空间/文件组（支持的目标库才生效）

	// 增量同步（水位线轮询方案，当前仅 PG 系 → PG 系生效）。
	// 首次运行水位线为空即全量基线（UPSERT 幂等），后续只搬增量；分区表
	// 以父表为读写对象（SELECT/INSERT 父表自动路由分区，无需感知子分区）。
	SyncMode         string            `json:"syncMode,omitempty"`         // "increment"=增量同步；空=一次性全量迁移（默认）
	IncrementColumns map[string]string `json:"incrementColumns,omitempty"` // 按表指定增量标识列（源表名→列名）；未指定的自动探测
	SyncIntervalSec  int               `json:"syncIntervalSec,omitempty"`  // >0 时按该间隔（秒）持续轮询；0=执行一轮后结束
}

// SchemaRule 正则形式的 Schema 映射规则
// Target 支持 $1/$2 捕获组引用（regexp.ReplaceAllString 语义）
type SchemaRule struct {
	Pattern string `json:"pattern"`
	Target  string `json:"target"`
}

// ProgressInfo 迁移进度信息
type ProgressInfo struct {
	Phase           string  `json:"phase"` // "parsing", "structure", "data", "verifying", "done"
	CurrentTable    string  `json:"currentTable"`
	ProcessedRows   int64   `json:"processedRows"`
	TotalRows       int64   `json:"totalRows"`
	TablesCompleted int     `json:"tablesCompleted"`
	TablesTotal     int     `json:"tablesTotal"`
	Percent         float64 `json:"percent"`
	Elapsed         string  `json:"elapsed"`
	Remaining       string  `json:"remaining,omitempty"`
}

// LogEntry 日志条目
type LogEntry struct {
	Time    string `json:"time"`
	Level   string `json:"level"` // "INFO", "WARN", "ERROR"
	Table   string `json:"table,omitempty"`
	Message string `json:"message"`
}

// MigrationReport 迁移报告
type MigrationReport struct {
	StartTime        string        `json:"startTime"`
	EndTime          string        `json:"endTime"`
	Duration         string        `json:"duration"`
	LogFile          string        `json:"logFile,omitempty"` // 本次迁移完整日志的本地文件路径
	TablesTotal      int           `json:"tablesTotal"`
	TablesSuccess    int           `json:"tablesSuccess"`
	TablesFailed     int           `json:"tablesFailed"`
	TablesCancelled  int           `json:"tablesCancelled,omitempty"` // 用户取消时未完成的表数
	TotalRows        int64         `json:"totalRows"`
	FailedTables     []string      `json:"failedTables,omitempty"`
	TableDetails     []TableReport `json:"tableDetails"`
	Backups          []BackupInfo  `json:"backups,omitempty"`          // 备份记录
	RollbackCount    int           `json:"rollbackCount,omitempty"`    // 回滚的表数
	Error            string        `json:"error,omitempty"`            // 迁移失败原因（含取消）
	CleanupWarnings  []string      `json:"cleanupWarnings,omitempty"`     // 数据迁移结束后的资源清理警告
	Warnings         []string      `json:"warnings,omitempty"`              // 非致命但需要人工关注的迁移后处理警告
	TriggersMigrated int           `json:"triggersMigrated,omitempty"` // 迁移的触发器数
	RoutinesMigrated int           `json:"routinesMigrated,omitempty"` // 迁移的存储过程/函数数
	TriggerErrors    []string      `json:"triggerErrors,omitempty"`    // 触发器迁移失败列表
	RoutineErrors    []string      `json:"routineErrors,omitempty"`    // 存储过程迁移失败列表
	PluginsMigrated  int           `json:"pluginsMigrated,omitempty"`  // 迁移的插件/扩展数
	PluginErrors     []string      `json:"pluginErrors,omitempty"`     // 插件迁移失败列表
	FKErrors         []string      `json:"fkErrors,omitempty"`         // 外键补建失败列表（不影响数据，需人工核对）
}

// TableReport 单表迁移报告
type TableReport struct {
	TableName     string `json:"tableName"`
	Rows          int64  `json:"rows"`
	Status        string `json:"status"` // "success", "failed", "skipped", "rolled_back"
	Error         string `json:"error,omitempty"`
	RollbackError string `json:"rollbackError,omitempty"` // 自动回滚失败原因（保留原始迁移错误）
	Duration      string `json:"duration"`
	BackupTable   string `json:"backupTable,omitempty"` // 备份表名（如果有）
	RolledBack    bool   `json:"rolledBack,omitempty"`  // 是否已回滚
}

// BackupInfo 单表备份信息
type BackupInfo struct {
	OriginalTable string `json:"originalTable"`
	BackupTable   string `json:"backupTable"`
	CreatedAt     string `json:"createdAt"`
	Restored      bool   `json:"restored,omitempty"` // 是否已恢复
}

// SyncStateTableName 增量同步水位线状态表名（PG 系目标库）
const SyncStateTableName = "_dbbridge_sync_state"

// WatermarkRecord 水位线记录（增量同步状态表的一行）
type WatermarkRecord struct {
	TableName  string `json:"tableName"`
	IncrColumn string `json:"incrColumn"`
	Watermark  string `json:"watermark"` // 空串 = 已登记、基线未完成
	UpdatedAt  string `json:"updatedAt"`
	SyncedRows int64  `json:"syncedRows"`
}

// WatermarkManager 可选能力：水位线状态表的查询与手工管理
// （查看 / 手工设置基线 / 删除记录）。手工设置基线用于"目标端数据
// 已通过其他方式就位、跳过基线直接进入增量"的场景——调用方须先
// 确认目标端数据完整，否则缺失数据将被永久跳过。
type WatermarkManager interface {
	ListWatermarks(ctx context.Context) ([]WatermarkRecord, error)
	SetWatermark(ctx context.Context, tableName, incrColumn, watermark string) error
	DeleteWatermark(ctx context.Context, tableName string) error
}

// WatermarkResult 水位线列表响应（桌面绑定）
type WatermarkResult struct {
	Records []WatermarkRecord `json:"records,omitempty"`
	Error   string            `json:"error,omitempty"`
}

// SimpleResult 通用操作结果（桌面绑定）
type SimpleResult struct {
	OK    bool   `json:"ok,omitempty"`
	Error string `json:"error,omitempty"`
}

// RestoreCommittedError indicates that a restore transaction committed, but a
// post-commit cleanup step failed. Callers must report the data as restored
// while surfacing the cleanup problem as a warning.
type RestoreCommittedError struct {
	Err error
}

func (e *RestoreCommittedError) Error() string {
	if e == nil || e.Err == nil {
		return "restore committed, but post-commit cleanup failed"
	}
	return e.Err.Error()
}

func (e *RestoreCommittedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// BackupDeletedError indicates that the backup was deleted, but a subsequent
// cleanup step (such as closing the database connection) failed. Callers must
// report deletion as completed while surfacing the cleanup problem as a warning.
type BackupDeletedError struct {
	Err error
}

func (e *BackupDeletedError) Error() string {
	if e == nil || e.Err == nil {
		return "backup deleted, but post-delete cleanup failed"
	}
	return e.Err.Error()
}

func (e *BackupDeletedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// BackupListWarning indicates that the backup list was read successfully, but
// a subsequent cleanup step failed. The returned list remains usable.
type BackupListWarning struct {
	Err error
}

func (e *BackupListWarning) Error() string {
	if e == nil || e.Err == nil {
		return "backup list retrieved, but post-query cleanup failed"
	}
	return e.Err.Error()
}

func (e *BackupListWarning) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// PartialWriteError reports a non-transactional batch write whose outcome is
// not fully successful. CommittedRows counts confirmed successful input rows;
// UncertainRows counts commands whose outcome could not be confirmed; the
// remainder were not attempted. It is safe for callers to use CommittedRows
// for progress accounting without treating uncertain writes as committed.
type PartialWriteError struct {
	CommittedRows    int64
	UncertainRows    int64
	NotAttemptedRows int64
	TotalRows        int64
	Err              error
}

func (e *PartialWriteError) Error() string {
	if e == nil {
		return "partial batch write"
	}
	if e.Err == nil {
		return fmt.Sprintf("partial batch write: committed %d/%d rows, %d uncertain, %d not attempted",
			e.CommittedRows, e.TotalRows, e.UncertainRows, e.NotAttemptedRows)
	}
	return fmt.Sprintf("partial batch write: committed %d/%d rows, %d uncertain, %d not attempted: %v",
		e.CommittedRows, e.TotalRows, e.UncertainRows, e.NotAttemptedRows, e.Err)
}

func (e *PartialWriteError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// BackupCreatedError reports that a complete backup copy exists even though
// a later step (for example, deleting the source table) failed. The backup is
// safe to register as a recoverable point; other retained/ambiguous artifacts
// must not be represented as completed backups.
type BackupCreatedError struct {
	BackupName string
	Err        error
}

func (e *BackupCreatedError) Error() string {
	if e == nil {
		return "backup was created, but a subsequent step failed"
	}
	if e.Err == nil {
		return fmt.Sprintf("backup %q was created, but a subsequent step failed", e.BackupName)
	}
	return fmt.Sprintf("backup %q was created, but a subsequent step failed: %v", e.BackupName, e.Err)
}

func (e *BackupCreatedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
