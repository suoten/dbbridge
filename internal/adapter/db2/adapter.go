// Package db2 registers IBM Db2 adapter.
//
// IBM Db2 is an enterprise-grade relational database. Since there is no pure Go
// driver for Db2 (official go_ibm_db requires CGO + DB2 client libraries), this
// adapter uses the database/sql standard interface with driver name "go_ibm_db"
// loaded at runtime (users need to install the driver themselves).
// Type mapping uses the typeconv neutral type system.
package db2

import (
	"context"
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
)

// Adapter Db2 database adapter
type Adapter struct {
	lifecycleMu sync.Mutex
	dbMu        sync.RWMutex
	db          *sql.DB
	brand      string
	tablespace string // 目标表空间（CREATE TABLE ... IN "ts"）
}

// SetTablespace 设置目标表空间（orchestrator 在连接后调用一次，无并发竞争）
func (a *Adapter) SetTablespace(tablespace string) error {
	a.tablespace = tablespace
	return nil
}

func init() {
	types.RegisterAdapter(types.Db2, func() types.DatabaseAdapter {
		return &Adapter{brand: "IBM Db2"}
	})
}

func (a *Adapter) Connect(ctx context.Context, config types.ConnectionConfig) error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()

	port := config.Port
	if port == 0 {
		port = 50000
	}
	dsn := fmt.Sprintf("DATABASE=%s;HOSTNAME=%s;PORT=%d;PROTOCOL=TCPIP;UID=%s;PWD=%s;",
		config.Database, config.Host, port, config.Username, config.Password)
	db, err := sql.Open("go_ibm_db", dsn)
	if err != nil {
		return fmt.Errorf("IBM Db2: open database failed: %w", err)
	}
	db.SetMaxOpenConns(10)
	if err := db.PingContext(ctx); err != nil {
		return errors.Join(
			fmt.Errorf("IBM Db2: connect failed: %w", err),
			wrapDb2CloseError(db.Close(), "close uninstalled connection pool failed"),
		)
	}
	return a.installConnectionPool(db)
}

// DB returns the current database connection pool.
func (a *Adapter) DB() *sql.DB {
	a.dbMu.RLock()
	defer a.dbMu.RUnlock()
	return a.db
}

// installConnectionPool replaces the active pool while lifecycleMu is held.
func (a *Adapter) installConnectionPool(db *sql.DB) error {
	a.dbMu.Lock()
	defer a.dbMu.Unlock()

	if a.db != nil {
		if err := a.DB().Close(); err != nil {
			a.db = nil
			return errors.Join(
				fmt.Errorf("IBM Db2: close old connection pool failed: %w", err),
				wrapDb2CloseError(db.Close(), "close uninstalled connection pool failed"),
			)
		}
	}
	a.db = db
	return nil
}

func wrapDb2CloseError(err error, message string) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("IBM Db2: %s: %w", message, err)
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
		return fmt.Errorf("IBM Db2: close connection pool failed: %w", err)
	}
	return nil
}

func (a *Adapter) GetVersion(ctx context.Context) (string, error) {
	var version string
	err := a.DB().QueryRowContext(ctx, "SELECT SERVICE_LEVEL FROM TABLE(SYSPROC.ENV_GET_INST_INFO()) AS T").Scan(&version)
	if err != nil {
		return "", fmt.Errorf("IBM Db2: get version failed: %w", err)
	}
	return "IBM Db2 " + version, nil
}

func (a *Adapter) GetTables(ctx context.Context) ([]types.TableMeta, error) {
	rows, err := a.DB().QueryContext(ctx, `
		SELECT TABNAME, REMARKS
		FROM SYSCAT.TABLES
		WHERE TABSCHEMA = CURRENT SCHEMA AND TYPE = 'T'
		ORDER BY TABNAME
	`)
	if err != nil {
		return nil, fmt.Errorf("IBM Db2: query tables failed: %w", err)
	}
	defer rows.Close()

	var tables []types.TableMeta
	for rows.Next() {
		var name string
		var remarks sql.NullString
		if err := rows.Scan(&name, &remarks); err != nil {
			return nil, fmt.Errorf("IBM Db2: scan table info failed: %w", err)
		}
		tables = append(tables, types.TableMeta{Name: name, Comment: remarks.String})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("IBM Db2: iterate tables failed: %w", err)
	}
	return tables, nil
}

func (a *Adapter) GetTableSchema(ctx context.Context, tableName string) (types.TableSchema, error) {
	schemaName, table := types.SplitQualified(tableName)
	schema := types.TableSchema{Name: tableName}

	// schemaFilter：未指定 schema 时用当前模式，否则用指定模式（统一转大写比较）
	schemaFilter := "TABSCHEMA = CASE WHEN ? = '' THEN CURRENT SCHEMA ELSE UPPER(?) END"
	schemaArgs := []any{schemaName, schemaName}

	rows, err := a.DB().QueryContext(ctx, `
		SELECT COLNAME, TYPENAME, LENGTH, SCALE, NULLS, DEFAULT, COLNO, GENERATED
		FROM SYSCAT.COLUMNS
		WHERE TABNAME = UPPER(?) AND `+schemaFilter+`
		ORDER BY COLNO
	`, append([]any{table}, schemaArgs...)...)
	if err != nil {
		return schema, fmt.Errorf("IBM Db2: query columns failed: %w", err)
	}
	defer rows.Close()

	var columns []types.ColumnMeta
	for rows.Next() {
		var name, dataType, nullable string
		var length, scale sql.NullInt64
		var defVal sql.NullString
		var colNo sql.NullInt64
		var generated string
		if err := rows.Scan(&name, &dataType, &length, &scale, &nullable, &defVal, &colNo, &generated); err != nil {
			return schema, fmt.Errorf("IBM Db2: scan column failed: %w", err)
		}
		col := types.ColumnMeta{
			Name:      name,
			DataType:  dataType,
			BaseType:  strings.ToUpper(dataType),
			Nullable:  nullable == "Y",
			Generated: generated == "Y",
		}
		if length.Valid {
			l := int(length.Int64)
			col.Length = &l
		}
		if scale.Valid {
			s := int(scale.Int64)
			col.Scale = &s
		}
		if defVal.Valid && defVal.String != "" {
			val := strings.TrimSpace(defVal.String)
			col.DefaultValue = &val
		}
		columns = append(columns, col)
	}
	if err := rows.Err(); err != nil {
		return schema, fmt.Errorf("IBM Db2: iterate columns failed: %w", err)
	}
	schema.Columns = columns

	// Primary key
	pkRows, err := a.DB().QueryContext(ctx, `
		SELECT COLNAME
		FROM SYSCAT.KEYCOLUSE
		WHERE TABNAME = UPPER(?) AND `+schemaFilter+`
		ORDER BY COLSEQ
	`, append([]any{table}, schemaArgs...)...)
	if err != nil {
		return schema, fmt.Errorf("IBM Db2: query primary key metadata failed: %w", err)
	}
	var pkCols []string
	for pkRows.Next() {
		var colName string
		if err := pkRows.Scan(&colName); err != nil {
			return schema, errors.Join(fmt.Errorf("IBM Db2: scan primary key metadata failed: %w", err), pkRows.Close())
		}
		pkCols = append(pkCols, colName)
	}
	if err := pkRows.Err(); err != nil {
		return schema, errors.Join(fmt.Errorf("IBM Db2: iterate primary key metadata failed: %w", err), pkRows.Close())
	}
	if err := pkRows.Close(); err != nil {
		return schema, fmt.Errorf("IBM Db2: close primary key metadata failed: %w", err)
	}
	if len(pkCols) > 0 {
		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name: "PRIMARY", Columns: pkCols, IsUnique: true, IsPrimary: true,
		})
		for i := range schema.Columns {
			for _, pk := range pkCols {
				if strings.EqualFold(schema.Columns[i].Name, pk) {
					schema.Columns[i].IsPrimaryKey = true
				}
			}
		}
	}

	// 获取二级索引（SYSCAT.INDEXES + SYSCAT.INDEXCOLUSE）
	idxRows, err := a.DB().QueryContext(ctx, `
		SELECT i.INDNAME, ic.COLNAME, i.UNIQUERULE
		FROM SYSCAT.INDEXES i
		JOIN SYSCAT.INDEXCOLUSE ic ON i.INDSCHEMA = ic.INDSCHEMA AND i.INDNAME = ic.INDNAME
		WHERE i.TABNAME = UPPER(?) AND i.TABSCHEMA = CASE WHEN ? = '' THEN CURRENT SCHEMA ELSE UPPER(?) END
		AND i.INDNAME NOT IN (
			SELECT CONSTNAME FROM SYSCAT.REFERENCES
			WHERE TABNAME = i.TABNAME
		)
		AND i.UNIQUERULE != 'P'
		ORDER BY i.INDNAME, ic.COLSEQ
	`, table, schemaName, schemaName)
	if err != nil {
		return schema, fmt.Errorf("IBM Db2: query secondary index metadata failed: %w", err)
	}
	idxMap := make(map[string]*types.IndexMeta)
	var idxOrder []string
	for idxRows.Next() {
		var idxName, colName, uniqueness string
		if err := idxRows.Scan(&idxName, &colName, &uniqueness); err != nil {
			return schema, errors.Join(fmt.Errorf("IBM Db2: scan secondary index metadata failed: %w", err), idxRows.Close())
		}
		if _, ok := idxMap[idxName]; !ok {
			idxMap[idxName] = &types.IndexMeta{
				Name: idxName, IsUnique: uniqueness == "U",
			}
			idxOrder = append(idxOrder, idxName)
		}
		idxMap[idxName].Columns = append(idxMap[idxName].Columns, colName)
	}
	if err := idxRows.Err(); err != nil {
		return schema, errors.Join(fmt.Errorf("IBM Db2: iterate secondary index metadata failed: %w", err), idxRows.Close())
	}
	if err := idxRows.Close(); err != nil {
		return schema, fmt.Errorf("IBM Db2: close secondary index metadata failed: %w", err)
	}
	for _, name := range idxOrder {
		schema.Indexes = append(schema.Indexes, *idxMap[name])
	}
	// 获取外键
	fkRows, err := a.DB().QueryContext(ctx, `
		SELECT r.CONSTNAME, k.COLNAME, r.REFTABNAME, rk.COLNAME,
		       r.DELETERULE, r.UPDATERULE
		FROM SYSCAT.REFERENCES r
		JOIN SYSCAT.KEYCOLUSE k ON r.CONSTNAME = k.CONSTNAME AND r.TABSCHEMA = k.TABSCHEMA AND r.TABNAME = k.TABNAME
		JOIN SYSCAT.KEYCOLUSE rk ON r.REFCONSTNAME = rk.CONSTNAME AND r.REFTABSCHEMA = rk.TABSCHEMA AND r.REFTABNAME = rk.TABNAME
		WHERE r.TABNAME = UPPER(?) AND r.TABSCHEMA = CASE WHEN ? = '' THEN CURRENT SCHEMA ELSE UPPER(?) END
		ORDER BY r.CONSTNAME, k.COLSEQ
	`, table, schemaName, schemaName)
	if err != nil {
		return schema, fmt.Errorf("IBM Db2: query foreign key metadata failed: %w", err)
	}
	fkMap := make(map[string]*types.ForeignKeyMeta)
	var fkOrder []string
	for fkRows.Next() {
		var cname, colName, refTable, refCol string
		var onDel, onUpd sql.NullString
		if err := fkRows.Scan(&cname, &colName, &refTable, &refCol, &onDel, &onUpd); err != nil {
			return schema, errors.Join(fmt.Errorf("IBM Db2: scan foreign key metadata failed: %w", err), fkRows.Close())
		}
		if _, ok := fkMap[cname]; !ok {
			fk := &types.ForeignKeyMeta{Name: cname, RefTable: refTable}
			if onDel.Valid {
				fk.OnDelete = strings.ToLower(onDel.String)
			}
			if onUpd.Valid {
				fk.OnUpdate = strings.ToLower(onUpd.String)
			}
			fkMap[cname] = fk
			fkOrder = append(fkOrder, cname)
		}
		fkMap[cname].Columns = append(fkMap[cname].Columns, colName)
		fkMap[cname].RefColumns = append(fkMap[cname].RefColumns, refCol)
	}
	if err := fkRows.Err(); err != nil {
		return schema, errors.Join(fmt.Errorf("IBM Db2: iterate foreign key metadata failed: %w", err), fkRows.Close())
	}
	if err := fkRows.Close(); err != nil {
		return schema, fmt.Errorf("IBM Db2: close foreign key metadata failed: %w", err)
	}
	for _, name := range fkOrder {
		schema.ForeignKeys = append(schema.ForeignKeys, *fkMap[name])
	}
	// 获取 CHECK 约束
	checkRows, err := a.DB().QueryContext(ctx, `
		SELECT c.CONSTNAME, c.TEXT
		FROM SYSCAT.CHECKS c
		WHERE c.TABNAME = UPPER(?) AND c.TABSCHEMA = CASE WHEN ? = '' THEN CURRENT SCHEMA ELSE UPPER(?) END
		ORDER BY c.CONSTNAME
	`, table, schemaName, schemaName)
	if err != nil {
		return schema, fmt.Errorf("IBM Db2: query CHECK constraint metadata failed: %w", err)
	}
	for checkRows.Next() {
		var name string
		var def sql.NullString
		if err := checkRows.Scan(&name, &def); err != nil {
			return schema, errors.Join(fmt.Errorf("IBM Db2: scan CHECK constraint metadata failed: %w", err), checkRows.Close())
		}
		if def.Valid {
			schema.Checks = append(schema.Checks, types.CheckMeta{
				Name:       name,
				Definition: def.String,
			})
		}
	}
	if err := checkRows.Err(); err != nil {
		return schema, errors.Join(fmt.Errorf("IBM Db2: iterate CHECK constraint metadata failed: %w", err), checkRows.Close())
	}
	if err := checkRows.Close(); err != nil {
		return schema, fmt.Errorf("IBM Db2: close CHECK constraint metadata failed: %w", err)
	}

	return schema, nil
}

func (a *Adapter) GetRowCount(ctx context.Context, tableName string) (int64, error) {
	var count int64
	err := a.DB().QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s`, qualifyTable(tableName))).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("IBM Db2: get row count failed: %w", err)
	}
	return count, nil
}

func (a *Adapter) TableExists(ctx context.Context, tableName string) (bool, error) {
	schemaName, table := types.SplitQualified(tableName)
	var count int
	err := a.DB().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM SYSCAT.TABLES
		WHERE TABNAME = UPPER(?) AND TABSCHEMA = CASE WHEN ? = '' THEN CURRENT SCHEMA ELSE UPPER(?) END AND TYPE = 'T'
	`, table, schemaName, schemaName).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("IBM Db2: check table exists failed: %w", err)
	}
	return count > 0, nil
}

func (a *Adapter) BackupTable(ctx context.Context, tableName string) (string, error) {
	// 备份表名取裸表名（避免限定名中的点号混入标识符）；RENAME 后留在原 schema
	_, bareTable := types.SplitQualified(tableName)
	backupName := fmt.Sprintf("_bak_%s_%s", bareTable, time.Now().Format("20060102_150405"))
	// Db2 RENAME TABLE 目标侧不能带 schema（重命名后留在原 schema）
	_, err := a.DB().ExecContext(ctx, fmt.Sprintf(`RENAME TABLE %s TO "%s"`, qualifyTable(tableName), escapeIdent(backupName)))
	if err != nil {
		return "", fmt.Errorf("IBM Db2: backup table failed: %w", err)
	}
	qualifiedBackup := tableName
	if schemaName, _ := types.SplitQualified(tableName); schemaName != "" {
		qualifiedBackup = schemaName + "." + backupName
	}
	return qualifiedBackup, nil
}
func (a *Adapter) RestoreFromBackup(ctx context.Context, backupName, originalName string) error {
	if backupName == originalName {
		return fmt.Errorf("IBM Db2: backup table and restore target must be different: %q", originalName)
	}
	backupSchema, _ := types.SplitQualified(backupName)
	targetSchema, _ := types.SplitQualified(originalName)
	if !strings.EqualFold(backupSchema, targetSchema) {
		return fmt.Errorf("IBM Db2: backup table %s and restore target %s must be in the same schema", backupName, originalName)
	}

	rollbackBare := db2RollbackTableName(originalName)
	rollbackName := rollbackBare
	if targetSchema != "" {
		rollbackName = targetSchema + "." + rollbackBare
	}
	rollbackExists, err := a.TableExists(ctx, rollbackName)
	if err != nil {
		return fmt.Errorf("IBM Db2: check recovery table %s failed: %w", rollbackName, err)
	}

	backupExists, err := a.TableExists(ctx, backupName)
	if err != nil {
		return fmt.Errorf("IBM Db2: check backup table %s failed: %w", backupName, err)
	}
	if !backupExists {
		if rollbackExists {
			return fmt.Errorf("IBM Db2: backup table %s is missing but recovery table %s remains; inspect target %s before retrying or removing the recovery table", backupName, rollbackName, originalName)
		}
		return fmt.Errorf("IBM Db2: backup table %s does not exist; target %s was not changed", backupName, originalName)
	}

	targetExists, err := a.TableExists(ctx, originalName)
	if err != nil {
		return fmt.Errorf("IBM Db2: check restore target %s failed: %w", originalName, err)
	}
	if rollbackExists && targetExists {
		return fmt.Errorf("IBM Db2: recovery table %s and target %s both exist; refusing to overwrite either table during recovery", rollbackName, originalName)
	}

	if targetExists {
		if _, err := a.DB().ExecContext(ctx, fmt.Sprintf(`RENAME TABLE %s TO "%s"`, qualifyTable(originalName), escapeIdent(rollbackBare))); err != nil {
			return fmt.Errorf("IBM Db2: preserve existing target %s before restore failed: %w", originalName, err)
		}
		rollbackExists = true
	}

	if _, err := a.DB().ExecContext(ctx, fmt.Sprintf(`RENAME TABLE %s TO "%s"`, qualifyTable(backupName), escapeIdent(qualifyBare(originalName)))); err != nil {
		if rollbackExists {
			// The caller may have cancelled after the original table was renamed.
			// Do not let that cancellation prevent the bounded rollback attempt.
			restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, restoreErr := a.DB().ExecContext(restoreCtx, fmt.Sprintf(`RENAME TABLE %s TO "%s"`, qualifyTable(rollbackName), escapeIdent(qualifyBare(originalName))))
			cancel()
			if restoreErr != nil {
				return errors.Join(
					fmt.Errorf("IBM Db2: promote backup %s failed: %w", backupName, err),
					fmt.Errorf("IBM Db2: restoring previous target also failed: %w; previous target remains at %s", restoreErr, rollbackName),
				)
			}
		}
		return fmt.Errorf("IBM Db2: promote backup %s to %s failed; previous target was preserved: %w", backupName, originalName, err)
	}

	if rollbackExists {
		if _, err := a.DB().ExecContext(ctx, fmt.Sprintf(`DROP TABLE %s`, qualifyTable(rollbackName))); err != nil {
			return &types.RestoreCommittedError{Err: fmt.Errorf("IBM Db2: restore succeeded, but previous target cleanup failed; previous target remains at %s: %w", rollbackName, err)}
		}
	}
	return nil
}

func db2RollbackTableName(originalName string) string {
	sum := sha256.Sum256([]byte(strings.ToUpper(strings.TrimSpace(originalName))))
	return fmt.Sprintf("DBB_RC_%x", sum[:8])
}

func (a *Adapter) DropBackup(ctx context.Context, backupName string) error {
	_, err := a.DB().ExecContext(ctx, fmt.Sprintf(`DROP TABLE %s`, qualifyTable(backupName)))
	if err != nil {
		return fmt.Errorf("IBM Db2: drop backup table failed: %w", err)
	}
	return nil
}

func (a *Adapter) GenerateCreateTableDDL(table types.TableSchema) (string, error) {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf(`CREATE TABLE %s (
`, qualifyTable(table.Name)))

	for i, col := range table.Columns {
		if i > 0 {
			sb.WriteString(",\n")
		}
		sb.WriteString("  ")
		sb.WriteString(fmt.Sprintf(`"%s" `, escapeIdent(col.Name)))
		sb.WriteString(a.MapType(col))
		if !col.Nullable && !col.Generated {
			sb.WriteString(" NOT NULL")
		}
		if col.DefaultValue != nil && *col.DefaultValue != "" && !col.AutoIncrement && !col.Generated {
			if quoted := typeconv.FormatDefault(*col.DefaultValue); quoted != "" {
				sb.WriteString(" DEFAULT " + quoted)
			}
		}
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
			sb.WriteString(fmt.Sprintf(`"%s"`, escapeIdent(c)))
		}
		sb.WriteString(")")
	}

	// CHECK 约束
	for _, ck := range table.Checks {
		sb.WriteString(",\n")
		def := ck.Definition
		if !strings.HasPrefix(strings.TrimSpace(def), "(") {
			def = "(" + def + ")"
		}
		sb.WriteString(fmt.Sprintf("  CONSTRAINT \"%s\" CHECK %s", escapeIdent(ck.Name), def))
	}

	sb.WriteString("\n)")
	// 目标表空间（Db2: IN 子句，连接后由 SetTablespace 配置）
	if a.tablespace != "" {
		sb.WriteString(fmt.Sprintf(" IN \"%s\"", escapeIdent(a.tablespace)))
	}

	// 二级索引（非主键索引）：Db2 需单独 CREATE INDEX 语句
	for _, idx := range table.Indexes {
		if idx.IsPrimary {
			continue
		}
		// sqlite_autoindex_<table>_<n> 是 SQLite 源库内部索引名，目标库应使用语义化名称
		idxName := idx.Name
		if strings.HasPrefix(idxName, "sqlite_autoindex_") {
			idxName = fmt.Sprintf("idx_%s_%s", table.Name, strings.Join(idx.Columns, "_"))
		}
		// Db2 标识符最长 128 字节
		if len(idxName) > 128 {
			idxName = idxName[:128]
		}
		sb.WriteString(";\n")
		if idx.IsUnique {
			sb.WriteString(fmt.Sprintf(`CREATE UNIQUE INDEX "%s" ON %s (`, escapeIdent(idxName), qualifyTable(table.Name)))
		} else {
			sb.WriteString(fmt.Sprintf(`CREATE INDEX "%s" ON %s (`, escapeIdent(idxName), qualifyTable(table.Name)))
		}
		for i, c := range idx.Columns {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(fmt.Sprintf(`"%s"`, escapeIdent(c)))
		}
		sb.WriteString(")")
	}

	return sb.String(), nil
}

func (a *Adapter) GenerateDropTableDDL(tableName string) (string, error) {
	return fmt.Sprintf(`DROP TABLE %s`, qualifyTable(tableName)), nil
}

func (a *Adapter) ReadData(ctx context.Context, tableName string, offset, limit int) ([]types.Row, error) {
	if _, err := pagination.OffsetFetchLimit(offset, limit); err != nil {
		return nil, fmt.Errorf("IBM Db2: 分页参数无效: %w", err)
	}
	if limit <= 0 {
		return []types.Row{}, nil
	}
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("IBM Db2: get schema failed: %w", err)
	}
	cols := schemaColumnNames(schema)
	// Db2 语法: OFFSET n ROWS FETCH NEXT m ROWS ONLY（OFFSET 在 FETCH 之前）
	query := fmt.Sprintf(`SELECT * FROM %s OFFSET %d ROWS FETCH FIRST %d ROWS ONLY`, qualifyTable(tableName), offset, limit)
	return a.scanRows(ctx, query, nil, cols)
}

func (a *Adapter) ReadDataKeyset(ctx context.Context, tableName, keyColumn string, lastKey any, limit int) ([]types.Row, error) {
	if limit <= 0 {
		return []types.Row{}, nil
	}
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("IBM Db2: get schema failed: %w", err)
	}
	cols := schemaColumnNames(schema)
	query := fmt.Sprintf(`SELECT * FROM %s`, qualifyTable(tableName))
	var args []any
	if lastKey != nil {
		query += fmt.Sprintf(` WHERE "%s" > ?`, escapeIdent(keyColumn))
		args = append(args, lastKey)
	}
	query += fmt.Sprintf(` ORDER BY "%s" ASC FETCH FIRST %d ROWS ONLY`, escapeIdent(keyColumn), limit)
	return a.scanRows(ctx, query, args, cols)
}

// WriteData 批量写入数据（多值 INSERT + 事务保证批次原子性）
// 使用 VALUES (?,?),(?,?),... 多值 INSERT 替代逐行 ExecContext，
// 大幅减少网络往返。Db2 参数上限较高，每批限制 500 行。
func (a *Adapter) WriteData(ctx context.Context, tableName string, columns []string, rows []types.Row) error {
	if len(rows) == 0 {
		return nil
	}

	// 预处理 time.Time 值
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
		return fmt.Errorf("IBM Db2: begin tx failed: %w", err)
	}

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

		query := fmt.Sprintf(`INSERT INTO %s (%s) VALUES %s`,
			qualifyTable(tableName), quoteIdentifiers(columns), strings.Join(valueParts, ","))

		args := make([]any, 0, len(batch)*len(columns))
		for _, vals := range batch {
			args = append(args, vals...)
		}

		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			tx.Rollback()
			return fmt.Errorf("IBM Db2: write data failed (offset=%d, batch=%d): %w", offset, len(batch), err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("IBM Db2: commit tx failed: %w", err)
	}
	return nil
}

func (a *Adapter) ExecContext(ctx context.Context, sqlText string) error {
	_, err := a.DB().ExecContext(ctx, sqlText)
	return err
}

func (a *Adapter) MapType(col types.ColumnMeta) string {
	return typeconv.ToDb2(typeconv.Normalize(col.BaseType), col)
}

func (a *Adapter) GetTriggers(ctx context.Context) ([]types.TriggerMeta, error) {
	rows, err := a.DB().QueryContext(ctx, `
		SELECT TRIGNAME, TRIGEVENT, TRIGTIME, TABNAME, TEXT
		FROM SYSCAT.TRIGGERS
		WHERE TABSCHEMA = CURRENT SCHEMA
		ORDER BY TRIGNAME
	`)
	if err != nil {
		return nil, fmt.Errorf("IBM Db2: query triggers failed: %w", err)
	}
	defer rows.Close()

	var triggers []types.TriggerMeta
	for rows.Next() {
		var name, event, timing, table string
		var body sql.NullString
		if err := rows.Scan(&name, &event, &timing, &table, &body); err != nil {
			return nil, fmt.Errorf("IBM Db2: scan trigger failed: %w", err)
		}
		triggers = append(triggers, types.TriggerMeta{
			Name: name, Event: event, Timing: timing, Table: table, Body: body.String,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("IBM Db2: iterate triggers failed: %w", err)
	}
	return triggers, nil
}

func (a *Adapter) GetRoutines(ctx context.Context) ([]types.RoutineMeta, error) {
	rows, err := a.DB().QueryContext(ctx, `
		SELECT ROUTINENAME, ROUTINETYPE
		FROM SYSCAT.ROUTINES
		WHERE ROUTINESCHEMA = CURRENT SCHEMA
		ORDER BY ROUTINENAME
	`)
	if err != nil {
		return nil, fmt.Errorf("IBM Db2: query routines failed: %w", err)
	}
	defer rows.Close()

	var routines []types.RoutineMeta
	for rows.Next() {
		var name, rType string
		if err := rows.Scan(&name, &rType); err != nil {
			return nil, fmt.Errorf("IBM Db2: scan routine failed: %w", err)
		}
		routines = append(routines, types.RoutineMeta{
			Name: name, Type: strings.ToLower(rType),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("IBM Db2: iterate routines failed: %w", err)
	}
	return routines, nil
}

func (a *Adapter) GenerateTriggerDDL(trigger types.TriggerMeta, targetDialect types.DatabaseType) (string, error) {
	switch targetDialect {
	case types.Db2:
		return trigger.Body, nil
	default:
		return "", fmt.Errorf("IBM Db2: trigger auto-conversion to %s not supported", targetDialect)
	}
}

func (a *Adapter) GenerateRoutineDDL(routine types.RoutineMeta, targetDialect types.DatabaseType) (string, error) {
	switch targetDialect {
	case types.Db2:
		return routine.Body, nil
	default:
		return "", fmt.Errorf("IBM Db2: routine auto-conversion to %s not supported", targetDialect)
	}
}

func (a *Adapter) scanRows(ctx context.Context, query string, args []any, cols []string) ([]types.Row, error) {
	rows, err := a.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("IBM Db2: query data failed: %w", err)
	}
	defer rows.Close()

	// 获取列类型信息，区分文本和二进制列
	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return nil, fmt.Errorf("IBM Db2: get column types failed: %w", err)
	}
	isBinary := make([]bool, len(cols))
	for i, ct := range colTypes {
		if i >= len(cols) {
			break
		}
		typeStr := strings.ToUpper(ct.DatabaseTypeName())
		isBinary[i] = strings.Contains(typeStr, "BLOB") ||
			strings.Contains(typeStr, "BINARY") ||
			strings.Contains(typeStr, "VARBINARY")
	}

	var result []types.Row
	for rows.Next() {
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("IBM Db2: scan data failed: %w", err)
		}
		row := make(types.Row)
		for i, col := range cols {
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
		return nil, fmt.Errorf("IBM Db2: iterate data failed: %w", err)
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
		quoted[i] = fmt.Sprintf(`"%s"`, escapeIdent(c))
	}
	return strings.Join(quoted, ", ")
}

// escapeIdent 转义 Db2 标识符中的双引号
func escapeIdent(name string) string {
	return strings.ReplaceAll(name, `"`, `""`)
}

// ReadDataByPhysicalRowID 基于 Db2 RID() 的物理行游标分页。
// Db2 没有可直接查询的 ROWID 伪列，但 Db2 9.7+ 提供 RID(t) 函数，
// 返回 BIGINT 类型的物理行标识（即使无主键也可用）。
//
// 防回归：不能用 ROW_NUMBER() OVER (ORDER BY 常量) 造行号——常量排序
// 下行号分配由访问计划决定、跨批次不确定，第一批与第二批的行号可能
// 对应不同物理行，游标推进后造成重复/静默丢数据且误报迁移完成。
// RID() 返回 BIGINT，Go 侧 int64 直接回传比较参数，类型往返无损。
// 返回的每行包含 _physrowid 列，编排器用它推进游标并在写入前移除。
func (a *Adapter) ReadDataByPhysicalRowID(ctx context.Context, tableName string, lastRowID any, limit int) ([]types.Row, error) {
	if limit <= 0 {
		return []types.Row{}, nil
	}
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("IBM Db2: 获取表结构失败: %w", err)
	}
	cols := schemaColumnNames(schema)
	if len(cols) == 0 {
		return nil, fmt.Errorf("IBM Db2: 表 %s 无可读列", tableName)
	}

	colList := quoteIdentifiers(cols)
	query := buildPhysicalRowIDQuery(colList, qualifyTable(tableName), lastRowID != nil)
	var args []any
	if lastRowID != nil {
		args = append(args, lastRowID, limit)
	} else {
		args = append(args, limit)
	}

	// 使用动态列扫描（查询返回 colList + "_physrowid"，别名加引号防 Db2 转大写）
	rows, err := a.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("IBM Db2: query data failed: %w", err)
	}
	defer rows.Close()

	colNames, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("IBM Db2: get columns failed: %w", err)
	}

	// 二进制安全逻辑：区分 BLOB 和 TEXT 列
	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return nil, fmt.Errorf("IBM Db2: get column types failed: %w", err)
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

	var result []types.Row
	for rows.Next() {
		values := make([]any, len(colNames))
		ptrs := make([]any, len(colNames))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("IBM Db2: scan data failed: %w", err)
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
		return nil, fmt.Errorf("IBM Db2: iterate data failed: %w", err)
	}
	return result, nil
}

// buildPhysicalRowIDQuery 构建 Db2 物理行游标分页查询（纯函数，便于单测防回归）。
// RID(%s) 返回 BIGINT 物理行标识；WHERE 游标比较与 ORDER BY 使用同一
// 表达式，保证排序语义一致；_physrowid 别名加引号，
// 防止 Db2 将未加引号的别名转为大写导致编排器取不到游标值。
// escapedTable 由调用方传 qualifyTable 结果（格式串只留裸 %s 占位）。
func buildPhysicalRowIDQuery(colList, escapedTable string, hasLastRowID bool) string {
	rid := fmt.Sprintf(`RID(%s)`, escapedTable)
	if hasLastRowID {
		return fmt.Sprintf(
			`SELECT %s, %s AS "_physrowid" FROM %s WHERE %s > ? ORDER BY %s FETCH FIRST ? ROWS ONLY`,
			colList, rid, escapedTable, rid, rid)
	}
	return fmt.Sprintf(
		`SELECT %s, %s AS "_physrowid" FROM %s ORDER BY %s FETCH FIRST ? ROWS ONLY`,
		colList, rid, escapedTable, rid)
}

// qualifyTable 限定表名："s.t" → "s"."t"，裸表名 → "t"
func qualifyTable(name string) string {
	schema, table := types.SplitQualified(name)
	if schema == "" {
		return `"` + escapeIdent(table) + `"`
	}
	return `"` + escapeIdent(schema) + `"."` + escapeIdent(table) + `"`
}

// qualifyBare 取限定名的裸表部分（供 RENAME 目标侧使用）
func qualifyBare(name string) string {
	_, table := types.SplitQualified(name)
	return table
}
