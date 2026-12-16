// Package iotdb 注册 Apache IoTDB 适配器（2.0.x 表模型，只读源库）。
//
// 适配器使用 Apache IoTDB 官方 Go Native API（github.com/apache/iotdb-client-go/v2），
// 通过表模型的 SHOW TABLES / DESC / SELECT 读取元数据与数据。IoTDB 当前只作为迁移源库：
// 写入、建表 DDL、备份恢复均明确拒绝，连接目标库的入口也会被上层提前拦截。
//
// 数据语义：
//   - TIME 列映射为 TIMESTAMP，作为主键第一列；
//   - TAG 列与 TIME 组成复合主键，TAG 在目标库中按字符串键处理；
//   - ATTRIBUTE/FIELD 映射为普通可空列；
//   - IoTDB 允许 TAG 为 NULL，但本适配器拒绝读取含空 TAG 的行，避免向关系型主键写入 NULL。
package iotdb

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"dbbridge/internal/typeconv"
	types "dbbridge/pkg"
)

const (
	iotdbBrand       = "IoTDB"
	primaryIndexName = "PRIMARY"
)

// Adapter Apache IoTDB 表模型适配器（只读源库）。
type Adapter struct {
	mu            sync.Mutex
	provider      sessionProvider
	timePrecision int // IoTDB 服务端 timestamp_precision 对应的小数秒位数（3/6/9）
}

func init() {
	types.RegisterAdapter(types.IoTDB, func() types.DatabaseAdapter {
		return &Adapter{}
	})
}

var (
	_ types.DatabaseAdapter       = (*Adapter)(nil)
	_ types.CompositeKeysetReader = (*Adapter)(nil)
	_ types.SourceOnlyAdapter     = (*Adapter)(nil)
	_ types.SourceTableValidator  = (*Adapter)(nil)
)

// SourceOnly 声明该适配器只能作为迁移源库使用。
func (a *Adapter) SourceOnly() bool { return true }

// Connect 连接 IoTDB 2.0.x 实例并选择配置中的 database，验证表访问并读取服务端时间精度。
func (a *Adapter) Connect(ctx context.Context, config types.ConnectionConfig) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("IoTDB: 连接已取消: %w", err)
	}
	host := strings.TrimSpace(config.Host)
	if host == "" {
		return errors.New("IoTDB: 主机地址不能为空")
	}
	database := strings.TrimSpace(config.Database)
	if database == "" {
		return errors.New("IoTDB: 数据库名不能为空（请填写 IoTDB database）")
	}
	port := config.Port
	if port == 0 {
		port = defaultPort
	}
	if port < 1 || port > 65535 {
		return fmt.Errorf("IoTDB: 端口无效: %d", port)
	}

	connectionTimeout := connectTimeout
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return ctx.Err()
		}
		if remaining < connectionTimeout {
			connectionTimeout = remaining
		}
	}
	timeoutMs := int(connectionTimeout / time.Millisecond)
	if timeoutMs < 1 {
		timeoutMs = 1
	}

	if err := a.Close(); err != nil {
		return err
	}
	provider := newPoolSessionProvider(host, port, config.Username, config.Password, database, timeoutMs)
	a.mu.Lock()
	a.provider = provider
	a.mu.Unlock()

	failConnect := func(err error) error {
		a.mu.Lock()
		if a.provider == provider {
			a.provider = nil
		}
		a.mu.Unlock()
		provider.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("IoTDB: 连接已取消: %w", ctxErr)
		}
		return fmt.Errorf("IoTDB: 连接失败: %w", err)
	}

	// 用 SHOW TABLES 验证所选 database 存在且当前账号可访问。
	// 官方客户端允许在不存在的 database 上建立会话并执行 SHOW VERSION，只在访问表时失败。
	if _, err := a.queryTables(ctx); err != nil {
		return failConnect(err)
	}
	precision, err := a.queryTimePrecision(ctx)
	if err != nil {
		return failConnect(err)
	}
	a.mu.Lock()
	a.timePrecision = precision
	a.mu.Unlock()
	return nil
}

// Close 关闭连接池。已在执行中的查询持有会话引用，会在归还后关闭底层连接池。
func (a *Adapter) Close() error {
	a.mu.Lock()
	provider := a.provider
	a.provider = nil
	a.mu.Unlock()
	if provider != nil {
		provider.Close()
	}
	return nil
}

func (a *Adapter) currentProvider() sessionProvider {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.provider
}

func (a *Adapter) currentTimePrecision() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.timePrecision
}

// withRows 获取会话、执行查询并在回调返回后归还会话/释放结果集。
// 官方客户端不支持 context 取消，这里把 context 截止时间转成查询超时，并在行间检查取消。
func (a *Adapter) withRows(ctx context.Context, sql string, fn func(rowSet) error) error {
	provider := a.currentProvider()
	if provider == nil {
		return errNotConnected
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sess, err := provider.GetSession()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("获取会话失败: %w", err)
	}
	defer func() { _ = sess.Close() }()

	if err := ctx.Err(); err != nil {
		return err
	}
	rows, err := sess.Query(sql, queryTimeoutMs(ctx))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	defer func() { _ = rows.Close() }()

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := fn(rows); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	return nil
}

// GetVersion 返回 "IoTDB <Version>"。
func (a *Adapter) GetVersion(ctx context.Context) (string, error) {
	version, err := a.showVersionRaw(ctx)
	if err != nil {
		return "", fmt.Errorf("IoTDB: 获取版本失败: %w", err)
	}
	if version == "" {
		return iotdbBrand, nil
	}
	if strings.HasPrefix(strings.ToUpper(version), "IOTDB") {
		return version, nil
	}
	return iotdbBrand + " " + version, nil
}

func (a *Adapter) showVersionRaw(ctx context.Context) (string, error) {
	var version string
	err := a.withRows(ctx, "SHOW VERSION", func(rows rowSet) error {
		data, err := readAllRows(ctx, rows)
		if err != nil {
			return err
		}
		if len(data.rows) == 0 {
			return errors.New("SHOW VERSION 未返回结果")
		}
		idx := data.findColumn("Version")
		if idx < 0 {
			idx = 0
		}
		if idx >= len(data.rows[0]) {
			return errors.New("SHOW VERSION 返回结构异常")
		}
		value, err := cellString(data.rows[0][idx])
		if err != nil {
			return fmt.Errorf("解析版本号失败: %w", err)
		}
		version = strings.TrimSpace(value)
		return nil
	})
	if err != nil {
		return "", err
	}
	return version, nil
}

// queryTimePrecision 通过 SHOW CURRENT_TIMESTAMP 的客户端字符串表示识别服务端时间精度。
// 客户端的 GetString 按 timestamp_precision 固定输出 3/6/9 位小数秒，且该命令对只读账号可用；
// SHOW VARIABLES 需要 SYSTEM 权限，不适合作为所有连接的前提。
func (a *Adapter) queryTimePrecision(ctx context.Context) (int, error) {
	var precision int
	err := a.withRows(ctx, "SHOW CURRENT_TIMESTAMP", func(rows rowSet) error {
		columns := rows.Columns()
		if len(columns) == 0 {
			return errors.New("SHOW CURRENT_TIMESTAMP 未返回列")
		}
		column := columns[0]
		for _, name := range columns {
			if strings.EqualFold(name, "CurrentTimestamp") {
				column = name
				break
			}
		}
		ok, err := rows.Next()
		if err != nil {
			return fmt.Errorf("读取 CurrentTimestamp 失败: %w", err)
		}
		if !ok {
			return errors.New("SHOW CURRENT_TIMESTAMP 未返回结果")
		}
		text, err := rows.StringValue(column)
		if err != nil {
			return fmt.Errorf("读取 CurrentTimestamp 字符串失败: %w", err)
		}
		p, err := parseTimePrecision(text)
		if err != nil {
			return err
		}
		precision = p
		return nil
	})
	if err != nil {
		return 0, err
	}
	return precision, nil
}

// parseTimePrecision 从 ISO 时间字符串的小数秒部分解析精度（3/6/9 对应 ms/us/ns）。
func parseTimePrecision(text string) (int, error) {
	text = strings.TrimSpace(text)
	dot := strings.IndexByte(text, '.')
	if dot < 0 {
		return 0, fmt.Errorf("无法解析 IoTDB 时间精度：%q 缺少小数秒", text)
	}
	end := dot + 1
	for end < len(text) && text[end] >= '0' && text[end] <= '9' {
		end++
	}
	digits := end - dot - 1
	switch digits {
	case 3, 6, 9:
		return digits, nil
	default:
		return 0, fmt.Errorf("不支持的 IoTDB 时间精度：%q 的小数秒位数为 %d（应为 3、6 或 9）", text, digits)
	}
}

// GetTables 列出当前 database 下的表。
func (a *Adapter) GetTables(ctx context.Context) ([]types.TableMeta, error) {
	tables, err := a.queryTables(ctx)
	if err != nil {
		return nil, fmt.Errorf("IoTDB: 获取表列表失败: %w", err)
	}
	return tables, nil
}

func (a *Adapter) queryTables(ctx context.Context) ([]types.TableMeta, error) {
	var tables []types.TableMeta
	err := a.withRows(ctx, "SHOW TABLES", func(rows rowSet) error {
		data, err := readAllRows(ctx, rows)
		if err != nil {
			return err
		}
		nameIdx := data.findColumn("TableName")
		if nameIdx < 0 {
			return errors.New("SHOW TABLES 返回结果缺少 TableName 列")
		}
		commentIdx := data.findColumn("Comment")
		for _, row := range data.rows {
			if nameIdx >= len(row) || row[nameIdx] == nil {
				continue
			}
			name, err := cellString(row[nameIdx])
			if err != nil {
				return fmt.Errorf("解析表名失败: %w", err)
			}
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			meta := types.TableMeta{Name: name}
			if commentIdx >= 0 && commentIdx < len(row) && row[commentIdx] != nil {
				if comment, err := cellString(row[commentIdx]); err == nil {
					meta.Comment = comment
				}
			}
			tables = append(tables, meta)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(tables, func(i, j int) bool { return tables[i].Name < tables[j].Name })
	return tables, nil
}

// GetTableSchema 读取表结构。TIME+TAG 构成复合主键，ATTRIBUTE/FIELD 为普通列。
func (a *Adapter) GetTableSchema(ctx context.Context, tableName string) (types.TableSchema, error) {
	schema := types.TableSchema{Name: tableName}
	if strings.TrimSpace(tableName) == "" {
		return schema, errors.New("IoTDB: 表名不能为空")
	}
	timePrecision := a.currentTimePrecision()

	err := a.withRows(ctx, "DESC "+quoteIdent(tableName), func(rows rowSet) error {
		data, err := readAllRows(ctx, rows)
		if err != nil {
			return err
		}
		nameIdx := data.findColumn("ColumnName")
		typeIdx := data.findColumn("DataType")
		categoryIdx := data.findColumn("Category")
		if nameIdx < 0 || typeIdx < 0 || categoryIdx < 0 {
			return errors.New("DESC 返回结果缺少 ColumnName/DataType/Category 列")
		}

		var timeColumn string
		var tagColumns []string
		for _, row := range data.rows {
			if nameIdx >= len(row) || row[nameIdx] == nil {
				continue
			}
			name, err := cellString(row[nameIdx])
			if err != nil {
				return fmt.Errorf("解析列名失败: %w", err)
			}
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			dataType, err := cellString(row[typeIdx])
			if err != nil {
				return fmt.Errorf("列 %s 的数据类型为空: %w", name, err)
			}
			category, err := cellString(row[categoryIdx])
			if err != nil {
				return fmt.Errorf("列 %s 的类别为空: %w", name, err)
			}
			dataType = strings.ToUpper(strings.TrimSpace(dataType))
			category = strings.ToUpper(strings.TrimSpace(category))
			columnCategory, err := parseColumnCategory(category)
			if err != nil {
				return fmt.Errorf("列 %s: %w", name, err)
			}
			if columnCategory == "TIME" && !isTimestampType(dataType) {
				return fmt.Errorf("列 %s 是 TIME 列，但数据类型为 %s（应为 TIMESTAMP）", name, dataType)
			}
			if columnCategory == "TAG" && !isStringType(dataType) {
				return fmt.Errorf("列 %s 是 TAG 列，但数据类型为 %s（应为 STRING）", name, dataType)
			}
			baseType, err := neutralBaseType(columnCategory, dataType)
			if err != nil {
				return fmt.Errorf("列 %s: %w", name, err)
			}

			col := types.ColumnMeta{
				Name:     name,
				DataType: dataType,
				BaseType: baseType,
				// IoTDB 物理上允许 TAG 为 NULL，但适配器读取时拒绝空 TAG，因此对外声明为不可空，
				// 使目标库主键和 keyset 语义与可迁移数据保持一致。
				Nullable:     columnCategory != "TIME" && columnCategory != "TAG",
				IsPrimaryKey: columnCategory == "TIME" || columnCategory == "TAG",
			}
			if baseType == "TIMESTAMP" && timePrecision > 0 {
				p := timePrecision
				col.TimePrecision = &p
			}
			switch columnCategory {
			case "TIME":
				if timeColumn != "" {
					return fmt.Errorf("表 %s 存在多个 TIME 列（%s、%s）", tableName, timeColumn, name)
				}
				timeColumn = name
			case "TAG":
				tagColumns = append(tagColumns, name)
			}
			schema.Columns = append(schema.Columns, col)
		}
		if len(schema.Columns) == 0 {
			return fmt.Errorf("表 %s 没有列", tableName)
		}
		if timeColumn == "" {
			return fmt.Errorf("表 %s 缺少 TIME 列", tableName)
		}
		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name:      primaryIndexName,
			Columns:   append([]string{timeColumn}, tagColumns...),
			IsUnique:  true,
			IsPrimary: true,
		})
		return nil
	})
	if err != nil {
		return schema, fmt.Errorf("IoTDB: 获取表结构失败: %w", err)
	}
	return schema, nil
}

func parseColumnCategory(category string) (string, error) {
	switch strings.ToUpper(strings.TrimSpace(category)) {
	case "TIME":
		return "TIME", nil
	case "TAG", "ID":
		return "TAG", nil
	case "ATTRIBUTE":
		return "ATTRIBUTE", nil
	case "FIELD", "MEASUREMENT":
		return "FIELD", nil
	default:
		return "", fmt.Errorf("不支持的列类别 %q", category)
	}
}

func isTimestampType(dataType string) bool {
	switch strings.ToUpper(strings.TrimSpace(dataType)) {
	case "TIMESTAMP", "DATETIME":
		return true
	}
	return false
}

func isStringType(dataType string) bool {
	switch strings.ToUpper(strings.TrimSpace(dataType)) {
	case "STRING", "VARCHAR", "TEXT":
		return true
	}
	return false
}

// neutralBaseType 把 IoTDB 表模型类型转成 DBBridge 中立基础类型。
// TAG 是复合主键成员，按可索引的 VARCHAR 表达；其他 STRING 列按 TEXT 表达以保留长度自由度。
func neutralBaseType(category, dataType string) (string, error) {
	switch strings.ToUpper(strings.TrimSpace(dataType)) {
	case "BOOLEAN", "BOOL":
		return "BOOLEAN", nil
	case "INT32", "INT", "INTEGER":
		return "INT", nil
	case "INT64", "BIGINT":
		return "BIGINT", nil
	case "FLOAT":
		return "FLOAT", nil
	case "DOUBLE":
		return "DOUBLE", nil
	case "STRING", "VARCHAR", "TEXT", "CLOB":
		if category == "TAG" {
			return "VARCHAR", nil
		}
		return "TEXT", nil
	case "BLOB", "BINARY":
		return "BLOB", nil
	case "TIMESTAMP", "DATETIME":
		return "TIMESTAMP", nil
	case "DATE":
		return "DATE", nil
	case "OBJECT":
		return "TEXT", nil
	default:
		return "", fmt.Errorf("不支持的 IoTDB 数据类型 %q", dataType)
	}
}

// GetRowCount 精确统计行数。
func (a *Adapter) GetRowCount(ctx context.Context, tableName string) (int64, error) {
	var count int64
	err := a.withRows(ctx, "SELECT COUNT(*) FROM "+quoteIdent(tableName), func(rows rowSet) error {
		data, err := readAllRows(ctx, rows)
		if err != nil {
			return err
		}
		if len(data.columns) == 0 || len(data.rows) == 0 || len(data.rows[0]) == 0 {
			return errors.New("COUNT(*) 未返回结果")
		}
		n, err := cellInt64(data.rows[0][0])
		if err != nil {
			return err
		}
		count = n
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("IoTDB: 获取行数失败: %w", err)
	}
	return count, nil
}

// TableExists 按 GetTables 结果做大小写不敏感匹配。
func (a *Adapter) TableExists(ctx context.Context, tableName string) (bool, error) {
	tables, err := a.GetTables(ctx)
	if err != nil {
		return false, err
	}
	for _, table := range tables {
		if strings.EqualFold(table.Name, tableName) {
			return true, nil
		}
	}
	return false, nil
}

// MapType 将中立类型映射为 IoTDB 表模型类型（接口要求保留，当前不用于目标 DDL）。
func (a *Adapter) MapType(col types.ColumnMeta) string {
	return typeconv.ToIoTDB(typeconv.Normalize(col.BaseType), col)
}

// GetTriggers IoTDB 不支持触发器。
func (a *Adapter) GetTriggers(context.Context) ([]types.TriggerMeta, error) {
	return nil, nil
}

// GetRoutines IoTDB 不支持存储过程/函数。
func (a *Adapter) GetRoutines(context.Context) ([]types.RoutineMeta, error) {
	return nil, nil
}

// 以下目标库能力当前均不支持。修改目标库数据的能力必须在后续实现，
// 不能在只读源适配器中静默降级。

func (a *Adapter) GenerateCreateTableDDL(types.TableSchema) (string, error) {
	return "", errTargetUnsupported
}

func (a *Adapter) GenerateDropTableDDL(string) (string, error) {
	return "", errTargetUnsupported
}

func (a *Adapter) BackupTable(context.Context, string) (string, error) {
	return "", errTargetUnsupported
}

func (a *Adapter) RestoreFromBackup(context.Context, string, string) error {
	return errTargetUnsupported
}

func (a *Adapter) DropBackup(context.Context, string) error {
	return errTargetUnsupported
}

func (a *Adapter) WriteData(context.Context, string, []string, []types.Row) error {
	return errTargetUnsupported
}

func (a *Adapter) ExecContext(context.Context, string) error {
	return errTargetUnsupported
}

func (a *Adapter) GenerateTriggerDDL(types.TriggerMeta, types.DatabaseType) (string, error) {
	return "", errTargetUnsupported
}

func (a *Adapter) GenerateRoutineDDL(types.RoutineMeta, types.DatabaseType) (string, error) {
	return "", errTargetUnsupported
}

// ====================================================================
// 元数据读取辅助
// ====================================================================

type tableData struct {
	columns []string
	rows    [][]any
}

func (t tableData) findColumn(name string) int {
	for i, col := range t.columns {
		if strings.EqualFold(col, name) {
			return i
		}
	}
	return -1
}

func readAllRows(ctx context.Context, rows rowSet) (tableData, error) {
	columns := append([]string(nil), rows.Columns()...)
	var data tableData
	data.columns = columns
	for {
		ok, err := rows.Next()
		if err != nil {
			return data, fmt.Errorf("读取结果集失败: %w", err)
		}
		if !ok {
			break
		}
		if err := ctx.Err(); err != nil {
			return data, err
		}
		row := make([]any, len(columns))
		for i, column := range columns {
			value, err := rows.Value(column)
			if err != nil {
				return data, fmt.Errorf("读取列 %s 失败: %w", column, err)
			}
			row[i] = value
		}
		data.rows = append(data.rows, row)
	}
	return data, nil
}

func cellString(value any) (string, error) {
	if value == nil {
		return "", errors.New("值为 NULL")
	}
	switch v := value.(type) {
	case string:
		return v, nil
	case []byte:
		return string(v), nil
	default:
		return fmt.Sprint(v), nil
	}
}

func cellInt64(value any) (int64, error) {
	switch v := value.(type) {
	case int64:
		return v, nil
	case int32:
		return int64(v), nil
	case int:
		return int64(v), nil
	case int16:
		return int64(v), nil
	case int8:
		return int64(v), nil
	case uint64:
		if v > uint64(^uint64(0)>>1) {
			return 0, fmt.Errorf("行数溢出: %d", v)
		}
		return int64(v), nil
	case uint32:
		return int64(v), nil
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("解析行数 %q 失败: %w", v, err)
		}
		return n, nil
	default:
		return 0, fmt.Errorf("COUNT(*) 结果类型 %T 无法解析", value)
	}
}

// primaryKeyColumns 返回表的复合主键列（TIME 在前，随后按 DESC 顺序的 TAG）。
func primaryKeyColumns(schema types.TableSchema) []string {
	for _, idx := range schema.Indexes {
		if idx.IsPrimary {
			return append([]string(nil), idx.Columns...)
		}
	}
	var columns []string
	for _, col := range schema.Columns {
		if col.IsPrimaryKey {
			columns = append(columns, col.Name)
		}
	}
	return columns
}

func schemaColumn(schema types.TableSchema, name string) (types.ColumnMeta, bool) {
	for _, col := range schema.Columns {
		if strings.EqualFold(col.Name, name) {
			return col, true
		}
	}
	return types.ColumnMeta{}, false
}
