// Package tdengine 注册 TDengine 适配器（国产开源物联网时序数据库）。
//
// TDengine 是面向物联网大数据平台设计的时序数据库，使用 SQL-like 语法。
// 本适配器将 TDengine 的超级表(STable)/子表映射为"表"，标签和列映射为"列"。
// 使用 database/sql 标准接口，驱动名 "taosJson" 在运行时加载（REST API，不依赖 CGO）。
package tdengine

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"dbbridge/internal/adapter/pagination"
	"dbbridge/internal/typeconv"
	types "dbbridge/pkg"

	_ "github.com/taosdata/driver-go/v3/taosRestful"
)

// Adapter TDengine 适配器
type Adapter struct {
	lifecycleMu sync.Mutex
	dbMu        sync.RWMutex
	db          *sql.DB
	brand       string
}

func init() {
	types.RegisterAdapter(types.TDengine, func() types.DatabaseAdapter {
		return &Adapter{brand: "TDengine"}
	})
}

func (a *Adapter) Connect(ctx context.Context, config types.ConnectionConfig) error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()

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
		return errors.Join(fmt.Errorf("TDengine: connect failed: %w", err), wrapTDengineCloseError(db.Close(), "close uninstalled connection pool failed"))
	}
	return a.installConnectionPool(db)
}

func (a *Adapter) DB() *sql.DB {
	a.dbMu.RLock()
	defer a.dbMu.RUnlock()
	return a.db
}

func (a *Adapter) installConnectionPool(db *sql.DB) error {
	a.dbMu.Lock()
	defer a.dbMu.Unlock()
	if a.db != nil {
		if err := a.db.Close(); err != nil {
			a.db = nil
			return errors.Join(fmt.Errorf("TDengine: close old connection pool failed: %w", err), wrapTDengineCloseError(db.Close(), "close uninstalled connection pool failed"))
		}
	}
	a.db = db
	return nil
}

func wrapTDengineCloseError(err error, message string) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("TDengine: %s: %w", message, err)
}

func (a *Adapter) Close() error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	a.dbMu.Lock()
	defer a.dbMu.Unlock()
	if a.db == nil {
		return nil
	}
	db := a.db
	a.db = nil
	if err := db.Close(); err != nil {
		return fmt.Errorf("TDengine: close connection pool failed: %w", err)
	}
	return nil
}

func (a *Adapter) GetVersion(ctx context.Context) (string, error) {
	var version string
	err := a.DB().QueryRowContext(ctx, "SELECT server_version()").Scan(&version)
	if err != nil {
		return "", fmt.Errorf("TDengine: get version failed: %w", err)
	}
	return "TDengine " + version, nil
}

func (a *Adapter) GetTables(ctx context.Context) ([]types.TableMeta, error) {
	rows, err := a.DB().QueryContext(ctx, `
		SELECT TABLE_NAME, TABLE_TYPE
		FROM INFORMATION_SCHEMA.INS_TABLES
		WHERE DB_NAME = DATABASE()
		ORDER BY TABLE_NAME
	`)
	if err != nil {
		// fallback to SHOW TABLES
		rows, err = a.DB().QueryContext(ctx, "SHOW TABLES")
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

// tdengineDescribeText normalizes textual DESCRIBE values across driver versions.
// Some drivers expose VARCHAR metadata as string while others return []byte.
func tdengineDescribeText(value any) string {
	switch text := value.(type) {
	case string:
		return strings.TrimSpace(text)
	case []byte:
		return strings.TrimSpace(string(text))
	default:
		return ""
	}
}

// tdengineDescribeLength converts the DESCRIBE length field across driver return types.
func tdengineDescribeLength(value any) (int, bool) {
	valid := func(length int) (int, bool) {
		if length < 0 {
			return 0, false
		}
		return length, true
	}
	switch length := value.(type) {
	case int:
		return valid(length)
	case int8:
		return valid(int(length))
	case int16:
		return valid(int(length))
	case int32:
		return valid(int(length))
	case int64:
		if length < 0 || int64(int(length)) != length {
			return 0, false
		}
		return int(length), true
	case uint:
		if uint(int(length)) != length {
			return 0, false
		}
		return int(length), true
	case uint8:
		return int(length), true
	case uint16:
		return int(length), true
	case uint32:
		if uint32(int(length)) != length {
			return 0, false
		}
		return int(length), true
	case uint64:
		if uint64(int(length)) != length {
			return 0, false
		}
		return int(length), true
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(length))
		if err != nil {
			return 0, false
		}
		return valid(parsed)
	case []byte:
		parsed, err := strconv.Atoi(strings.TrimSpace(string(length)))
		if err != nil {
			return 0, false
		}
		return valid(parsed)
	default:
		return 0, false
	}
}

func (a *Adapter) GetTableSchema(ctx context.Context, tableName string) (schema types.TableSchema, retErr error) {
	schema = types.TableSchema{Name: tableName}

	// DESCRIBE returns field | type | length | note. Scan dynamically because
	// supported TDengine versions expose different result column counts.
	rows, err := a.DB().QueryContext(ctx, fmt.Sprintf("DESCRIBE `%s`", escapeIdent(tableName)))
	if err != nil {
		return schema, fmt.Errorf("TDengine: describe table failed: %w", err)
	}
	defer func() {
		retErr = errors.Join(retErr, rows.Close())
	}()

	colNames, err := rows.Columns()
	if err != nil {
		return schema, fmt.Errorf("TDengine: get column names failed: %w", err)
	}
	if len(colNames) < 2 {
		return schema, fmt.Errorf("TDengine: DESCRIBE returned %d columns; expected at least field and type", len(colNames))
	}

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

		colName := tdengineDescribeText(values[0])
		dataType := tdengineDescribeText(values[1])
		if colName == "" || dataType == "" {
			return schema, fmt.Errorf("TDengine: DESCRIBE returned an incomplete column definition")
		}

		col := types.ColumnMeta{
			Name: colName, DataType: dataType,
			BaseType: strings.ToUpper(dataType), Nullable: true,
		}
		if len(values) > 2 {
			if length, ok := tdengineDescribeLength(values[2]); ok {
				col.Length = &length
			}
		}
		if len(values) > 3 && strings.EqualFold(tdengineDescribeText(values[3]), "TAG") {
			col.Comment = "TAG"
		}
		if strings.Contains(strings.ToLower(dataType), "timestamp") {
			col.IsPrimaryKey = true
			col.Nullable = false
			pkCols = append(pkCols, colName)
		}
		schema.Columns = append(schema.Columns, col)
	}
	if err := rows.Err(); err != nil {
		return schema, fmt.Errorf("TDengine: iterate columns failed: %w", err)
	}
	if len(schema.Columns) == 0 {
		return schema, fmt.Errorf("TDengine: DESCRIBE returned no columns")
	}
	if len(pkCols) > 0 {
		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name: "PRIMARY", Columns: pkCols, IsUnique: true, IsPrimary: true,
		})
	}
	return schema, nil
}

func (a *Adapter) GetRowCount(ctx context.Context, tableName string) (int64, error) {
	var count int64
	err := a.DB().QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM `%s`", escapeIdent(tableName))).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("TDengine: get row count failed: %w", err)
	}
	return count, nil
}

func (a *Adapter) TableExists(ctx context.Context, tableName string) (bool, error) {
	var count int
	err := a.DB().QueryRowContext(ctx, `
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

var tdengineBackupNamePattern = regexp.MustCompile("^_bak_(.+)_(\\d{8}_\\d{6}(?:_\\d{9})?)$")

// isValidTDengineBackupName accepts legacy second-precision and current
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
func validateTDengineRestoredRowCount(expected, actual int64) error {
	if expected < 0 || actual < 0 {
		return fmt.Errorf("TDengine: restored row counts must not be negative")
	}
	if expected != actual {
		return fmt.Errorf("TDengine: recreated target row count mismatch (staged=%d target=%d)", expected, actual)
	}
	return nil
}

func equalTDengineLength(left, right *int) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func validateTDengineRestoreSchema(expected, actual types.TableSchema) error {
	if len(expected.Columns) == 0 || len(actual.Columns) == 0 {
		return fmt.Errorf("TDengine: restore schema inspection returned no columns (expected=%d actual=%d)", len(expected.Columns), len(actual.Columns))
	}
	if len(expected.Columns) != len(actual.Columns) {
		return fmt.Errorf("TDengine: restored schema column count mismatch (expected=%d actual=%d)", len(expected.Columns), len(actual.Columns))
	}
	for i, want := range expected.Columns {
		got := actual.Columns[i]
		if want.Name != got.Name ||
			!strings.EqualFold(strings.TrimSpace(want.DataType), strings.TrimSpace(got.DataType)) ||
			!equalTDengineLength(want.Length, got.Length) ||
			(want.Comment == "TAG") != (got.Comment == "TAG") {
			return fmt.Errorf("TDengine: restored schema mismatch at column %d (expected %q %q length=%v tag=%t, actual %q %q length=%v tag=%t)", i, want.Name, want.DataType, want.Length, want.Comment == "TAG", got.Name, got.DataType, got.Length, got.Comment == "TAG")
		}
	}
	return nil
}

func validateTDengineBackupCounts(sourceBefore, sourceAfter, backup int64) error {
	if sourceBefore < 0 || sourceAfter < 0 || backup < 0 {
		return fmt.Errorf("TDengine: backup row counts must not be negative")
	}
	if sourceBefore != sourceAfter {
		return fmt.Errorf("TDengine: source changed during backup (before=%d after=%d)", sourceBefore, sourceAfter)
	}
	if backup != sourceBefore {
		return fmt.Errorf("TDengine: backup row count mismatch (source=%d backup=%d)", sourceBefore, backup)
	}
	return nil
}

func validateTDengineStagedRestoreCounts(backupBefore, backupAfter, staged int64) error {
	if backupBefore < 0 || backupAfter < 0 || staged < 0 {
		return fmt.Errorf("TDengine: restore row counts must not be negative")
	}
	if backupBefore != backupAfter {
		return fmt.Errorf("TDengine: backup changed during restore staging (before=%d after=%d)", backupBefore, backupAfter)
	}
	if staged != backupBefore {
		return fmt.Errorf("TDengine: staged restore row count mismatch (backup=%d staged=%d)", backupBefore, staged)
	}
	return nil
}

const tdengineMaxTableNameBytes = 192

func tdengineBackupIdentifier(tableName, timestamp string) (string, error) {
	if tableName == "" {
		return "", fmt.Errorf("TDengine: backup source table name must not be empty")
	}
	backupName := fmt.Sprintf("_bak_%s_%s", tableName, timestamp)
	if size := len([]byte(backupName)); size > tdengineMaxTableNameBytes {
		return "", fmt.Errorf("TDengine: generated backup table name for %q is %d bytes; maximum is %d bytes", tableName, size, tdengineMaxTableNameBytes)
	}
	return backupName, nil
}

func (a *Adapter) BackupTable(ctx context.Context, tableName string) (string, error) {
	backupName, err := tdengineBackupIdentifier(tableName, formatTDengineBackupTimestamp(time.Now()))
	if err != nil {
		return "", err
	}

	sourceSchemaBefore, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return "", fmt.Errorf("TDengine: inspect source table %q before backup failed: %w", tableName, err)
	}
	sourceRowsBefore, err := a.GetRowCount(ctx, tableName)
	if err != nil {
		return "", fmt.Errorf("TDengine: count source table %q before backup failed: %w", tableName, err)
	}

	if _, err := a.DB().ExecContext(ctx, fmt.Sprintf("CREATE TABLE `%s` AS SELECT * FROM `%s`", escapeIdent(backupName), escapeIdent(tableName))); err != nil {
		// A transport failure may be returned after the server committed the
		// CREATE. Do not DROP a name whose ownership is uncertain.
		return "", fmt.Errorf("TDengine: create backup for %q returned an ambiguous error; backup table may exist as %q: %w", tableName, backupName, err)
	}

	backupVerificationFailure := func(cause error) (string, error) {
		// Once CREATE succeeds, later verification failures do not prove this
		// name is still exclusively owned by this operation. Never DROP it
		// automatically: another client may have replaced or reused the name.
		// Keep the source untouched and return the retained backup name for inspection.
		return backupName, fmt.Errorf("%w; backup table %q was retained for inspection; source table %q was not modified", cause, backupName, tableName)
	}

	sourceSchemaAfter, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return backupVerificationFailure(fmt.Errorf("TDengine: inspect source table %q after backup failed: %w", tableName, err))
	}
	if err := validateTDengineRestoreSchema(sourceSchemaBefore, sourceSchemaAfter); err != nil {
		return backupVerificationFailure(fmt.Errorf("TDengine: source table %q schema changed during backup: %w", tableName, err))
	}
	sourceRowsAfter, err := a.GetRowCount(ctx, tableName)
	if err != nil {
		return backupVerificationFailure(fmt.Errorf("TDengine: recount source table %q after backup failed: %w", tableName, err))
	}
	backupSchema, err := a.GetTableSchema(ctx, backupName)
	if err != nil {
		return backupVerificationFailure(fmt.Errorf("TDengine: inspect created backup %q failed: %w", backupName, err))
	}
	if err := validateTDengineRestoreSchema(sourceSchemaBefore, backupSchema); err != nil {
		return backupVerificationFailure(fmt.Errorf("TDengine: created backup %q schema verification failed: %w", backupName, err))
	}
	backupRows, err := a.GetRowCount(ctx, backupName)
	if err != nil {
		return backupVerificationFailure(fmt.Errorf("TDengine: count created backup %q failed: %w", backupName, err))
	}
	if err := validateTDengineBackupCounts(sourceRowsBefore, sourceRowsAfter, backupRows); err != nil {
		return backupVerificationFailure(fmt.Errorf("TDengine: backup %q verification failed: %w", backupName, err))
	}
	return backupName, nil
}

// newTDengineRestoreStagingName creates an unpredictable, collision-resistant
// temporary identifier. A random token avoids relying on wall-clock precision
// when multiple application instances restore the same table concurrently.
func newTDengineRestoreStagingName() (string, error) {
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", fmt.Errorf("TDengine: generate restore staging identifier failed: %w", err)
	}
	return "_dbbridge_restore_" + hex.EncodeToString(token[:]), nil
}

// tdengineCommittedRestoreWarning distinguishes a completed restore from cleanup-only failures.
func tdengineCommittedRestoreWarning(err error) error {
	return &types.RestoreCommittedError{Err: err}
}

func (a *Adapter) RestoreFromBackup(ctx context.Context, backupName, originalName string) error {
	if err := validateTDengineRestoreNames(backupName, originalName); err != nil {
		return err
	}
	// Stage the backup before touching the live table. Keep the staged copy
	// available if replacement or compensation fails.
	stagingName, err := newTDengineRestoreStagingName()
	if err != nil {
		return err
	}
	dropTable := func(name string) error {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := a.DB().ExecContext(cleanupCtx, fmt.Sprintf("DROP TABLE IF EXISTS `%s`", escapeIdent(name)))
		return err
	}
	cleanupStaging := func(cause error) error {
		if cleanupErr := dropTable(stagingName); cleanupErr != nil {
			return fmt.Errorf("%w; staging table %q cleanup failed: %v", cause, stagingName, cleanupErr)
		}
		return cause
	}

	backupSchema, err := a.GetTableSchema(ctx, backupName)
	if err != nil {
		return fmt.Errorf("TDengine: inspect backup schema %q failed; target %q was not changed: %w", backupName, originalName, err)
	}
	backupRowsBefore, err := a.GetRowCount(ctx, backupName)
	if err != nil {
		return fmt.Errorf("TDengine: count backup %q before staging failed; target %q was not changed: %w", backupName, originalName, err)
	}
	if _, err := a.DB().ExecContext(ctx, fmt.Sprintf("CREATE TABLE `%s` AS SELECT * FROM `%s`", escapeIdent(stagingName), escapeIdent(backupName))); err != nil {
		// Do not drop the generated name here: CREATE may have failed because
		// another object already owns it, and cleanup could delete that object.
		// CREATE may have completed on the server even if its response was
		// lost. The target is untouched, but the generated staging name may
		// now exist and must be reported for safe operator cleanup.
		return fmt.Errorf("TDengine: prepare restore from backup %q returned an ambiguous error; target %q was not changed; staging table may exist as %q: %w", backupName, originalName, stagingName, err)
	}
	backupRowsAfter, err := a.GetRowCount(ctx, backupName)
	if err != nil {
		return cleanupStaging(fmt.Errorf("TDengine: recount backup %q after staging failed; target %q was not changed: %w", backupName, originalName, err))
	}
	// Verify the live backup schema again after CTAS. A row-count match alone
	// cannot detect a concurrent schema change while the staging copy runs.
	backupSchemaAfter, err := a.GetTableSchema(ctx, backupName)
	if err != nil {
		return cleanupStaging(fmt.Errorf("TDengine: re-inspect backup schema %q after staging failed; target %q was not changed: %w", backupName, originalName, err))
	}
	if err := validateTDengineRestoreSchema(backupSchema, backupSchemaAfter); err != nil {
		return cleanupStaging(fmt.Errorf("TDengine: backup %q schema changed during restore staging: %w", backupName, err))
	}
	stagedRows, err := a.GetRowCount(ctx, stagingName)
	if err != nil {
		return cleanupStaging(fmt.Errorf("TDengine: count staged restore %q failed; target %q was not changed: %w", stagingName, originalName, err))
	}
	if err := validateTDengineStagedRestoreCounts(backupRowsBefore, backupRowsAfter, stagedRows); err != nil {
		return cleanupStaging(fmt.Errorf("%w; target %q was not changed", err, originalName))
	}
	stagedSchema, err := a.GetTableSchema(ctx, stagingName)
	if err != nil {
		return cleanupStaging(fmt.Errorf("TDengine: inspect staged restore schema %q failed; target %q was not changed: %w", stagingName, originalName, err))
	}
	if err := validateTDengineRestoreSchema(backupSchema, stagedSchema); err != nil {
		return cleanupStaging(fmt.Errorf("%w; target %q was not changed", err, originalName))
	}

	// A successful CREATE TABLE AS SELECT is not guaranteed after DROP TABLE.
	// Preserve the current target independently so a failed replacement can be
	// compensated instead of leaving the production table missing.
	targetExists, err := a.TableExists(ctx, originalName)
	if err != nil {
		return cleanupStaging(fmt.Errorf("TDengine: check target %q before replacement failed; target was not changed: %w", originalName, err))
	}
	var rollbackName string
	var rollbackSchema types.TableSchema
	var targetRows int64
	if targetExists {
		rollbackName, err = newTDengineRestoreStagingName()
		if err != nil {
			return cleanupStaging(fmt.Errorf("TDengine: generate target rollback staging name failed; target %q was not changed: %w", originalName, err))
		}
		targetSchema, schemaErr := a.GetTableSchema(ctx, originalName)
		if schemaErr != nil {
			return cleanupStaging(fmt.Errorf("TDengine: inspect target schema %q before replacement failed; target was not changed: %w", originalName, schemaErr))
		}
		targetRows, err = a.GetRowCount(ctx, originalName)
		if err != nil {
			return cleanupStaging(fmt.Errorf("TDengine: count target %q before replacement failed; target was not changed: %w", originalName, err))
		}
		if _, err := a.DB().ExecContext(ctx, fmt.Sprintf("CREATE TABLE `%s` AS SELECT * FROM `%s`", escapeIdent(rollbackName), escapeIdent(originalName))); err != nil {
			// As with every remote DDL, a transport failure cannot establish
			// whether CREATE committed. Report the possible snapshot name.
			return cleanupStaging(fmt.Errorf("TDengine: preserve target %q before replacement returned an ambiguous error; target was not changed; rollback snapshot may exist as %q: %w", originalName, rollbackName, err))
		}
		rollbackSchema, schemaErr := a.GetTableSchema(ctx, rollbackName)
		if schemaErr != nil {
			return fmt.Errorf("TDengine: inspect rollback snapshot schema %q failed; target %q was not changed; snapshot retained: %w", rollbackName, originalName, schemaErr)
		}
		if schemaErr := validateTDengineRestoreSchema(targetSchema, rollbackSchema); schemaErr != nil {
			return fmt.Errorf("%w; target %q was not changed; rollback snapshot retained in %q", schemaErr, originalName, rollbackName)
		}
		rollbackRows, countErr := a.GetRowCount(ctx, rollbackName)
		if countErr != nil {
			return fmt.Errorf("TDengine: verify rollback snapshot %q failed; target %q was not changed; snapshot retained: %w", rollbackName, originalName, countErr)
		}
		// Re-read the live target after the snapshot copy. Comparing only the
		// snapshot against a count captured before CREATE TABLE AS SELECT can
		// miss writes that arrive while the copy is running.
		targetSchemaAfterSnapshot, schemaErr := a.GetTableSchema(ctx, originalName)
		if schemaErr != nil {
			return fmt.Errorf("TDengine: re-inspect target schema %q after rollback snapshot failed; target was not changed; snapshot %q retained: %w", originalName, rollbackName, schemaErr)
		}
		if schemaErr := validateTDengineRestoreSchema(targetSchema, targetSchemaAfterSnapshot); schemaErr != nil {
			return fmt.Errorf("%w; target %q was not changed; rollback snapshot retained in %q", schemaErr, originalName, rollbackName)
		}
		targetRowsAfterSnapshot, countErr := a.GetRowCount(ctx, originalName)
		if countErr != nil {
			return fmt.Errorf("TDengine: recount target %q after rollback snapshot failed; target was not changed; snapshot %q retained: %w", originalName, rollbackName, countErr)
		}
		if err := validateTDengineBackupCounts(targetRows, targetRowsAfterSnapshot, rollbackRows); err != nil {
			return fmt.Errorf("%w; target %q was not changed; rollback snapshot retained in %q", err, originalName, rollbackName)
		}
	}

	restoreOriginal := func(cause error) error {
		if !targetExists {
			return fmt.Errorf("%w; target %q did not previously exist; staged recovery data remains in %q", cause, originalName, stagingName)
		}
		// Never DROP the target as compensation: after a failed or ambiguous
		// CREATE, another client may already have created/replaced that name.
		// If the target exists, preserve it and both recovery copies for manual
		// reconciliation rather than risk deleting another client's data.
		inspectCtx, inspectCancel := context.WithTimeout(context.Background(), 10*time.Second)
		targetNow, inspectErr := a.TableExists(inspectCtx, originalName)
		inspectCancel()
		if inspectErr != nil {
			return fmt.Errorf("%w; could not inspect target %q during compensation: %v; rollback snapshot retained in %q and staged backup retained in %q", cause, originalName, inspectErr, rollbackName, stagingName)
		}
		if targetNow {
			return fmt.Errorf("%w; target %q still exists after the failed replacement and was left untouched; rollback snapshot retained in %q and staged backup retained in %q", cause, originalName, rollbackName, stagingName)
		}
		rollbackCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := a.DB().ExecContext(rollbackCtx, fmt.Sprintf("CREATE TABLE `%s` AS SELECT * FROM `%s`", escapeIdent(originalName), escapeIdent(rollbackName))); err != nil {
			return fmt.Errorf("%w; restoring previous target %q failed: %v; rollback snapshot retained in %q", cause, originalName, err, rollbackName)
		}
		restoredSchema, schemaErr := a.GetTableSchema(rollbackCtx, originalName)
		if schemaErr != nil {
			return fmt.Errorf("%w; previous target %q was recreated but its schema could not be verified: %v; rollback snapshot retained in %q", cause, originalName, schemaErr, rollbackName)
		}
		if schemaErr := validateTDengineRestoreSchema(rollbackSchema, restoredSchema); schemaErr != nil {
			return fmt.Errorf("%w; previous target %q was recreated but schema verification failed: %v; rollback snapshot retained in %q", cause, originalName, schemaErr, rollbackName)
		}
		restoredCount, err := a.GetRowCount(rollbackCtx, originalName)
		if err != nil {
			return fmt.Errorf("%w; previous target %q was recreated but could not be verified: %v; rollback snapshot retained in %q", cause, originalName, err, rollbackName)
		}
		if err := validateTDengineRestoredRowCount(targetRows, restoredCount); err != nil {
			return fmt.Errorf("%w; previous target %q was recreated but verification failed: %v; rollback snapshot retained in %q", cause, originalName, err, rollbackName)
		}
		if err := dropTable(rollbackName); err != nil {
			return fmt.Errorf("%w; previous target %q restored, but rollback snapshot cleanup failed: %v", cause, originalName, err)
		}
		return cleanupStaging(cause)
	}

	if targetExists {
		if _, err := a.DB().ExecContext(ctx, fmt.Sprintf("DROP TABLE `%s`", escapeIdent(originalName))); err != nil {
			// A transport error does not prove the server rejected the DDL:
			// DROP may have committed remotely before the response was lost.
			// Never delete either recovery copy while the target's state is
			// ambiguous; report both names so an operator can inspect them.
			return fmt.Errorf("TDengine: drop target %q returned an ambiguous error: %w; rollback snapshot retained in %q; backup staging copy retained in %q",
				originalName, err, rollbackName, stagingName)
		}
	}
	if _, err := a.DB().ExecContext(ctx, fmt.Sprintf("CREATE TABLE `%s` AS SELECT * FROM `%s`", escapeIdent(originalName), escapeIdent(stagingName))); err != nil {
		return restoreOriginal(fmt.Errorf("TDengine: recreate target %q failed: %w", originalName, err))
	}
	restoredSchema, err := a.GetTableSchema(ctx, originalName)
	if err != nil {
		return restoreOriginal(fmt.Errorf("TDengine: inspect recreated target schema %q failed: %w", originalName, err))
	}
	if err := validateTDengineRestoreSchema(stagedSchema, restoredSchema); err != nil {
		return restoreOriginal(err)
	}
	restoredRows, err := a.GetRowCount(ctx, originalName)
	if err != nil {
		return restoreOriginal(fmt.Errorf("TDengine: count recreated target %q failed: %w", originalName, err))
	}
	if err := validateTDengineRestoredRowCount(stagedRows, restoredRows); err != nil {
		return restoreOriginal(err)
	}
	if err := dropTable(stagingName); err != nil {
		warning := fmt.Errorf("TDengine: restore completed and row count verified, but staging table %q cleanup failed: %w", stagingName, err)
		if targetExists {
			warning = fmt.Errorf("%w; previous-target snapshot retained as %q", warning, rollbackName)
		}
		return tdengineCommittedRestoreWarning(warning)
	}
	if targetExists {
		if err := dropTable(rollbackName); err != nil {
			return tdengineCommittedRestoreWarning(fmt.Errorf("TDengine: restore completed and row count verified, but previous-target snapshot %q cleanup failed: %w", rollbackName, err))
		}
	}
	return nil
}

func (a *Adapter) DropBackup(ctx context.Context, backupName string) error {
	if !isValidTDengineBackupName(backupName) {
		return fmt.Errorf("TDengine: refusing to drop non-backup table %q", backupName)
	}
	_, err := a.DB().ExecContext(ctx, fmt.Sprintf("DROP TABLE IF EXISTS `%s`", escapeIdent(backupName)))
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
	if _, err := pagination.OffsetFetchLimit(offset, limit); err != nil {
		return nil, fmt.Errorf("TDengine: 分页参数无效: %w", err)
	}
	if limit <= 0 {
		return []types.Row{}, nil
	}
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("TDengine: get schema failed: %w", err)
	}
	cols := schemaColumnNames(schema)
	query := fmt.Sprintf("SELECT * FROM `%s` LIMIT %d OFFSET %d", escapeIdent(tableName), limit, offset)
	return a.scanRows(ctx, query, nil, cols)
}

func (a *Adapter) ReadDataKeyset(ctx context.Context, tableName, keyColumn string, lastKey any, limit int) ([]types.Row, error) {
	if limit <= 0 {
		return []types.Row{}, nil
	}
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

	tx, err := a.DB().BeginTx(ctx, nil)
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
	_, err := a.DB().ExecContext(ctx, sqlText)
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
	rows, err := a.DB().QueryContext(ctx, query, args...)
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
