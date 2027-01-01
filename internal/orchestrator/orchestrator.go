// Package orchestrator 实现迁移编排：连接 → 逐表迁结构/迁数据 → 报告。
//
// 设计要点：
//   - 全链路 context 贯通，支持取消（CancelMigration）；
//   - 多表并发迁移（config.Concurrency，默认 4），进度与统计并发安全；
//   - 数据读取优先走主键游标分页（深翻页 O(1)），无单列主键时回退 OFFSET；
//   - 所有错误显式传播，不再静默吞错。
package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"dbbridge/internal/incremental"
	"dbbridge/internal/migrationlog"
	"dbbridge/internal/typeconv"
	types "dbbridge/pkg"
)

// ProgressCallback 进度回调函数
type ProgressCallback func(info types.ProgressInfo)

// LogCallback 日志回调函数
type LogCallback func(entry types.LogEntry)

// Orchestrator 迁移控制器
type Orchestrator struct {
	config        types.MigrationConfig
	sourceAdapter types.DatabaseAdapter
	targetAdapter types.DatabaseAdapter
	onProgress    ProgressCallback
	onLog         LogCallback
	startTime     time.Time

	// 并发安全状态
	mu           sync.Mutex
	tablesDone   int
	tablesTotal  int
	backups      []types.BackupInfo
	tableReports map[int]types.TableReport // 按表序号保存，保证报告顺序稳定
	pendingFKs   []pendingFK               // 延后添加的外键（数据迁完后统一补建）
	logFile      *migrationlog.Writer      // 本地日志文件（可能为 nil：创建失败时降级）
	activeReport *types.MigrationReport    // 当前运行报告；由 mu 保护，供并发 worker 记录结构化警告

	// Schema 映射：compiledRules 在 Run 启动阶段预编译，之后只读（并发 worker 安全）
	compiledRules []compiledSchemaRule
}

// compiledSchemaRule 预编译后的正则映射规则（避免 worker 并发重复编译）
type compiledSchemaRule struct {
	re     *regexp.Regexp
	target string
}

// schemalessTarget 目标库不支持 schema 概念的类型（限定名映射对其无意义）
func schemalessTarget(t types.DatabaseType) bool {
	switch t {
	case types.SQLite, types.Cassandra, types.ScyllaDB:
		return true
	}
	return false
}

// initSchemaMapping 启动阶段预编译正则规则并输出映射摘要日志。
// 返回是否配置了任何映射（含非法正则：照样告警但不阻断）。
func (o *Orchestrator) initSchemaMapping() bool {
	cfg := o.config
	hasMapping := cfg.SchemaDefault != "" || len(cfg.SchemaTables) > 0 || len(cfg.SchemaRegex) > 0
	if !hasMapping {
		return false
	}

	if schemalessTarget(cfg.Target.Type) {
		o.log("WARN", "", fmt.Sprintf("目标数据库 %s 不支持 schema 概念，模式映射配置将被忽略", cfg.Target.Type))
		return false
	}

	o.compiledRules = o.compiledRules[:0]
	for i, rule := range cfg.SchemaRegex {
		re, err := regexp.Compile(rule.Pattern)
		if err != nil {
			o.log("WARN", "", fmt.Sprintf("正则映射规则 #%d 非法，已跳过（pattern=%q）: %v", i+1, rule.Pattern, err))
			continue
		}
		o.compiledRules = append(o.compiledRules, compiledSchemaRule{re: re, target: rule.Target})
	}

	o.log("INFO", "", fmt.Sprintf("Schema 映射已启用: 全局默认=%q, 按表覆盖=%d 条, 正则规则=%d 条, 目标表空间=%q",
		cfg.SchemaDefault, len(cfg.SchemaTables), len(o.compiledRules), cfg.Tablespace))
	return true
}

// resolveTargetName 将源表名解析为目标限定表名（"schema.table" 或原样裸名）。
// 优先级：按表覆盖 > 正则规则（顺序匹配首个命中）> 全局默认。
// 正则规则语义：
//   - Target 不含点号：Pattern 仅做匹配判定（不消费匹配段），Target 即目标
//     Schema 名，结果为 Target.原表名；
//   - Target 含点号：视为完整目标表名模板，用 regexp.ReplaceAllString 展开
//     （支持 $1 捕获组引用），如 Pattern `^ods_(\w+)$` + Target `archive.$1`。
//
// 未配置任何映射时返回原表名，行为与既往版本完全一致。
func (o *Orchestrator) resolveTargetName(sourceTable string) string {
	cfg := o.config
	if cfg.SchemaDefault == "" && len(cfg.SchemaTables) == 0 && len(cfg.SchemaRegex) == 0 {
		return sourceTable
	}
	if schemalessTarget(cfg.Target.Type) {
		return sourceTable
	}

	// 1. 按表覆盖（精确匹配，优先级最高）
	if s, ok := cfg.SchemaTables[sourceTable]; ok && s != "" {
		return s + "." + sourceTable
	}
	// 2. 正则规则（顺序匹配，首个命中生效）
	for _, rule := range o.compiledRules {
		if !rule.re.MatchString(sourceTable) {
			continue
		}
		if strings.Contains(rule.target, ".") {
			// 完整目标表名模板：展开 $1 捕获组
			return rule.re.ReplaceAllString(sourceTable, rule.target)
		}
		// 纯 Schema 名：不消费匹配段，直接拼回原表名
		return rule.target + "." + sourceTable
	}
	// 3. 全局默认
	if cfg.SchemaDefault != "" {
		return cfg.SchemaDefault + "." + sourceTable
	}
	return sourceTable
}

// dependencyLayers 计算 DataOnly 模式的写入分层（Kahn 拓扑分层）。
// 背景：目标表已存在且携带外键时（DataOnly 语义），并行写数据没有表间
// 顺序保证，子表数据先于父表落库会触发目标库外键违反。按源表外键依赖
// 分层：同层并行、层间串行（父层全部写完才派发子层）。
// 仅统计引用目标在本次迁移集内的依赖；自引用忽略。无依赖时返回 nil；
// 元数据读取失败必须返回错误，不能把未知依赖误判为无依赖并退化为全并行。
func (o *Orchestrator) dependencyLayers(ctx context.Context, tables []string) ([][]indexedTable, error) {
	n := len(tables)
	if n == 0 {
		return nil, nil
	}
	index := make(map[string]int, n)
	for i, name := range tables {
		_, bare := types.SplitQualified(name)
		index[bare] = i
	}

	parents := make([]map[int]bool, n)
	for i := range parents {
		parents[i] = map[int]bool{}
	}
	edges := 0
	for i, name := range tables {
		schema, err := o.sourceAdapter.GetTableSchema(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("读取表 %s 的外键依赖失败: %w", name, err)
		}
		for _, fk := range schema.ForeignKeys {
			parentTarget := o.resolveTargetName(fk.RefTable)
			_, bare := types.SplitQualified(parentTarget)
			if j, ok := index[bare]; ok && j != i {
				parents[i][j] = true
				edges++
			}
		}
	}
	if edges == 0 {
		return nil, nil
	}

	done := make([]bool, n)
	placed := 0
	var layers [][]indexedTable
	for placed < n {
		var cur []indexedTable
		for i := 0; i < n; i++ {
			if done[i] {
				continue
			}
			ready := true
			for p := range parents[i] {
				if !done[p] {
					ready = false
					break
				}
			}
			if ready {
				cur = append(cur, indexedTable{index: i, name: tables[i], target: o.resolveTargetName(tables[i])})
			}
		}
		if len(cur) == 0 {
			// 存在循环外键时无法构造安全的父先子后顺序；不能退化为并行写入。
			return nil, fmt.Errorf("表间存在循环外键依赖，无法安全分层迁移")
		}
		layers = append(layers, cur)
		for _, t := range cur {
			done[t.index] = true
			placed++
		}
	}
	return layers, nil
}

// pendingFK 待补建的外键
type pendingFK struct {
	table string
	fk    types.ForeignKeyMeta
}

// hasEmptyRefColumn 检查外键引用列中是否有空值
// 源库（如 SQLite）可能未显式指定引用列，RefColumns 中放入空字符串
func hasEmptyRefColumn(refCols []string) bool {
	if len(refCols) == 0 {
		return true
	}
	for _, c := range refCols {
		if strings.TrimSpace(c) == "" {
			return true
		}
	}
	return false
}

// isFKDDLGenerator 判断适配器是否支持延迟外键 DDL 生成
func isFKDDLGenerator(a types.DatabaseAdapter) bool {
	_, ok := a.(types.ForeignKeyDDLGenerator)
	return ok
}

// applyFKs 数据迁移完成后统一补建延后的外键约束。
// 单独报告错误（FKErrors）而不让整个迁移失败：外键缺失影响一致性但不丢数据，
// 用户可依据报告手动修复（如孤儿行导致约束失败）。
func (o *Orchestrator) applyFKs(ctx context.Context, report *types.MigrationReport) {
	o.mu.Lock()
	fks := o.pendingFKs
	o.pendingFKs = nil
	o.mu.Unlock()

	if len(fks) == 0 {
		return
	}
	o.log("INFO", "", fmt.Sprintf("开始补建外键约束（共 %d 条）...", len(fks)))

	gen, ok := o.targetAdapter.(types.ForeignKeyDDLGenerator)
	if !ok {
		return
	}
	for i, p := range fks {
		if err := ctx.Err(); err != nil {
			// Do not silently omit constraints that remain unapplied when the
			// user cancels post-processing. Keep each affected table/constraint
			// visible in the migration report for manual follow-up.
			for _, pending := range fks[i:] {
				msg := fmt.Sprintf("外键 %s.%s: 因迁移取消未执行", pending.table, pending.fk.Name)
				report.FKErrors = append(report.FKErrors, msg)
				o.log("WARN", pending.table, msg)
			}
			return
		}
		ddl, err := gen.GenerateAddForeignKeyDDL(p.table, p.fk)
		if err != nil {
			msg := fmt.Sprintf("外键 %s.%s: 生成 DDL 失败 - %v", p.table, p.fk.Name, err)
			o.log("ERROR", p.table, msg)
			report.FKErrors = append(report.FKErrors, msg)
			continue
		}
		if err := o.targetAdapter.ExecContext(ctx, ddl); err != nil {
			msg := fmt.Sprintf("外键 %s.%s: 创建失败 - %v（常见原因：子表存在引用列上不存在的父表值）", p.table, p.fk.Name, err)
			o.log("ERROR", p.table, msg)
			report.FKErrors = append(report.FKErrors, msg)
			continue
		}
		o.log("INFO", p.table, fmt.Sprintf("外键 %s 创建成功", p.fk.Name))
	}
}

// execDDL 按目标方言执行可能包含多条语句/过程体的 DDL：
//   - PG 系目标：触发器/函数体用美元引号包裹，splitSQL 能正确切分（先建函数再建触发器）；
//   - MySQL 系/SQLite 目标：过程体（BEGIN...END）内含分号，按分号切分会切碎语句，
//     依赖 MultiStatements=true 整体执行。
func (o *Orchestrator) execDDL(ctx context.Context, ddl string) error {
	switch o.config.Target.Type {
	case types.PostgreSQL, types.OpenGauss, types.KingbaseES, types.CockroachDB:
		for _, stmt := range splitSQL(ddl) {
			stmt = strings.TrimSpace(stmt)
			if stmt == "" {
				continue
			}
			if err := o.targetAdapter.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	default:
		return o.targetAdapter.ExecContext(ctx, ddl)
	}
}

// NewOrchestrator 创建迁移控制器
func NewOrchestrator(config types.MigrationConfig, onProgress ProgressCallback, onLog LogCallback) *Orchestrator {
	return &Orchestrator{
		config:       config,
		onProgress:   onProgress,
		onLog:        onLog,
		tableReports: make(map[int]types.TableReport),
	}
}

// workerCount 计算并发数：默认 4，上限 8
func (o *Orchestrator) workerCount() int {
	n := o.config.Concurrency
	if n <= 0 {
		n = 4
	}
	if n > 8 {
		n = 8
	}
	return n
}

// log 记录日志（同时写入回调与本地日志文件，两者内容完全一致）

// recordCleanupWarning adds a resource cleanup failure to the active migration
// report. Snapshot cleanup can run in parallel table workers, so the report
// mutation must use the orchestrator mutex.
func (o *Orchestrator) recordCleanupWarning(table, message string) {
	warning := message
	if table != "" {
		warning = fmt.Sprintf("%s: %s", table, message)
	}
	o.mu.Lock()
	if o.activeReport != nil {
		o.activeReport.CleanupWarnings = append(o.activeReport.CleanupWarnings, warning)
	}
	o.mu.Unlock()
	o.log("WARN", table, warning)
}

func (o *Orchestrator) log(level, table, message string) {
	entry := types.LogEntry{
		Time:    time.Now().Format("2006-01-02 15:04:05"),
		Level:   level,
		Table:   table,
		Message: message,
	}
	if o.onLog != nil {
		o.onLog(entry)
	}
	o.logFile.Write(entry)
}

// reportProgress 上报进度
func (o *Orchestrator) reportProgress(ctx context.Context, phase, table string, processedRows, totalRows int64) {
	if o.onProgress == nil {
		return
	}
	o.mu.Lock()
	tablesDone, tablesTotal := o.tablesDone, o.tablesTotal
	o.mu.Unlock()

	elapsed := time.Since(o.startTime)
	var percent float64
	if tablesTotal > 0 {
		tablePercent := float64(tablesDone) / float64(tablesTotal)
		rowPercent := 0.0
		if totalRows > 0 {
			rowPercent = float64(processedRows) / float64(totalRows)
		}
		percent = (tablePercent + rowPercent/float64(tablesTotal)) * 100
		if percent > 100 {
			percent = 100
		}
	}

	var remaining string
	if percent > 0 && percent < 100 {
		remainingSec := elapsed.Seconds() / percent * (100 - percent)
		remaining = time.Duration(remainingSec * float64(time.Second)).Round(time.Second).String()
	}

	o.onProgress(types.ProgressInfo{
		Phase:           phase,
		CurrentTable:    table,
		ProcessedRows:   processedRows,
		TotalRows:       totalRows,
		TablesCompleted: tablesDone,
		TablesTotal:     tablesTotal,
		Percent:         percent,
		Elapsed:         elapsed.Round(time.Second).String(),
		Remaining:       remaining,
	})
}

// Run 执行迁移。ctx 取消（用户取消或失败快速中止）时尽快返回。
func (o *Orchestrator) Run(ctx context.Context) (*types.MigrationReport, error) {
	o.startTime = time.Now()
	report := &types.MigrationReport{
		StartTime: o.startTime.Format("2006-01-02 15:04:05"),
	}
	o.mu.Lock()
	o.activeReport = report
	o.mu.Unlock()
	defer func() {
		o.mu.Lock()
		o.activeReport = nil
		o.mu.Unlock()
	}()

	// 本地日志文件：完整记录本次迁移所有日志（含失败详情），便于事后查看与复制。
	// 创建失败仅告警降级，不阻塞迁移。
	logWriter, logErr := migrationlog.NewWriter()
	if logErr == nil {
		defer func() {
			if err := logWriter.Close(); err != nil {
				warning := "关闭迁移日志文件失败或存在日志写入错误: " + err.Error()
				report.CleanupWarnings = append(report.CleanupWarnings, warning)
				o.log("WARN", "", warning)
			}
		}()
		o.logFile = logWriter
		report.LogFile = logWriter.Path()
	} else {
		o.log("WARN", "", "本地日志文件创建失败（不影响迁移，仅保留界面日志）: "+logErr.Error())
	}
	// SQL 文件模式尚未实现（解析器未接入编排器）：在启动阶段快速失败，
	// 避免先连接目标库、执行到取表结构阶段才中途报错。
	if o.config.SQLFilePath != "" {
		return report, fmt.Errorf("SQL 文件迁移模式暂未支持，请使用直连模式")
	}
	// runCtx：fail-fast 或用户取消均可中止整个流水线；
	// 父 ctx 仅在用户主动取消时关闭。
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	// 1. 连接源和目标
	var closeSource func() error
	if o.config.SQLFilePath == "" {
		// 直连模式
		o.log("INFO", "", "连接源数据库...")
		o.sourceAdapter = types.NewAdapter(o.config.Source.Type)
		if o.sourceAdapter == nil {
			return report, fmt.Errorf("不支持的源数据库类型: %s", o.config.Source.Type)
		}
		var sourceCloseOnce sync.Once
		var sourceCloseErr error
		closeSource = func() error {
			sourceCloseOnce.Do(func() { sourceCloseErr = o.sourceAdapter.Close() })
			return sourceCloseErr
		}
		defer func() {
			if err := closeSource(); err != nil {
				warning := "关闭源数据库连接失败: " + err.Error()
				report.CleanupWarnings = append(report.CleanupWarnings, warning)
				o.log("WARN", "", warning)
			}
		}()
		if err := o.sourceAdapter.Connect(runCtx, o.config.Source); err != nil {
			return report, fmt.Errorf("连接源数据库失败: %w", err)
		}

		// 按表 WHERE 过滤注入源端适配器（数据读取与行数统计生效，结构全量）
		if len(o.config.TableFilters) > 0 {
			if fs, ok := o.sourceAdapter.(types.TableFilterSetter); ok {
				fs.SetTableFilters(o.config.TableFilters)
				o.log("INFO", "", fmt.Sprintf("已启用按表过滤条件（%d 张表）", len(o.config.TableFilters)))
			} else if o.config.DataOnly {
				// 仅数据模式下目标表已存在：带过滤的迁移会造成部分覆盖，
				// 结构+数据模式则目标表按过滤建行，需明确提示
				o.log("WARN", "", "源库不支持按表过滤，过滤条件将被忽略")
			}
		}

		version := o.databaseVersion(runCtx, o.sourceAdapter, "源数据库")
		o.log("INFO", "", fmt.Sprintf("源数据库: %s", version))
	}

	// 连接目标库
	o.log("INFO", "", "连接目标数据库...")
	o.targetAdapter = types.NewAdapter(o.config.Target.Type)
	if o.targetAdapter == nil {
		return report, fmt.Errorf("不支持的目标数据库类型: %s", o.config.Target.Type)
	}
	var targetCloseOnce sync.Once
	var targetCloseErr error
	closeTarget := func() error {
		targetCloseOnce.Do(func() { targetCloseErr = o.targetAdapter.Close() })
		return targetCloseErr
	}
	defer func() {
		if err := closeTarget(); err != nil {
			warning := "关闭目标数据库连接失败: " + err.Error()
			report.CleanupWarnings = append(report.CleanupWarnings, warning)
			o.log("WARN", "", warning)
		}
	}()
	if err := o.targetAdapter.Connect(runCtx, o.config.Target); err != nil {
		return report, fmt.Errorf("连接目标数据库失败: %w", err)
	}

	version := o.databaseVersion(runCtx, o.targetAdapter, "目标数据库")
	o.log("INFO", "", fmt.Sprintf("目标数据库: %s", version))

	// 取消兜底：ctx 取消后流水线靠批间检查退出，若卡在不可中断的长查询/
	// 大批写入上，"正在取消"会无限等待（实测 471 万行 OFFSET 查询取消无响应）。
	// 给 5 秒宽限，仍未退出就强断源/目标连接，所有挂起 I/O 立即报错返回；
	// 此时 runCtx.Err() 非空，强断产生的报错会被归类为"迁移已取消"而非失败。
	// Run 正常完成时 done 先关闭，goroutine 不做任何事即退出。
	forceCancelDone := make(chan struct{})
	defer close(forceCancelDone)
	go func() {
		select {
		case <-ctx.Done():
		case <-forceCancelDone:
			return
		}
		select {
		case <-forceCancelDone:
			return
		case <-time.After(5 * time.Second):
		}
		o.log("WARN", "", "取消等待超时，强制断开数据库连接以中止迁移")
		if closeSource != nil {
			if err := closeSource(); err != nil {
				o.log("WARN", "", "强制关闭源数据库连接失败: "+err.Error())
			}
		}
		if o.targetAdapter != nil {
			if err := closeTarget(); err != nil {
				o.log("WARN", "", "强制关闭目标数据库连接失败: "+err.Error())
			}
		}
	}()

	// Schema 映射预编译与摘要日志（未配置时无副作用，行为与既往版本一致）
	o.initSchemaMapping()

	// 目标表空间：连接后设置一次（连接级配置，无并发竞争）。
	// 仅 Oracle/PG 系/MSSQL/Db2 等实现 TablespaceAware 的目标库生效，其余告警忽略。
	if o.config.Tablespace != "" {
		if ts, ok := o.targetAdapter.(types.TablespaceAware); ok {
			if err := ts.SetTablespace(o.config.Tablespace); err != nil {
				return report, fmt.Errorf("设置目标表空间失败: %w", err)
			}
			o.log("INFO", "", fmt.Sprintf("目标表空间已设置: %s", o.config.Tablespace))
		} else {
			o.log("WARN", "", fmt.Sprintf("目标数据库 %s 不支持表空间配置，已忽略 tablespace=%s", o.config.Target.Type, o.config.Tablespace))
		}
	}

	// 运行后缀：先删后建/备份模式下，备份表（RENAME 而来）会携带旧约束名/
	// 索引名存活，而 MSSQL 约束/索引名 schema 级唯一、PG 索引名 schema 级
	// 唯一，重跑迁移建同名对象必冲突（真实库实测 Error 2714）。
	// 注入每次运行唯一的后缀，适配器在建表时对 PK/CHECK/索引命名去重。
	if o.config.BackupBefore || o.config.DropIfExists {
		if rs, ok := o.targetAdapter.(types.RunSuffixAware); ok {
			rs.SetRunSuffix(fmt.Sprintf("%x", time.Now().UnixNano()%1_000_000_00))
		}
	}

	// 1.5 迁移插件/扩展（如 PostGIS）：必须先于建表执行，
	// 否则源表含 geometry 等扩展类型列时，目标库建表 DDL 直接失败。
	if o.config.MigratePlugins {
		o.migratePlugins(runCtx, report)
	}

	// 1.6 增量同步模式：水位线轮询方案，与一次性全量迁移完全分流。
	// 首轮水位线为空即全量基线（UPSERT 幂等），此后每轮只搬增量；
	// SyncIntervalSec > 0 时持续轮询直至取消。复用已建立的源/目标连接。
	if o.config.SyncMode == "increment" {
		syncer := incremental.New(o.sourceAdapter, o.targetAdapter, o.config,
			o.onProgress, o.onLog)
		syncReport, err := syncer.Run(runCtx)
		if syncReport != nil {
			report.TablesTotal = syncReport.TablesTotal
			report.TablesSuccess = syncReport.TablesSuccess
			report.TablesFailed = syncReport.TablesFailed
			report.TablesCancelled = syncReport.TablesCancelled
			report.TotalRows = syncReport.TotalRows
			report.FailedTables = syncReport.FailedTables
			report.TableDetails = syncReport.TableDetails
		}
		if err != nil {
			report.Error = err.Error()
			return report, err
		}
		if report.TablesFailed > 0 {
			report.Error = fmt.Sprintf("增量同步完成，%d 张表失败", report.TablesFailed)
		}
		report.EndTime = time.Now().Format("2006-01-02 15:04:05")
		report.Duration = time.Since(o.startTime).Round(time.Millisecond).String()
		return report, nil
	}

	// 2. 获取表列表
	var tables []string
	if len(o.config.Tables) > 0 {
		tables = o.config.Tables
	} else if o.sourceAdapter != nil {
		tableMetas, err := o.sourceAdapter.GetTables(runCtx)
		if err != nil {
			return report, fmt.Errorf("获取源库表列表失败: %w", err)
		}
		for _, t := range tableMetas {
			tables = append(tables, t.Name)
		}
	}

	o.mu.Lock()
	o.tablesTotal = len(tables)
	o.mu.Unlock()
	o.log("INFO", "", fmt.Sprintf("待迁移表数: %d, 并发数: %d", len(tables), o.workerCount()))

	// 依赖元数据必须在任何目标表预删除/数据写入前完整读取。
	// 读取失败时中止本次迁移，避免把未知外键关系误当作无依赖而并行执行。
	var tableLayers [][]indexedTable
	needDependencyLayers := len(tables) > 1 && (o.config.DataOnly ||
		(o.config.DropIfExists && !o.config.BackupBefore && !o.config.DataOnly) ||
		(!o.config.DataOnly && o.config.Target.Type == types.SQLite))
	if needDependencyLayers {
		var err error
		tableLayers, err = o.dependencyLayers(runCtx, tables)
		if err != nil {
			return report, fmt.Errorf("迁移前依赖检查失败，未开始目标表删除或数据写入: %w", err)
		}
	}

	// 1.6 迁移枚举类型：表列引用的枚举必须先于建表存在（PG 系）。
	// 仅迁数据模式不建表，无需处理。
	if !o.config.DataOnly {
		o.migrateEnumTypes(runCtx, tables)
	}

	// 先删后建：按依赖逆序（子表先删）预删除目标表。
	// 并行乱序删除会被子表外键阻塞（PG 2BP01 / MySQL 3730 / MSSQL 3726），
	// 真实库集成测试实测：orders.user_id → users.id 时先删 users 必败。
	// 预删后 migrateTable 的同名检测自然走建表分支。
	// 注意：BackupBefore 时不能预删——单表分支的优先级是"备份优先于删除"
	// （备份把旧表改名让位，数据随 _bak_* 保留）；预删会把旧数据直接丢掉，
	// 使备份选项静默失效。仅纯先删后建模式预删。
	if o.config.DropIfExists && !o.config.BackupBefore && !o.config.DataOnly && len(tables) > 1 {
		order := tables
		if len(tableLayers) > 0 {
			order = nil
			for i := len(tableLayers) - 1; i >= 0; i-- {
				for _, t := range tableLayers[i] {
					order = append(order, t.name)
				}
			}
		}
		o.log("INFO", "", fmt.Sprintf("先删后建：按依赖逆序预删除目标表（%d 张）", len(order)))
		for _, name := range order {
			target := o.resolveTargetName(name)
			exists, err := o.targetAdapter.TableExists(runCtx, target)
			if err != nil {
				return report, fmt.Errorf("检查目标表 %s 失败: %w", target, err)
			}
			if !exists {
				continue
			}
			if err := o.dropTargetTable(runCtx, target); err != nil {
				return report, fmt.Errorf("预删除目标表 %s 失败: %w", target, err)
			}
			// 分区父表：DROP 已级联清掉 attached 分区，这里兜底清理旧版本
			// 平铺迁移遗留的游离子表，否则新层级建分区因重名失败
			o.dropStalePartitionChildren(runCtx, name)
			o.log("INFO", name, fmt.Sprintf("已预删除目标表: %s", target))
		}
	}

	// 3. 并发迁移（worker pool）
	workers := o.workerCount()
	tableCh := make(chan indexedTable)
	// layerDone：worker 每完成一个任务发出一次信号，供 DataOnly
	// 依赖分层派发器做层间同步（父层全部写完才派发子层）
	layerDone := make(chan struct{}, len(tables)+1)
	var wg sync.WaitGroup
	var firstErr error // 触发快速中止的首个错误（fail-fast 模式下）

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range tableCh {
				// 检查取消状态
				if runCtx.Err() != nil {
					return
				}
				tStart := time.Now()
				rows, err := o.migrateTable(runCtx, t.name, t.target)
				tReport := types.TableReport{
					TableName:   t.name,
					Rows:        rows, // 失败/取消时也保留已成功写入的行数
					BackupTable: o.backupTableFor(t.name),
					Duration:    time.Since(tStart).Round(time.Millisecond).String(),
				}
				failureErr := err
				if err != nil {
					// fail-fast 内部取消和用户取消都可能发生在写入中途；
					// 只要本表确有迁移前备份，就用独立的限时上下文尽力恢复。
					cancelled := runCtx.Err() != nil
					if cancelled {
						tReport.Status = "cancelled"
						tReport.Error = "迁移已取消"
					} else {
						o.log("ERROR", t.name, err.Error())
						tReport.Status = "failed"
						tReport.Error = err.Error()
					}

					if o.config.BackupBefore && o.config.AutoRollback && tReport.BackupTable != "" {
						rollbackCtx, rollbackCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
						rollbackErr := o.tryRollback(rollbackCtx, t.name, t.target)
						rollbackCancel()
						if rollbackErr != nil {
							tReport.RollbackError = rollbackErr.Error()
							tReport.Error = fmt.Sprintf("%s；自动回滚失败：%v", tReport.Error, rollbackErr)
							failureErr = fmt.Errorf("%w；自动回滚失败：%w", err, rollbackErr)
							o.log("ERROR", t.name, fmt.Sprintf("自动回滚失败，备份保留待人工恢复: %v", rollbackErr))
						} else {
							tReport.RolledBack = true
							if !cancelled {
								tReport.Status = "rolled_back"
							}
							o.log("WARN", t.name, "已回滚到迁移前状态")
						}
					}
				} else {
					tReport.Status = "success"
					tReport.Rows = rows
				}

				o.mu.Lock()
				o.tableReports[t.index] = tReport
				o.tablesDone++
				failed := err != nil && runCtx.Err() == nil
				o.mu.Unlock()

				if failed && !o.config.IgnoreErrors {
					// fail-fast：记录首个错误，取消其余任务（解除派发阻塞，避免死锁）
					o.mu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("迁移表 %s 失败: %w", t.name, failureErr)
					}
					o.mu.Unlock()
					runCancel()
					// 用 continue 而非 return：保证 layerDone 计数不丢（派发器层间同步依赖它）
					// 下一轮循环顶部 runCtx.Err() 检查会使 worker 自然退出
					layerDone <- struct{}{}
					continue
				}
				layerDone <- struct{}{}
			}
		}()
	}

	// 派发任务（在独立 goroutine 中，取消时退出派发，解除 worker 阻塞）
	go func() {
		defer close(tableCh)
		// DataOnly 模式：目标表已存在且可能携带外键，并行写数据没有表间
		// 顺序保证，子表数据先于父表落库会触发目标库外键违反（MySQL 1452 /
		// PG 23503，真实库集成测试实测）。按外键依赖分层：同层并行、层间串行。
		if o.config.DataOnly {
			if len(tableLayers) > 0 {
				if len(tableLayers) > 1 {
					o.log("INFO", "", fmt.Sprintf("DataOnly 外键依赖分层: %d 层（父层写完再写子层，避免目标外键违反）", len(tableLayers)))
				}
				for _, layer := range tableLayers {
					for _, t := range layer {
						select {
						case tableCh <- t:
						case <-runCtx.Done():
							return
						}
					}
					for i := 0; i < len(layer); i++ {
						select {
						case <-layerDone:
						case <-runCtx.Done():
							return
						}
					}
				}
				return
			}
		}
		// SQLite 目标库：SQLite 无法 ALTER ADD CONSTRAINT，外键内联在 CREATE TABLE 中，
		// 必须按依赖顺序建表（父表先于子表），否则会报 "no such table" 错误。
		if !o.config.DataOnly && o.config.Target.Type == types.SQLite && len(tables) > 1 {
			if len(tableLayers) > 0 {
				if len(tableLayers) > 1 {
					o.log("INFO", "", fmt.Sprintf("SQLite 建表外键依赖分层: %d 层（父表先建，子表后建）", len(tableLayers)))
				}
				for _, layer := range tableLayers {
					for _, t := range layer {
						select {
						case tableCh <- t:
						case <-runCtx.Done():
							return
						}
					}
					for i := 0; i < len(layer); i++ {
						select {
						case <-layerDone:
						case <-runCtx.Done():
							return
						}
					}
				}
				return
			}
		}
		for i, name := range tables {
			select {
			case tableCh <- indexedTable{index: i, name: name, target: o.resolveTargetName(name)}:
			case <-runCtx.Done():
				return
			}
		}
	}()

	// 等待所有 worker 结束（fail-fast 或取消时 runCtx 已关闭，worker 快速退出）
	wg.Wait()

	// 4. 汇总报告（按原始表顺序）
	o.mu.Lock()
	report.TablesTotal = len(tables)
	report.Backups = o.backups
	for i := 0; i < len(tables); i++ {
		tr, ok := o.tableReports[i]
		if !ok {
			continue
		}
		report.TableDetails = append(report.TableDetails, tr)
		switch tr.Status {
		case "success":
			report.TablesSuccess++
			report.TotalRows += tr.Rows
		case "failed":
			report.TablesFailed++
			report.FailedTables = append(report.FailedTables, tr.TableName)
		case "rolled_back":
			report.TablesFailed++
			report.FailedTables = append(report.FailedTables, tr.TableName)
		case "cancelled":
			report.TablesCancelled++
		}
	}
	report.RollbackCount = o.countRollbacks(report.TableDetails)
	o.mu.Unlock()

	report.EndTime = time.Now().Format("2006-01-02 15:04:05")
	report.Duration = time.Since(o.startTime).Round(time.Second).String()

	// 判定最终状态
	o.mu.Lock()
	fErr := firstErr
	o.mu.Unlock()
	if fErr != nil {
		report.Error = fErr.Error()
		o.log("ERROR", "", fmt.Sprintf("迁移中止: %v", fErr))
		return report, fErr
	}
	if runCtx.Err() != nil && ctx.Err() == nil && fErr == nil {
		// runCtx 被取消但既非用户取消也非 fail-fast：防御性分支
		report.Error = "迁移已中止"
		return report, fmt.Errorf("迁移已中止")
	}
	if ctx.Err() != nil {
		cancelMessage := "迁移已取消"
		var rollbackFailures []string
		for _, detail := range report.TableDetails {
			if detail.RollbackError != "" {
				rollbackFailures = append(rollbackFailures, fmt.Sprintf("%s: %s", detail.TableName, detail.RollbackError))
			}
		}
		if len(rollbackFailures) > 0 {
			cancelMessage += "；自动回滚失败: " + strings.Join(rollbackFailures, "；")
		}
		report.Error = cancelMessage
		return report, fmt.Errorf("%s", cancelMessage)
	}

	// 4.5 补建延后的外键约束（StructureOnly 模式也需要：建表时刻意未带外键）
	if !o.config.DataOnly {
		o.applyFKs(runCtx, report)
	}

	// 5. 迁移触发器
	if o.config.MigrateTriggers && o.sourceAdapter != nil {
		o.migrateTriggers(runCtx, report)
	}

	// 6. 迁移存储过程/函数
	if o.config.MigrateRoutines && o.sourceAdapter != nil {
		o.migrateRoutines(runCtx, report)
	}

	// 后处理阶段（外键、触发器、存储过程）也可能执行较长的数据库操作。
	// 若用户在这些阶段取消，不能因为表 worker 已全部完成就错误地报告整个迁移成功。
	if err := ctx.Err(); err != nil {
		report.Error = "迁移已取消"
		o.log("WARN", "", "迁移后处理阶段收到取消请求，已停止后续操作")
		return report, fmt.Errorf("迁移已取消: %w", err)
	}

	// 表数据迁移成功不代表完整迁移成功：后处理对象失败必须进入最终错误，
	// 让桌面端、历史记录和调用方都能识别“部分成功”，而不是误报完全成功。
	if postErr := postProcessingError(report); postErr != nil {
		report.Error = postErr.Error()
		o.log("ERROR", "", "迁移后处理存在未完成项目: "+postErr.Error())
		return report, postErr
	}

	// done 事件必须携带真实累计行数（report.TotalRows 已在上方汇总），否则前端进度条归零
	o.reportProgress(ctx, "done", "", report.TotalRows, report.TotalRows)
	o.log("INFO", "", fmt.Sprintf("迁移完成！成功: %d, 失败: %d, 耗时: %s",
		report.TablesSuccess, report.TablesFailed, report.Duration))

	if len(report.Backups) > 0 {
		o.log("INFO", "", fmt.Sprintf("已备份 %d 张表，备份表名格式: _bak_原表名_时间戳", len(report.Backups)))
	}

	return report, nil
}

func postProcessingError(report *types.MigrationReport) error {
	if report == nil {
		return nil
	}
	var failures []error
	appendFailures := func(label string, items []string) {
		if len(items) > 0 {
			failures = append(failures, fmt.Errorf("%s失败 %d 项: %s", label, len(items), strings.Join(items, "；")))
		}
	}
	appendFailures("外键约束", report.FKErrors)
	appendFailures("触发器", report.TriggerErrors)
	appendFailures("存储过程/函数", report.RoutineErrors)
	appendFailures("插件/扩展", report.PluginErrors)
	return errors.Join(failures...)
}

// indexedTable 带原始序号的表任务（保证报告顺序稳定）
type indexedTable struct {
	index  int
	name   string // 源表名
	target string // 目标限定表名（未配置映射时与源表名相同）
}

// databaseVersion 读取数据库版本用于迁移日志。版本信息不影响迁移执行，
// 但读取失败必须进入报告，避免日志中的空版本被误认为已成功识别。
func (o *Orchestrator) databaseVersion(ctx context.Context, adapter types.DatabaseAdapter, label string) string {
	version, err := adapter.GetVersion(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return "未知（迁移已取消）"
		}
		message := fmt.Sprintf("获取%s版本失败，迁移仍将继续: %v", label, err)
		o.recordMigrationWarning("", message)
		o.log("WARN", "", message)
		return "未知（获取失败）"
	}
	return version
}

// warnSourceSnapshotNotPinned 明确提示当前全量迁移没有跨批次源端快照。
// 各批次通过连接池独立执行查询，行数统计、分页读取和分段边界可能来自不同时间点；
// 即使使用主键 Keyset，也不能保证并发 UPDATE/DELETE/INSERT 下得到单一时刻的数据视图。
func (o *Orchestrator) warnSourceSnapshotNotPinned(tableName string) {
	message := "源端读取未固定跨批次一致性快照；行数统计、分页查询和并行分段边界可能来自不同时间点。迁移期间若源表持续 INSERT/UPDATE/DELETE/DDL，结果可能不代表同一时刻的数据状态。建议迁移期间暂停源端写入，或使用数据库原生快照/CDC 方案，并在迁移后执行数据校验"
	o.recordMigrationWarning(tableName, message)
	o.log("WARN", tableName, message)
}

// sourceRowCount 获取源表行数用于进度估算。统计失败不阻断数据迁移，
// 但必须在报告中明确提示进度总量未知，避免用户把 0 行误认为真实统计结果。
func (o *Orchestrator) sourceRowCount(ctx context.Context, tableName string) int64 {
	count, err := o.sourceAdapter.GetRowCount(ctx, tableName)
	if err != nil {
		if ctx.Err() != nil {
			return 0
		}
		message := fmt.Sprintf("获取源表行数失败，迁移仍将继续但进度估算不可用: %v", err)
		o.recordMigrationWarning(tableName, message)
		o.log("WARN", tableName, message)
		return 0
	}
	return count
}

// migrateTable 迁移单张表，返回迁移的行数。
// tableName 为源表名（源库读侧），targetName 为目标限定表名（目标库写侧）。
// 表迁移在并行 worker 中执行，因此 schema 解析必须无状态：
// 禁止在目标连接上做 SetSchema（连接池复用会产生竞争），
// 统一用 "schema.table" 限定名传递。
func (o *Orchestrator) migrateTable(ctx context.Context, tableName, targetName string) (processed int64, retErr error) {
	// 仅清理本次迁移新建的目标表；DataOnly 写入已有表，不能安全地整表删除。
	createdTarget := false
	defer func() {
		if retErr == nil || !createdTarget {
			return
		}
		// 即使迁移因用户取消而失败，也尽力清理本次创建的部分目标表。
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := o.dropTargetTable(cleanupCtx, targetName); err != nil {
			retErr = fmt.Errorf("%w；清理本次创建的目标表 %s 失败: %w", retErr, targetName, err)
			o.log("ERROR", tableName, fmt.Sprintf("部分目标表清理失败: %v", err))
			return
		}
		o.log("WARN", tableName, fmt.Sprintf("迁移失败，已清理本次创建的部分目标表 %s", targetName))
	}()

	// 延后索引模式收集的二级索引 DDL（结构迁移时收集，数据迁移完成后统一创建）
	var deferredIndexDDLs []string

	// 获取源表结构
	if o.sourceAdapter == nil {
		// SQL 文件模式：从解析器获取（Phase 0 暂只支持直连模式）
		return 0, fmt.Errorf("SQL 文件模式尚未实现")
	}
	schema, err := o.sourceAdapter.GetTableSchema(ctx, tableName)
	if err != nil {
		return 0, fmt.Errorf("获取表结构失败: %w", err)
	}

	o.log("INFO", tableName, fmt.Sprintf("表结构: %d 列, %d 索引", len(schema.Columns), len(schema.Indexes)))
	if targetName != tableName {
		o.log("INFO", tableName, fmt.Sprintf("表映射: %s → %s", tableName, targetName))
	}

	// DataOnly 模式直接向已存在的表追加数据，备份/回滚（基于表重命名）不适用，
	// 显式告警避免用户误以为有备份保护
	if o.config.DataOnly && o.config.BackupBefore {
		o.log("WARN", tableName, "仅迁数据模式不支持迁移前备份与自动回滚（该机制依赖表重命名）")
	}

	// 迁移结构
	if !o.config.DataOnly {
		// 处理目标库已存在的同名表。
		// 防回归：TableExists 的错误禁止吞掉——一旦检查失败而按"不存在"处理，
		// 备份/删除选项会静默失效，建表又被 CREATE TABLE 静默跳过（已禁用
		// IF NOT EXISTS）或数据直接追加，造成数据重复且用户毫无感知。
		targetExists, err := o.targetAdapter.TableExists(ctx, targetName)
		if err != nil {
			return 0, fmt.Errorf("检查目标表是否存在失败: %w", err)
		}
		if targetExists {
			if o.config.BackupBefore {
				// 备份模式：将目标表重命名为备份表名
				o.log("INFO", tableName, "目标库存在同名表，正在备份...")
				backupName, err := o.targetAdapter.BackupTable(ctx, targetName)
				// 只有完整备份成功，或适配器明确标记“备份已完整创建”的错误，
				// 才能登记为可恢复点。仅返回名称的部分/状态不明对象只记录告警。
				backupCreated := err == nil
				if err != nil {
					var createdErr *types.BackupCreatedError
					backupCreated = errors.As(err, &createdErr) && createdErr.BackupName == backupName && backupName != ""
				}
				if backupCreated {
					o.mu.Lock()
					o.backups = append(o.backups, types.BackupInfo{
						OriginalTable: tableName,
						BackupTable:   backupName,
						CreatedAt:     time.Now().Format("2006-01-02 15:04:05"),
					})
					o.mu.Unlock()
				}
				if err != nil {
					if backupName != "" && !backupCreated {
						o.log("ERROR", tableName, fmt.Sprintf("备份操作失败，检测到需人工检查的残留对象 %s（未登记为可恢复备份）: %v", backupName, err))
					} else if backupCreated {
						o.log("ERROR", tableName, fmt.Sprintf("完整备份副本 %s 已保留，但后续步骤失败: %v", backupName, err))
					}
					if backupName != "" && !backupCreated {
						return 0, fmt.Errorf("备份目标表失败；残留对象 %q 未验证为可恢复备份: %w", backupName, err)
					}
					return 0, fmt.Errorf("备份目标表失败: %w", err)
				}
				o.log("INFO", tableName, fmt.Sprintf("已备份为 %s", backupName))
				// 分区父表：BackupTable 已随层级改名 attached 分区；
				// 旧版本平铺迁移遗留的游离同名子表在此兜底改名让位
				o.backupStalePartitionChildren(ctx, tableName)
			} else if o.config.DropIfExists {
				// 直接删除模式（错误显式传播）
				o.log("INFO", tableName, "目标库存在同名表，正在删除...")
				if err := o.dropTargetTable(ctx, targetName); err != nil {
					return 0, fmt.Errorf("删除目标同名表失败: %w", err)
				}
				o.dropStalePartitionChildren(ctx, tableName)
			}
			// 如果既不备份也不删除，且表已存在，建表会失败，让错误自然抛出
		}

		// 外键延后添加：多表并发迁移时若内联外键，被引用表可能尚未创建而报错。
		// 支持延迟 DDL 的目标库先建无外键的表，数据全部迁完后统一 ALTER TABLE 补建。
		deferFK := len(schema.ForeignKeys) > 0 &&
			o.config.Target.Type != types.SQLite && // SQLite 无法 ALTER ADD CONSTRAINT，只能内联
			isFKDDLGenerator(o.targetAdapter)
		if deferFK {
			o.mu.Lock()
			for _, fk := range schema.ForeignKeys {
				// 跳过引用列为空的外键：源库可能未显式指定引用列（SQLite 允许），
				// 空引用列在目标库会生成语法错误 DDL（如 ``REFERENCES tab (``）
				if hasEmptyRefColumn(fk.RefColumns) {
					o.log("WARN", tableName, fmt.Sprintf("外键 %s 引用列信息缺失，跳过（源库未显式指定引用列）", fk.Name))
					continue
				}
				// 引用表同样走映射（否则跨 schema 外键会指回源 schema）
				fk.RefTable = o.resolveTargetName(fk.RefTable)
				o.pendingFKs = append(o.pendingFKs, pendingFK{table: targetName, fk: fk})
			}
			o.mu.Unlock()
			schema.ForeignKeys = nil
		} else {
			// 内联外键（SQLite 或不支持延迟 DDL 的目标库）：同样映射引用表
			for i := range schema.ForeignKeys {
				schema.ForeignKeys[i].RefTable = o.resolveTargetName(schema.ForeignKeys[i].RefTable)
			}
		}

		// 建表 DDL 用目标限定表名（适配器内部 qualifyTable 按 schema.Name 解析）
		schema.Name = targetName
		// 生成并执行建表 SQL（类型已由目标适配器 MapType 完成异构映射）
		createDDL, err := o.targetAdapter.GenerateCreateTableDDL(schema)
		if err != nil {
			return 0, fmt.Errorf("生成建表SQL失败: %w", err)
		}

		o.log("INFO", tableName, "创建表结构...")
		// 分割多条 SQL 语句并逐条执行（MySQL DDL 隐式提交，PG 逐语句原子）
		// 延后索引模式：二级索引（CREATE INDEX / CREATE UNIQUE INDEX）延后到
		// 数据迁移完成后统一创建——写入时省去逐行索引维护，bulk load 提速。
		// 主键/唯一约束内联在建表语句中保留（数据完整性与 UPSERT 依赖）。
		for _, stmt := range splitSQL(createDDL) {
			stmt = strings.TrimSpace(stmt)
			if stmt == "" {
				continue
			}
			upper := strings.ToUpper(stmt)
			if o.config.DeferIndexes && !o.config.StructureOnly &&
				(strings.HasPrefix(upper, "CREATE INDEX") || strings.HasPrefix(upper, "CREATE UNIQUE INDEX")) {
				deferredIndexDDLs = append(deferredIndexDDLs, stmt)
				continue
			}
			if err := o.targetAdapter.ExecContext(ctx, stmt); err != nil {
				return 0, fmt.Errorf("执行建表SQL失败: %w (SQL: %s)%s", err, truncate(stmt, 500), missingTypeHint(schema, err))
			}
			if isCreateTableStatement(stmt) {
				createdTarget = true
			}
		}
		o.log("INFO", tableName, "表结构创建完成")
		if len(deferredIndexDDLs) > 0 {
			o.log("INFO", tableName, fmt.Sprintf("已延后 %d 个二级索引（数据迁移完成后创建）", len(deferredIndexDDLs)))
		}
		if schema.PartitionBy != "" {
			o.log("INFO", tableName, fmt.Sprintf("分区表 (%s)，已创建 %d 个分区", schema.PartitionBy, len(schema.Partitions)))
		}
	}

	// 迁移数据
	if !o.config.StructureOnly {
		// 如果是仅迁移数据且没有获取结构，则需要获取目标表结构
		if o.config.DataOnly && len(schema.Columns) == 0 {
			schema, err = o.targetAdapter.GetTableSchema(ctx, targetName)
			if err != nil {
				return 0, fmt.Errorf("获取目标表结构失败: %w", err)
			}
		}

		columns := make([]string, 0, len(schema.Columns))
		genCount := 0
		for _, c := range schema.Columns {
			if c.Generated {
				genCount++
				continue // 生成列（GENERATED ALWAYS AS / COMPUTED）由目标库自动计算，不可显式 INSERT
			}
			columns = append(columns, c.Name)
		}
		if genCount > 0 {
			o.log("INFO", tableName, fmt.Sprintf("跳过 %d 个生成列（不可显式插入）", genCount))
		}

		// 获取总行数（失败不阻塞，仅影响进度百分比）
		totalRows := o.sourceRowCount(ctx, tableName)
		o.log("INFO", tableName, fmt.Sprintf("开始迁移数据, 总行数: %d", totalRows))

		batchSize, hasLOB := effectiveBatchSize(o.config, schema)
		requestedBatchSize := o.config.BatchSize
		if requestedBatchSize <= 0 {
			requestedBatchSize = 5000
		}
		if hasLOB && requestedBatchSize > batchSize {
			o.log("INFO", tableName, fmt.Sprintf("检测到大字段列(LOB)，批量大小 %d → %d 以控制内存（可在迁移选项中调整）", requestedBatchSize, batchSize))
		}

		// 主键游标分页优先级：单列主键 keyset > 复合主键行值比较 keyset
		// （PG 系，深翻页 O(1)）> 无主键单列唯一索引 keyset > 物理行ID > OFFSET
		// 复合主键不能只用第一列做 keyset（重复值会跳行），必须整组做游标；
		// 回退 OFFSET 的深翻页每批 O(N)，实测 471 万行 LOB 表 3 小时迁不完
		var pkCol string
		var pkCols []string
		for _, idx := range schema.Indexes {
			if idx.IsPrimary {
				pkCols = idx.Columns
				break
			}
		}
		if len(pkCols) > 1 {
			// 复合主键：PG 系适配器支持行值比较游标时优先使用
			if _, ok := o.sourceAdapter.(types.CompositeKeysetReader); ok {
				o.log("INFO", tableName, fmt.Sprintf("复合主键（%d列），使用行值比较游标分页", len(pkCols)))
			} else {
				pkCols = nil
				o.log("WARN", tableName, fmt.Sprintf("复合主键（%d列）且源库不支持行值比较游标，回退 OFFSET 分页：大表会越迁越慢", len(pkCols)))
			}
		} else {
			for _, c := range schema.Columns {
				if c.IsPrimaryKey {
					pkCol = c.Name
					break
				}
			}
		}
		if pkCol == "" && len(pkCols) == 0 {
			for _, idx := range schema.Indexes {
				if !idx.IsUnique || len(idx.Columns) != 1 {
					continue
				}
				for _, c := range schema.Columns {
					if c.Name == idx.Columns[0] && !c.Nullable {
						pkCol = c.Name
						break
					}
				}
				if pkCol != "" {
					o.log("INFO", tableName, fmt.Sprintf("无主键，使用唯一索引列 %s 做游标分页", pkCol))
					break
				}
			}
		}
		useKeyset := pkCol != ""
		useCompositeKeyset := !useKeyset && len(pkCols) > 0
		// 无主键/唯一索引时，检查适配器是否支持物理行ID游标分页（避免 OFFSET 深翻页 O(N)）
		usePhysRowID := !useKeyset && !useCompositeKeyset
		if usePhysRowID {
			if _, ok := o.sourceAdapter.(types.PhysicalRowIDReader); !ok {
				usePhysRowID = false
			}
		}
		if !useKeyset && !useCompositeKeyset && !usePhysRowID {
			o.log("WARN", tableName, "表无主键/可用唯一索引，回退 OFFSET 分页：源库存在并发写入或执行计划变化时可能漏行/重复行，建议迁完后核对行数")
		}
		if usePhysRowID {
			o.log("WARN", tableName, "表无主键/可用唯一索引，使用物理行ID/行号游标分页；分页稳定性取决于适配器实现，迁移期间请避免修改或重建源表，并在迁移后核对行数")
		}
		// 物理行 ID 游标 + 按表过滤不兼容：ctid 是物理顺序，叠加 WHERE 会让
		// 游标错位跳行——宁可报错也不能静默迁错数据
		if usePhysRowID && len(o.config.TableFilters) > 0 {
			if _, hasFilter := o.config.TableFilters[tableName]; hasFilter {
				return 0, fmt.Errorf("表 %s 配置了过滤条件但无主键（物理行 ID 分页不支持过滤，会导致漏行/重复），请为其添加主键或移除过滤", tableName)
			}
		}

		// ====== 单表并行分段：大表按主键切 N 段并行"读+写" ======
		// 条件：源适配器支持分段读取 + 表有主键 + 行数达阈值（NTILE 切分
		// 要全表扫一遍主键，小表不值得）；不满足时回退串行流水线。
		// 段数取并发表数配置（clamp 2~8），段间行不相交可安全并发写入。
		if segReader, okSeg := o.sourceAdapter.(types.SegmentParallelReader); okSeg &&
			len(pkCols) > 0 && totalRows >= segmentParallelMinRows {
			rows, err := o.migrateTableParallel(ctx, segReader, tableName, targetName, pkCols, totalRows, batchSize)
			processed += rows // 即使某个分段失败，也保留其他分段已成功写入的行数
			if err != nil {
				return processed, err
			}
			o.log("INFO", tableName, fmt.Sprintf("数据迁移完成, 已迁移 %d 行（分段并行）", processed))
			o.finalizeTableData(ctx, tableName, targetName, schema, deferredIndexDDLs)
			return processed, nil
		}

		// 串行 keyset 路径可复用 PostgreSQL 导出快照：每批在独立只读事务
		// 中导入同一个快照，避免批次之间看到不同时间点的数据。
		snapshotKeyCols := append([]string(nil), pkCols...)
		if len(snapshotKeyCols) == 0 && pkCol != "" {
			snapshotKeyCols = []string{pkCol}
		}
		snapshotReader, hasSnapshotReader := o.sourceAdapter.(types.ConsistentSnapshotSegmentReader)
		snapshotPhysicalReader, hasSnapshotPhysicalReader := o.sourceAdapter.(types.ConsistentSnapshotPhysicalRowIDReader)
		useSnapshotPhysicalRead := usePhysRowID && hasSnapshotPhysicalReader
		useSnapshotRead := hasSnapshotReader && snapshotReader.SupportsConsistentSnapshot() &&
			(len(snapshotKeyCols) > 0 || useSnapshotPhysicalRead)
		snapshotID := ""
		if useSnapshotRead {
			snapshotID, err = snapshotReader.BeginConsistentSnapshot(ctx)
			if err != nil {
				return processed, fmt.Errorf("开启串行迁移一致性快照失败: %w", err)
			}
			defer func() {
				cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cleanupCancel()
				if cleanupErr := snapshotReader.EndConsistentSnapshot(cleanupCtx, snapshotID); cleanupErr != nil {
					o.recordCleanupWarning(tableName, fmt.Sprintf("释放串行迁移一致性快照失败: %v", cleanupErr))
				}
			}()
			if useSnapshotPhysicalRead && len(snapshotKeyCols) == 0 {
				o.log("INFO", tableName, "无主键表的 ctid 分页启用源端一致性快照")
			} else {
				o.log("INFO", tableName, "串行 keyset 分页启用源端一致性快照")
			}
		} else {
			o.warnSourceSnapshotNotPinned(tableName)
		}

		// ====== 双缓冲流水线：读取与写入并行 ======
		// 串行"读一批→写一批"模式下读取与写入互相等待（LOB 大批尤其明显）；
		// 改为 producer 预读下一批、consumer 写当前批，吞吐趋近两者耗时的较大者。
		// 缓冲深度 1（最多预读一批）：LOB 大批内存翻倍可控。
		// 读取侧状态（游标/offset）在 producer 内推进；写入失败或任何出口
		// 通过 cancelPipeline 让 producer 立即退出，不泄漏 goroutine。
		pipelineCtx, cancelPipeline := context.WithCancel(ctx)
		defer cancelPipeline()

		type batchResult struct {
			rows []types.Row
			err  error
		}
		batches := make(chan batchResult, 1)

		var lastKey any
		var lastKeys []any
		var lastPhysRowID any
		offset := 0

		go func() {
			defer close(batches)
			for {
				if pipelineCtx.Err() != nil {
					return
				}

				var rows []types.Row
				var err error
				if useSnapshotRead && useSnapshotPhysicalRead && len(snapshotKeyCols) == 0 {
					rows, err = snapshotPhysicalReader.ReadDataByPhysicalRowIDWithSnapshot(pipelineCtx, snapshotID, tableName, lastPhysRowID, batchSize)
				} else if useSnapshotRead {
					rows, err = snapshotReader.ReadDataSegmentWithSnapshot(pipelineCtx, snapshotID, tableName, snapshotKeyCols, lastKeys, nil, batchSize)
				} else if useKeyset {
					rows, err = o.sourceAdapter.ReadDataKeyset(pipelineCtx, tableName, pkCol, lastKey, batchSize)
				} else if useCompositeKeyset {
					reader := o.sourceAdapter.(types.CompositeKeysetReader)
					rows, err = reader.ReadDataKeysetComposite(pipelineCtx, tableName, pkCols, lastKeys, batchSize)
				} else if usePhysRowID {
					physReader := o.sourceAdapter.(types.PhysicalRowIDReader)
					rows, err = physReader.ReadDataByPhysicalRowID(pipelineCtx, tableName, lastPhysRowID, batchSize)
				} else {
					rows, err = o.sourceAdapter.ReadData(pipelineCtx, tableName, offset, batchSize)
				}
				if err != nil {
					if pipelineCtx.Err() != nil {
						return // 取消导致的读取中断不作为失败上报
					}
					batches <- batchResult{err: fmt.Errorf("读取数据失败: %w", err)}
					return
				}
				if len(rows) == 0 {
					return // keyset/physRowID/offset 模式均靠空批结束
				}
				if !useKeyset && !useCompositeKeyset && !usePhysRowID {
					// OFFSET 游标必须在 producer 中推进；否则每次都会重复读取第一页。
					offset += len(rows)
				}

				// 规范化时间值：SQLite 等库可能把 time.Time 以 Go 字符串形式存入 TEXT 列，
				// 直接写入目标库会报 1292/22007，这里统一还原为标准 datetime 字符串
				for _, row := range rows {
					for k, v := range row {
						if s, ok := v.(string); ok {
							if nv, changed := typeconv.NormalizeTimeValue(s); changed {
								row[k] = nv
							}
						}
					}
				}

				// 物理行ID：在写入前提取并移除，避免污染目标数据
				if usePhysRowID {
					lastPhysRowID = rows[len(rows)-1]["_physrowid"]
					for i := range rows {
						delete(rows[i], "_physrowid")
					}
				}

				// keyset 游标：在写入前提取，避免 WriteData 实现意外修改 row 数据
				if useSnapshotRead {
					last := rows[len(rows)-1]
					lastKeys = make([]any, len(snapshotKeyCols))
					for i, c := range snapshotKeyCols {
						v := last[c]
						if v == nil {
							batches <- batchResult{err: fmt.Errorf("主键列 %s 存在 NULL 值，无法使用一致性快照游标分页", c)}
							return
						}
						lastKeys[i] = v
					}
				}
				if useKeyset && !useSnapshotRead {
					lastKey = rows[len(rows)-1][pkCol]
					// 主键列含 NULL 时游标无法推进，SQL 会退化为无条件的全表首查导致死循环
					if lastKey == nil {
						batches <- batchResult{err: fmt.Errorf("主键列 %s 存在 NULL 值，无法使用游标分页，请为该列补充 NOT NULL 约束或去除 NULL 数据后重试", pkCol)}
						return
					}
				}
				// 复合 keyset 游标：提取本批末行全部主键列的值（主键列 NOT NULL 由约束保证，
				// 但防御式检查——任何一列为 NULL 行值比较结果为 NULL，游标会停滞死循环）
				if useCompositeKeyset && !useSnapshotRead {
					last := rows[len(rows)-1]
					lastKeys = make([]any, len(pkCols))
					for i, c := range pkCols {
						v := last[c]
						if v == nil {
							batches <- batchResult{err: fmt.Errorf("主键列 %s 存在 NULL 值，无法使用游标分页", c)}
							return
						}
						lastKeys[i] = v
					}
				}

				select {
				case batches <- batchResult{rows: rows}:
				case <-pipelineCtx.Done():
					return // consumer 已退出（写入失败/取消），producer 立即结束
				}
			}
		}()

		for br := range batches {
			if br.err != nil {
				return processed, fmt.Errorf("%w (已处理 %d 行)", br.err, processed)
			}

			if err := o.targetAdapter.WriteData(ctx, targetName, columns, br.rows); err != nil {
				var partial *types.PartialWriteError
				if errors.As(err, &partial) {
					processed += partial.CommittedRows
					o.reportProgress(ctx, "data", tableName, processed, totalRows)
				}
				return processed, fmt.Errorf("写入数据失败 (已确认处理 %d 行): %w", processed, err)
			}

			processed += int64(len(br.rows))
			o.reportProgress(ctx, "data", tableName, processed, totalRows)

			// OFFSET 模式可提前结束；游标类模式靠空批结束
			if !useKeyset && !useCompositeKeyset && !usePhysRowID && shouldStopOffsetPagination(processed, totalRows) {
				break
			}
		}

		// 流水线因取消退出时归类为取消而非成功完成
		if ctx.Err() != nil {
			return processed, fmt.Errorf("迁移已取消")
		}

		o.log("INFO", tableName, fmt.Sprintf("数据迁移完成, 已迁移 %d 行", processed))

		// 公共收尾：延后索引 + 自增序列修复（并行分段路径同样调用）
		o.finalizeTableData(ctx, tableName, targetName, schema, deferredIndexDDLs)
	}

	return processed, nil
}

// shouldStopOffsetPagination 只有已知的正数总行数才能用于提前结束。
// totalRows == 0 同时代表空表和统计失败；统计失败时必须持续读取到空批，
// 否则 OFFSET 模式会在首批后误判完成并静默漏迁剩余数据。
func shouldStopOffsetPagination(processed, totalRows int64) bool {
	return totalRows > 0 && processed >= totalRows
}

// effectiveBatchSize 统一计算串行与并行迁移的批量大小及 LOB 内存保护。
func effectiveBatchSize(config types.MigrationConfig, schema types.TableSchema) (int, bool) {
	batchSize := config.BatchSize
	if batchSize <= 0 {
		batchSize = 5000
	}

	hasLOB := false
	for _, column := range schema.Columns {
		switch typeconv.Normalize(column.BaseType) {
		case typeconv.KindBlob, typeconv.KindText, typeconv.KindJSON:
			hasLOB = true
		}
		if column.ExactType {
			hasLOB = true
		}
		if hasLOB {
			break
		}
	}

	if hasLOB {
		lobLimit := config.LobBatchSize
		if lobLimit <= 0 {
			lobLimit = 200
		}
		if batchSize > lobLimit {
			batchSize = lobLimit
		}
	}
	return batchSize, hasLOB
}

// segmentParallelMinRows 单表并行分段的行数阈值：NTILE 切分要全表扫一遍
// 主键，小表上切分成本高于收益，行数不足时走串行流水线。
const segmentParallelMinRows = 50000

// migrateTableParallel 单表并行分段迁移：按主键字典序切 N 段
// （NTILE 边界一次索引扫描），每段一个 worker 并行"游标读取 + 写入"。
// 段间行不相交（(prev, cur] 半开区间）可安全并发写入；
// 任一段失败即整表失败，其余段跑完后返回首个错误。
func (o *Orchestrator) migrateTableParallel(ctx context.Context, segReader types.SegmentParallelReader,
	tableName, targetName string, pkCols []string, totalRows int64, batchSize int) (int64, error) {

	snapshotReader, hasSnapshot := o.sourceAdapter.(types.ConsistentSnapshotSegmentReader)
	useSnapshot := hasSnapshot && snapshotReader.SupportsConsistentSnapshot()
	snapshotID := ""
	if useSnapshot {
		var snapshotErr error
		snapshotID, snapshotErr = snapshotReader.BeginConsistentSnapshot(ctx)
		if snapshotErr != nil {
			return 0, fmt.Errorf("开启源端一致性快照失败: %w", snapshotErr)
		}
		defer func() {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cleanupCancel()
			if cleanupErr := snapshotReader.EndConsistentSnapshot(cleanupCtx, snapshotID); cleanupErr != nil {
				o.recordCleanupWarning(tableName, fmt.Sprintf("释放源端一致性快照失败: %v", cleanupErr))
			}
		}()
	} else {
		o.warnSourceSnapshotNotPinned(tableName)
	}

	segments := o.config.Concurrency
	if segments < 2 {
		segments = 2
	}
	if segments > 8 {
		segments = 8
	}
	var bounds [][]any
	var err error
	if useSnapshot {
		bounds, err = snapshotReader.SegmentBoundariesWithSnapshot(ctx, snapshotID, tableName, pkCols, segments)
	} else {
		bounds, err = segReader.SegmentBoundaries(ctx, tableName, pkCols, segments)
	}
	if err != nil {
		return 0, fmt.Errorf("计算分段边界失败: %w", err)
	}
	if len(bounds) < 2 {
		// 行数不足以切分（理论上不会到此：入口有行数阈值），回退串行由调用方处理
		return 0, fmt.Errorf("分段数不足 (%d)，请重试", len(bounds))
	}
	o.log("INFO", tableName, fmt.Sprintf("大表启用分段并行迁移：%d 段（每段 %d 行均值）", len(bounds), totalRows/int64(len(bounds))))

	schema, err := o.sourceAdapter.GetTableSchema(ctx, tableName)
	if err != nil {
		return 0, fmt.Errorf("获取源表结构失败: %w", err)
	}
	// 写入列：排除生成列
	columns := make([]string, 0, len(schema.Columns))
	for _, c := range schema.Columns {
		if !c.Generated {
			columns = append(columns, c.Name)
		}
	}

	parallelCtx, cancelParallel := context.WithCancel(ctx)
	defer cancelParallel()

	var mu sync.Mutex
	var processed int64
	var firstErr error
	var wg sync.WaitGroup
	recordSegmentError := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
			cancelParallel()
		}
		mu.Unlock()
	}

	// 段 worker：段间并行 + 段内双缓冲流水线（producer 预读下一批与
	// consumer 写当前批重叠），单段吞吐同样趋近读取/写入较大者
	prev := []any(nil)
	for segIdx := range bounds {
		start, end := prev, bounds[segIdx]
		prev = bounds[segIdx]
		wg.Add(1)
		go func(segIdx int, start, end []any) {
			defer wg.Done()

			segCtx, segCancel := context.WithCancel(parallelCtx)
			defer segCancel()

			type segBatch struct {
				rows []types.Row
				err  error
			}
			batches := make(chan segBatch, 1)

			// producer：段内游标读取 + 时间值规范化 + 主键 NULL 防御
			var lastKeys []any
			if segIdx > 0 {
				lastKeys = start // 首段从头，其余段从上一段末行之后（> start）
			}
			go func() {
				defer close(batches)
				for {
					if segCtx.Err() != nil {
						return
					}
					var rows []types.Row
					var err error
					if useSnapshot {
						rows, err = snapshotReader.ReadDataSegmentWithSnapshot(segCtx, snapshotID, tableName, pkCols, lastKeys, end, batchSize)
					} else {
						rows, err = segReader.ReadDataSegment(segCtx, tableName, pkCols, lastKeys, end, batchSize)
					}
					if err != nil {
						if segCtx.Err() != nil {
							return // 取消中断不算失败
						}
						select {
						case batches <- segBatch{err: fmt.Errorf("读取数据失败: %w", err)}:
						case <-segCtx.Done():
						}
						return
					}
					if len(rows) == 0 {
						return // 段内游标靠空批结束
					}

					// 规范化时间值（同串行流水线）
					for _, row := range rows {
						for k, v := range row {
							if s, ok := v.(string); ok {
								if nv, changed := typeconv.NormalizeTimeValue(s); changed {
									row[k] = nv
								}
							}
						}
					}

					// 段游标推进 + 主键 NULL 防御
					last := rows[len(rows)-1]
					lastKeys = make([]any, len(pkCols))
					for i, c := range pkCols {
						v := last[c]
						if v == nil {
							select {
							case batches <- segBatch{err: fmt.Errorf("主键列 %s 存在 NULL 值，无法使用游标分页", c)}:
							case <-segCtx.Done():
							}
							return
						}
						lastKeys[i] = v
					}

					select {
					case batches <- segBatch{rows: rows}:
					case <-segCtx.Done():
						return
					}
				}
			}()

			// consumer：写入 + 进度汇总
			for br := range batches {
				if br.err != nil {
					if parallelCtx.Err() == nil {
						recordSegmentError(fmt.Errorf("段 %d: %w", segIdx+1, br.err))
					}
					return
				}
				if err := o.targetAdapter.WriteData(segCtx, targetName, columns, br.rows); err != nil {
					var partial *types.PartialWriteError
					if errors.As(err, &partial) {
						mu.Lock()
						processed += partial.CommittedRows
						cur := processed
						mu.Unlock()
						o.reportProgress(ctx, "data", tableName, cur, totalRows)
					}
					if parallelCtx.Err() == nil {
						recordSegmentError(fmt.Errorf("段 %d 写入失败: %w", segIdx+1, err))
					}
					return
				}
				mu.Lock()
				processed += int64(len(br.rows))
				cur := processed
				mu.Unlock()
				o.reportProgress(ctx, "data", tableName, cur, totalRows)
			}
		}(segIdx, start, end)
	}
	wg.Wait()

	if ctx.Err() != nil {
		return processed, fmt.Errorf("迁移已取消")
	}
	return processed, parallelMigrationError(firstErr, processed)
}

// parallelMigrationError 将并行分段的已确认写入量附加到失败信息中，
// 使部分提交后失败时调用方能够区分已落库数据与未完成数据。
func parallelMigrationError(err error, processed int64) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w (已确认处理 %d 行)", err, processed)
}

// recordMigrationWarning 将非致命但会影响目标库完整性/后续写入的警告写入结构化报告。
func (o *Orchestrator) recordMigrationWarning(tableName, message string) {
	warning := message
	if tableName != "" {
		warning = tableName + ": " + warning
	}
	o.mu.Lock()
	if o.activeReport != nil {
		o.activeReport.Warnings = append(o.activeReport.Warnings, warning)
	}
	o.mu.Unlock()
}

// finalizeTableData 数据迁移完成后的公共收尾：延后索引创建 + 自增序列修复。
// 并行分段路径与串行流水线路径共用。
func (o *Orchestrator) finalizeTableData(ctx context.Context, tableName, targetName string,
	schema types.TableSchema, deferredIndexDDLs []string) {

	// 延后索引：数据迁移完成后统一创建（DeferIndexes 模式）
	if len(deferredIndexDDLs) > 0 {
		o.log("INFO", tableName, fmt.Sprintf("开始创建 %d 个延后索引...", len(deferredIndexDDLs)))
		for _, stmt := range deferredIndexDDLs {
			if err := o.targetAdapter.ExecContext(ctx, stmt); err != nil {
				message := fmt.Sprintf("创建延后索引失败（数据已迁移，可手动补建）: %v (SQL: %s)", err, truncate(stmt, 200))
				o.recordMigrationWarning(tableName, message)
				o.log("WARN", tableName, message)
			}
		}
		o.log("INFO", tableName, "延后索引创建完成")
	}

	// 自增序列修复：显式插入自增列不会推进种子（MSSQL IDENTITY / PG SERIAL），
	// 不修复的话目标库下一条自动 INSERT 会主键冲突。失败只告警不阻断迁移结果。
	if fixer, ok := o.targetAdapter.(types.SequenceFixer); ok {
		if err := fixer.FixAutoIncrementSequences(ctx, targetName, schema.Columns); err != nil {
			message := fmt.Sprintf("自增序列修复失败（后续 INSERT 可能主键冲突）: %v", err)
			o.recordMigrationWarning(tableName, message)
			o.log("WARN", tableName, message)
		} else {
			o.log("INFO", tableName, "自增序列已重置到当前最大值")
		}
	}

	// 目标端统计信息更新（ANALYZE）：数据校验的估算行数与目标端查询计划
	// 都依赖 pg_class.reltuples——COPY 大量数据后统计信息是旧的，不更新会导致
	// 校验的估算比对全部回退精确 COUNT（慢）甚至误报不一致。失败仅告警。
	if err := o.targetAdapter.ExecContext(ctx, fmt.Sprintf(`ANALYZE %s`, targetName)); err != nil {
		message := fmt.Sprintf("更新目标表统计信息失败（不影响迁移结果，可手动 ANALYZE）: %v", err)
		o.recordMigrationWarning(tableName, message)
		o.log("WARN", tableName, message)
	} else {
		o.log("INFO", tableName, "目标表统计信息已更新（ANALYZE）")
	}
}

// backupTableFor 返回指定源表对应的备份表名；在迁移 worker 结束后调用，
// 确保单表报告能关联到本次实际创建的备份记录。
func (o *Orchestrator) backupTableFor(sourceName string) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i := len(o.backups) - 1; i >= 0; i-- {
		if o.backups[i].OriginalTable == sourceName {
			return o.backups[i].BackupTable
		}
	}
	return ""
}

// tryRollback 尝试回滚单张表到迁移前状态
// sourceName 用于查找备份记录（BackupInfo.OriginalTable 存源表名），
// targetName（目标限定表名）用于目标库上的恢复操作。
// 注意：RestoreFromBackup 是网络 I/O，必须在锁外执行，否则会阻塞所有进度上报。
// migrateEnumTypes 迁移枚举类型：读取源库中选定表的列引用的枚举类型，
// 在目标库创建缺失的类型并补齐缺失的标签（PG 系）。
// 源或目标不支持时静默跳过；单个类型处理失败仅记录错误不中断——
// 引用它的表会在建表时报 type "xxx" does not exist，由各表结果体现。
func (o *Orchestrator) migrateEnumTypes(ctx context.Context, tables []string) {
	if o.sourceAdapter == nil || len(tables) == 0 {
		return
	}
	src, ok := o.sourceAdapter.(types.EnumTypeAware)
	if !ok {
		return
	}
	tgt, ok := o.targetAdapter.(types.EnumTypeAware)
	if !ok {
		return
	}
	enums, err := src.EnumTypes(ctx, tables)
	if err != nil {
		message := fmt.Sprintf("读取源库枚举类型失败: %v", err)
		o.recordMigrationWarning("", message)
		o.log("WARN", "", message)
		return
	}
	if len(enums) == 0 {
		return
	}
	o.log("INFO", "", fmt.Sprintf("发现 %d 个枚举类型，开始检查目标库...", len(enums)))
	for i, e := range enums {
		if err := ctx.Err(); err != nil {
			for _, pending := range enums[i:] {
				message := fmt.Sprintf("枚举类型 %s: 因迁移取消未处理", pending.Name)
				o.recordMigrationWarning("", message)
				o.log("WARN", "", message)
			}
			return
		}
		created, added, err := tgt.EnsureEnumType(ctx, e)
		if err != nil {
			message := fmt.Sprintf("枚举类型 %s 处理失败: %v", e.Name, err)
			o.recordMigrationWarning("", message)
			o.log("ERROR", "", message)
			continue
		}
		switch {
		case created:
			o.log("INFO", "", fmt.Sprintf("枚举类型 %s 创建成功（%d 个标签）", e.Name, len(e.Labels)))
		case added > 0:
			o.log("INFO", "", fmt.Sprintf("枚举类型 %s 已存在，补齐 %d 个缺失标签", e.Name, added))
		default:
			o.log("INFO", "", fmt.Sprintf("枚举类型 %s 已存在", e.Name))
		}
	}
}

// missingTypeHint 建表报错涉及扩展/自定义类型缺失时补充可操作提示。
// 典型场景：源表含 PostGIS geometry 列，目标库未装 PostGIS（未开启插件迁移）
// 或缺少枚举等自定义类型，PG 报 type "geometry" does not exist。
func missingTypeHint(schema types.TableSchema, err error) string {
	if !strings.Contains(err.Error(), "does not exist") {
		return ""
	}
	seen := map[string]bool{}
	var names []string
	for _, c := range schema.Columns {
		if !c.ExactType {
			continue
		}
		name := c.DataType
		if i := strings.IndexAny(name, "(["); i >= 0 {
			name = name[:i]
		}
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("\n提示: 该表使用了扩展/自定义类型 %s，目标库缺少对应的扩展或类型。"+
		"PostgreSQL 系目标请开启「插件迁移」（如 PostGIS），或先在目标库手动安装扩展/创建类型后重试",
		strings.Join(names, ", "))
}

// backupStalePartitionChildren 分区父表备份后的兜底：旧版本把分区当普通表
// 平铺迁移，目标库遗留与源分区子表同名的游离独立表（不挂在任何层级下），
// BackupTable 的层级改名覆盖不到它们，需逐个改名让位，否则新层级建
// CREATE TABLE ... PARTITION OF 必因名字占用失败。失败仅告警不阻断。
func (o *Orchestrator) backupStalePartitionChildren(ctx context.Context, sourceTable string) {
	hier, ok := o.sourceAdapter.(types.TableHierarchyAware)
	if !ok {
		return
	}
	children, err := hier.PartitionChildren(ctx, sourceTable)
	if err != nil {
		message := fmt.Sprintf("读取分区子表清单失败，无法检查游离子表备份: %v", err)
		o.recordMigrationWarning(sourceTable, message)
		o.log("WARN", sourceTable, message)
		return
	}
	for _, m := range children {
		target := o.resolveTargetName(m.Name)
		exists, err := o.targetAdapter.TableExists(ctx, target)
		if err != nil {
			message := fmt.Sprintf("检查游离子表 %s 是否存在失败，未执行备份: %v", target, err)
			o.recordMigrationWarning(sourceTable, message)
			o.log("WARN", sourceTable, message)
			continue
		}
		if !exists {
			continue
		}
		bak, err := o.targetAdapter.BackupTable(ctx, target)
		if err != nil {
			message := fmt.Sprintf("备份游离子表 %s 失败: %v", target, err)
			o.recordMigrationWarning(sourceTable, message)
			o.log("WARN", sourceTable, message)
			continue
		}
		o.log("INFO", sourceTable, fmt.Sprintf("已备份游离子表 %s → %s", target, bak))
	}
}

// dropStalePartitionChildren 分区父表删除后的兜底：清理目标库中与源分区子表
// 同名的游离残留表（attached 分区已随父表 DROP 级联删除，这里只兜底游离残留）。
// 失败仅告警不阻断——残留存在时后续建分区会给出明确的失败原因。
func (o *Orchestrator) dropStalePartitionChildren(ctx context.Context, sourceTable string) {
	hier, ok := o.sourceAdapter.(types.TableHierarchyAware)
	if !ok {
		return
	}
	children, err := hier.PartitionChildren(ctx, sourceTable)
	if err != nil {
		message := fmt.Sprintf("读取分区子表清单失败，无法检查游离子表清理: %v", err)
		o.recordMigrationWarning(sourceTable, message)
		o.log("WARN", sourceTable, message)
		return
	}
	for _, m := range children {
		target := o.resolveTargetName(m.Name)
		exists, err := o.targetAdapter.TableExists(ctx, target)
		if err != nil {
			message := fmt.Sprintf("检查游离子表 %s 是否存在失败，未执行清理: %v", target, err)
			o.recordMigrationWarning(sourceTable, message)
			o.log("WARN", sourceTable, message)
			continue
		}
		if !exists {
			continue
		}
		dropDDL, err := o.targetAdapter.GenerateDropTableDDL(target)
		if err != nil {
			message := fmt.Sprintf("生成游离子表 %s 的删除 SQL 失败，未执行清理: %v", target, err)
			o.recordMigrationWarning(sourceTable, message)
			o.log("WARN", sourceTable, message)
			continue
		}
		if err := o.targetAdapter.ExecContext(ctx, dropDDL); err != nil {
			message := fmt.Sprintf("清理游离子表 %s 失败（可能存在依赖，请手动处理）: %v", target, err)
			o.recordMigrationWarning(sourceTable, message)
			o.log("WARN", sourceTable, message)
			continue
		}
		o.log("INFO", sourceTable, fmt.Sprintf("已清理游离子表 %s", target))
	}
}

func (o *Orchestrator) tryRollback(ctx context.Context, sourceName, targetName string) error {
	o.mu.Lock()
	backupIndex := -1
	backupTable := ""
	for i := range o.backups {
		if o.backups[i].OriginalTable == sourceName && !o.backups[i].Restored {
			backupIndex = i
			backupTable = o.backups[i].BackupTable
			break
		}
	}
	o.mu.Unlock()

	if backupIndex < 0 {
		return fmt.Errorf("未找到表 %s 可用的未恢复备份记录", sourceName)
	}
	if o.targetAdapter == nil {
		return fmt.Errorf("恢复表 %s 失败：目标数据库适配器不可用", targetName)
	}

	if err := o.targetAdapter.RestoreFromBackup(ctx, backupTable, targetName); err != nil {
		o.log("ERROR", sourceName, fmt.Sprintf("回滚失败: %v", err))
		return fmt.Errorf("从备份 %s 恢复目标表 %s 失败: %w", backupTable, targetName, err)
	}
	o.mu.Lock()
	// 不跨锁持有 slice 元素指针：并发 append 可能触发底层数组扩容，
	// 旧指针将不再指向 o.backups 中的记录。
	if backupIndex < len(o.backups) &&
		o.backups[backupIndex].OriginalTable == sourceName &&
		o.backups[backupIndex].BackupTable == backupTable {
		o.backups[backupIndex].Restored = true
	} else {
		o.mu.Unlock()
		return fmt.Errorf("表 %s 已从备份恢复，但备份记录在并发更新后无法匹配；请核对备份 %s", targetName, backupTable)
	}
	o.mu.Unlock()
	return nil
}

// countRollbacks 统计已回滚的表数
func (o *Orchestrator) countRollbacks(reports []types.TableReport) int {
	count := 0
	for _, r := range reports {
		if r.RolledBack {
			count++
		}
	}
	return count
}

// isCreateTableStatement recognizes common dialect variants so failed migrations
// still clean up a table created by CREATE TEMP, CREATE UNLOGGED, etc.
func isCreateTableStatement(stmt string) bool {
	remaining := strings.TrimSpace(stmt)
	for {
		switch {
		case strings.HasPrefix(remaining, "--"):
			newline := strings.IndexByte(remaining, '\n')
			if newline < 0 {
				return false
			}
			remaining = strings.TrimSpace(remaining[newline+1:])
		case strings.HasPrefix(remaining, "/*"):
			end := strings.Index(remaining[2:], "*/")
			if end < 0 {
				return false
			}
			remaining = strings.TrimSpace(remaining[end+4:])
		default:
			goto parse
		}
	}

parse:
	fields := strings.Fields(strings.ToUpper(remaining))
	if len(fields) < 2 || fields[0] != "CREATE" {
		return false
	}
	for i := 1; i < len(fields); i++ {
		switch fields[i] {
		case "GLOBAL", "LOCAL", "TEMP", "TEMPORARY", "UNLOGGED":
			continue
		case "TABLE":
			return true
		default:
			return false
		}
	}
	return false
}

// splitSQL 分割多条 SQL 语句（忽略引号内的分号与反斜杠转义；
// 识别 PG 美元引号 $$...$$ / $tag$...$tag$，函数体内部分号不再误切）
func splitSQL(sqlText string) []string {
	var statements []string
	var current strings.Builder
	inSingleQuote := false
	inDoubleQuote := false
	escaped := false // 单引号内反斜杠转义（MySQL 语义）
	dollarTag := ""  // 非空表示处于 $tag$...$tag$ 美元引号块内

	for i := 0; i < len(sqlText); i++ {
		ch := sqlText[i]

		if dollarTag != "" {
			// 美元引号块内：寻找闭合标记 $tag$
			current.WriteByte(ch)
			if ch == '$' && strings.HasPrefix(sqlText[i:], dollarTag) {
				current.WriteString(dollarTag[1:])
				i += len(dollarTag) - 1
				dollarTag = ""
			}
			continue
		}

		if inSingleQuote && escaped {
			// 转义字符（\' 或 \\）随其后字符原样保留
			escaped = false
			current.WriteByte(ch)
			continue
		}

		// 美元引号开始（PG plpgsql 函数体）：$tag$ 开启，直到匹配的 $tag$
		if ch == '$' && !inSingleQuote && !inDoubleQuote {
			if end := strings.IndexByte(sqlText[i+1:], '$'); end >= 0 {
				tag := "$" + sqlText[i+1:i+1+end] + "$"
				// 空 tag（$$）或纯标识符 tag 才是美元引号；避免把普通 $ 字符误判
				if tag == "$$" || isDollarTagIdent(sqlText[i+1:i+1+end]) {
					dollarTag = tag
					current.WriteByte(ch)
					current.WriteString(tag[1:])
					i += len(tag) - 1
					continue
				}
			}
		}

		switch ch {
		case '\'':
			if !inDoubleQuote {
				inSingleQuote = !inSingleQuote
			}
		case '"':
			if !inSingleQuote {
				inDoubleQuote = !inDoubleQuote
			}
		case '\\':
			if inSingleQuote {
				escaped = true
			}
		case ';':
			if !inSingleQuote && !inDoubleQuote {
				stmt := current.String()
				if strings.TrimSpace(stmt) != "" {
					statements = append(statements, stmt)
				}
				current.Reset()
				continue
			}
		}
		current.WriteByte(ch)
	}

	// 最后一条语句
	stmt := current.String()
	if strings.TrimSpace(stmt) != "" {
		statements = append(statements, stmt)
	}

	return statements
}

// isDollarTagIdent 判断美元引号标签是否为合法标识符（字母/数字/下划线）
func isDollarTagIdent(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}

// truncate 截断字符串用于错误信息展示（按 rune 截断，避免切断多字节 UTF-8 产生乱码）
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	runes := []rune(s)
	// 按 rune 收集不超过 n 字节的前缀
	var sb strings.Builder
	used := 0
	for _, r := range runes {
		size := len(string(r))
		if used+size > n {
			break
		}
		sb.WriteRune(r)
		used += size
	}
	return sb.String() + "..."
}

// migratePlugins 迁移插件/扩展（如 PostGIS、pg_trgm）：从源库读取已安装插件，
// 在目标库逐一创建。仅 PG 系数据库支持（插件是 PG 生态概念），
// 源或目标不支持时告警跳过，不影响迁移主流程。
func (o *Orchestrator) migratePlugins(ctx context.Context, report *types.MigrationReport) {
	o.log("INFO", "", "开始迁移插件/扩展...")

	src, ok := o.sourceAdapter.(types.PluginAware)
	if !ok {
		o.log("INFO", "", fmt.Sprintf("源数据库 %s 无插件/扩展概念，跳过插件迁移", o.config.Source.Type))
		return
	}

	plugins, err := src.ListPlugins(ctx)
	if err != nil {
		msg := fmt.Sprintf("读取源库插件列表失败: %v", err)
		o.log("WARN", "", msg)
		report.PluginErrors = append(report.PluginErrors, msg)
		return
	}
	if len(plugins) == 0 {
		o.log("INFO", "", "源库无已安装插件")
		return
	}

	tgt, ok := o.targetAdapter.(types.PluginAware)
	if !ok {
		names := make([]string, 0, len(plugins))
		for _, plugin := range plugins {
			names = append(names, plugin.Name)
		}
		msg := fmt.Sprintf("目标数据库 %s 不支持插件创建，无法迁移源库的 %d 个插件: %s", o.config.Target.Type, len(plugins), strings.Join(names, ", "))
		o.log("WARN", "", msg)
		report.PluginErrors = append(report.PluginErrors, msg)
		return
	}

	o.log("INFO", "", fmt.Sprintf("发现 %d 个插件，开始在目标库创建...", len(plugins)))
	for i, plugin := range plugins {
		if err := ctx.Err(); err != nil {
			for _, pending := range plugins[i:] {
				msg := fmt.Sprintf("插件 %s: 因迁移取消未执行", pending.Name)
				report.PluginErrors = append(report.PluginErrors, msg)
				o.log("WARN", "", msg)
			}
			return
		}

		ddl, err := tgt.CreatePluginDDL(plugin)
		if err != nil {
			msg := fmt.Sprintf("插件 %s: 生成 DDL 失败 - %v", plugin.Name, err)
			o.log("ERROR", "", msg)
			report.PluginErrors = append(report.PluginErrors, msg)
			continue
		}

		// CREATE EXTENSION 需整体执行，不能按分号拆分
		if err := o.execDDL(ctx, ddl); err != nil {
			msg := fmt.Sprintf("插件 %s: 创建失败 - %v (SQL: %s)", plugin.Name, err, truncate(ddl, 120))
			o.log("ERROR", "", msg)
			report.PluginErrors = append(report.PluginErrors, msg)
			continue
		}

		report.PluginsMigrated++
		o.log("INFO", "", fmt.Sprintf("插件 %s 创建成功", plugin.Name))
	}

	o.log("INFO", "", fmt.Sprintf("插件迁移完成: 成功 %d, 失败 %d", report.PluginsMigrated, len(report.PluginErrors)))
}

// migrateTriggers 迁移触发器：从源库读取触发器定义，转换为目标方言，在目标库执行。
func (o *Orchestrator) migrateTriggers(ctx context.Context, report *types.MigrationReport) {
	o.log("INFO", "", "开始迁移触发器...")

	triggers, err := o.sourceAdapter.GetTriggers(ctx)
	if err != nil {
		msg := fmt.Sprintf("读取源库触发器失败: %v", err)
		o.log("WARN", "", msg)
		report.TriggerErrors = append(report.TriggerErrors, msg)
		return
	}
	if len(triggers) == 0 {
		o.log("INFO", "", "源库无触发器")
		return
	}

	o.log("INFO", "", fmt.Sprintf("发现 %d 个触发器，开始转换并执行...", len(triggers)))

	targetDialect := o.config.Target.Type
	for i, trigger := range triggers {
		if err := ctx.Err(); err != nil {
			for _, pending := range triggers[i:] {
				msg := fmt.Sprintf("触发器 %s: 因迁移取消未执行", pending.Name)
				report.TriggerErrors = append(report.TriggerErrors, msg)
				o.log("WARN", pending.Table, msg)
			}
			return
		}

		ddl, err := o.sourceAdapter.GenerateTriggerDDL(trigger, targetDialect)
		if err != nil {
			msg := fmt.Sprintf("触发器 %s: 转换失败 - %v", trigger.Name, err)
			o.log("ERROR", trigger.Table, msg)
			report.TriggerErrors = append(report.TriggerErrors, msg)
			continue
		}

		// 按目标方言执行（PG 系逐语句，MySQL 系整体执行避免过程体被分号切碎）
		if err := o.execDDL(ctx, ddl); err != nil {
			msg := fmt.Sprintf("触发器 %s: 执行失败 - %v (SQL: %s)", trigger.Name, err, truncate(ddl, 120))
			o.log("ERROR", trigger.Table, msg)
			report.TriggerErrors = append(report.TriggerErrors, msg)
			continue
		}

		report.TriggersMigrated++
		o.log("INFO", trigger.Table, fmt.Sprintf("触发器 %s 迁移成功", trigger.Name))
	}

	o.log("INFO", "", fmt.Sprintf("触发器迁移完成: 成功 %d, 失败 %d", report.TriggersMigrated, len(report.TriggerErrors)))
}

// migrateRoutines 迁移存储过程/函数：从源库读取定义，转换为目标方言，在目标库执行。
func (o *Orchestrator) migrateRoutines(ctx context.Context, report *types.MigrationReport) {
	o.log("INFO", "", "开始迁移存储过程/函数...")

	routines, err := o.sourceAdapter.GetRoutines(ctx)
	if err != nil {
		msg := fmt.Sprintf("读取源库存储过程失败: %v", err)
		o.log("WARN", "", msg)
		report.RoutineErrors = append(report.RoutineErrors, msg)
		return
	}
	if len(routines) == 0 {
		o.log("INFO", "", "源库无存储过程/函数")
		return
	}

	o.log("INFO", "", fmt.Sprintf("发现 %d 个存储过程/函数，开始转换并执行...", len(routines)))

	targetDialect := o.config.Target.Type
	for i, routine := range routines {
		if err := ctx.Err(); err != nil {
			for _, pending := range routines[i:] {
				msg := fmt.Sprintf("存储过程 %s: 因迁移取消未执行", pending.Name)
				report.RoutineErrors = append(report.RoutineErrors, msg)
				o.log("WARN", "", msg)
			}
			return
		}

		ddl, err := o.sourceAdapter.GenerateRoutineDDL(routine, targetDialect)
		if err != nil {
			msg := fmt.Sprintf("存储过程 %s: 转换失败 - %v", routine.Name, err)
			o.log("ERROR", "", msg)
			report.RoutineErrors = append(report.RoutineErrors, msg)
			continue
		}

		// 按目标方言执行（同触发器：PG 系逐语句，MySQL 系整体执行）
		if err := o.execDDL(ctx, ddl); err != nil {
			msg := fmt.Sprintf("存储过程 %s: 执行失败 - %v (SQL: %s)", routine.Name, err, truncate(ddl, 120))
			o.log("ERROR", "", msg)
			report.RoutineErrors = append(report.RoutineErrors, msg)
			continue
		}

		report.RoutinesMigrated++
		o.log("INFO", "", fmt.Sprintf("存储过程 %s 迁移成功", routine.Name))
	}

	o.log("INFO", "", fmt.Sprintf("存储过程迁移完成: 成功 %d, 失败 %d", report.RoutinesMigrated, len(report.RoutineErrors)))
}

// dropTargetTable 删除目标库中的表，处理跨库表名大小写不匹配问题。
// 跨库迁移时源库表名大小写可能与目标库不一致（如 Oracle 返回大写 USERS，
// 但目标 SQLite/MySQL 中存储为小写 users），直接 DROP TABLE IF EXISTS "USERS"
// 不会删除 users 表。此方法先尝试用源表名删除，失败后通过 GetTables 查找
// 目标库中大小写不敏感匹配的实际表名再删除。
func (o *Orchestrator) dropTargetTable(ctx context.Context, tableName string) error {
	dropDDL, err := o.targetAdapter.GenerateDropTableDDL(tableName)
	if err != nil {
		return fmt.Errorf("生成删除目标表 SQL 失败: %w", err)
	}
	dropErr := o.targetAdapter.ExecContext(ctx, dropDDL)
	if dropErr == nil {
		// DROP TABLE IF EXISTS 在某些库中即使未删除也不报错，必须复查元数据。
		stillExists, existsErr := o.targetAdapter.TableExists(ctx, tableName)
		if existsErr == nil && !stillExists {
			return nil
		}
		if existsErr != nil {
			dropErr = fmt.Errorf("删除后检查目标表状态失败: %w", existsErr)
		} else if stillExists {
			dropErr = fmt.Errorf("执行删除语句后目标表 %s 仍然存在", tableName)
		}
	}

	// 首次删除失败或表仍存在时，查找数据库返回的实际大小写名称。
	targetTables, listErr := o.targetAdapter.GetTables(ctx)
	if listErr != nil {
		if dropErr != nil {
			return fmt.Errorf("%w；查找目标库表列表失败: %v", dropErr, listErr)
		}
		return fmt.Errorf("查找目标库表列表失败: %w", listErr)
	}
	lowerTarget := strings.ToLower(tableName)
	for _, table := range targetTables {
		if strings.ToLower(table.Name) != lowerTarget {
			continue
		}
		if table.Name == tableName {
			// 不能把"仍存在的同名表"误判为已清理；这会让迁移失败后留下半成品。
			return fmt.Errorf("删除目标表 %s 失败，表仍存在: %w", tableName, dropErr)
		}
		actualDDL, genErr := o.targetAdapter.GenerateDropTableDDL(table.Name)
		if genErr != nil {
			return fmt.Errorf("为目标表 %s (实际名 %s) 生成删除 SQL 失败: %w", tableName, table.Name, genErr)
		}
		if execErr := o.targetAdapter.ExecContext(ctx, actualDDL); execErr != nil {
			return fmt.Errorf("删除目标表 %s (实际名 %s) 失败: %w", tableName, table.Name, execErr)
		}
		stillExists, verifyErr := o.targetAdapter.TableExists(ctx, table.Name)
		if verifyErr != nil {
			return fmt.Errorf("删除目标表 %s 后验证失败: %w", table.Name, verifyErr)
		}
		if stillExists {
			return fmt.Errorf("删除目标表 %s (实际名 %s) 后表仍然存在", tableName, table.Name)
		}
		o.log("INFO", tableName, fmt.Sprintf("目标表大小写不匹配，已用实际名 %s 删除", table.Name))
		return nil
	}

	// 元数据列表已确认不存在匹配表：即使首次 DROP 返回错误，也无需继续清理。
	return nil
}
