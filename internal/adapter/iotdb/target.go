package iotdb

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"dbbridge/internal/typeconv"
	types "dbbridge/pkg"
)

const (
	iotdbCategoryTime      = "TIME"
	iotdbCategoryTag       = "TAG"
	iotdbCategoryAttribute = "ATTRIBUTE"
	iotdbCategoryField     = "FIELD"
)

var iotdbColumnTypes = map[string]bool{
	"BOOLEAN": true, "INT32": true, "INT64": true, "FLOAT": true, "DOUBLE": true,
	"TEXT": true, "STRING": true, "BLOB": true, "TIMESTAMP": true, "DATE": true,
	"OBJECT": true,
}

const (
	backupTablePrefix = "_bak_"
	// maxBackupTableNameBytes 是生成名的防御性上限（IoTDB 2.0 文档未声明固定表名长度）。
	// 超限直接报错而不截断原表名，避免破坏从备份名反解析原表名的能力。
	maxBackupTableNameBytes = 64 * 1024
)

// GenerateCreateTableDDL 将源表结构映射为 IoTDB 表模型建表语句。
//
// 映射规则：
//   - 选择一个 TIMESTAMP/DATETIME 列作为 TIME（优先主键列）；
//   - 其余源主键列映射为 STRING TAG；
//   - 其余列映射为 FIELD。
//
// 未连接时无法读取目标服务端时间精度，因此只做结构映射；迁移流程中连接后
// 会同时校验源时间精度是否超过目标服务端精度。
func (a *Adapter) GenerateCreateTableDDL(table types.TableSchema) (string, error) {
	columns, err := a.mapSourceSchema(table)
	if err != nil {
		return "", err
	}
	return buildCreateTableDDL(table.Name, columns)
}

func (a *Adapter) mapSourceSchema(table types.TableSchema) ([]tableColumn, error) {
	if len(table.Columns) == 0 {
		return nil, errors.New("IoTDB 目标表至少需要一列")
	}
	for _, column := range table.Columns {
		if column.Generated {
			return nil, fmt.Errorf("IoTDB 目标不支持生成列 %s，无法无损迁移", column.Name)
		}
	}

	byName := make(map[string]types.ColumnMeta, len(table.Columns))
	for _, column := range table.Columns {
		key := strings.ToLower(strings.TrimSpace(column.Name))
		if column.Name == "" || key == "" {
			return nil, errors.New("源表存在空列名")
		}
		if _, exists := byName[key]; exists {
			return nil, fmt.Errorf("源表存在重复列名 %s", column.Name)
		}
		byName[key] = column
	}

	primaryKeys := primaryKeyColumns(table)
	for _, name := range primaryKeys {
		if _, ok := byName[strings.ToLower(strings.TrimSpace(name))]; !ok {
			return nil, fmt.Errorf("源表主键列 %s 不在列定义中", name)
		}
	}

	timeColumn, ok := selectTimeColumn(table, primaryKeys, byName)
	if !ok {
		return nil, errors.New("IoTDB 目标表必须有 TIMESTAMP/DATETIME 类型的 TIME 列，但源表没有时间列")
	}

	targetPrecision := a.currentTimePrecision()
	if err := checkSourceTimePrecision(timeColumn, targetPrecision); err != nil {
		return nil, err
	}

	timeKey := strings.ToLower(strings.TrimSpace(timeColumn.Name))
	tagKeys := make(map[string]bool)
	var tags []types.ColumnMeta
	for _, name := range primaryKeys {
		key := strings.ToLower(strings.TrimSpace(name))
		if key == timeKey || tagKeys[key] {
			continue
		}
		column, ok := byName[key]
		if !ok {
			return nil, fmt.Errorf("源表主键列 %s 不在列定义中", name)
		}
		tagKeys[key] = true
		tags = append(tags, column)
	}

	columns := make([]tableColumn, 0, len(table.Columns))
	columns = append(columns, tableColumn{Name: timeColumn.Name, DataType: "TIMESTAMP", Category: iotdbCategoryTime})
	for _, tag := range tags {
		// IoTDB 表模型的 TAG 只支持 STRING，其他类型的主键列也按字符串保存以保持主键唯一性。
		columns = append(columns, tableColumn{Name: tag.Name, DataType: "STRING", Category: iotdbCategoryTag})
	}
	for _, field := range table.Columns {
		key := strings.ToLower(strings.TrimSpace(field.Name))
		if key == timeKey || tagKeys[key] {
			continue
		}
		targetType := a.MapType(field)
		if !iotdbColumnTypes[strings.ToUpper(strings.TrimSpace(targetType))] {
			return nil, fmt.Errorf("源列 %s 的类型 %s 无法映射为 IoTDB 字段类型", field.Name, targetType)
		}
		if strings.EqualFold(targetType, "TIMESTAMP") {
			if err := checkSourceTimePrecision(field, targetPrecision); err != nil {
				return nil, err
			}
		}
		columns = append(columns, tableColumn{Name: field.Name, DataType: targetType, Category: iotdbCategoryField})
	}
	return columns, nil
}

// selectTimeColumn 优先在源主键中找时间列；没有时退回源表首个时间列。
func selectTimeColumn(table types.TableSchema, primaryKeys []string, byName map[string]types.ColumnMeta) (types.ColumnMeta, bool) {
	for _, name := range primaryKeys {
		column, ok := byName[strings.ToLower(strings.TrimSpace(name))]
		if ok && isTimestampColumn(column) {
			return column, true
		}
	}
	for _, column := range table.Columns {
		if isTimestampColumn(column) {
			return column, true
		}
	}
	return types.ColumnMeta{}, false
}

func isTimestampColumn(column types.ColumnMeta) bool {
	baseType := strings.TrimSpace(column.BaseType)
	if baseType == "" {
		baseType = column.DataType
	}
	switch typeconv.Normalize(baseType) {
	case typeconv.KindDateTime, typeconv.KindTimestamp:
		return true
	default:
		return false
	}
}

func checkSourceTimePrecision(column types.ColumnMeta, targetPrecision int) error {
	if column.TimePrecision == nil || targetPrecision <= 0 {
		return nil
	}
	if *column.TimePrecision > targetPrecision {
		return fmt.Errorf("IoTDB 服务端时间精度为 %d 位小数秒，源列 %s 需要 %d 位小数秒，无法无损迁移",
			targetPrecision, column.Name, *column.TimePrecision)
	}
	return nil
}

// normalizeTableColumns 校验 DESC 结果或将目标列映射统一为可生成 DDL 的定义。
func normalizeTableColumns(columns []tableColumn) ([]tableColumn, string, error) {
	if len(columns) == 0 {
		return nil, "", errors.New("表没有列")
	}
	normalized := make([]tableColumn, 0, len(columns))
	var timeColumn string
	for _, column := range columns {
		name := strings.TrimSpace(column.Name)
		if name == "" {
			return nil, "", errors.New("表存在空列名")
		}
		category, err := parseColumnCategory(column.Category)
		if err != nil {
			return nil, "", fmt.Errorf("列 %s: %w", name, err)
		}
		dataType := strings.ToUpper(strings.TrimSpace(column.DataType))
		if dataType == "" {
			return nil, "", fmt.Errorf("列 %s 的数据类型为空", name)
		}
		switch category {
		case iotdbCategoryTime:
			if !isTimestampType(dataType) {
				return nil, "", fmt.Errorf("列 %s 是 TIME 列，但数据类型为 %s（应为 TIMESTAMP）", name, dataType)
			}
			if timeColumn != "" {
				return nil, "", fmt.Errorf("表存在多个 TIME 列（%s、%s）", timeColumn, name)
			}
			timeColumn = name
			dataType = "TIMESTAMP"
		case iotdbCategoryTag:
			if !isStringType(dataType) {
				return nil, "", fmt.Errorf("列 %s 是 TAG 列，但数据类型为 %s（应为 STRING）", name, dataType)
			}
			dataType = "STRING"
		default:
			if !iotdbColumnTypes[dataType] {
				return nil, "", fmt.Errorf("列 %s 使用了不支持的 IoTDB 数据类型 %s", name, dataType)
			}
		}
		normalized = append(normalized, tableColumn{Name: name, DataType: dataType, Category: category})
	}
	if timeColumn == "" {
		return nil, "", errors.New("表缺少 TIME 列")
	}
	return normalized, timeColumn, nil
}

func buildCreateTableDDL(tableName string, columns []tableColumn) (string, error) {
	tableName = strings.TrimSpace(tableName)
	if tableName == "" {
		return "", errors.New("IoTDB 表名不能为空")
	}
	columns, _, err := normalizeTableColumns(columns)
	if err != nil {
		return "", err
	}
	var builder strings.Builder
	builder.WriteString("CREATE TABLE ")
	builder.WriteString(quoteIdent(tableName))
	builder.WriteString(" (\n")
	for i, column := range columns {
		if i > 0 {
			builder.WriteString(",\n")
		}
		builder.WriteString("  ")
		builder.WriteString(quoteIdent(column.Name))
		builder.WriteString(" ")
		builder.WriteString(column.DataType)
		builder.WriteString(" ")
		builder.WriteString(column.Category)
	}
	builder.WriteString("\n)")
	return builder.String(), nil
}

func (a *Adapter) GenerateDropTableDDL(tableName string) (string, error) {
	tableName = strings.TrimSpace(tableName)
	if tableName == "" {
		return "", errors.New("IoTDB 表名不能为空")
	}
	return "DROP TABLE IF EXISTS " + quoteIdent(tableName), nil
}

func (a *Adapter) ExecContext(ctx context.Context, sql string) error {
	if strings.TrimSpace(sql) == "" {
		return errors.New("IoTDB: SQL 不能为空")
	}
	err := a.withSession(ctx, func(session clientSession) error {
		return session.Exec(sql)
	})
	if err != nil {
		return fmt.Errorf("IoTDB: 执行 SQL 失败: %w", err)
	}
	return nil
}

func (a *Adapter) BackupTable(ctx context.Context, tableName string) (string, error) {
	columns, err := a.readTableColumns(ctx, tableName)
	if err != nil {
		return "", fmt.Errorf("IoTDB: 备份表 %s 失败: %w", tableName, err)
	}
	normalized, _, err := normalizeTableColumns(columns)
	if err != nil {
		return "", fmt.Errorf("IoTDB: 备份表 %s 失败: %w", tableName, err)
	}
	backupName, err := newBackupTableName(tableName)
	if err != nil {
		return "", fmt.Errorf("IoTDB: 备份表 %s 失败: %w", tableName, err)
	}
	createDDL, err := buildCreateTableDDL(backupName, normalized)
	if err != nil {
		return "", fmt.Errorf("IoTDB: 备份表 %s 失败: %w", tableName, err)
	}
	copySQL := copyTableSQL(tableName, backupName, normalized)
	dropOriginal := "DROP TABLE IF EXISTS " + quoteIdent(tableName)
	var dropErr error

	err = a.withSession(ctx, func(session clientSession) error {
		if err := session.Exec(createDDL); err != nil {
			return fmt.Errorf("创建备份表失败: %w", err)
		}
		if err := session.Exec(copySQL); err != nil {
			_ = session.Exec("DROP TABLE IF EXISTS " + quoteIdent(backupName))
			return fmt.Errorf("复制备份表数据失败: %w", err)
		}
		if err := session.Exec(dropOriginal); err != nil {
			dropErr = err
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("IoTDB: 备份表 %s 失败: %w", tableName, err)
	}
	if dropErr != nil {
		return a.handleBackupDropFailure(ctx, tableName, backupName, dropErr)
	}
	return backupName, nil
}

// lastBackupTimestampNs 是进程内单调递增的纳秒时间，避免同一进程内并发或快速重试时
// 生成相同备份表名；跨进程唯一性依赖纳秒时间戳本身。
var lastBackupTimestampNs atomic.Int64

// newBackupTableName 生成带纳秒时间戳后缀的备份表名，格式为
// _bak_<原表名>_YYYYMMDD_HHMMSS_NNNNNNNNN，与备份管理服务的时间戳后缀校验兼容。
func newBackupTableName(tableName string) (string, error) {
	return buildBackupTableName(tableName, nextBackupTimestamp())
}

func nextBackupTimestamp() time.Time {
	for {
		now := time.Now().UnixNano()
		last := lastBackupTimestampNs.Load()
		if now <= last {
			now = last + 1
		}
		if lastBackupTimestampNs.CompareAndSwap(last, now) {
			return time.Unix(0, now).UTC()
		}
	}
}

func buildBackupTableName(tableName string, now time.Time) (string, error) {
	now = now.UTC()
	name := fmt.Sprintf("%s%s_%s_%09d", backupTablePrefix, tableName,
		now.Format("20060102_150405"), now.Nanosecond())
	if err := validateBackupTableName(name); err != nil {
		return "", err
	}
	return name, nil
}

// validateBackupTableName 校验生成名可以安全作为带双引号的 IoTDB 标识符使用。
// IoTDB 的标识符在双引号内允许特殊字符（双引号本身由 quoteIdent 转义）；
// 这里拒绝空名、非法 UTF-8、控制字符和过长的名称，不静默截断原表名。
func validateBackupTableName(name string) error {
	if name == "" {
		return errors.New("IoTDB 备份表名不能为空")
	}
	if !utf8.ValidString(name) {
		return errors.New("IoTDB 备份表名不是有效的 UTF-8")
	}
	if strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return errors.New("IoTDB 备份表名不能包含控制字符")
	}
	if len(name) > maxBackupTableNameBytes {
		return fmt.Errorf("IoTDB 备份表名过长: %d 字节，最大 %d 字节", len(name), maxBackupTableNameBytes)
	}
	return nil
}

// handleBackupDropFailure 处理备份表已复制成功、但删除原表失败的情况。
// 仅当独立查询确认原表仍存在时才清理刚创建的备份表；原表已不存在、无法确认
// 原表状态或清理失败时保留备份并返回备份表名，供调用方登记恢复点。
func (a *Adapter) handleBackupDropFailure(ctx context.Context, tableName, backupName string, dropErr error) (string, error) {
	if ctx.Err() != nil {
		return backupName, fmt.Errorf("IoTDB: 备份表 %s 失败: 删除原表失败，备份表 %s 已保留: %w", tableName, backupName, dropErr)
	}
	originalExists, checkErr := a.TableExists(ctx, tableName)
	if checkErr != nil {
		return backupName, fmt.Errorf("IoTDB: 备份表 %s 失败: 删除原表失败，且无法确认原表状态，备份表 %s 已保留: %v: %w", tableName, backupName, checkErr, dropErr)
	}
	if !originalExists {
		return backupName, fmt.Errorf("IoTDB: 备份表 %s 失败: 原表已不存在，备份表 %s 已保留: %w", tableName, backupName, dropErr)
	}
	if cleanupErr := a.DropBackup(ctx, backupName); cleanupErr != nil {
		return backupName, fmt.Errorf("IoTDB: 备份表 %s 失败: 删除原表失败，清理备份表 %s 失败，备份表已保留: %w；清理错误: %v", tableName, backupName, dropErr, cleanupErr)
	}
	return "", fmt.Errorf("IoTDB: 备份表 %s 失败: 删除原表失败，原表仍在，已清理备份表 %s: %w", tableName, backupName, dropErr)
}

func (a *Adapter) RestoreFromBackup(ctx context.Context, backupName, originalName string) error {
	columns, err := a.readTableColumns(ctx, backupName)
	if err != nil {
		return fmt.Errorf("IoTDB: 恢复表 %s 失败: %w", originalName, err)
	}
	normalized, _, err := normalizeTableColumns(columns)
	if err != nil {
		return fmt.Errorf("IoTDB: 恢复表 %s 失败: %w", originalName, err)
	}
	createDDL, err := buildCreateTableDDL(originalName, normalized)
	if err != nil {
		return fmt.Errorf("IoTDB: 恢复表 %s 失败: %w", originalName, err)
	}
	dropOriginal := "DROP TABLE IF EXISTS " + quoteIdent(originalName)
	copySQL := copyTableSQL(backupName, originalName, normalized)

	err = a.withSession(ctx, func(session clientSession) error {
		if err := session.Exec(dropOriginal); err != nil {
			return fmt.Errorf("删除当前目标表失败: %w", err)
		}
		if err := session.Exec(createDDL); err != nil {
			return fmt.Errorf("重建目标表失败: %w", err)
		}
		if err := session.Exec(copySQL); err != nil {
			return fmt.Errorf("恢复备份数据失败: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("IoTDB: 恢复表 %s 失败: %w", originalName, err)
	}
	return nil
}

func (a *Adapter) DropBackup(ctx context.Context, backupName string) error {
	err := a.withSession(ctx, func(session clientSession) error {
		return session.Exec("DROP TABLE IF EXISTS " + quoteIdent(backupName))
	})
	if err != nil {
		return fmt.Errorf("IoTDB: 删除备份表 %s 失败: %w", backupName, err)
	}
	return nil
}

func copyTableSQL(source, target string, columns []tableColumn) string {
	names := make([]string, len(columns))
	for i, column := range columns {
		names[i] = column.Name
	}
	quoted := quoteIdentList(names)
	return "INSERT INTO " + quoteIdent(target) + " (" + quoted + ") SELECT " + quoted + " FROM " + quoteIdent(source)
}

func (a *Adapter) GenerateTriggerDDL(types.TriggerMeta, types.DatabaseType) (string, error) {
	return "", fmt.Errorf("IoTDB 不支持触发器迁移")
}

func (a *Adapter) GenerateRoutineDDL(types.RoutineMeta, types.DatabaseType) (string, error) {
	return "", fmt.Errorf("IoTDB 不支持存储过程/函数迁移")
}
