package types

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// DatabaseAdapter 数据库适配器接口
// 每种数据库（MySQL、PostgreSQL、SQLite 等）实现此接口。
//
// 设计约定：
//   - 所有涉及网络/IO 的方法都接收 context.Context，以支持取消与超时；
//   - 关系型数据库适配器的 WriteData 使用内部事务保证单批原子性；
//     Redis、IoTDB 等不提供等价事务语义的存储可能部分提交，错误必须说明已提交/不确定的范围；
//   - 适配器不暴露跨调用的会话级事务（历史版本的裸 BEGIN/COMMIT 在连接池上不成立，已移除）；
//   - 适配器实例是无状态的（除连接本身），可安全并发使用。
type DatabaseAdapter interface {
	// 连接管理
	Connect(ctx context.Context, config ConnectionConfig) error
	Close() error
	GetVersion(ctx context.Context) (string, error)

	// 元数据读取（直连模式）
	GetTables(ctx context.Context) ([]TableMeta, error)
	GetTableSchema(ctx context.Context, tableName string) (TableSchema, error)
	GetRowCount(ctx context.Context, tableName string) (int64, error)
	TableExists(ctx context.Context, tableName string) (bool, error)

	// DDL 生成（纯函数，不触库）
	GenerateCreateTableDDL(table TableSchema) (string, error)
	GenerateDropTableDDL(tableName string) (string, error)

	// 备份与恢复
	// BackupTable 将 tableName 重命名为备份名，返回备份表名
	BackupTable(ctx context.Context, tableName string) (backupName string, err error)
	// RestoreFromBackup 将备份表恢复为原表名（会删除当前同名表）
	RestoreFromBackup(ctx context.Context, backupName, originalName string) error
	// DropBackup 删除备份表
	DropBackup(ctx context.Context, backupName string) error

	// 数据操作
	// ReadData 按偏移量分页读取（无主键表或复合主键表的兜底方案）
	ReadData(ctx context.Context, tableName string, offset, limit int) ([]Row, error)
	// ReadDataKeyset 基于单列主键的游标分页读取，lastKey 为上一批末行的主键值（nil 表示从头开始）
	ReadDataKeyset(ctx context.Context, tableName, keyColumn string, lastKey any, limit int) ([]Row, error)
	// WriteData 批量写入；批次原子性取决于具体适配器及底层存储的事务能力
	WriteData(ctx context.Context, tableName string, columns []string, rows []Row) error
	// ExecContext 执行原始 SQL（DDL 等）
	ExecContext(ctx context.Context, sql string) error

	// 类型映射支持
	// MapType 将源数据库的列类型映射为目标数据库的类型
	MapType(col ColumnMeta) string

	// 触发器与存储过程（可选功能，不支持时返回空切片或 nil 错误）
	// GetTriggers 获取数据库中所有触发器定义
	GetTriggers(ctx context.Context) ([]TriggerMeta, error)
	// GetRoutines 获取数据库中所有存储过程和函数定义
	GetRoutines(ctx context.Context) ([]RoutineMeta, error)
	// GenerateTriggerDDL 将源方言的触发器转为目标方言的 DDL
	GenerateTriggerDDL(trigger TriggerMeta, targetDialect DatabaseType) (string, error)
	// GenerateRoutineDDL 将源方言的存储过程/函数转为目标方言的 DDL
	GenerateRoutineDDL(routine RoutineMeta, targetDialect DatabaseType) (string, error)
}

// ForeignKeyDDLGenerator 可选能力：延后添加外键约束。
//
// 背景多张表并发迁移时，若建表 DDL 内联外键，被引用表可能尚未创建
// （MSSQL 报 Error 1767，MySQL 报 Error 1824），导致迁移随机失败。
// 实现该能力的适配器会被编排器改为：先建无外键的表，数据全部迁完后
// 再用 ALTER TABLE 逐条补建外键。
type ForeignKeyDDLGenerator interface {
	// GenerateAddForeignKeyDDL 生成 "ALTER TABLE tableName ADD CONSTRAINT ..." 语句
	GenerateAddForeignKeyDDL(tableName string, fk ForeignKeyMeta) (string, error)
}

// SequenceFixer 可选能力：数据迁移后修复自增序列。
//
// 显式插入自增列的值不会推进序列/种子：
//   - MSSQL：IDENTITY 种子停在初始值，后续 INSERT 报主键冲突；
//   - PostgreSQL：SERIAL 序列停在 1，后续 INSERT 报 duplicate key。
//
// 实现该能力的适配器会在数据迁移完成后被编排器调用。
type SequenceFixer interface {
	// FixAutoIncrementSequences 将表的序列/自增种子重置到当前最大值
	FixAutoIncrementSequences(ctx context.Context, tableName string, columns []ColumnMeta) error
}

// PhysicalRowIDReader 可选能力：无主键表的物理行标识符游标分页。
//
// 当表没有主键也没有单列唯一索引时，OFFSET 深翻页性能 O(N)。
// 实现此接口的适配器可以使用数据库的物理行标识符（如 PostgreSQL ctid、
// Oracle ROWID、MSSQL %%physloc%%）做游标分页，将复杂度降为 O(1)。
//
// 编排器会优先使用主键游标 > 唯一索引游标 > 物理行ID游标 > OFFSET 兜底。
type PhysicalRowIDReader interface {
	// ReadDataByPhysicalRowID 基于物理行标识符的游标分页读取。
	// lastRowID 为上一批末行的物理行ID（nil 表示从头开始），返回值中包含物理行ID用于下一批。
	ReadDataByPhysicalRowID(ctx context.Context, tableName string, lastRowID any, limit int) ([]Row, error)
}

// IncrementalReader 可选能力：水位线增量读取（PG 系实现）。
//
// 按增量列的半开区间 (lower, upper] 读取数据，配合 UpsertWriter 实现
// 幂等增量同步：lower 为上一轮水位线（nil 表示从头开始的全量基线），
// upper 为本轮开始时源表增量列的最大值（轮内新写入的数据留给下一轮）。
// tieColumns 为防边界丢行的次级排序列（通常为主键列去掉增量列后的剩余列，
// 复合主键/分区表主键均适用），配合行值比较构成全序游标；空表示无可用
// tie 列（此时按增量列单列游标，大批量相同增量值时可能跳过边界行）。
type IncrementalReader interface {
	// ReadDataIncremental 按增量区间分页读取。
	// lowerIncr/lowerTie 组成复合游标（lowerTie 与 tieColumns 一一对应）。
	ReadDataIncremental(ctx context.Context, tableName, incrColumn string, tieColumns []string,
		lowerIncr any, lowerTie []any, upperIncr any, limit int) ([]Row, error)
	// MaxColumnValue 返回表某列的当前最大值（无行时返回 nil, nil）
	MaxColumnValue(ctx context.Context, tableName, column string) (any, error)
}

// UpsertWriter 可选能力：UPSERT 批量写入（PG 系 ON CONFLICT 实现）。
//
// pkColumns 非空时按主键做 ON CONFLICT DO UPDATE（幂等，可重放）；
// 为空（无主键表）时退化为 ON CONFLICT DO NOTHING（跳过重复键，
// 行为近似幂等；无约束冲突时仍会插入重复行，属已知限制）。
type UpsertWriter interface {
	// WriteDataUpsert 按 UPSERT 语义批量写入；columns 不含生成列
	WriteDataUpsert(ctx context.Context, tableName string, pkColumns, columns []string, rows []Row) error
}

// CompositeKeysetReader 可选能力：复合主键表的行值比较游标分页。
//
// 背景：数据迁移的 keyset 分页原只支持单列主键，复合主键表回退 OFFSET
// 深翻页（每批 O(N) 扫过前面全部行），几百万行的大表越迁越慢，实测
// 471 万行 LOB 表 3 小时迁不完。PG 系实现本接口后，编排器对复合主键
// 表改用行值比较 (c1,c2,...) > ($1,$2,...) 游标，深翻页降为 O(1)。
type CompositeKeysetReader interface {
	// ReadDataKeysetComposite 按复合主键游标分页读取。
	// lastKeys 为上一批末行各主键列的值（nil 表示从头开始），
	// 与 keyColumns 一一对应；返回按 keyColumns 升序的 limit 行。
	ReadDataKeysetComposite(ctx context.Context, tableName string, keyColumns []string, lastKeys []any, limit int) ([]Row, error)
}

// ChunkHashReader 可选能力：无增量列表的"块 hash 校验修复"同步（PG 系实现）。
//
// 背景：水位线增量依赖时间戳列/自增主键，两者皆无的表无法增量。
// 块 hash 方案：按主键游标分块，服务端计算每行整行指纹（md5(row_to_json)，
// 只传指纹不传行数据），源/目标按主键点查比对——指纹不同或缺行的块内
// 行数重搬（UPSERT 幂等）。能发现 UPDATE；DELETE 与水位线方案同为已知
// 边界（目标端多余行不删除，仅计数提示）。
//
// 适用前提：表有主键（复合主键亦可，整组作为游标与点查键）；
// 源/目标为同大版本 PG（row_to_json 输出格式跨大版本可能变化）。
type ChunkHashReader interface {
	// ReadChunkHashes 按主键游标读取一批行的主键值与整行指纹。
	// lastKeys 为上一批末行主键值（nil 表示从头开始），与 keyColumns 一一对应；
	// 返回按 keyColumns 升序的 limit 行，每行 Keys 与 keyColumns 顺序对应。
	ReadChunkHashes(ctx context.Context, tableName string, keyColumns []string, lastKeys []any, limit int) ([]ChunkRow, error)

	// ReadChunkHashesByKeys 按主键集合点查行指纹（目标端比对用）。
	// 返回行数可能少于 keys（目标端缺行），顺序不保证。
	ReadChunkHashesByKeys(ctx context.Context, tableName string, keyColumns []string, keys [][]any) ([]ChunkRow, error)

	// ReadRowsByKeys 按主键集合读取完整行数据（差异行回读修复用）。
	ReadRowsByKeys(ctx context.Context, tableName string, keyColumns []string, keys [][]any) ([]Row, error)
}

// ChunkRow 单行指纹：主键值与整行哈希。
type ChunkRow struct {
	Keys []any  `json:"keys"` // 主键值（与 keyColumns 顺序对应）
	Hash string `json:"hash"` // 整行指纹（服务端计算）
}

// ConsistentSnapshotSegmentReader provides a shared PostgreSQL MVCC snapshot
// for segment boundaries and every parallel keyset batch.
type ConsistentSnapshotSegmentReader interface {
	SupportsConsistentSnapshot() bool
	BeginConsistentSnapshot(context.Context) (string, error)
	EndConsistentSnapshot(context.Context, string) error
	SegmentBoundariesWithSnapshot(context.Context, string, string, []string, int) ([][]any, error)
	ReadDataSegmentWithSnapshot(context.Context, string, string, []string, []any, []any, int) ([]Row, error)
}

// ConsistentSnapshotPhysicalRowIDReader reads physical-row cursor batches from
// the same exported MVCC snapshot. This keeps no-primary-key PostgreSQL tables
// stable across batches without relying on OFFSET pagination.
type ConsistentSnapshotPhysicalRowIDReader interface {
	ReadDataByPhysicalRowIDWithSnapshot(context.Context, string, string, any, int) ([]Row, error)
}

// SegmentParallelReader 可选能力：按主键范围切段的单表并行分页读取（PG 系实现）。
//
// 背景：大表迁移单线程"读→写"流水线受限于单连接吞吐。本接口支持将表
// 按主键字典序均分为 N 段（NTILE 边界，一次索引扫描），N 个 worker 并行
// "游标读取 + 写入"各自段内数据——单表迁移提速 N 倍（受源库 IO 与目标
// 库写入吞吐上限约束）。范围条件使用与 v2.1.8 相同的"索引友好骨架"形式，
// 确保段边界与游标都完整利用复合主键索引。
//
// 适用前提：表有主键（复合主键亦可）；行数达到并行阈值（切分扫描的
// 成本在大表上才值得）；源库为 PG 系（写入端任意支持 UPSERT/INSERT 的库）。
type SegmentParallelReader interface {
	// SegmentBoundaries 将表按主键顺序均分为 segments 段，返回每段的
	// 上界键（段 i 的字典序最大主键值，按段序排列；末段上界即全表最大值）。
	// 实际返回段数可能少于请求（表行数少于段数时）。
	SegmentBoundaries(ctx context.Context, tableName string, keyColumns []string, segments int) ([][]any, error)

	// ReadDataSegment 按主键游标读取段内数据。
	// lastKeys 为上一批末行主键值（nil 表示从段首开始），与 keyColumns 对应；
	// endKeys 为本段上界键（nil 表示无上界），段内数据满足
	// (start, end] 字典序范围且 ORDER BY keyColumns ASC。
	ReadDataSegment(ctx context.Context, tableName string, keyColumns []string, lastKeys, endKeys []any, limit int) ([]Row, error)
}

// ValidateWriteData 检查关系型批量写入的列清单，避免空列或重复列生成无效/歧义 SQL。
// 空 rows 由调用方先行作为 no-op 处理；有数据时至少需要一个有效且唯一的列名。
func ValidateWriteData(columns []string, rows []Row) error {
	if len(rows) == 0 {
		return nil
	}
	if len(columns) == 0 {
		return fmt.Errorf("写入列清单不能为空")
	}
	seen := make(map[string]struct{}, len(columns))
	for i, column := range columns {
		if strings.TrimSpace(column) == "" {
			return fmt.Errorf("第 %d 个写入列名为空", i+1)
		}
		if _, exists := seen[column]; exists {
			return fmt.Errorf("写入列名重复: %q", column)
		}
		seen[column] = struct{}{}
	}
	return nil
}

// AdapterFactory 适配器工厂函数类型
type AdapterFactory func() DatabaseAdapter

// adapterRegistry 适配器注册表
var adapterRegistry = make(map[DatabaseType]AdapterFactory)

// RegisterAdapter 注册一个数据库适配器
func RegisterAdapter(dbType DatabaseType, factory AdapterFactory) {
	adapterRegistry[dbType] = factory
}

// NewAdapter 根据数据库类型创建适配器实例
func NewAdapter(dbType DatabaseType) DatabaseAdapter {
	if factory, ok := adapterRegistry[dbType]; ok {
		return factory()
	}
	return nil
}

// SupportedDatabases 返回已注册的数据库类型列表
func SupportedDatabases() []DatabaseType {
	dbs := make([]DatabaseType, 0, len(adapterRegistry))
	for t := range adapterRegistry {
		dbs = append(dbs, t)
	}
	sort.Slice(dbs, func(i, j int) bool {
		return dbs[i] < dbs[j]
	})
	return dbs
}

// TablePreflight 增量同步预检结果：单张表的增量能力探测与推荐。
// 在发起同步前展示，让用户提前知道每张表将采用的模式与局限，
// 避免跑到一半才发现表无法增量（如无增量列报错、自增主键漏 UPDATE）。
type TablePreflight struct {
	TableName     string `json:"tableName"`
	Mode          string `json:"mode"`          // "watermark"（水位线）| "chunkhash"（块 hash 修复）| "unsupported"（无法增量）
	IncrementCol  string `json:"incrementCol"`  // 探测到的增量列（unsupported 时为空）
	IncrementKind string `json:"incrementKind"` // "timestamp" | "number" | ""
	Capture       string `json:"capture"`       // 能捕获的变更："新增+更新" | "仅新增" | "新增+更新(无删除)" | "无"
	Suggestion    string `json:"suggestion"`    // 人类可读的建议与说明
}

// PreflightResult 增量预检响应（桌面绑定/Web 通用）
type PreflightResult struct {
	Preflight []TablePreflight `json:"preflight,omitempty"`
	Error     string           `json:"error,omitempty"`
}

// TableFilterSetter 可选能力：按表设置 WHERE 过滤条件（源端读取时生效）。
// 用于大表只迁活跃数据（如近一年）的场景——过滤条件为 SQL 表达式，
// 由具备源库权限的操作者输入；结构迁移不受过滤影响（结构仍全量）。
// 注意：数据校验需使用相同过滤条件比对，否则行数会不一致。
type TableFilterSetter interface {
	SetTableFilters(filters map[string]string)
}

// EstimatedRowCounter 可选能力：返回表行数估算值（来自优化器统计信息，
// 毫秒级返回，不扫描表）。校验等场景先按估算值快速比对，差异超出
// 容忍带再回退精确 COUNT 复核。估算值依赖统计信息新鲜度（ANALYZE），
// 返回 0 表示无可靠统计（调用方应回退精确计数）。
type EstimatedRowCounter interface {
	GetEstimatedRowCount(ctx context.Context, tableName string) (int64, error)
}
