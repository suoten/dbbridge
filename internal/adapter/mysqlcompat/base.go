// Package mysqlcompat 提供基于 MySQL 线协议的共享适配器基座。
//
// MySQL、MariaDB、TiDB、OceanBase 以及达梦(MySQL 兼容模式)共用本实现，
// 各数据库只需覆写差异点（如版本查询、品牌名）。
package mysqlcompat

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"dbbridge/internal/adapter/pagination"
	"dbbridge/internal/typeconv"
	types "dbbridge/pkg"

	"github.com/go-sql-driver/mysql"
)

// Base MySQL 兼容协议适配器基座。
// 连接池引用通过 dbMu 保护；Connect/Close 由 lifecycleMu 串行化。
type Base struct {
	Brand string // 品牌名，用于错误信息与版本展示

	lifecycleMu sync.Mutex
	dbMu        sync.RWMutex
	db          *sql.DB
}

// New 创建基座实例
func New(brand string) *Base {
	return &Base{Brand: brand}
}

// DB 暴露底层连接，供子类覆写方法使用
func (a *Base) DB() *sql.DB {
	a.dbMu.RLock()
	defer a.dbMu.RUnlock()
	return a.db
}

// Connect 连接数据库
func (a *Base) Connect(ctx context.Context, config types.ConnectionConfig) error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()

	cfg := mysql.NewConfig()
	cfg.User = config.Username
	cfg.Passwd = config.Password
	cfg.Net = "tcp"
	cfg.Addr = fmt.Sprintf("%s:%d", config.Host, config.Port)
	cfg.DBName = config.Database
	cfg.ParseTime = true
	// 触发器/存储过程体可能包含多条语句，ExecContext 整体下发需要 multiStatements
	cfg.MultiStatements = true
	if config.Charset != "" {
		cfg.Params = map[string]string{"charset": config.Charset}
	} else {
		cfg.Params = map[string]string{"charset": "utf8mb4"}
	}

	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return fmt.Errorf("%s: 打开数据库失败: %w", a.brand(), err)
	}
	db.SetMaxOpenConns(10)
	// sql.Open 不实际建连，用 Ping 立刻暴露连接参数/网络错误
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return fmt.Errorf("%s: 连接失败: %w", a.brand(), err)
	}
	return a.installConnectionPool(db)
}

// installConnectionPool 在生命周期锁保护下替换连接池。
func (a *Base) installConnectionPool(db *sql.DB) error {
	a.dbMu.Lock()
	defer a.dbMu.Unlock()

	if a.db != nil {
		if err := a.db.Close(); err != nil {
			a.db = nil
			return errors.Join(
				fmt.Errorf("%s: 关闭旧连接池失败: %w", a.brand(), err),
				wrapCloseError(a.brand(), db.Close()),
			)
		}
	}
	a.db = db
	return nil
}

// Close 关闭连接。
func (a *Base) Close() error {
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
		return fmt.Errorf("%s: 关闭连接池失败: %w", a.brand(), err)
	}
	return nil
}

func wrapCloseError(brand string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: 关闭新连接池失败: %w", brand, err)
}

func (a *Base) brand() string {
	if a.Brand == "" {
		return "MySQL"
	}
	return a.Brand
}

// GetVersion 获取数据库版本
func (a *Base) GetVersion(ctx context.Context) (string, error) {
	var version string
	err := a.DB().QueryRowContext(ctx, "SELECT VERSION()").Scan(&version)
	if err != nil {
		return "", fmt.Errorf("%s: 获取版本失败: %w", a.brand(), err)
	}
	return a.brand() + " " + version, nil
}

// GetTables 获取所有表
func (a *Base) GetTables(ctx context.Context) (tables []types.TableMeta, retErr error) {
	rows, err := a.DB().QueryContext(ctx, `
		SELECT TABLE_NAME, TABLE_COMMENT
		FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = DATABASE()
		AND TABLE_TYPE = 'BASE TABLE'
		ORDER BY TABLE_NAME
	`)
	if err != nil {
		return nil, fmt.Errorf("%s: 查询表列表失败: %w", a.brand(), err)
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()

	tables = nil
	for rows.Next() {
		var name, comment string
		if err := rows.Scan(&name, &comment); err != nil {
			return nil, fmt.Errorf("%s: 读取表信息失败: %w", a.brand(), err)
		}
		tables = append(tables, types.TableMeta{
			Name:    name,
			Comment: comment,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: 遍历表列表失败: %w", a.brand(), err)
	}
	return tables, nil
}

// GetTableSchema 获取表结构。
// tableName 支持 "schema.table" 限定名（Schema 映射场景由 orchestrator 传入）；
// 未配置映射时为普通表名，行为与既往版本一致。
func (a *Base) GetTableSchema(ctx context.Context, tableName string) (schema types.TableSchema, retErr error) {
	schema = types.TableSchema{
		Name: tableName,
	}
	schemaName, table := types.SplitQualified(tableName)
	schemaFilter := "TABLE_SCHEMA = CASE WHEN ? = '' THEN DATABASE() ELSE ? END"
	schemaArgs := []any{schemaName, schemaName}

	// 获取表注释和引擎
	var tableComment, engine, charset, collation sql.NullString
	err := a.DB().QueryRowContext(ctx, `
SELECT TABLE_COMMENT, ENGINE, TABLE_COLLATION,
(SELECT CHARACTER_SET_NAME FROM information_schema.COLLATION_CHARACTER_SET_APPLICABILITY WHERE COLLATION_NAME = TABLE_COLLATION LIMIT 1)
FROM information_schema.TABLES
WHERE `+schemaFilter+` AND TABLE_NAME = ?
`, append(schemaArgs, table)...).Scan(&tableComment, &engine, &collation, &charset)
	if err != nil {
		return schema, fmt.Errorf("%s: 获取表信息失败: %w", a.brand(), err)
	}
	if tableComment.Valid {
		schema.Comment = tableComment.String
	}
	if engine.Valid {
		schema.Engine = engine.String
	}
	if charset.Valid {
		schema.Charset = charset.String
	}
	if collation.Valid {
		schema.Collation = collation.String
	}

	// 获取列信息
	rows, err := a.DB().QueryContext(ctx, `
		SELECT COLUMN_NAME, COLUMN_TYPE, IS_NULLABLE, COLUMN_DEFAULT,
		       COLUMN_KEY, EXTRA, COLUMN_COMMENT, DATA_TYPE,
		       CHARACTER_MAXIMUM_LENGTH, NUMERIC_PRECISION, NUMERIC_SCALE
		FROM information_schema.COLUMNS
		WHERE `+schemaFilter+` AND TABLE_NAME = ?
		ORDER BY ORDINAL_POSITION
	`, append(schemaArgs, table)...)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询列信息失败: %w", a.brand(), err)
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()

	var columns []types.ColumnMeta
	var pkColumns []string

	for rows.Next() {
		var name, colType, nullable, colKey, extra, comment, dataType string
		var defVal sql.NullString
		var maxLen, numPrecision, numScale sql.NullInt64

		if err := rows.Scan(&name, &colType, &nullable, &defVal, &colKey, &extra, &comment, &dataType, &maxLen, &numPrecision, &numScale); err != nil {
			return schema, fmt.Errorf("%s: 读取列信息失败: %w", a.brand(), err)
		}

		col := types.ColumnMeta{
			Name:          name,
			DataType:      colType,
			BaseType:      strings.ToUpper(dataType),
			Nullable:      nullable == "YES",
			Comment:       comment,
			IsPrimaryKey:  colKey == "PRI",
			AutoIncrement: strings.Contains(extra, "auto_increment"),
			Unsigned:      strings.Contains(strings.ToLower(colType), "unsigned"),
			Generated:     strings.Contains(strings.ToUpper(extra), "GENERATED"),
		}

		if defVal.Valid && defVal.String != "" {
			val := defVal.String
			col.DefaultValue = &val
		}

		if maxLen.Valid {
			l := int(maxLen.Int64)
			col.Length = &l
		}
		if numPrecision.Valid {
			p := int(numPrecision.Int64)
			col.Precision = &p
		}
		if numScale.Valid {
			s := int(numScale.Int64)
			col.Scale = &s
		}

		if col.IsPrimaryKey {
			pkColumns = append(pkColumns, name)
		}

		columns = append(columns, col)
	}

	if err := rows.Err(); err != nil {
		return schema, fmt.Errorf("%s: 遍历列信息失败: %w", a.brand(), err)
	}

	schema.Columns = columns

	// 获取索引信息
	indexRows, err := a.DB().QueryContext(ctx, `
		SELECT INDEX_NAME, COLUMN_NAME, NON_UNIQUE, SEQ_IN_INDEX
		FROM information_schema.STATISTICS
		WHERE `+schemaFilter+` AND TABLE_NAME = ?
		ORDER BY INDEX_NAME, SEQ_IN_INDEX
	`, append(schemaArgs, table)...)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询索引信息失败: %w", a.brand(), err)
	}
	defer func() { retErr = errors.Join(retErr, indexRows.Close()) }()

	indexMap := make(map[string]*types.IndexMeta)
	var indexOrder []string
	for indexRows.Next() {
		var idxName, colName string
		var nonUnique, seqInIndex int
		if err := indexRows.Scan(&idxName, &colName, &nonUnique, &seqInIndex); err != nil {
			return schema, fmt.Errorf("%s: 读取索引信息失败: %w", a.brand(), err)
		}
		isPrimary := idxName == "PRIMARY"
		if isPrimary {
			continue // 主键已在列信息中处理
		}
		if _, ok := indexMap[idxName]; !ok {
			indexMap[idxName] = &types.IndexMeta{
				Name:     idxName,
				IsUnique: nonUnique == 0,
			}
			indexOrder = append(indexOrder, idxName)
		}
		indexMap[idxName].Columns = append(indexMap[idxName].Columns, colName)
	}
	if err := indexRows.Err(); err != nil {
		return schema, fmt.Errorf("%s: 遍历索引信息失败: %w", a.brand(), err)
	}

	for _, name := range indexOrder {
		schema.Indexes = append(schema.Indexes, *indexMap[name])
	}

	if len(pkColumns) > 0 {
		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name:      "PRIMARY",
			Columns:   pkColumns,
			IsUnique:  true,
			IsPrimary: true,
		})
	}

	// 获取外键信息（JOIN REFERENTIAL_CONSTRAINTS 以获取 ON DELETE/ON UPDATE 动作）
	fkRows, err := a.DB().QueryContext(ctx, `
		SELECT kcu.CONSTRAINT_NAME, kcu.COLUMN_NAME, kcu.REFERENCED_TABLE_NAME, kcu.REFERENCED_COLUMN_NAME,
		       rc.DELETE_RULE, rc.UPDATE_RULE
		FROM information_schema.KEY_COLUMN_USAGE kcu
		LEFT JOIN information_schema.REFERENTIAL_CONSTRAINTS rc
			ON rc.CONSTRAINT_NAME = kcu.CONSTRAINT_NAME
			AND rc.CONSTRAINT_SCHEMA = kcu.TABLE_SCHEMA
		WHERE `+schemaFilter+`
		AND kcu.TABLE_NAME = ?
		AND kcu.REFERENCED_TABLE_NAME IS NOT NULL
		ORDER BY kcu.CONSTRAINT_NAME, kcu.ORDINAL_POSITION
	`, append(schemaArgs, table)...)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询外键信息失败: %w", a.brand(), err)
	}
	defer func() { retErr = errors.Join(retErr, fkRows.Close()) }()
	fkMap := make(map[string]*types.ForeignKeyMeta)
	var fkOrder []string
	for fkRows.Next() {
		var constraintName, columnName, refTable, refColumn string
		var deleteRule, updateRule sql.NullString
		if err := fkRows.Scan(&constraintName, &columnName, &refTable, &refColumn, &deleteRule, &updateRule); err != nil {
			return schema, fmt.Errorf("%s: 读取外键信息失败: %w", a.brand(), err)
		}
		if _, ok := fkMap[constraintName]; !ok {
			fk := &types.ForeignKeyMeta{
				Name:     constraintName,
				RefTable: refTable,
			}
			if deleteRule.Valid {
				fk.OnDelete = strings.ToLower(deleteRule.String)
			}
			if updateRule.Valid {
				fk.OnUpdate = strings.ToLower(updateRule.String)
			}
			fkMap[constraintName] = fk
			fkOrder = append(fkOrder, constraintName)
		}
		fkMap[constraintName].Columns = append(fkMap[constraintName].Columns, columnName)
		fkMap[constraintName].RefColumns = append(fkMap[constraintName].RefColumns, refColumn)
	}
	if err := fkRows.Err(); err != nil {
		return schema, fmt.Errorf("%s: 遍历外键信息失败: %w", a.brand(), err)
	}
	for _, name := range fkOrder {
		schema.ForeignKeys = append(schema.ForeignKeys, *fkMap[name])
	}

	// 获取 CHECK 约束（MySQL 8.0.16+）
	checkRows, err := a.DB().QueryContext(ctx, `
		SELECT cc.CONSTRAINT_NAME, cc.CHECK_CLAUSE
		FROM information_schema.CHECK_CONSTRAINTS cc
		WHERE cc.CONSTRAINT_SCHEMA = CASE WHEN ? = '' THEN DATABASE() ELSE ? END
		AND cc.TABLE_NAME = ?
	`, append(schemaArgs, table)...)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询 CHECK 约束失败: %w", a.brand(), err)
	}
	defer func() { retErr = errors.Join(retErr, checkRows.Close()) }()
	for checkRows.Next() {
		var name, clause string
		if err := checkRows.Scan(&name, &clause); err != nil {
			return schema, fmt.Errorf("%s: 读取 CHECK 约束失败: %w", a.brand(), err)
		}
		schema.Checks = append(schema.Checks, types.CheckMeta{
			Name:       name,
			Definition: clause,
		})
	}
	if err := checkRows.Err(); err != nil {
		return schema, fmt.Errorf("%s: 遍历 CHECK 约束失败: %w", a.brand(), err)
	}

	return schema, nil
}

// GetRowCount 获取表的行数
func (a *Base) GetRowCount(ctx context.Context, tableName string) (int64, error) {
	var count int64
	query := fmt.Sprintf("SELECT COUNT(*) FROM %s", qualifyTable(tableName))
	err := a.DB().QueryRowContext(ctx, query).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("%s: 获取行数失败: %w", a.brand(), err)
	}
	return count, nil
}

// TableExists 检查表是否存在（支持 "schema.table" 限定名，大小写不敏感）
func (a *Base) TableExists(ctx context.Context, tableName string) (bool, error) {
	var count int
	schemaName, table := types.SplitQualified(tableName)
	var err error
	if schemaName == "" {
		err = a.DB().QueryRowContext(ctx, `
			SELECT COUNT(*) FROM information_schema.TABLES
			WHERE TABLE_SCHEMA = DATABASE() AND LOWER(TABLE_NAME) = LOWER(?)
		`, table).Scan(&count)
	} else {
		err = a.DB().QueryRowContext(ctx, `
			SELECT COUNT(*) FROM information_schema.TABLES
			WHERE TABLE_SCHEMA = ? AND LOWER(TABLE_NAME) = LOWER(?)
		`, schemaName, table).Scan(&count)
	}
	if err != nil {
		return false, fmt.Errorf("%s: 检查表存在失败: %w", a.brand(), err)
	}
	return count > 0, nil
}

// BackupTable 将表重命名为备份表名（支持 "schema.table" 限定名，
// 备份表落在同一 Schema 下，返回限定名便于后续恢复/删除定位）
func (a *Base) BackupTable(ctx context.Context, tableName string) (string, error) {
	schemaName, _ := types.SplitQualified(tableName)
	backupName, err := newBackupTableName()
	if err != nil {
		return "", fmt.Errorf("%s: 生成备份表名失败: %w", a.brand(), err)
	}
	qualifiedBackup := backupName
	if schemaName != "" {
		qualifiedBackup = schemaName + "." + backupName
	}
	// A random, fixed-length name avoids same-second collisions and keeps
	// the identifier within MySQL-compatible servers' 64-character limit.
	// RENAME TABLE itself arbitrates concurrent attempts atomically: if the
	// generated name is already occupied, the rename fails without replacing it.
	_, err = a.DB().ExecContext(ctx, fmt.Sprintf("RENAME TABLE %s TO %s",
		qualifyTable(tableName), qualifyTable(qualifiedBackup)))
	if err != nil {
		return "", fmt.Errorf("%s: 备份表失败 (%s→%s): %w", a.brand(), tableName, qualifiedBackup, err)
	}
	return qualifiedBackup, nil
}

func newBackupTableName() (string, error) {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("_dbb_bak_%x", suffix[:]), nil
}

// RestoreFromBackup 从备份表恢复（删除当前同名表，将备份表重命名回去）
func (a *Base) RestoreFromBackup(ctx context.Context, backupName, originalName string) (retErr error) {
	if backupName == originalName {
		return fmt.Errorf("MySQL-compatible: backup table and restore target must be different: %q", originalName)
	}
	lockName := restoreLockName(originalName)
	conn, err := a.DB().Conn(ctx)
	if err != nil {
		return fmt.Errorf("%s: 获取恢复专用连接失败: %w", a.brand(), err)
	}
	restoreCommitted := false
	defer func() {
		if closeErr := conn.Close(); closeErr != nil {
			combined := errors.Join(retErr, fmt.Errorf("%s: 关闭恢复专用连接失败: %w", a.brand(), closeErr))
			if restoreCommitted {
				retErr = &types.RestoreCommittedError{Err: combined}
			} else {
				retErr = combined
			}
		}
	}()
	var lockResult sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 30)", lockName).Scan(&lockResult); err != nil {
		return fmt.Errorf("%s: 获取恢复锁失败: %w", a.brand(), err)
	}
	if !lockResult.Valid || lockResult.Int64 != 1 {
		return fmt.Errorf("%s: 无法获取目标 %s 的恢复锁（GET_LOCK 返回 %v）", a.brand(), originalName, lockResult)
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var releaseResult sql.NullInt64
		releaseErr := conn.QueryRowContext(releaseCtx, "SELECT RELEASE_LOCK(?)", lockName).Scan(&releaseResult)
		if releaseErr == nil && (!releaseResult.Valid || releaseResult.Int64 != 1) {
			releaseErr = fmt.Errorf("RELEASE_LOCK returned %v", releaseResult)
		}
		if releaseErr != nil {
			combined := errors.Join(retErr, fmt.Errorf("%s: 释放恢复锁失败: %w", a.brand(), releaseErr))
			if restoreCommitted {
				retErr = &types.RestoreCommittedError{Err: combined}
			} else {
				retErr = combined
			}
		}
	}()
	backupExists, err := tableExistsOnConn(ctx, conn, backupName)
	if err != nil {
		return fmt.Errorf("MySQL-compatible: 检查备份表是否存在失败: %w", err)
	}
	if !backupExists {
		return fmt.Errorf("MySQL-compatible: 备份表 %s 不存在，拒绝恢复目标 %s", backupName, originalName)
	}
	targetExists, err := tableExistsOnConn(ctx, conn, originalName)
	if err != nil {
		return fmt.Errorf("%s: 检查恢复目标是否存在失败: %w", a.brand(), err)
	}
	if !targetExists {
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("RENAME TABLE %s TO %s", qualifyTable(backupName), qualifyTable(originalName))); err != nil {
			return fmt.Errorf("%s: 恢复备份失败 (%s→%s): %w", a.brand(), backupName, originalName, err)
		}
		restoreCommitted = true
		return nil
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return fmt.Errorf("%s: 生成恢复回滚表名失败: %w", a.brand(), err)
	}
	schema, _ := types.SplitQualified(originalName)
	rollbackBare := fmt.Sprintf("_dbbridge_restore_old_%x", suffix[:])
	rollbackName := rollbackBare
	if schema != "" {
		rollbackName = schema + "." + rollbackBare
	}
	rollbackExists, err := tableExistsOnConn(ctx, conn, rollbackName)
	if err != nil {
		return fmt.Errorf("%s: 检查恢复临时表名失败: %w", a.brand(), err)
	}
	if rollbackExists {
		return fmt.Errorf("%s: 恢复临时表 %s 已存在，拒绝覆盖", a.brand(), rollbackName)
	}
	statement := fmt.Sprintf("RENAME TABLE %s TO %s, %s TO %s", qualifyTable(originalName), qualifyTable(rollbackName), qualifyTable(backupName), qualifyTable(originalName))
	if _, err := conn.ExecContext(ctx, statement); err != nil {
		return fmt.Errorf("%s: 原子切换恢复目标失败；原目标和备份表均应保持原状: %w", a.brand(), err)
	}
	restoreCommitted = true
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("DROP TABLE %s", qualifyTable(rollbackName))); err != nil {
		return &types.RestoreCommittedError{Err: fmt.Errorf("%s: 恢复已成功，但旧目标表清理失败；旧目标保留在 %s: %w", a.brand(), rollbackName, err)}
	}
	return nil
}

func restoreLockName(target string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(target))))
	return fmt.Sprintf("dbbridge:restore:%x", sum[:16])
}

func tableExistsOnConn(ctx context.Context, conn *sql.Conn, tableName string) (bool, error) {
	schema, table := types.SplitQualified(tableName)
	query := "SELECT COUNT(*) FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA = COALESCE(NULLIF(?, ''), DATABASE()) AND TABLE_NAME = ?"
	var count int
	if err := conn.QueryRowContext(ctx, query, schema, table).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

// DropBackup 删除备份表
func (a *Base) DropBackup(ctx context.Context, backupName string) error {
	_, err := a.DB().ExecContext(ctx, fmt.Sprintf("DROP TABLE IF EXISTS %s", qualifyTable(backupName)))
	if err != nil {
		return fmt.Errorf("%s: 删除备份表失败: %w", a.brand(), err)
	}
	return nil
}

// GenerateCreateTableDDL 生成建表 SQL（类型经 typeconv 映射，支持异构迁移）
// 注意：禁止使用 CREATE TABLE IF NOT EXISTS —— 目标表已存在时建表会被
// 数据库静默跳过，掩盖前置的备份/删除判断失效，导致数据重复追加。
// 表存在性由 orchestrator 通过 TableExists 显式判断并执行备份/删除/报错。
func (a *Base) GenerateCreateTableDDL(table types.TableSchema) (string, error) {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("CREATE TABLE %s (\n", qualifyTable(table.Name)))

	// 收集参与索引（主键/唯一/普通）的列：MySQL 键列不允许 TEXT/BLOB/JSON 无长度（Error 1170）
	indexedCols := map[string]bool{}
	for _, idx := range table.Indexes {
		for _, c := range idx.Columns {
			indexedCols[c] = true
		}
	}
	for _, col := range table.Columns {
		if col.IsPrimaryKey {
			indexedCols[col.Name] = true
		}
	}

	// 大文本/二进制列（TEXT/BLOB 家族）：保持列类型不变，索引用前缀索引 col(191)，
	// 不能把列本身降级成 VARCHAR(191)——那会截断超长数据导致迁移失败甚至数据丢失。
	// JSON 列无法加任何索引（含前缀），只能降级 VARCHAR（超长会在写入时报错，不会静默截断）。
	longTextCols := map[string]bool{}
	jsonCols := map[string]bool{}
	for _, col := range table.Columns {
		switch typeconv.Normalize(col.BaseType) {
		case typeconv.KindText, typeconv.KindBlob:
			longTextCols[col.Name] = true
		case typeconv.KindJSON:
			jsonCols[col.Name] = true
		}
	}

	for i, col := range table.Columns {
		if i > 0 {
			sb.WriteString(",\n")
		}
		sb.WriteString("  ")
		sb.WriteString(fmt.Sprintf("`%s` ", escapeIdent(col.Name)))
		colType := a.MapType(col)
		// JSON 列（无法加索引）降级为 VARCHAR(191)
		if indexedCols[col.Name] && jsonCols[col.Name] {
			switch colType {
			case "JSON", "LONGTEXT", "MEDIUMTEXT", "TINYTEXT", "TEXT", "BLOB":
				colType = "VARCHAR(191)"
			}
		}
		// 主键中的 TEXT/BLOB 列：MySQL 不允许 TEXT 做主键（Error 1170），
		// 也不支持前缀索引做主键，必须降级为 VARCHAR(255)
		if col.IsPrimaryKey && longTextCols[col.Name] {
			switch colType {
			case "LONGTEXT", "MEDIUMTEXT", "TINYTEXT", "TEXT", "BLOB", "LONGBLOB", "MEDIUMBLOB", "TINYBLOB":
				colType = "VARCHAR(255)"
			}
		}
		sb.WriteString(colType)

		// 生成列在目标库创建为普通列（无法还原生成表达式），数据迁移时跳过写入。
		// 强制允许 NULL，避免 NOT NULL 约束导致 INSERT 失败。
		if !col.Nullable && !col.Generated {
			sb.WriteString(" NOT NULL")
		}

		if col.AutoIncrement && !col.Generated {
			sb.WriteString(" AUTO_INCREMENT")
		}

		if col.DefaultValue != nil && *col.DefaultValue != "" && !col.AutoIncrement && !col.Generated {
			if quoted := typeconv.FormatDefault(*col.DefaultValue); quoted != "" {
				sb.WriteString(" DEFAULT " + quoted)
			}
		}

		if col.Comment != "" {
			sb.WriteString(fmt.Sprintf(" COMMENT '%s'", escapeSingleQuote(col.Comment)))
		}
	}

	// 主键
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

	// CHECK 约束（MySQL 8.0.16+）
	for _, ck := range table.Checks {
		sb.WriteString(",\n")
		def := ck.Definition
		if !strings.HasPrefix(strings.TrimSpace(def), "(") {
			def = "(" + def + ")"
		}
		sb.WriteString(fmt.Sprintf("  CONSTRAINT `%s` CHECK %s", escapeIdent(ck.Name), def))
	}

	// 唯一索引和普通索引（大文本/二进制列自动加 191 前缀，utf8mb4 下 764 字节，兼容所有 InnoDB 行格式）
	for _, idx := range table.Indexes {
		if idx.IsPrimary {
			continue
		}
		// sqlite_autoindex_<table>_<n> 是 SQLite 源库内部索引名，目标库应使用语义化名称
		idxName := idx.Name
		if strings.HasPrefix(idxName, "sqlite_autoindex_") {
			idxName = fmt.Sprintf("idx_%s_%s", table.Name, strings.Join(idx.Columns, "_"))
		}
		sb.WriteString(",\n")
		if idx.IsUnique {
			sb.WriteString(fmt.Sprintf("  UNIQUE INDEX `%s` (", escapeIdent(idxName)))
		} else {
			sb.WriteString(fmt.Sprintf("  INDEX `%s` (", escapeIdent(idxName)))
		}
		for i, c := range idx.Columns {
			if i > 0 {
				sb.WriteString(", ")
			}
			if longTextCols[c] {
				sb.WriteString(fmt.Sprintf("`%s`(191)", escapeIdent(c)))
			} else {
				sb.WriteString(fmt.Sprintf("`%s`", escapeIdent(c)))
			}
		}
		sb.WriteString(")")
	}

	sb.WriteString("\n)")

	// 表选项
	if table.Engine != "" {
		sb.WriteString(fmt.Sprintf(" ENGINE=%s", table.Engine))
	} else {
		sb.WriteString(" ENGINE=InnoDB")
	}
	sb.WriteString(" DEFAULT CHARSET=utf8mb4")

	if table.Comment != "" {
		sb.WriteString(fmt.Sprintf(" COMMENT='%s'", escapeSingleQuote(table.Comment)))
	}

	return sb.String(), nil
}

// GenerateDropTableDDL 生成删表 SQL
func (a *Base) GenerateDropTableDDL(tableName string) (string, error) {
	return fmt.Sprintf("DROP TABLE IF EXISTS %s", qualifyTable(tableName)), nil
}

// ReadData 按偏移量分页读取数据
func (a *Base) ReadData(ctx context.Context, tableName string, offset, limit int) ([]types.Row, error) {
	if _, err := pagination.OffsetFetchLimit(offset, limit); err != nil {
		return nil, fmt.Errorf("%s: 分页参数无效: %w", a.brand(), err)
	}
	if limit <= 0 {
		return []types.Row{}, nil
	}
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("%s: 获取表结构失败: %w", a.brand(), err)
	}

	cols := schemaColumnNames(schema)
	query := fmt.Sprintf("SELECT * FROM %s LIMIT %d OFFSET %d", qualifyTable(tableName), limit, offset)
	return a.scanRows(ctx, query, nil, cols)
}

// ReadDataKeyset 基于单列主键的游标分页读取（深翻页 O(1)，替代 OFFSET）
func (a *Base) ReadDataKeyset(ctx context.Context, tableName, keyColumn string, lastKey any, limit int) ([]types.Row, error) {
	if limit <= 0 {
		return []types.Row{}, nil
	}
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("%s: 获取表结构失败: %w", a.brand(), err)
	}

	cols := schemaColumnNames(schema)
	query := fmt.Sprintf("SELECT * FROM %s", qualifyTable(tableName))
	args := []any{}
	if lastKey != nil {
		query += fmt.Sprintf(" WHERE `%s` > ?", escapeIdent(keyColumn))
		args = append(args, lastKey)
	}
	query += fmt.Sprintf(" ORDER BY `%s` ASC LIMIT %d", escapeIdent(keyColumn), limit)
	return a.scanRows(ctx, query, args, cols)
}

// WriteData 批量写入数据（多值 INSERT + 事务保证批次原子性）
// 使用 VALUES (?,?),(?,?),... 多值 INSERT 替代逐行 ExecContext，
// 大幅减少网络往返，大表迁移性能提升 5-10 倍。
func (a *Base) WriteData(ctx context.Context, tableName string, columns []string, rows []types.Row) error {
	if len(rows) == 0 {
		return nil
	}

	if err := types.ValidateWriteData(columns, rows); err != nil {
		return fmt.Errorf("%s: 无效的批量写入参数: %w", a.brand(), err)
	}

	// 预处理 time.Time 值，统一格式化为标准 datetime（保留微秒精度）
	processedRows := make([][]any, len(rows))
	for i, row := range rows {
		values := make([]any, len(columns))
		for j, col := range columns {
			if val, ok := row[col]; ok {
				if t, isTime := val.(time.Time); isTime {
					val = t.Format("2006-01-02 15:04:05.999999")
				}
				values[j] = val
			} else {
				values[j] = nil
			}
		}
		processedRows[i] = values
	}

	oneRowPlaceholders := "(" + strings.Repeat("?,", len(columns)-1) + "?)"

	tx, err := a.DB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: 开启事务失败: %w", a.brand(), err)
	}
	defer tx.Rollback()

	// 多值 INSERT 批次大小：MySQL max_allowed_packet 默认 64MB，
	// 限制每批不超过 500 行（避免 SQL 过长）
	const multiRowBatchSize = 500

	for offset := 0; offset < len(processedRows); offset += multiRowBatchSize {
		end := offset + multiRowBatchSize
		if end > len(processedRows) {
			end = len(processedRows)
		}
		batch := processedRows[offset:end]

		valueParts := make([]string, len(batch))
		for i := range batch {
			valueParts[i] = oneRowPlaceholders
		}

		query := fmt.Sprintf(
			"INSERT INTO %s (%s) VALUES %s",
			qualifyTable(tableName),
			quoteIdentifiers(columns),
			strings.Join(valueParts, ","),
		)

		args := make([]any, 0, len(batch)*len(columns))
		for _, vals := range batch {
			args = append(args, vals...)
		}

		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			tx.Rollback()
			return fmt.Errorf("%s: 写入数据失败 (offset=%d, batch=%d): %w", a.brand(), offset, len(batch), err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s: 提交事务失败: %w", a.brand(), err)
	}

	return nil
}

// ExecContext 执行原始 SQL 语句
func (a *Base) ExecContext(ctx context.Context, sqlText string) error {
	_, err := a.DB().ExecContext(ctx, sqlText)
	return err
}

// MapType 将源数据库的列类型映射为 MySQL 类型
func (a *Base) MapType(col types.ColumnMeta) string {
	return typeconv.ToMySQL(typeconv.Normalize(col.BaseType), col)
}

// scanRows 执行查询并按列名映射为 Row。
// MySQL 驱动对 TEXT/VARCHAR 返回 []byte，对 BLOB/BINARY 也返回 []byte。
// 直接 string(b) 会破坏 BLOB 中的非 UTF-8 字节（NULL 字节、二进制数据）。
// 安全方案：对 TEXT 类列转 string（便于 NormalizeTimeValue 等字符串处理），
// 对 BLOB/BINARY 列保留 []byte 原样传递给目标库驱动。
func (a *Base) scanRows(ctx context.Context, query string, args []any, cols []string) (result []types.Row, retErr error) {
	rows, err := a.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: 查询数据失败: %w", a.brand(), err)
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()

	// 获取列类型信息，区分文本和二进制列
	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return nil, fmt.Errorf("%s: 获取列类型失败: %w", a.brand(), err)
	}
	isBinary := make([]bool, len(cols))
	for i, ct := range colTypes {
		if i >= len(cols) {
			break
		}
		typeStr := strings.ToUpper(ct.DatabaseTypeName())
		// BLOB/BINARY/VARBINARY 等二进制类型保留 []byte
		isBinary[i] = strings.Contains(typeStr, "BLOB") ||
			strings.Contains(typeStr, "BINARY") ||
			strings.Contains(typeStr, "VARBINARY")
	}

	result = nil
	for rows.Next() {
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("%s: 读取数据失败: %w", a.brand(), err)
		}
		row := make(types.Row)
		for i, col := range cols {
			if b, ok := values[i].([]byte); ok {
				if isBinary[i] {
					// 二进制列保留 []byte，避免 string() 转换破坏非 UTF-8 字节
					row[col] = b
				} else {
					row[col] = string(b)
				}
			} else {
				row[col] = values[i]
			}
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: 遍历数据失败: %w", a.brand(), err)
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

// GetTriggers 获取 MySQL 触发器定义
func (a *Base) GetTriggers(ctx context.Context) ([]types.TriggerMeta, error) {
	rows, err := a.DB().QueryContext(ctx, `
		SELECT TRIGGER_NAME, EVENT_MANIPULATION, ACTION_TIMING, EVENT_OBJECT_TABLE,
		       ACTION_STATEMENT, ACTION_ORIENTATION
		FROM information_schema.TRIGGERS
		WHERE TRIGGER_SCHEMA = DATABASE()
		ORDER BY TRIGGER_NAME
	`)
	if err != nil {
		return nil, fmt.Errorf("%s: 查询触发器失败: %w", a.brand(), err)
	}
	defer rows.Close()

	var triggers []types.TriggerMeta
	for rows.Next() {
		var name, event, timing, table, body, orientation string
		if err := rows.Scan(&name, &event, &timing, &table, &body, &orientation); err != nil {
			return nil, fmt.Errorf("%s: 读取触发器失败: %w", a.brand(), err)
		}
		triggers = append(triggers, types.TriggerMeta{
			Name:       name,
			Event:      event,
			Timing:     timing,
			Table:      table,
			Body:       body,
			ForEachRow: orientation == "ROW",
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: 遍历触发器失败: %w", a.brand(), err)
	}
	return triggers, nil
}

// GetRoutines 获取 MySQL 存储过程和函数定义
func (a *Base) GetRoutines(ctx context.Context) ([]types.RoutineMeta, error) {
	rows, err := a.DB().QueryContext(ctx, `
		SELECT ROUTINE_NAME, ROUTINE_TYPE, ROUTINE_DEFINITION, DTD_IDENTIFIER
		FROM information_schema.ROUTINES
		WHERE ROUTINE_SCHEMA = DATABASE()
		ORDER BY ROUTINE_NAME
	`)
	if err != nil {
		return nil, fmt.Errorf("%s: 查询存储过程失败: %w", a.brand(), err)
	}
	defer rows.Close()

	var routines []types.RoutineMeta
	for rows.Next() {
		var name, rType string
		var body, returns sql.NullString
		if err := rows.Scan(&name, &rType, &body, &returns); err != nil {
			return nil, fmt.Errorf("%s: 读取存储过程失败: %w", a.brand(), err)
		}
		routine := types.RoutineMeta{
			Name: name,
			Type: strings.ToLower(rType),
		}
		if body.Valid {
			routine.Body = body.String
		}
		if returns.Valid {
			routine.Returns = returns.String
		}
		routines = append(routines, routine)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: 遍历存储过程失败: %w", a.brand(), err)
	}
	return routines, nil
}

// GenerateTriggerDDL 将触发器转换为目标方言的 DDL
func (a *Base) GenerateTriggerDDL(trigger types.TriggerMeta, targetDialect types.DatabaseType) (string, error) {
	switch targetDialect {
	case types.MySQL, types.MariaDB, types.TiDB, types.OceanBase, types.Dameng, types.PolarDB, types.Aurora:
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("CREATE TRIGGER `%s` %s %s ON `%s` FOR EACH ROW\n",
			escapeIdent(trigger.Name), trigger.Timing, trigger.Event, escapeIdent(trigger.Table)))
		sb.WriteString(trigger.Body)
		return sb.String(), nil
	case types.PostgreSQL, types.OpenGauss, types.KingbaseES, types.CockroachDB, types.TimescaleDB, types.SQLite:
		// PL/pgSQL 与 MySQL 触发器体语法差异大（变量引用、异常处理、 EXECUTE FUNCTION 机制），
		// SQLite 方言也不兼容（DELIMITER、DEFINER、变量声明均不同），
		// 拼接产物必然非法且会造成“已迁移”假象，明确拒绝比静默产出坏 SQL 更安全
		return "", fmt.Errorf("%s: 暂不支持将触发器自动转换为 %s 方言，请手动迁移（触发器 %s）", a.brand(), targetDialect, trigger.Name)
	default:
		return "", fmt.Errorf("%s: 不支持的目标方言 %s", a.brand(), targetDialect)
	}
}

// GenerateRoutineDDL 将存储过程/函数转换为目标方言的 DDL
func (a *Base) GenerateRoutineDDL(routine types.RoutineMeta, targetDialect types.DatabaseType) (string, error) {
	switch targetDialect {
	case types.MySQL, types.MariaDB, types.TiDB, types.OceanBase, types.Dameng, types.PolarDB, types.Aurora:
		if routine.Type == "function" {
			return fmt.Sprintf("CREATE FUNCTION `%s`() RETURNS %s\nBEGIN\n%s\nEND",
				escapeIdent(routine.Name), routine.Returns, routine.Body), nil
		}
		return fmt.Sprintf("CREATE PROCEDURE `%s`()\nBEGIN\n%s\nEND",
			escapeIdent(routine.Name), routine.Body), nil
	case types.PostgreSQL, types.OpenGauss, types.KingbaseES, types.CockroachDB, types.TimescaleDB, types.SQLite:
		// 同触发器：语法转换非拼接可实现，明确拒绝
		return "", fmt.Errorf("%s: 暂不支持将存储过程/函数自动转换为 %s 方言，请手动迁移（%s）", a.brand(), targetDialect, routine.Name)
	default:
		return "", fmt.Errorf("%s: 不支持的目标方言 %s", a.brand(), targetDialect)
	}
}

// uniqueFKName 生成库级唯一的外键约束名。
// MySQL 约束名作用域是整个库：迁移前备份会把旧表（连同旧约束名）
// 重命名留在同库，重跑迁移若沿用源库约束名必然 Error 1826 重名。
// 保留源名前缀（可追溯），追加 4 字节随机后缀；基础名超长截断（限 64）。
func uniqueFKName(sourceName, tableName, refTable string) string {
	base := sourceName
	if base == "" {
		_, bareTable := types.SplitQualified(tableName)
		_, bareRef := types.SplitQualified(refTable)
		base = fmt.Sprintf("FK_%s_%s", bareTable, bareRef)
	}
	if len(base) > 50 {
		base = base[:50]
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s_%x", base, b)
}

// 之前 MySQL 目标库直接丢弃源库外键（保真度丢失）；启用延后添加后外键得以完整迁移。
// 注意：MySQL 外键约束名在【库级】唯一（备份表 RENAME 后仍携带旧约束名存活），
// 因此必须加随机后缀避免重跑迁移时 Error 1826 重名冲突。
func (a *Base) GenerateAddForeignKeyDDL(tableName string, fk types.ForeignKeyMeta) (string, error) {
	fkName := uniqueFKName(fk.Name, tableName, fk.RefTable)
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT `%s` FOREIGN KEY (",
		qualifyTable(tableName), escapeIdent(fkName)))
	for i, c := range fk.Columns {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(fmt.Sprintf("`%s`", escapeIdent(c)))
	}
	sb.WriteString(fmt.Sprintf(") REFERENCES %s (", qualifyTable(fk.RefTable)))
	for i, c := range fk.RefColumns {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(fmt.Sprintf("`%s`", escapeIdent(c)))
	}
	sb.WriteString(")")
	if fk.OnDelete != "" && !strings.EqualFold(fk.OnDelete, "no_action") {
		sb.WriteString(" ON DELETE " + strings.ToUpper(fk.OnDelete))
	}
	if fk.OnUpdate != "" && !strings.EqualFold(fk.OnUpdate, "no_action") {
		sb.WriteString(" ON UPDATE " + strings.ToUpper(fk.OnUpdate))
	}
	return sb.String(), nil
}

// escapeIdent 转义 MySQL 标识符，防止 SQL 注入
// qualifyTable 生成反引号包裹的表名片段，支持 "schema.table" 限定名
// （Schema 映射场景由 orchestrator 传入；未配置映射时为普通表名）
func qualifyTable(name string) string {
	schema, table := types.SplitQualified(name)
	if schema == "" {
		return "`" + escapeIdent(table) + "`"
	}
	return "`" + escapeIdent(schema) + "`.`" + escapeIdent(table) + "`"
}

func escapeIdent(name string) string {
	return strings.ReplaceAll(name, "`", "``")
}

// ReadDataByPhysicalRowID 基于 MySQL 窗口函数的伪行号游标分页。
// MySQL 没有 Oracle ROWID / PG ctid / MSSQL %%physloc%% 这样的物理行标识符，
// 但 MySQL 8.0+ 支持 ROW_NUMBER() 窗口函数，可以用行号做游标分页。
//
// 已知限制：窗口 ORDER BY (SELECT NULL) 为常量排序，行号分配依赖引擎按
// 聚簇索引顺序扫描（InnoDB 对无主键表使用内部 rowid 单调递增的
// GEN_CLUST_INDEX，静态表下跨批次一致）。无法用全列排序替代：
// 每批都会引入 O(N log N) filesort，且完全重复行组之间顺序仍不确定。
// 无主键表建议优先建主键/唯一索引走 keyset 路径；编排器在回退
// OFFSET/行号路径时已有漏行/重复行风险告警。
// 返回的每行包含 _physrowid 列存储行号，编排器用它推进游标并在写入前移除。
func (a *Base) ReadDataByPhysicalRowID(ctx context.Context, tableName string, lastRowID any, limit int) (result []types.Row, retErr error) {
	if limit <= 0 {
		return []types.Row{}, nil
	}
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("%s: 获取表结构失败: %w", a.brand(), err)
	}
	cols := schemaColumnNames(schema)
	if len(cols) == 0 {
		return nil, fmt.Errorf("%s: 表 %s 无可读列", a.brand(), tableName)
	}

	colList := quoteIdentifiers(cols)
	// 使用 CTE + ROW_NUMBER() 生成查询内行号分页（并非数据库持久物理行ID）。
	// 行号从 1 开始，lastRowID 是上一批末行的行号；依赖源表在分页期间不发生写入、重建，
	// 且数据库重复执行时保持一致的扫描顺序，因此只能作为无主键表的尽力而为方案。
	var query string
	var args []any
	if lastRowID != nil {
		query = fmt.Sprintf(
			"WITH numbered AS ("+
				"SELECT %s, ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) AS rn "+
				"FROM %s"+
				") SELECT *, rn AS _physrowid FROM numbered WHERE rn > ? ORDER BY rn LIMIT ?",
			colList, qualifyTable(tableName))
		args = append(args, lastRowID, limit)
	} else {
		query = fmt.Sprintf(
			"WITH numbered AS ("+
				"SELECT %s, ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) AS rn "+
				"FROM %s"+
				") SELECT *, rn AS _physrowid FROM numbered ORDER BY rn LIMIT ?",
			colList, qualifyTable(tableName))
		args = append(args, limit)
	}

	// 使用动态列扫描（CTE 会返回 colList + rn + _physrowid）
	rows, err := a.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: 查询数据失败: %w", a.brand(), err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("%s: 关闭物理行ID查询结果失败: %w", a.brand(), closeErr))
		}
	}()

	colNames, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("%s: 获取列名失败: %w", a.brand(), err)
	}

	// 二进制安全逻辑：区分 BLOB 和 TEXT 列
	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return nil, fmt.Errorf("%s: 获取列类型失败: %w", a.brand(), err)
	}
	isBinary := make([]bool, len(colNames))
	for i, ct := range colTypes {
		if i >= len(colNames) {
			break
		}
		typeStr := strings.ToUpper(ct.DatabaseTypeName())
		isBinary[i] = strings.Contains(typeStr, "BLOB") ||
			strings.Contains(typeStr, "BINARY") ||
			strings.Contains(typeStr, "VARBINARY")
	}

	for rows.Next() {
		values := make([]any, len(colNames))
		ptrs := make([]any, len(colNames))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("%s: 读取数据失败: %w", a.brand(), err)
		}
		row := make(types.Row)
		for i, col := range colNames {
			if b, ok := values[i].([]byte); ok {
				if isBinary[i] {
					row[col] = b
				} else {
					row[col] = string(b)
				}
			} else {
				row[col] = values[i]
			}
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: 遍历数据失败: %w", a.brand(), err)
	}
	return result, nil
}

// escapeSingleQuote 转义单引号
func escapeSingleQuote(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

// quoteIdentifiers 给列名加反引号
func quoteIdentifiers(cols []string) string {
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = fmt.Sprintf("`%s`", escapeIdent(c))
	}
	return strings.Join(quoted, ", ")
}
