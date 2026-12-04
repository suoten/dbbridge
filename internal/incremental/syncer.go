// Package incremental 实现基于水位线轮询的增量同步（方案 A）。
//
// 定位：PG 系 → PG 系的单表/多表增量同步，天然支持分区表——
// 源端 SELECT 父表自动覆盖全部分区，目标端 INSERT 父表自动路由分区；
// 分区表的主键天然包含分区键，满足 ON CONFLICT 仲裁列要求。
//
// 工作方式：
//   - 每张表选一个增量标识列（updated_at 类时间戳列优先，其次自增主键）；
//   - 水位线持久化在目标库 _dbbridge_sync_state 表；
//   - 每轮同步：取源表增量列当前最大值 upper，分页搬移 (水位线, upper] 区间，
//     目标端按主键 UPSERT（幂等，可安全重放），完成后水位线推进到 upper；
//   - 首次运行水位线为空，即全量基线同步（UPSERT 保证与存量数据合并）；
//   - SyncIntervalSec > 0 时持续轮询，直到 context 取消。
//
// 已知边界（水位线方案的固有局限，非分区问题）：
//   - 源端 DELETE 不会同步到目标端；
//   - 更新未触碰增量列的行不会被发现（时间戳列要求业务写入时刷新该列）；
//   - 无主键表退化为 ON CONFLICT DO NOTHING，源端存在重复行时会插入重复数据。
package incremental

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"dbbridge/internal/typeconv"
	types "dbbridge/pkg"
)

// errNoIncrementColumn 哨兵错误：表既无 updated_at 类时间戳列也无可用自增主键，
// 水位线增量无从下手。属能力边界而非运行故障——调用方据此将表标记为
// skipped（跳过）而非 failed，UI 上以 WARN 级别提示而非红色错误。
var errNoIncrementColumn = errors.New("no increment column")

// 增量同步状态表：水位线按表持久化在目标库。
// watermark 存文本形式（时间戳/数值统一），绑定参数时 PG 按列类型隐式转换。
const stateTableName = types.SyncStateTableName // 水位线状态表名（常量收敛到 types，供水位线管理共用）

const createStateTableSQL = `CREATE TABLE IF NOT EXISTS ` + stateTableName + ` (
	table_name  text PRIMARY KEY,
	incr_column text NOT NULL,
	watermark   text,
	updated_at  timestamptz NOT NULL DEFAULT now(),
	synced_rows bigint NOT NULL DEFAULT 0
)`

// watermarkStore 目标适配器需具备的水位线读写能力（pgcompat.Base 实现）
type watermarkStore interface {
	QueryWatermark(ctx context.Context, tableName string) (string, error)
	WriteWatermark(ctx context.Context, tableName, incrColumn, watermark string, rows int64) error
}

// ProgressCallback 进度回调（与编排器 ProgressCallback 签名一致）
type ProgressCallback = func(types.ProgressInfo)

// LogCallback 日志回调（与编排器 LogCallback 签名一致）
type LogCallback = func(types.LogEntry)

// Syncer 增量同步器
type Syncer struct {
	source     types.DatabaseAdapter
	target     types.DatabaseAdapter
	config     types.MigrationConfig
	onProgress ProgressCallback
	onLog      LogCallback
}

// New 创建增量同步器。source/target 必须已连接。
func New(source, target types.DatabaseAdapter, config types.MigrationConfig,
	onProgress ProgressCallback, onLog LogCallback) *Syncer {
	if onProgress == nil {
		onProgress = func(types.ProgressInfo) {}
	}
	if onLog == nil {
		onLog = func(types.LogEntry) {}
	}
	// 按表 WHERE 过滤注入源端（水位线读取与行数统计生效）
	if len(config.TableFilters) > 0 {
		if fs, ok := source.(types.TableFilterSetter); ok {
			fs.SetTableFilters(config.TableFilters)
		}
	}
	return &Syncer{
		source:     source,
		target:     target,
		config:     config,
		onProgress: onProgress,
		onLog:      onLog,
	}
}

func (s *Syncer) log(level, table, message string) {
	s.onLog(types.LogEntry{
		Time:    time.Now().Format("15:04:05"),
		Level:   level,
		Table:   table,
		Message: message,
	})
}

// Run 执行增量同步。单轮模式（SyncIntervalSec<=0）跑完一轮即返回；
// 持续模式按配置间隔轮询，直到 ctx 取消（返回已完成部分的报告，不视为错误）。
func (s *Syncer) Run(ctx context.Context) (*types.MigrationReport, error) {
	report := &types.MigrationReport{StartTime: time.Now().Format("2006-01-02 15:04:05")}
	startAt := time.Now()

	reader, okR := s.source.(types.IncrementalReader)
	upserter, okW := s.target.(types.UpsertWriter)
	if !okR || !okW {
		return report, fmt.Errorf("增量同步当前仅支持 PG 系数据库（源/目标需支持增量读取与 UPSERT）；源=%s 目标=%s",
			s.config.Source.Type, s.config.Target.Type)
	}

	// 不适用的迁移选项显式拒绝，避免静默失效让用户误以为有保护
	if s.config.BackupBefore || s.config.DropIfExists || s.config.StructureOnly {
		return report, fmt.Errorf("增量同步模式不支持 backupBefore/dropIfExists/structureOnly 选项")
	}

	s.log("INFO", "", "增量同步模式（水位线轮询），水位线持久化于目标库 "+stateTableName)

	// 确保水位线状态表存在
	if err := s.target.ExecContext(ctx, createStateTableSQL); err != nil {
		return report, fmt.Errorf("创建水位线状态表 %s 失败: %w", stateTableName, err)
	}

	// 表列表
	tables := s.config.Tables
	if len(tables) == 0 {
		metas, err := s.source.GetTables(ctx)
		if err != nil {
			return report, fmt.Errorf("获取源库表列表失败: %w", err)
		}
		for _, m := range metas {
			tables = append(tables, m.Name)
		}
	}
	report.TablesTotal = len(tables)
	if len(tables) == 0 {
		s.log("WARN", "", "源库没有可同步的表")
	}

	interval := s.config.SyncIntervalSec
	for round := 1; ; round++ {
		if ctx.Err() != nil {
			break
		}
		if interval > 0 {
			s.log("INFO", "", fmt.Sprintf("=== 第 %d 轮同步开始 ===", round))
		}
		s.syncRound(ctx, reader, upserter, tables, report)

		if interval <= 0 {
			break
		}
		// 持续模式：sleep 可被取消打断
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(interval) * time.Second):
		}
	}

	report.EndTime = time.Now().Format("2006-01-02 15:04:05")
	report.Duration = time.Since(startAt).Round(time.Millisecond).String()
	if ctx.Err() != nil {
		report.Error = "增量同步已取消"
	}
	// 终态上报：与 orchestrator 对齐（此前增量完成后 phase 停留在 data，
	// 前端判定为"运行中"，取消按钮与运行中文案在完成后仍然残留）
	finalPhase := "done"
	if ctx.Err() != nil {
		finalPhase = "cancelled"
	}
	s.onProgress(types.ProgressInfo{
		Phase:         finalPhase,
		CurrentTable:  "",
		ProcessedRows: report.TotalRows,
		TotalRows:     report.TotalRows,
		Percent:       100,
	})
	return report, nil
}

// syncRound 执行一轮同步：并发处理所有表。
// 单轮模式下每表追加一条 TableReport；持续轮询模式下仅保留最后一轮结果。
func (s *Syncer) syncRound(ctx context.Context, reader types.IncrementalReader,
	upserter types.UpsertWriter, tables []string, report *types.MigrationReport) {

	workers := s.config.Concurrency
	if workers <= 0 {
		workers = 4
	}
	if workers > len(tables) {
		workers = len(tables)
	}
	if workers <= 0 {
		return
	}

	tableCh := make(chan string)
	var wg sync.WaitGroup
	var mu sync.Mutex

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for tableName := range tableCh {
				if ctx.Err() != nil {
					return
				}
				start := time.Now()
				rows, err := s.syncTable(ctx, reader, upserter, tableName)
				tr := types.TableReport{
					TableName: tableName,
					Rows:      rows,
					Duration:  time.Since(start).Round(time.Millisecond).String(),
				}
			if err != nil {
				if errors.Is(err, errNoIncrementColumn) {
					// 能力边界：无可用增量列的表——有主键时已降级块 hash（syncTable 内），
					// 走到这里的只剩"无主键且不支持块修复"的表：WARN 跳过，不计入失败
					s.log("WARN", tableName, err.Error()+"；该表已跳过增量同步")
					tr.Status = "skipped"
					tr.Error = err.Error()
				} else if ctx.Err() != nil {
					tr.Status = "cancelled"
					tr.Error = "同步已取消"
				} else {
					s.log("ERROR", tableName, err.Error())
					tr.Status = "failed"
					tr.Error = err.Error()
				}
			} else {
				tr.Status = "success"
			}
				mu.Lock()
				report.TableDetails = append(report.TableDetails, tr)
				mu.Unlock()
			}
		}()
	}

	for _, t := range tables {
		tableCh <- t
	}
	close(tableCh)
	wg.Wait()

	// 汇总（持续轮询模式下先按表名去重，只保留各表最后一轮结果）
	mu.Lock()
	defer mu.Unlock()
	if s.config.SyncIntervalSec > 0 {
		latest := make(map[string]types.TableReport, len(tables))
		for _, tr := range report.TableDetails {
			latest[tr.TableName] = tr
		}
		report.TableDetails = report.TableDetails[:0]
		for _, t := range tables {
			if tr, ok := latest[t]; ok {
				report.TableDetails = append(report.TableDetails, tr)
			}
		}
	}
	report.TablesSuccess, report.TablesFailed, report.TotalRows = 0, 0, 0
	report.FailedTables = nil
	for _, tr := range report.TableDetails {
		switch tr.Status {
		case "success":
			report.TablesSuccess++
			report.TotalRows += tr.Rows
		case "failed":
			report.TablesFailed++
			report.FailedTables = append(report.FailedTables, tr.TableName)
		}
	}
}
// syncTable 同步单张表：探测增量列 → 确保目标表存在 → 搬移增量区间 → 推进水位线。
// 返回本轮同步的行数。
func (s *Syncer) syncTable(ctx context.Context, reader types.IncrementalReader,
	upserter types.UpsertWriter, tableName string) (int64, error) {

	schema, err := s.source.GetTableSchema(ctx, tableName)
	if err != nil {
		return 0, fmt.Errorf("获取源表结构失败: %w", err)
	}

	targetName := s.resolveTargetName(tableName)

	// 块 hash + 按表过滤不兼容：指纹比对是全表对全表，过滤会造成假差异
	if len(s.config.TableFilters) > 0 {
		if _, hasFilter := s.config.TableFilters[tableName]; hasFilter {
			return 0, fmt.Errorf("%w: 表 %s 配置了过滤条件但无增量列——块 hash 修复不支持过滤比对，请移除该表过滤或指定增量列", errNoIncrementColumn, tableName)
		}
	}

	// 总行数：进度百分比展示用（统计失败为 0，前端降级为按行数展示）
	totalRows, _ := s.source.GetRowCount(ctx, tableName)

	// 增量列：显式配置优先，否则自动探测
	incrCol, incrKind, err := s.pickIncrementColumn(tableName, schema)
	if err != nil {
		// 无可用增量列 ≠ 直接跳过：有主键的表降级为"块 hash 校验修复"
		// （无增量列的次优解——每轮全表扫描行指纹，能发现 UPDATE，代价高于水位线）；
		// 无主键的表 UPSERT/精确定位无从谈起，仍跳过并建议加主键
		if errors.Is(err, errNoIncrementColumn) {
			pkCols := primaryKeys(schema)
			hashReader, okHash := s.source.(types.ChunkHashReader)
			tgtHashReader, okTgtHash := s.target.(types.ChunkHashReader)
			if len(pkCols) > 0 && okHash && okTgtHash {
				return s.chunkHashSyncTable(ctx, hashReader, tgtHashReader, upserter, tableName)
			}
			if len(pkCols) == 0 {
				return 0, fmt.Errorf("%w: 表 %s 无增量列且无主键，无法修复（建议为表添加主键后重试）", errNoIncrementColumn, tableName)
			}
		}
		return 0, err
	}
	s.log("INFO", tableName, fmt.Sprintf("增量标识列: %s (%s)", incrCol, incrKindLabel(incrKind)))
	if incrKind == incrNumber {
		s.log("WARN", tableName, "增量列为自增主键：只能捕获新增行，UPDATE 不会同步（建议增加 updated_at 类时间戳列）")
	}

	// 防边界丢行的次级排序列：主键列去掉增量列后的剩余列，
	// 配合 PG 行值比较构成全序游标（复合主键/分区表主键均适用）；
	// 结果为空说明增量列本身唯一（如自增主键），退化为单列游标
	pkCols := primaryKeys(schema)
	var tieCols []string
	for _, pk := range pkCols {
		if pk != incrCol {
			tieCols = append(tieCols, pk)
		}
	}

	if err := s.ensureTargetTable(ctx, tableName, targetName, schema); err != nil {
		return 0, err
	}

	// 搬移列：排除生成列（与全量迁移行为一致）
	columns := make([]string, 0, len(schema.Columns))
	for _, c := range schema.Columns {
		if !c.Generated {
			columns = append(columns, c.Name)
		}
	}

	watermark, err := s.loadWatermark(ctx, targetName)
	if err != nil {
		return 0, err
	}
	if watermark == "" {
		s.log("INFO", tableName, "无历史水位线，执行全量基线同步")
	}

	// 本轮上界：源表增量列当前最大值（轮内并发新写入留给下一轮）。
	// 空表返回 nil，直接落初始水位线。
	upper, err := reader.MaxColumnValue(ctx, tableName, incrCol)
	if err != nil {
		return 0, fmt.Errorf("获取增量列上界失败: %w", err)
	}
	if upper == nil {
		if err := s.saveWatermark(ctx, targetName, incrCol, "", 0); err != nil {
			return 0, err
		}
		s.log("INFO", tableName, "源表为空，无数据可同步")
		return 0, nil
	}

	// 时间戳列回看窗口：提交晚于读取游标但增量值 <= 上界的行会被本轮漏掉，
	// 每轮从 水位线-1s 重读，UPSERT 幂等保证最终一致（数值自增列无此问题）。
	// 水位线与上界相同（已追平）时回看窗口重读尾部 1 秒的数据量通常极小。
	overlap := time.Duration(0)
	if incrKind == incrTimestamp && watermark != "" {
		overlap = -time.Second
	}

	batchSize := s.config.BatchSize
	if batchSize <= 0 {
		batchSize = 5000
	}

	var synced int64
	lowerIncr, lowerTie := cursorFromWatermark(watermark, overlap)
	for {
		if ctx.Err() != nil {
			// 断点续传：取消时当前游标 = 已成功写入数据的增量列位置，
			// 保存为水位线后下次运行直接从该位置继续（UPSERT 幂等保证
			// 与已迁数据精确衔接，不重不漏）。用独立短超时上下文尽力保存
			// （主 ctx 已取消；保存失败则退化为下次重新基线，无害）。
			saveCtx, saveCancel := context.WithTimeout(context.Background(), 3*time.Second)
			if saveErr := s.saveWatermark(saveCtx, targetName, incrCol, lowerIncr, synced); saveErr == nil {
				s.log("INFO", tableName, fmt.Sprintf("已保存断点水位线（%s ≤ %s，已同步 %d 行），下次运行将从该位置继续",
					incrCol, watermarkText(lowerIncr), synced))
			}
			saveCancel()
			return synced, fmt.Errorf("同步已取消")
		}

		rows, err := reader.ReadDataIncremental(ctx, tableName, incrCol, tieCols,
			lowerIncr, lowerTie, upper, batchSize)
		if err != nil {
			return synced, fmt.Errorf("读取增量数据失败: %w", err)
		}
		if len(rows) == 0 {
			// 区间搬完（或本来就没有新数据）：水位线推进到本轮上界
			if err := s.saveWatermark(ctx, targetName, incrCol, upper, synced); err != nil {
				return synced, err
			}
			s.log("INFO", tableName, fmt.Sprintf("本轮同步 %d 行，水位线推进至 %s", synced, watermarkText(upper)))
			return synced, nil
		}

		if err := upserter.WriteDataUpsert(ctx, targetName, pkCols, columns, rows); err != nil {
			return synced, fmt.Errorf("UPSERT 写入失败 (已同步 %d 行): %w", synced, err)
		}
		synced += int64(len(rows))
		s.reportProgress(tableName, synced, totalRows)

		// 游标推进：取本批末行的增量列与 tie 列组值
		last := rows[len(rows)-1]
		lowerIncr = watermarkParam(last[incrCol])
		lowerTie = make([]any, len(tieCols))
		for i, tc := range tieCols {
			lowerTie[i] = watermarkParam(last[tc])
		}

		// 不足一批说明已读完整个区间，下一轮循环由空批收尾推进水位线
		if len(rows) < batchSize {
			continue
		}
	}
}

// resolveTargetName 应用 schema 映射（与全量迁移的 resolveTargetName 语义一致：
// 仅在配置了映射时生成 "schema.table" 限定名）
func (s *Syncer) resolveTargetName(sourceTable string) string {
	if s.config.SchemaDefault == "" && len(s.config.SchemaTables) == 0 {
		return sourceTable
	}
	schemaName, bare := types.SplitQualified(sourceTable)
	if mapped, ok := s.config.SchemaTables[sourceTable]; ok {
		return mapped + "." + bare
	}
	if schemaName == "" && s.config.SchemaDefault != "" {
		return s.config.SchemaDefault + "." + bare
	}
	return sourceTable
}

// ensureTargetTable 确保目标表存在；缺失时用源结构建表（含分区 DDL 与枚举类型）。
// 目标表已存在时假定结构与源一致（增量同步不做结构变更/备份/删除）。
func (s *Syncer) ensureTargetTable(ctx context.Context, sourceName, targetName string, schema types.TableSchema) error {
	exists, err := s.target.TableExists(ctx, targetName)
	if err != nil {
		return fmt.Errorf("检查目标表 %s 是否存在失败: %w", targetName, err)
	}
	if exists {
		return nil
	}

	s.log("INFO", sourceName, fmt.Sprintf("目标表 %s 不存在，自动创建（含分区结构）", targetName))

	// 枚举类型必须先于建表存在（PG 系）
	if ea, ok := s.target.(types.EnumTypeAware); ok {
		if sa, ok2 := s.source.(types.EnumTypeAware); ok2 {
			enums, err := sa.EnumTypes(ctx, []string{sourceName})
			if err == nil {
				for _, e := range enums {
					if _, _, err := ea.EnsureEnumType(ctx, e); err != nil {
						s.log("WARN", sourceName, fmt.Sprintf("确保枚举类型 %s 失败: %v", e.Name, err))
					}
				}
			}
		}
	}

	createSchema := schema
	createSchema.Name = targetName
	ddl, err := s.target.GenerateCreateTableDDL(createSchema)
	if err != nil {
		return fmt.Errorf("生成建表SQL失败: %w", err)
	}
	// 建表 DDL 可能含多条语句（建父表 + CREATE TABLE ... PARTITION OF 建分区），
	// lib/pq 不支持单次 Exec 多语句，按分号拆分逐条执行
	for _, stmt := range splitDDL(ddl) {
		if err := s.target.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("执行建表SQL失败: %w (SQL: %s)", err, truncateSQL(stmt, 500))
		}
	}
	if schema.PartitionBy != "" {
		s.log("INFO", sourceName, fmt.Sprintf("分区表 (%s)，已创建 %d 个分区", schema.PartitionBy, len(schema.Partitions)))
	}
	return nil
}

// splitDDL 按分号拆分建表 DDL（建表语句不含函数体，简单拆分足够）
func splitDDL(ddl string) []string {
	var stmts []string
	for _, part := range strings.Split(ddl, ";") {
		part = strings.TrimSpace(part)
		if part != "" {
			stmts = append(stmts, part)
		}
	}
	return stmts
}

// pickIncrementColumn 确定表的增量标识列。
// 优先级：显式配置 > 常见更新时间命名的列 > 自增主键 > 任意时间戳列。
// 都没有时报错（增量同步无法可靠探测变更，宁可不迁也不能漏）。
func (s *Syncer) pickIncrementColumn(tableName string, schema types.TableSchema) (string, incrKind, error) {
	if col, ok := s.config.IncrementColumns[tableName]; ok {
		for _, c := range schema.Columns {
			if c.Name == col {
				return col, incrExplicit, nil
			}
		}
		return "", incrUnknown, fmt.Errorf("配置的增量列 %s 在表 %s 中不存在", col, tableName)
	}

	nameHits := make([]string, 0, 2)
	otherTimes := make([]string, 0, 2)
	for _, c := range schema.Columns {
		// 时间戳类列（TIMESTAMP/DATETIME 类，PG 源的 timestamp without time zone
		// 归为 KindTimestamp）；DATE/TIME 精度不够或语义不符，不做增量列
		kind := typeconv.Normalize(c.BaseType)
		if kind != typeconv.KindTimestamp && kind != typeconv.KindDateTime {
			continue
		}
		lower := strings.ToLower(c.Name)
		if strings.Contains(lower, "updated") || strings.Contains(lower, "update_time") ||
			strings.Contains(lower, "modified") || strings.Contains(lower, "modify_time") ||
			strings.Contains(lower, "sync_time") {
			nameHits = append(nameHits, c.Name)
		} else {
			otherTimes = append(otherTimes, c.Name)
		}
	}
	sort.Strings(nameHits)
	if len(nameHits) > 0 {
		return nameHits[0], incrTimestamp, nil
	}
	for _, c := range schema.Columns {
		if c.IsPrimaryKey && c.AutoIncrement {
			return c.Name, incrNumber, nil
		}
	}
	if len(otherTimes) > 0 {
		sort.Strings(otherTimes)
		return otherTimes[0], incrTimestamp, nil
	}
	// 无可用增量列是该表的能力边界而非运行故障：调用方据此跳过（skipped）而非失败
	return "", incrUnknown, fmt.Errorf("%w: 表 %s 无可用增量标识列（建议含 updated_at 类时间戳列，或用 incrementColumns 显式指定）", errNoIncrementColumn, tableName)
}

// primaryKeys 返回表的主键列名（优先主键索引定义顺序；无主键索引时回退列标记）
func primaryKeys(schema types.TableSchema) []string {
	for _, idx := range schema.Indexes {
		if idx.IsPrimary {
			return idx.Columns
		}
	}
	var cols []string
	for _, c := range schema.Columns {
		if c.IsPrimaryKey {
			cols = append(cols, c.Name)
		}
	}
	return cols
}

type incrKind int

const (
	incrUnknown incrKind = iota
	incrExplicit
	incrTimestamp
	incrNumber
)

func incrKindLabel(k incrKind) string {
	switch k {
	case incrExplicit:
		return "显式指定"
	case incrTimestamp:
		return "时间戳"
	case incrNumber:
		return "自增数值"
	default:
		return "未知"
	}
}

// loadWatermark 从目标库状态表读取表的水位线文本（无记录返回空串）
func (s *Syncer) loadWatermark(ctx context.Context, targetName string) (string, error) {
	store, ok := s.target.(watermarkStore)
	if !ok {
		return "", fmt.Errorf("目标适配器不支持水位线存储")
	}
	return store.QueryWatermark(ctx, targetName)
}

// saveWatermark 水位线写入状态表（UPSERT）；watermark 为 nil/空表示落初始记录
func (s *Syncer) saveWatermark(ctx context.Context, targetName, incrCol string, watermark any, rows int64) error {
	store, ok := s.target.(watermarkStore)
	if !ok {
		return fmt.Errorf("目标适配器不支持水位线存储")
	}
	return store.WriteWatermark(ctx, targetName, incrCol, watermarkText(watermark), rows)
}

// watermarkParam 将增量值转为查询参数（time.Time 原样传递；其余转文本，
// PG 按列类型隐式转换 timestamp/bigint 等比较）
func watermarkParam(v any) any {
	switch t := v.(type) {
	case time.Time:
		return t
	case []byte:
		return string(t)
	case nil:
		return nil
	default:
		return fmt.Sprintf("%v", t)
	}
}

// watermarkText 将增量值转为状态表存储文本
func watermarkText(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case time.Time:
		return t.Format("2006-01-02 15:04:05.999999")
	case []byte:
		return string(t)
	case string:
		return t
	default:
		return fmt.Sprintf("%v", t)
	}
}

// cursorFromWatermark 将存储的水位线文本还原为查询参数。
// overlap < 0 时（时间戳列回看窗口）水位线前移 overlap 秒。
// 水位线为空返回 nil, nil（从头开始的全量基线）。
func cursorFromWatermark(watermark string, overlap time.Duration) (any, []any) {
	if watermark == "" {
		return nil, nil
	}
	if overlap != 0 {
		if t, err := time.ParseInLocation("2006-01-02 15:04:05.999999", watermark, time.Local); err == nil {
			return t.Add(overlap).Format("2006-01-02 15:04:05.999999"), nil
		}
	}
	return watermark, nil
}

// reportProgress 上报单表进度（totalRows 从源表行数统计获取，失败为 0 时
// 前端按"已处理行数"展示而非百分比）
func (s *Syncer) reportProgress(tableName string, synced int64, totalRows int64) {
	s.onProgress(types.ProgressInfo{
		Phase:         "data",
		CurrentTable:  tableName,
		ProcessedRows: synced,
		TotalRows:     totalRows,
	})
}

// truncateSQL 截断 SQL 用于错误信息
func truncateSQL(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
