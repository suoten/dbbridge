// Package tdengine 注册 TDengine 适配器（国产开源物联网时序数据库）。
//
// TDengine 是面向物联网大数据平台设计的时序数据库，使用 SQL-like 语法。
// 本适配器将 TDengine 的超级表(STable)/子表映射为"表"，标签和列映射为"列"。
// 使用 database/sql 标准接口，驱动名 "taosJson" 在运行时加载（REST API，不依赖 CGO）。
package tdengine

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"

	"dbbridge/internal/typeconv"
	types "dbbridge/pkg"

	_ "github.com/taosdata/driver-go/v3/taosRestful"
)

// Adapter TDengine 适配器
type Adapter struct {
	db    *sql.DB
	brand string
}

func init() {
	types.RegisterAdapter(types.TDengine, func() types.DatabaseAdapter {
		return &Adapter{brand: "TDengine"}
	})
}

func (a *Adapter) Connect(ctx context.Context, config types.ConnectionConfig) error {
	port := config.Port
	if port == 0 {
		port = 6041
	}
	// TDengine 使用 REST API 接口（不依赖 CGO）
	// DSN 格式: user:pass@http(host:port)/db
	dsn := fmt.Sprintf("%s:%s@http(%s:%d)/%s",
		config.Username, config.Password, config.Host, port, config.Database)
	db, err := sql.Open("taosRestful", dsn)
	if err != nil {
		return fmt.Errorf("TDengine: open database failed: %w", err)
	}
	db.SetMaxOpenConns(10)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return fmt.Errorf("TDengine: connect failed: %w", err)
	}
	a.db = db
	return nil
}

func (a *Adapter) Close() error {
	if a.db != nil {
		return a.db.Close()
	}
	return nil
}

func (a *Adapter) GetVersion(ctx context.Context) (string, error) {
	var version string
	err := a.db.QueryRowContext(ctx, "SELECT server_version()").Scan(&version)
	if err != nil {
		return "", fmt.Errorf("TDengine: get version failed: %w", err)
	}
	return "TDengine " + version, nil
}

func (a *Adapter) GetTables(ctx context.Context) ([]types.TableMeta, error) {
	rows, err := a.db.QueryContext(ctx, `
		SELECT TABLE_NAME, TABLE_TYPE
		FROM INFORMATION_SCHEMA.INS_TABLES
		WHERE DB_NAME = DATABASE()
		ORDER BY TABLE_NAME
	`)
	if err != nil {
		// fallback to SHOW TABLES
		rows, err = a.db.QueryContext(ctx, "SHOW TABLES")
		if err != nil {
			return nil, fmt.Errorf("TDengine: query tables failed: %w", err)
		}
	}
	defer rows.Close()

	var tables []types.TableMeta
	for rows.Next() {
		var name string
		var tableType sql.NullString
		if err := rows.Scan(&name, &tableType); err != nil {
			tables = append(tables, types.TableMeta{Name: name})
		} else {
			tables = append(tables, types.TableMeta{Name: name, Comment: tableType.String})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("TDengine: iterate tables failed: %w", err)
	}
	return tables, nil
}

func (a *Adapter) GetTableSchema(ctx context.Context, tableName string) (types.TableSchema, error) {
	schema := types.TableSchema{Name: tableName}

	// TDengine DESCRIBE 返回: field | type | length | note
	// 不同版本可能返回不同列数，使用动态列扫描提高兼容性
	rows, err := a.db.QueryContext(ctx, fmt.Sprintf("DESCRIBE `%s`", escapeIdent(tableName)))
	if err != nil {
		return schema, fmt.Errorf("TDengine: describe table failed: %w", err)
	}
	defer rows.Close()

	colNames, err := rows.Columns()
	if err != nil {
		return schema, fmt.Errorf("TDengine: get column names failed: %w", err)
	}

	var columns []types.ColumnMeta
	var pkCols []string
	for rows.Next() {
		values := make([]any, len(colNames))
		ptrs := make([]any, len(colNames))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return schema, fmt.Errorf("TDengine: scan column failed: %w", err)
		}

		colName, _ := values[0].(string)
		dataType, _ := values[1].(string)
		if colName == "" || dataType == "" {
			continue
		}

		col := types.ColumnMeta{
			Name:     colName,
			DataType: dataType,
			BaseType: strings.ToUpper(dataType),
			Nullable: true,
		}

		// 第三列可能是 length，第四列可能是 note
		if len(values) > 3 {
			if note, ok := values[3].(string); ok && note == "TAG" {
				col.Comment = "TAG"
			}
		}

		if strings.Contains(strings.ToLower(dataType), "timestamp") {
			col.IsPrimaryKey = true
			col.Nullable = false
			pkCols = append(pkCols, colName)
		}
		columns = append(columns, col)
	}
	if err := rows.Err(); err != nil {
		return schema, fmt.Errorf("TDengine: iterate columns failed: %w", err)
	}
	schema.Columns = columns
	if len(pkCols) > 0 {
		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name: "PRIMARY", Columns: pkCols, IsUnique: true, IsPrimary: true,
		})
	}
	return schema, nil
}

func (a *Adapter) GetRowCount(ctx context.Context, tableName string) (int64, error) {
	var count int64
	err := a.db.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM `%s`", escapeIdent(tableName))).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("TDengine: get row count failed: %w", err)
	}
	return count, nil
}

func (a *Adapter) TableExists(ctx context.Context, tableName string) (bool, error) {
	var count int
	err := a.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM INFORMATION_SCHEMA.INS_TABLES
		WHERE DB_NAME = DATABASE() AND TABLE_NAME = ?
	`, tableName).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("TDengine: check table exists failed: %w", err)
	}
	return count > 0, nil
}

// formatTDengineBackupTimestamp uses an explicit nanosecond field because
// Go's time layout syntax only parses fractional seconds after a dot or comma.
func formatTDengineBackupTimestamp(now time.Time) string {
	utc := now.UTC()
	return fmt.Sprintf("%s_%09d", utc.Format("20060102_150405"), utc.Nanosecond())
}

var tdengineBackupNamePattern = regexp.MustCompile(`^_bak_(.+)_(\\d{8}_\\d{6}(?:_\\d{9})?)// Package tdengine 注册 TDengine 适配器（国产开源物联网时序数据库）。
//
// TDengine 是面向物联网大数据平台设计的时序数据库，使用 SQL-like 语法。
// 本适配器将 TDengine 的超级表(STable)/子表映射为"表"，标签和列映射为"列"。
// 使用 database/sql 标准接口，驱动名 "taosJson" 在运行时加载（REST API，不依赖 CGO）。
package tdengine

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"

	"dbbridge/internal/typeconv"
	types "dbbridge/pkg"

	_ "github.com/taosdata/driver-go/v3/taosRestful"
)

// Adapter TDengine 适配器
type Adapter struct {
	db    *sql.DB
	brand string
}

func init() {
	types.RegisterAdapter(types.TDengine, func() types.DatabaseAdapter {
		return &Adapter{brand: "TDengine"}
	})
}

func (a *Adapter) Connect(ctx context.Context, config types.ConnectionConfig) error {
	port := config.Port
	if port == 0 {
		port = 6041
	}
	// TDengine 使用 REST API 接口（不依赖 CGO）
	// DSN 格式: user:pass@http(host:port)/db
	dsn := fmt.Sprintf("%s:%s@http(%s:%d)/%s",
		config.Username, config.Password, config.Host, port, config.Database)
	db, err := sql.Open("taosRestful", dsn)
	if err != nil {
		return fmt.Errorf("TDengine: open database failed: %w", err)
	}
	db.SetMaxOpenConns(10)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return fmt.Errorf("TDengine: connect failed: %w", err)
	}
	a.db = db
	return nil
}

func (a *Adapter) Close() error {
	if a.db != nil {
		return a.db.Close()
	}
	return nil
}

func (a *Adapter) GetVersion(ctx context.Context) (string, error) {
	var version string
	err := a.db.QueryRowContext(ctx, "SELECT server_version()").Scan(&version)
	if err != nil {
		return "", fmt.Errorf("TDengine: get version failed: %w", err)
	}
	return "TDengine " + version, nil
}

func (a *Adapter) GetTables(ctx context.Context) ([]types.TableMeta, error) {
	rows, err := a.db.QueryContext(ctx, `
		SELECT TABLE_NAME, TABLE_TYPE
		FROM INFORMATION_SCHEMA.INS_TABLES
		WHERE DB_NAME = DATABASE()
		ORDER BY TABLE_NAME
	`)
	if err != nil {
		// fallback to SHOW TABLES
		rows, err = a.db.QueryContext(ctx, "SHOW TABLES")
		if err != nil {
			return nil, fmt.Errorf("TDengine: query tables failed: %w", err)
		}
	}
	defer rows.Close()

	var tables []types.TableMeta
	for rows.Next() {
		var name string
		var tableType sql.NullString
		if err := rows.Scan(&name, &tableType); err != nil {
			tables = append(tables, types.TableMeta{Name: name})
		} else {
			tables = append(tables, types.TableMeta{Name: name, Comment: tableType.String})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("TDengine: iterate tables failed: %w", err)
	}
	return tables, nil
}

func (a *Adapter) GetTableSchema(ctx context.Context, tableName string) (types.TableSchema, error) {
	schema := types.TableSchema{Name: tableName}

	// TDengine DESCRIBE 返回: field | type | length | note
	// 不同版本可能返回不同列数，使用动态列扫描提高兼容性
	rows, err := a.db.QueryContext(ctx, fmt.Sprintf("DESCRIBE `%s`", escapeIdent(tableName)))
	if err != nil {
		return schema, fmt.Errorf("TDengine: describe table failed: %w", err)
	}
	defer rows.Close()

	colNames, err := rows.Columns()
	if err != nil {
		return schema, fmt.Errorf("TDengine: get column names failed: %w", err)
	}

	var columns []types.ColumnMeta
	var pkCols []string
	for rows.Next() {
		values := make([]any, len(colNames))
		ptrs := make([]any, len(colNames))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return schema, fmt.Errorf("TDengine: scan column failed: %w", err)
		}

		colName, _ := values[0].(string)
		dataType, _ := values[1].(string)
		if colName == "" || dataType == "" {
			continue
		}

		col := types.ColumnMeta{
			Name:     colName,
			DataType: dataType,
			BaseType: strings.ToUpper(dataType),
			Nullable: true,
		}

		// 第三列可能是 length，第四列可能是 note
		if len(values) > 3 {
			if note, ok := values[3].(string); ok && note == "TAG" {
				col.Comment = "TAG"
			}
		}

		if strings.Contains(strings.ToLower(dataType), "timestamp") {
			col.IsPrimaryKey = true
			col.Nullable = false
			pkCols = append(pkCols, colName)
		}
		columns = append(columns, col)
	}
	if err := rows.Err(); err != nil {
		return schema, fmt.Errorf("TDengine: iterate columns failed: %w", err)
	}
	schema.Columns = columns
	if len(pkCols) > 0 {
		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name: "PRIMARY", Columns: pkCols, IsUnique: true, IsPrimary: true,
		})
	}
	return schema, nil
}

func (a *Adapter) GetRowCount(ctx context.Context, tableName string) (int64, error) {
	var count int64
	err := a.db.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM `%s`", escapeIdent(tableName))).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("TDengine: get row count failed: %w", err)
	}
	return count, nil
}

func (a *Adapter) TableExists(ctx context.Context, tableName string) (bool, error) {
	var count int
	err := a.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM INFORMATION_SCHEMA.INS_TABLES
		WHERE DB_NAME = DATABASE() AND TABLE_NAME = ?
	`, tableName).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("TDengine: check table exists failed: %w", err)
	}
	return count > 0, nil
}

// formatTDengineBackupTimestamp uses an explicit nanosecond field because
// Go's time layout syntax only parses fractional seconds after a dot or comma.
func formatTDengineBackupTimestamp(now time.Time) string {
	utc := now.UTC()
	return fmt.Sprintf("%s_%09d", utc.Format("20060102_150405"), utc.Nanosecond())
}

)

// isValidTDengineBackupName accepts both legacy second-precision and current
// nanosecond-precision backup names, and validates the timestamp itself.
func isValidTDengineBackupName(backupName string) bool {
	match := tdengineBackupNamePattern.FindStringSubmatch(backupName)
	if match == nil {
		return false
	}
	timestamp := match[2]
	layout := "20060102_150405"
	if len(timestamp) == len("20060102_150405_000000000") {
		timestamp = timestamp[:15] + "." + timestamp[16:]
		layout = "20060102_150405.000000000"
	}
	_, err := time.Parse(layout, timestamp)
	return err == nil
}

func validateTDengineRestoreNames(backupName, originalName string) error {
	if !isValidTDengineBackupName(backupName) {
		return fmt.Errorf("TDengine: invalid backup name %q", backupName)
	}
	match := tdengineBackupNamePattern.FindStringSubmatch(backupName)
	if originalName == "" || match[1] != originalName {
		return fmt.Errorf("TDengine: backup %q does not belong to target table %q", backupName, originalName)
	}
	return nil
}

func (a *Adapter) BackupTable(ctx context.Context, tableName string) (string, error) {
	backupName := fmt.Sprintf("_bak_%s_%s", tableName, formatTDengineBackupTimestamp(time.Now()))
	if _, err := a.db.ExecContext(ctx, fmt.Sprintf("CREATE TABLE `%s` AS SELECT * FROM `%s`", escapeIdent(backupName), escapeIdent(tableName))); err != nil {
		return "", fmt.Errorf("TDengine: create backup for %q failed: %w", tableName, err)
	}
	return backupName, nil
}

func (a *Adapter) RestoreFromBackup(ctx context.Context, backupName, originalName string) error {
	if err := validateTDengineRestoreNames(backupName, originalName); err != nil {
		return err
	}
	// Stage a complete copy first. If the backup is missing or cannot be read,
	// the live table remains untouched. Keep the staging table if final creation
	// fails so the data remains available for a retry/manual recovery.
	stagingName := fmt.Sprintf("_dbbridge_restore_%d", time.Now().UnixNano())
	if _, err := a.db.ExecContext(ctx, fmt.Sprintf("CREATE TABLE `%s` AS SELECT * FROM `%s`", escapeIdent(stagingName), escapeIdent(backupName))); err != nil {
		return fmt.Errorf("TDengine: prepare restore from backup %q failed; target %q was not changed: %w", backupName, originalName, err)
	}
	if _, err := a.db.ExecContext(ctx, fmt.Sprintf("DROP TABLE IF EXISTS `%s`", escapeIdent(originalName))); err != nil {
		_, cleanupErr := a.db.ExecContext(context.Background(), fmt.Sprintf("DROP TABLE IF EXISTS `%s`", escapeIdent(stagingName)))
		if cleanupErr != nil {
			return fmt.Errorf("TDengine: drop target %q failed: %w; staging table %q cleanup failed: %v", originalName, err, stagingName, cleanupErr)
		}
		return fmt.Errorf("TDengine: drop target %q failed: %w", originalName, err)
	}
	if _, err := a.db.ExecContext(ctx, fmt.Sprintf("CREATE TABLE `%s` AS SELECT * FROM `%s`", escapeIdent(originalName), escapeIdent(stagingName))); err != nil {
		return fmt.Errorf("TDengine: recreate target %q failed: %w; staged recovery data remains in %q", originalName, err, stagingName)
	}
	if _, err := a.db.ExecContext(ctx, fmt.Sprintf("DROP TABLE IF EXISTS `%s`", escapeIdent(stagingName))); err != nil {
		return fmt.Errorf("TDengine: restore completed but staging table %q cleanup failed: %w", stagingName, err)
	}
	return nil
}

func (a *Adapter) DropBackup(ctx context.Context, backupName string) error {
	if !isValidTDengineBackupName(backupName) {
		return fmt.Errorf("TDengine: refusing to drop non-backup table %q", backupName)
	}
	_, err := a.db.ExecContext(ctx, fmt.Sprintf("DROP TABLE IF EXISTS `%s`", escapeIdent(backupName)))
	if err != nil {
		return fmt.Errorf("TDengine: drop backup %q failed: %w", backupName, err)
	}
	return nil
}

func (a *Adapter) GenerateCreateTableDDL(table types.TableSchema) (string, error) {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("CREATE TABLE IF NOT EXISTS `%s` (\n", escapeIdent(table.Name)))

	for i, col := range table.Columns {
		if i > 0 {
			sb.WriteString(",\n")
		}
		sb.WriteString("  ")
		sb.WriteString(fmt.Sprintf("`%s` %s", escapeIdent(col.Name), a.MapType(col)))
	}

	pkCols := []string{}
	for _, idx := range table.Indexes {
		if idx.IsPrimary {
			pkCols = idx.Columns
			break
		}
	}
	if len(pkCols) == 0 {
		for _, col := range table.Columns {
			if col.IsPrimaryKey {
				pkCols = append(pkCols, col.Name)
			}
		}
	}
	if len(pkCols) > 0 {
		sb.WriteString(",\n  PRIMARY KEY (")
		for i, c := range pkCols {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(fmt.Sprintf("`%s`", escapeIdent(c)))
		}
		sb.WriteString(")")
	}

	sb.WriteString("\n)")
	return sb.String(), nil
}

func (a *Adapter) GenerateDropTableDDL(tableName string) (string, error) {
	return fmt.Sprintf("DROP TABLE IF EXISTS `%s`", escapeIdent(tableName)), nil
}

func (a *Adapter) ReadData(ctx context.Context, tableName string, offset, limit int) ([]types.Row, error) {
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("TDengine: get schema failed: %w", err)
	}
	cols := schemaColumnNames(schema)
	query := fmt.Sprintf("SELECT * FROM `%s` LIMIT %d OFFSET %d", escapeIdent(tableName), limit, offset)
	return a.scanRows(ctx, query, nil, cols)
}

func (a *Adapter) ReadDataKeyset(ctx context.Context, tableName, keyColumn string, lastKey any, limit int) ([]types.Row, error) {
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("TDengine: get schema failed: %w", err)
	}
	cols := schemaColumnNames(schema)
	query := fmt.Sprintf("SELECT * FROM `%s`", escapeIdent(tableName))
	var args []any
	if lastKey != nil {
		query += fmt.Sprintf(" WHERE `%s` > ?", escapeIdent(keyColumn))
		args = append(args, lastKey)
	}
	query += fmt.Sprintf(" ORDER BY `%s` ASC LIMIT %d", escapeIdent(keyColumn), limit)
	return a.scanRows(ctx, query, args, cols)
}

func (a *Adapter) WriteData(ctx context.Context, tableName string, columns []string, rows []types.Row) error {
	if len(rows) == 0 {
		return nil
	}

	oneRowPlaceholders := "(" + strings.Repeat("?,", len(columns)-1) + "?)"

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("TDengine: begin tx failed: %w", err)
	}

	// TDengine 参数上限未知，保守每批 500 行
	const multiRowBatchSize = 500

	for offset := 0; offset < len(rows); offset += multiRowBatchSize {
		end := offset + multiRowBatchSize
		if end > len(rows) {
			end = len(rows)
		}
		batch := rows[offset:end]

		valueParts := make([]string, len(batch))
		for i := range batch {
			valueParts[i] = oneRowPlaceholders
		}

		query := fmt.Sprintf("INSERT INTO `%s` (%s) VALUES %s",
			escapeIdent(tableName), quoteIdentifiers(columns), strings.Join(valueParts, ","))

		args := make([]any, 0, len(batch)*len(columns))
		for _, row := range batch {
			for _, col := range columns {
				if val, ok := row[col]; ok {
					args = append(args, val)
				} else {
					args = append(args, nil)
				}
			}
		}

		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			tx.Rollback()
			return fmt.Errorf("TDengine: write data failed (offset=%d, batch=%d): %w", offset, len(batch), err)
		}
	}

	return tx.Commit()
}

func (a *Adapter) ExecContext(ctx context.Context, sqlText string) error {
	_, err := a.db.ExecContext(ctx, sqlText)
	return err
}

func (a *Adapter) MapType(col types.ColumnMeta) string {
	return typeconv.ToTDengine(typeconv.Normalize(col.BaseType), col)
}

func (a *Adapter) GetTriggers(ctx context.Context) ([]types.TriggerMeta, error) {
	return nil, nil
}

func (a *Adapter) GetRoutines(ctx context.Context) ([]types.RoutineMeta, error) {
	return nil, nil
}

func (a *Adapter) GenerateTriggerDDL(trigger types.TriggerMeta, targetDialect types.DatabaseType) (string, error) {
	return "", fmt.Errorf("TDengine: triggers not supported")
}

func (a *Adapter) GenerateRoutineDDL(routine types.RoutineMeta, targetDialect types.DatabaseType) (string, error) {
	return "", fmt.Errorf("TDengine: routines not supported")
}

func (a *Adapter) scanRows(ctx context.Context, query string, args []any, cols []string) ([]types.Row, error) {
	rows, err := a.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("TDengine: query data failed: %w", err)
	}
	defer rows.Close()

	var result []types.Row
	for rows.Next() {
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("TDengine: scan data failed: %w", err)
		}
		row := make(types.Row)
		for i, col := range cols {
			row[col] = values[i]
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("TDengine: iterate data failed: %w", err)
	}
	return result, nil
}

func schemaColumnNames(schema types.TableSchema) []string {
	var cols []string
	for _, c := range schema.Columns {
		cols = append(cols, c.Name)
	}
	return cols
}

func quoteIdentifiers(cols []string) string {
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = fmt.Sprintf("`%s`", escapeIdent(c))
	}
	return strings.Join(quoted, ", ")
}

// escapeIdent 转义 TDengine 标识符中的反引号
func escapeIdent(name string) string {
	return strings.ReplaceAll(name, "`", "``")
}
