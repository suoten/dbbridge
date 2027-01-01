// Package oracle 注册 Oracle 数据库适配器。
//
// Oracle 是全球顶级商业关系型数据库，本适配器基于纯 Go 的 go-ora 驱动（无 CGO 依赖）。
// 类型映射使用 typeconv 中立类型体系，支持与其他数据库互转。
package oracle

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"dbbridge/internal/adapter/pagination"
	"dbbridge/internal/typeconv"
	types "dbbridge/pkg"

	_ "github.com/sijms/go-ora/v2"
)

// Adapter Oracle 数据库适配器
type Adapter struct {
	lifecycleMu sync.Mutex
	dbMu        sync.RWMutex
	db          *sql.DB
	brand       string

	tablespace string // 目标表空间（可选，CREATE TABLE 时追加 TABLESPACE 子句）

	identityOnce sync.Once
	identityOK   bool // 目标库支持 IDENTITY 列（Oracle 12c+）；否则自增回退 SEQUENCE+触发器
}

// SetTablespace 设置目标表空间（TablespaceAware 接口）
func (a *Adapter) SetTablespace(tablespace string) error {
	a.tablespace = tablespace
	return nil
}

// qualifyTable 生成表名片段，支持 "schema.table" 限定名
// （Schema 映射场景由 orchestrator 传入；未配置映射时为普通表名）
func qualifyTable(name string) string {
	schema, table := types.SplitQualified(name)
	if schema == "" {
		return oraIdent(table)
	}
	return oraIdent(schema) + "." + oraIdent(table)
}

// qualifyBare 取限定名的裸表部分（供 RENAME 目标侧使用，Oracle 不允许带 schema）
func qualifyBare(name string) string {
	_, table := types.SplitQualified(name)
	return table
}

func init() {
	types.RegisterAdapter(types.Oracle, func() types.DatabaseAdapter {
		return &Adapter{brand: "Oracle"}
	})
}

// Connect 连接 Oracle 数据库
func (a *Adapter) Connect(ctx context.Context, config types.ConnectionConfig) error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()

	port := config.Port
	if port == 0 {
		port = 1521
	}
	// go-ora DSN 格式: oracle://user:pass@host:port/service_name
	dsn := fmt.Sprintf("oracle://%s:%s@%s:%d/%s",
		config.Username, config.Password, config.Host, port, config.Database)
	db, err := sql.Open("oracle", dsn)
	if err != nil {
		return fmt.Errorf("Oracle: 打开数据库失败: %w", err)
	}
	db.SetMaxOpenConns(10)
	if err := db.PingContext(ctx); err != nil {
		return errors.Join(
			fmt.Errorf("Oracle: 连接失败: %w", err),
			wrapOracleCloseError(db.Close(), "关闭未安装的新连接池失败"),
		)
	}
	// 设置 NLS 日期格式，使 Oracle 能接受标准 SQL datetime 字符串（YYYY-MM-DD HH:MI:SS）
	// 跨库迁移时 SQLite/MySQL 等源库返回的日期为标准格式，Oracle 默认 NLS_DATE_FORMAT 为 DD-MON-RR
	// 不设置会导致 ORA-01843/01858 错误
	for _, nls := range []string{
		`ALTER SESSION SET NLS_DATE_FORMAT = 'YYYY-MM-DD HH24:MI:SS'`,
		`ALTER SESSION SET NLS_TIMESTAMP_FORMAT = 'YYYY-MM-DD HH24:MI:SS.FF6'`,
		`ALTER SESSION SET NLS_TIMESTAMP_TZ_FORMAT = 'YYYY-MM-DD HH24:MI:SS.FF6 TZH:TZM'`,
	} {
		if _, err := db.ExecContext(ctx, nls); err != nil {
			return errors.Join(
				fmt.Errorf("Oracle: 设置 NLS 格式失败: %w", err),
				wrapOracleCloseError(db.Close(), "关闭未安装的新连接池失败"),
			)
		}
	}
	return a.installConnectionPool(db)
}

// versionBannerRe 从 BANNER 提取主版本号（避免服务端 REGEXP_SUBSTR/TO_NUMBER
// 在旧版本上的兼容问题）
var versionBannerRe = regexp.MustCompile(`\d+`)

// ensureIdentityDetected 惰性检测目标库是否支持 IDENTITY（12c 引入）。
// 刻意不在 Connect 时做：连接路径保持与历史版本完全一致（连接失败时只
// 报连接错误，不叠加任何额外查询）。检测推迟到首次建表前，自带短超时，
// 失败时保守回退到 SEQUENCE+触发器方案（所有版本均可用）。
func (a *Adapter) ensureIdentityDetected() {
	a.identityOnce.Do(func() {
		db := a.DB()
		if db == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var banner string
		err := db.QueryRowContext(ctx,
			`SELECT BANNER FROM v$version WHERE ROWNUM = 1`).Scan(&banner)
		if err != nil {
			return // 检测失败 → 回退序列方案
		}
		m := versionBannerRe.FindString(banner)
		if m == "" {
			return
		}
		var major int
		if _, err := fmt.Sscanf(m, "%d", &major); err != nil {
			return
		}
		a.identityOK = major >= 12
	})
}

// DB 返回当前连接池句柄。
func (a *Adapter) DB() *sql.DB {
	a.dbMu.RLock()
	defer a.dbMu.RUnlock()
	return a.db
}

// installConnectionPool 在生命周期锁保护下替换连接池。
func (a *Adapter) installConnectionPool(db *sql.DB) error {
	a.dbMu.Lock()
	defer a.dbMu.Unlock()

	if a.db != nil {
		if err := a.DB().Close(); err != nil {
			a.db = nil
			return errors.Join(
				fmt.Errorf("Oracle: 关闭旧连接池失败: %w", err),
				wrapOracleCloseError(db.Close(), "关闭未安装的新连接池失败"),
			)
		}
	}
	a.db = db
	return nil
}

func wrapOracleCloseError(err error, message string) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("Oracle: %s: %w", message, err)
}

// Close 关闭连接。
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
		return fmt.Errorf("Oracle: 关闭连接池失败: %w", err)
	}
	return nil
}

// GetVersion 获取数据库版本
func (a *Adapter) GetVersion(ctx context.Context) (string, error) {
	var version string
	err := a.DB().QueryRowContext(ctx, "SELECT BANNER FROM v$version WHERE ROWNUM = 1").Scan(&version)
	if err != nil {
		return "", fmt.Errorf("Oracle: 获取版本失败: %w", err)
	}
	return "Oracle " + version, nil
}

// GetTables 获取所有表（当前用户 schema）
func (a *Adapter) GetTables(ctx context.Context) ([]types.TableMeta, error) {
	rows, err := a.DB().QueryContext(ctx, `
		SELECT t.TABLE_NAME, c.COMMENTS
		FROM USER_TABLES t
		LEFT JOIN USER_TAB_COMMENTS c ON t.TABLE_NAME = c.TABLE_NAME
		ORDER BY t.TABLE_NAME
	`)
	if err != nil {
		return nil, fmt.Errorf("Oracle: 查询表列表失败: %w", err)
	}
	defer rows.Close()

	var tables []types.TableMeta
	for rows.Next() {
		var name string
		var comments sql.NullString
		if err := rows.Scan(&name, &comments); err != nil {
			return nil, fmt.Errorf("Oracle: 读取表信息失败: %w", err)
		}
		tables = append(tables, types.TableMeta{Name: name, Comment: comments.String})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("Oracle: 遍历表列表失败: %w", err)
	}
	return tables, nil
}

// GetTableSchema 获取表结构
func (a *Adapter) GetTableSchema(ctx context.Context, tableName string) (types.TableSchema, error) {
	schema := types.TableSchema{Name: tableName}
	schemaName, table := types.SplitQualified(tableName)

	// 获取列信息（IDENTITY_COLUMN/VIRTUAL_COLUMN 为 12c+ 新增列，11g 上查询失败则回退）
	rows, err := a.DB().QueryContext(ctx, `
SELECT COLUMN_NAME, DATA_TYPE, DATA_LENGTH, DATA_PRECISION, DATA_SCALE,
       NULLABLE, DATA_DEFAULT, COLUMN_ID, IDENTITY_COLUMN, VIRTUAL_COLUMN
FROM ALL_TAB_COLUMNS
WHERE OWNER = NVL(:1, USER) AND TABLE_NAME = UPPER(:2)
ORDER BY COLUMN_ID
`, schemaName, table)
	if err != nil {
		rows, err = a.DB().QueryContext(ctx, `
SELECT COLUMN_NAME, DATA_TYPE, DATA_LENGTH, DATA_PRECISION, DATA_SCALE,
       NULLABLE, DATA_DEFAULT, COLUMN_ID, 'NO', 'NO'
FROM ALL_TAB_COLUMNS
WHERE OWNER = NVL(:1, USER) AND TABLE_NAME = UPPER(:2)
ORDER BY COLUMN_ID
`, schemaName, table)
	}
	if err != nil {
		return schema, fmt.Errorf("Oracle: 查询列信息失败: %w", err)
	}
	defer rows.Close()

	var columns []types.ColumnMeta
	for rows.Next() {
		var name, dataType, nullable, identityCol, virtualCol string
		var dataLen, dataPrec, dataScale, colID sql.NullInt64
		var defVal sql.NullString
		if err := rows.Scan(&name, &dataType, &dataLen, &dataPrec, &dataScale, &nullable, &defVal, &colID, &identityCol, &virtualCol); err != nil {
			return schema, fmt.Errorf("Oracle: 读取列信息失败: %w", err)
		}
		col := types.ColumnMeta{
			Name:     name,
			DataType: dataType,
			BaseType: strings.ToUpper(dataType),
			Nullable: nullable == "Y",
			// IDENTITY 列映射为通用 AutoIncrement 语义（迁移到其他目标库时
			// 由各自适配器生成对应自增 DDL）
			AutoIncrement: strings.EqualFold(identityCol, "YES"),
			// VIRTUAL_COLUMN=YES 表示生成列（Oracle 11g+ 的虚拟列）
			Generated: strings.EqualFold(virtualCol, "YES"),
		}
		// Oracle NUMBER 类型根据精度/小数位细化基础类型：
		// NUMBER(p, 0) → 整数类（INT/BIGINT），NUMBER(p, s) → DECIMAL
		if strings.EqualFold(dataType, "NUMBER") {
			if dataScale.Valid && dataScale.Int64 == 0 {
				if dataPrec.Valid {
					switch {
					case dataPrec.Int64 <= 5:
						col.BaseType = "SMALLINT"
					case dataPrec.Int64 <= 10:
						col.BaseType = "INT"
					default:
						col.BaseType = "BIGINT"
					}
				} else {
					col.BaseType = "DECIMAL"
				}
			}
		}
		if dataLen.Valid {
			l := int(dataLen.Int64)
			col.Length = &l
		}
		if dataPrec.Valid {
			p := int(dataPrec.Int64)
			col.Precision = &p
		}
		if dataScale.Valid {
			s := int(dataScale.Int64)
			col.Scale = &s
		}
		if defVal.Valid && defVal.String != "" {
			val := strings.TrimSpace(defVal.String)
			col.DefaultValue = &val
		}
		columns = append(columns, col)
	}
	if err := rows.Err(); err != nil {
		return schema, fmt.Errorf("Oracle: 遍历列信息失败: %w", err)
	}
	schema.Columns = columns

	// 获取主键
	pkRows, err := a.DB().QueryContext(ctx, `
	SELECT cc.COLUMN_NAME
	FROM ALL_CONSTRAINTS c
	JOIN ALL_CONS_COLUMNS cc ON c.CONSTRAINT_NAME = cc.CONSTRAINT_NAME AND c.OWNER = cc.OWNER
	WHERE c.OWNER = NVL(:1, USER) AND c.TABLE_NAME = UPPER(:2) AND c.CONSTRAINT_TYPE = 'P'
	ORDER BY cc.POSITION
`, schemaName, table)
	if err != nil {
		return schema, fmt.Errorf("Oracle: 查询主键信息失败: %w", err)
	}
	var pkCols []string
	for pkRows.Next() {
		var colName string
		if err := pkRows.Scan(&colName); err != nil {
			return schema, errors.Join(fmt.Errorf("Oracle: 读取主键信息失败: %w", err), pkRows.Close())
		}
		pkCols = append(pkCols, colName)
	}
	if err := pkRows.Err(); err != nil {
		return schema, errors.Join(fmt.Errorf("Oracle: 遍历主键信息失败: %w", err), pkRows.Close())
	}
	if err := pkRows.Close(); err != nil {
		return schema, fmt.Errorf("Oracle: 关闭主键信息结果失败: %w", err)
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

	// 获取二级索引（ALL_IND_COLUMNS + ALL_INDEXES）
	idxRows, err := a.DB().QueryContext(ctx, `
SELECT i.INDEX_NAME, ic.COLUMN_NAME, i.UNIQUENESS
FROM ALL_INDEXES i
JOIN ALL_IND_COLUMNS ic ON i.INDEX_NAME = ic.INDEX_NAME AND i.OWNER = ic.INDEX_OWNER
WHERE i.TABLE_OWNER = NVL(:1, USER) AND i.TABLE_NAME = UPPER(:2)
AND i.INDEX_NAME NOT IN (
	SELECT c.CONSTRAINT_NAME FROM ALL_CONSTRAINTS c
	WHERE c.OWNER = i.TABLE_OWNER AND c.TABLE_NAME = i.TABLE_NAME
	AND c.CONSTRAINT_TYPE = 'P'
)
ORDER BY i.INDEX_NAME, ic.COLUMN_POSITION
`, schemaName, table)
	if err != nil {
		return schema, fmt.Errorf("Oracle: 查询二级索引失败: %w", err)
	}
	idxMap := make(map[string]*types.IndexMeta)
	var idxOrder []string
	for idxRows.Next() {
		var idxName, colName, uniqueness string
		if err := idxRows.Scan(&idxName, &colName, &uniqueness); err != nil {
			return schema, errors.Join(fmt.Errorf("Oracle: 读取二级索引失败: %w", err), idxRows.Close())
		}
		if _, ok := idxMap[idxName]; !ok {
			idxMap[idxName] = &types.IndexMeta{
				Name: idxName, IsUnique: uniqueness == "UNIQUE",
			}
			idxOrder = append(idxOrder, idxName)
		}
		idxMap[idxName].Columns = append(idxMap[idxName].Columns, colName)
	}
	if err := idxRows.Err(); err != nil {
		return schema, errors.Join(fmt.Errorf("Oracle: 遍历二级索引失败: %w", err), idxRows.Close())
	}
	if err := idxRows.Close(); err != nil {
		return schema, fmt.Errorf("Oracle: 关闭二级索引结果失败: %w", err)
	}
	for _, name := range idxOrder {
		schema.Indexes = append(schema.Indexes, *idxMap[name])
	}
	// 获取外键
	fkRows, err := a.DB().QueryContext(ctx, `
SELECT c.CONSTRAINT_NAME, cc.COLUMN_NAME, r.TABLE_NAME, rc.COLUMN_NAME,
       c.DELETE_RULE, c.UPDATE_RULE
FROM ALL_CONSTRAINTS c
JOIN ALL_CONS_COLUMNS cc ON c.CONSTRAINT_NAME = cc.CONSTRAINT_NAME AND c.OWNER = cc.OWNER
JOIN ALL_CONSTRAINTS r ON c.R_CONSTRAINT_NAME = r.CONSTRAINT_NAME AND c.R_OWNER = r.OWNER
JOIN ALL_CONS_COLUMNS rc ON r.CONSTRAINT_NAME = rc.CONSTRAINT_NAME AND r.OWNER = rc.OWNER
WHERE c.OWNER = NVL(:1, USER) AND c.TABLE_NAME = UPPER(:2)
AND c.CONSTRAINT_TYPE = 'R'
ORDER BY c.CONSTRAINT_NAME, cc.POSITION
`, schemaName, table)
	if err != nil {
		return schema, fmt.Errorf("Oracle: 查询外键信息失败: %w", err)
	}
	fkMap := make(map[string]*types.ForeignKeyMeta)
	var fkOrder []string
	for fkRows.Next() {
		var cname, colName, refTable, refCol string
		var onDel, onUpd sql.NullString
		if err := fkRows.Scan(&cname, &colName, &refTable, &refCol, &onDel, &onUpd); err != nil {
			return schema, errors.Join(fmt.Errorf("Oracle: 读取外键信息失败: %w", err), fkRows.Close())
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
		return schema, errors.Join(fmt.Errorf("Oracle: 遍历外键信息失败: %w", err), fkRows.Close())
	}
	if err := fkRows.Close(); err != nil {
		return schema, fmt.Errorf("Oracle: 关闭外键信息结果失败: %w", err)
	}
	for _, name := range fkOrder {
		schema.ForeignKeys = append(schema.ForeignKeys, *fkMap[name])
	}
	// 获取 CHECK 约束
	checkRows, err := a.DB().QueryContext(ctx, `
SELECT c.CONSTRAINT_NAME, c.SEARCH_CONDITION
FROM ALL_CONSTRAINTS c
WHERE c.OWNER = NVL(:1, USER) AND c.TABLE_NAME = UPPER(:2)
AND c.CONSTRAINT_TYPE = 'C'
AND c.GENERATED = 'USER NAME'
ORDER BY c.CONSTRAINT_NAME
`, schemaName, table)
	if err != nil {
		return schema, fmt.Errorf("Oracle: 查询 CHECK 约束失败: %w", err)
	}
	for checkRows.Next() {
		var name string
		var def sql.NullString
		if err := checkRows.Scan(&name, &def); err != nil {
			return schema, errors.Join(fmt.Errorf("Oracle: 读取 CHECK 约束失败: %w", err), checkRows.Close())
		}
		if def.Valid {
			schema.Checks = append(schema.Checks, types.CheckMeta{
				Name:       name,
				Definition: def.String,
			})
		}
	}
	if err := checkRows.Err(); err != nil {
		return schema, errors.Join(fmt.Errorf("Oracle: 遍历 CHECK 约束失败: %w", err), checkRows.Close())
	}
	if err := checkRows.Close(); err != nil {
		return schema, fmt.Errorf("Oracle: 关闭 CHECK 约束结果失败: %w", err)
	}

	return schema, nil
}

// GetRowCount 获取表的行数
func (a *Adapter) GetRowCount(ctx context.Context, tableName string) (int64, error) {
	var count int64
	err := a.DB().QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s`, qualifyTable(tableName))).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("Oracle: 获取行数失败: %w", err)
	}
	return count, nil
}

// TableExists 检查表是否存在（支持 "schema.table" 限定名；未配置时查当前用户 Schema）
func (a *Adapter) TableExists(ctx context.Context, tableName string) (bool, error) {
	var count int
	schemaName, table := types.SplitQualified(tableName)
	err := a.DB().QueryRowContext(ctx, `
SELECT COUNT(*) FROM ALL_TABLES WHERE OWNER = NVL(:1, USER) AND TABLE_NAME = UPPER(:2)
`, schemaName, table).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("Oracle: 检查表存在失败: %w", err)
	}
	return count > 0, nil
}

// tableObjectID returns Oracle's stable object identity for a table. Unlike
// name existence, this can prove that a backup table itself was renamed into
// the target name after an ambiguous DDL response.
func (a *Adapter) tableObjectID(ctx context.Context, tableName string) (int64, error) {
	schemaName, table := types.SplitQualified(tableName)
	var objectID int64
	err := a.DB().QueryRowContext(ctx, `
SELECT OBJECT_ID FROM ALL_OBJECTS
WHERE OWNER = NVL(:1, USER) AND OBJECT_NAME = UPPER(:2) AND OBJECT_TYPE = 'TABLE'
`, schemaName, table).Scan(&objectID)
	if err != nil {
		return 0, fmt.Errorf("Oracle: inspect table object identity for %s failed: %w", tableName, err)
	}
	return objectID, nil
}

// BackupTable 将表重命名为备份表名（支持 "schema.table" 限定名）。
// Oracle 的 RENAME 只能在当前 Schema 下操作，跨 Schema 统一用
// ALTER TABLE ... RENAME TO（重命名后留在原 Schema），返回限定名
// 便于后续恢复/删除定位。
func (a *Adapter) BackupTable(ctx context.Context, tableName string) (string, error) {
	schemaName, _ := types.SplitQualified(tableName)
	backupName, err := newOracleBackupTableName(tableName)
	if err != nil {
		return "", fmt.Errorf("Oracle: generate backup table name for %s failed: %w", tableName, err)
	}
	qualifiedBackup := backupName
	if schemaName != "" {
		qualifiedBackup = schemaName + "." + backupName
	}
	_, err = a.DB().ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s RENAME TO %s`,
		qualifyTable(tableName), oraIdent(backupName)))
	if err != nil {
		return "", fmt.Errorf("Oracle: 备份表失败 (%s→%s): %w", tableName, qualifiedBackup, err)
	}
	return qualifiedBackup, nil
}

// RestoreFromBackup 从备份表恢复
// 注意：RENAME TO 目标侧不能带 schema（Oracle 语法限制），
// 重命名后留在备份表所在 schema（与原表一致）。
func (a *Adapter) RestoreFromBackup(ctx context.Context, backupName, originalName string) error {
	if backupName == originalName {
		return fmt.Errorf("Oracle: backup table and restore target must be different: %q", originalName)
	}
	backupSchema, _ := types.SplitQualified(backupName)
	targetSchema, _ := types.SplitQualified(originalName)
	if !strings.EqualFold(backupSchema, targetSchema) {
		return fmt.Errorf("Oracle: backup table %s and restore target %s must be in the same schema", backupName, originalName)
	}

	rollbackBare := oracleRollbackTableName(originalName)
	rollbackName := rollbackBare
	if targetSchema != "" {
		rollbackName = targetSchema + "." + rollbackBare
	}
	rollbackExists, err := a.TableExists(ctx, rollbackName)
	if err != nil {
		return fmt.Errorf("Oracle: check recovery table %s failed: %w", rollbackName, err)
	}

	backupExists, err := a.TableExists(ctx, backupName)
	if err != nil {
		return fmt.Errorf("Oracle: check backup table %s failed: %w", backupName, err)
	}
	if !backupExists {
		if rollbackExists {
			return fmt.Errorf("Oracle: backup table %s is missing but recovery table %s remains; inspect target %s before retrying or removing the recovery table", backupName, rollbackName, originalName)
		}
		return fmt.Errorf("Oracle: backup table %s does not exist; target %s was not changed", backupName, originalName)
	}

	targetExists, err := a.TableExists(ctx, originalName)
	if err != nil {
		return fmt.Errorf("Oracle: check restore target %s failed: %w", originalName, err)
	}
	targetExistedBefore := targetExists
	// Capture the backup object's identity before any rename. If the target
	// was originally absent, this is the only safe way to distinguish a
	// committed backup promotion from an unrelated table created concurrently.
	backupObjectID, err := a.tableObjectID(ctx, backupName)
	if err != nil {
		return err
	}
	if err := validateOracleRecoveryTableAvailable(rollbackExists, rollbackName, originalName); err != nil {
		return err
	}

	if targetExists {
		if _, err := a.DB().ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s RENAME TO %s", qualifyTable(originalName), oraIdent(rollbackBare))); err != nil {
			// As with promotion, an Oracle DDL error does not prove that the
			// rename was rolled back. Verify both names before deciding whether
			// the target is still in place or has moved to the recovery name.
			inspectCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			targetNow, targetErr := a.TableExists(inspectCtx, originalName)
			rollbackNow, rollbackErr := a.TableExists(inspectCtx, rollbackName)
			cancel()
			if inspectErr := errors.Join(targetErr, rollbackErr); inspectErr != nil {
				return errors.Join(
					fmt.Errorf("Oracle: preserve existing target %s returned an ambiguous error: %w", originalName, err),
					fmt.Errorf("Oracle: inspect target and recovery table failed: %w; retain both names for manual inspection", inspectErr),
				)
			}
			switch classifyOraclePreserveOutcome(targetNow, rollbackNow) {
			case "preserved":
				return fmt.Errorf("Oracle: preserve existing target %s failed; original target remains unchanged: %w", originalName, err)
			case "moved":
				rollbackExists = true
				targetExists = false
			default:
				return fmt.Errorf("Oracle: preserve existing target %s returned an ambiguous error (target=%t recovery=%t); retain both names for manual inspection: %w", originalName, targetNow, rollbackNow, err)
			}
		} else {
			rollbackExists = true
			targetExists = false
		}
	}

	if _, err := a.DB().ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s RENAME TO %s", qualifyTable(backupName), oraIdent(qualifyBare(originalName)))); err != nil {
		// Oracle DDL may commit even when the client loses the response. Inspect
		// all three names with an independent context before compensating; never
		// blindly rename the rollback table into a possibly occupied target.
		inspectCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		targetNow, targetErr := a.TableExists(inspectCtx, originalName)
		backupNow, backupErr := a.TableExists(inspectCtx, backupName)
		rollbackNow, rollbackErr := a.TableExists(inspectCtx, rollbackName)
		cancel()
		if inspectErr := errors.Join(targetErr, backupErr, rollbackErr); inspectErr != nil {
			return errors.Join(
				fmt.Errorf("Oracle: promote backup %s to %s returned an ambiguous error: %w", backupName, originalName, err),
				fmt.Errorf("Oracle: inspect target/backup/recovery tables after ambiguous DDL failed: %w; retain %s and %s for manual inspection", inspectErr, backupName, rollbackName),
			)
		}

		var targetObjectID int64
		if !targetExistedBefore && targetNow && !backupNow && !rollbackNow {
			identityCtx, identityCancel := context.WithTimeout(context.Background(), 5*time.Second)
			targetObjectID, err = a.tableObjectID(identityCtx, originalName)
			identityCancel()
			if err != nil {
				return fmt.Errorf("Oracle: backup promotion response was ambiguous and target identity could not be verified; retain target %s for manual inspection: %w", originalName, err)
			}
		}
		switch classifyOraclePromotionOutcomeWithIdentity(targetNow, backupNow, rollbackNow, targetExistedBefore, targetObjectID, backupObjectID) {
		case "promoted":
			if rollbackNow {
				return &types.RestoreCommittedError{Err: fmt.Errorf("Oracle: backup promotion appears committed despite the DDL response error; previous target remains at %s for inspection: %w", rollbackName, err)}
			}
			return nil
		case "restore_previous":
			// The backup remains in place and the target is absent, so restoring
			// the previous target cannot overwrite a newly-created target.
			restoreCtx, restoreCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, restoreErr := a.DB().ExecContext(restoreCtx, fmt.Sprintf("ALTER TABLE %s RENAME TO %s", qualifyTable(rollbackName), oraIdent(qualifyBare(originalName))))
			restoreCancel()
			if restoreErr != nil {
				return errors.Join(
					fmt.Errorf("Oracle: promote backup %s failed: %w", backupName, err),
					fmt.Errorf("Oracle: restoring previous target also failed: %w; previous target remains at %s and backup remains at %s", restoreErr, rollbackName, backupName),
				)
			}
			return fmt.Errorf("Oracle: promote backup %s failed; previous target was restored and backup remains available: %w", backupName, err)
		default:
			return fmt.Errorf("Oracle: promote backup %s to %s returned an ambiguous error and table state is not safe to reconcile (target=%t backup=%t recovery=%t); retain all remaining tables for manual inspection: %w", backupName, originalName, targetNow, backupNow, rollbackNow, err)
		}
	}

	if rollbackExists {
		if _, err := a.DB().ExecContext(ctx, fmt.Sprintf("DROP TABLE %s PURGE", qualifyTable(rollbackName))); err != nil {
			// DROP may have committed even if the response was lost. Verify the
			// recovery table with an independent context before describing its
			// state; never retry the destructive DDL blindly.
			inspectCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			rollbackNow, inspectErr := a.TableExists(inspectCtx, rollbackName)
			cancel()
			if inspectErr != nil {
				return &types.RestoreCommittedError{Err: errors.Join(
					fmt.Errorf("Oracle: restore succeeded, but previous-target cleanup returned an ambiguous error: %w", err),
					fmt.Errorf("Oracle: inspect recovery table %s after cleanup failed: %w; target %s is restored", rollbackName, inspectErr, originalName),
				)}
			}
			switch classifyOracleCleanupOutcome(rollbackNow) {
			case "remains":
				return &types.RestoreCommittedError{Err: fmt.Errorf("Oracle: restore succeeded, but previous target remains at %s because cleanup failed: %w", rollbackName, err)}
			case "removed":
				return &types.RestoreCommittedError{Err: fmt.Errorf("Oracle: restore succeeded and recovery table %s is absent; cleanup returned an ambiguous response: %w", rollbackName, err)}
			}
		}
	}
	return nil
}

func classifyOracleCleanupOutcome(rollbackExists bool) string {
	if rollbackExists {
		return "remains"
	}
	return "removed"
}

func classifyOraclePreserveOutcome(targetExists, rollbackExists bool) string {
	if targetExists && !rollbackExists {
		return "preserved"
	}
	if !targetExists && rollbackExists {
		return "moved"
	}
	return "unknown"
}

func classifyOraclePromotionOutcome(targetExists, backupExists, rollbackExists bool) string {
	// A target with no backup is not sufficient evidence of promotion: a
	// concurrent actor could have created the target after the backup was
	// removed. The rollback table proves that the original target was moved
	// aside as part of this restore, so require it before reporting success.
	if targetExists && !backupExists && rollbackExists {
		return "promoted"
	}
	if !targetExists && backupExists && rollbackExists {
		return "restore_previous"
	}
	return "unknown"
}

func classifyOraclePromotionOutcomeWithIdentity(targetExists, backupExists, rollbackExists, targetExistedBefore bool, targetObjectID, backupObjectID int64) string {
	if outcome := classifyOraclePromotionOutcome(targetExists, backupExists, rollbackExists); outcome != "unknown" {
		return outcome
	}
	// When no target existed before restore there is no rollback table to
	// prove promotion. Oracle preserves OBJECT_ID across ALTER TABLE RENAME,
	// so matching the pre-rename backup identity proves this exact object
	// became the target without accepting an unrelated same-name table.
	if !targetExistedBefore && targetExists && !backupExists && !rollbackExists &&
		targetObjectID > 0 && targetObjectID == backupObjectID {
		return "promoted"
	}
	return "unknown"
}

func newOracleBackupTableName(tableName string) (string, error) {
	// Oracle identifiers are limited to 30 bytes. Keep the generated name
	// fixed-width and use random entropy so concurrent backups in the same
	// second cannot collide on the old timestamp-only naming scheme.
	sum := sha256.Sum256([]byte(strings.ToUpper(strings.TrimSpace(tableName))))
	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generate unique suffix: %w", err)
	}
	return "DBB_" + hex.EncodeToString(sum[:4]) + "_" + hex.EncodeToString(random), nil
}

func validateOracleRecoveryTableAvailable(exists bool, rollbackName, originalName string) error {
	if !exists {
		return nil
	}
	// The deterministic recovery name may belong to an earlier interrupted
	// restore. Never treat it as disposable: even when the live target is
	// absent, promoting this backup and dropping rollbackName could destroy
	// the only surviving copy of the previous target.
	return fmt.Errorf("Oracle: recovery table %s already exists; refusing to reuse or delete it during restore of %s; inspect the recovery table before retrying", rollbackName, originalName)
}

func oracleRollbackTableName(originalName string) string {
	sum := sha256.Sum256([]byte(strings.ToUpper(strings.TrimSpace(originalName))))
	return fmt.Sprintf("DBB_RC_%x", sum[:8])
}

// DropBackup 删除备份表
func (a *Adapter) DropBackup(ctx context.Context, backupName string) error {
	_, err := a.DB().ExecContext(ctx, fmt.Sprintf(`DROP TABLE %s PURGE`, qualifyTable(backupName)))
	if err != nil {
		return fmt.Errorf("Oracle: 删除备份表失败: %w", err)
	}
	return nil
}

// GenerateCreateTableDDL 生成建表 SQL
func (a *Adapter) GenerateCreateTableDDL(table types.TableSchema) (string, error) {
	a.ensureIdentityDetected()
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf(`CREATE TABLE %s (
`, qualifyTable(table.Name)))

	for i, col := range table.Columns {
		if i > 0 {
			sb.WriteString(",\n")
		}
		sb.WriteString("  ")
		sb.WriteString(fmt.Sprintf(`%s `, oraIdent(col.Name)))
		sb.WriteString(a.MapType(col))
		// 自增：12c+ 优先用 IDENTITY 列（内联、无额外对象，语义等同 MySQL
		// AUTO_INCREMENT）。BY DEFAULT ON NULL 允许迁移期显式插入已有 id 值，
		// 应用后续不传该列时仍自动递增。
		if col.AutoIncrement && a.identityOK && !col.Generated {
			sb.WriteString(" GENERATED BY DEFAULT ON NULL AS IDENTITY")
		}
		// Oracle 语法要求 DEFAULT 在 NOT NULL 之前
		if col.DefaultValue != nil && *col.DefaultValue != "" && !col.AutoIncrement && !col.Generated {
			if d := a.formatOracleDefault(col, *col.DefaultValue); d != "" {
				sb.WriteString(" DEFAULT " + d)
			}
		}
		if !col.Nullable && !col.Generated {
			sb.WriteString(" NOT NULL")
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
			sb.WriteString(fmt.Sprintf(`%s`, oraIdent(c)))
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
		// Oracle 标识符最长 30 字节
		ckName := ck.Name
		if len(ckName) > 30 {
			ckName = ckName[:30]
		}
		sb.WriteString(fmt.Sprintf("  CONSTRAINT %s CHECK %s", oraIdent(ckName), def))
	}

	sb.WriteString("\n)")

	// 表空间（可选；未配置时使用目标库默认值）
	if a.tablespace != "" {
		sb.WriteString(fmt.Sprintf("\nTABLESPACE %s", oraIdent(a.tablespace)))
	}

	// 二级索引（非主键索引）：Oracle 需单独 CREATE INDEX 语句
	for _, idx := range table.Indexes {
		if idx.IsPrimary {
			continue
		}
		// sqlite_autoindex_<table>_<n> 是 SQLite 源库内部索引名，目标库应使用语义化名称
		idxName := idx.Name
		if strings.HasPrefix(idxName, "sqlite_autoindex_") {
			idxName = fmt.Sprintf("idx_%s_%s", table.Name, strings.Join(idx.Columns, "_"))
		}
		// Oracle 标识符最长 30 字节
		if len(idxName) > 30 {
			idxName = idxName[:30]
		}
		sb.WriteString(";\n")
		if idx.IsUnique {
			sb.WriteString(fmt.Sprintf("CREATE UNIQUE INDEX %s ON %s (", oraIdent(idxName), qualifyTable(table.Name)))
		} else {
			sb.WriteString(fmt.Sprintf("CREATE INDEX %s ON %s (", oraIdent(idxName), qualifyTable(table.Name)))
		}
		for i, c := range idx.Columns {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(oraIdent(c))
		}
		sb.WriteString(")")
	}

	return sb.String(), nil
}

// formatOracleDefault 将源库默认值转换为 Oracle 合法的 DEFAULT 字面量。
// Oracle 在 CREATE TABLE 时即校验日期类默认值字面量的隐式格式
// （NLS_DATE_FORMAT 通常为 'DD-MON-RR'），MySQL 风格 '2024-01-01 00:00:00'
// 直接嵌入会报 ORA-01858，故日期类字符串默认值必须显式 TO_DATE/TO_TIMESTAMP；
// 日期零值（'0000-00-00'）Oracle 无对应表示，丢弃默认值。
func (a *Adapter) formatOracleDefault(col types.ColumnMeta, val string) string {
	quoted := typeconv.FormatDefault(val)
	if quoted == "" {
		return ""
	}
	// 布尔关键字：Oracle NUMBER(1) 无 TRUE/FALSE 关键字
	switch strings.ToLower(quoted) {
	case "true":
		return "1"
	case "false":
		return "0"
	}
	// 非字符串字面量（数值/函数/关键字如 CURRENT_TIMESTAMP）原样返回
	if !strings.HasPrefix(quoted, "'") {
		return quoted
	}
	lit := strings.Trim(quoted, "'")
	if isZeroDate(lit) {
		return ""
	}
	// 根据列的中立类型选择显式转换函数与格式掩码
	fmtMask := "SYYYY-MM-DD"
	if strings.Contains(lit, " ") {
		fmtMask += " HH24:MI:SS"
		if strings.Contains(lit, ".") {
			fmtMask += ".FF6"
		}
	}
	switch typeconv.Normalize(col.BaseType) {
	case typeconv.KindDate:
		return fmt.Sprintf("TO_DATE('%s', 'SYYYY-MM-DD')", lit)
	case typeconv.KindDateTime, typeconv.KindTimestamp, typeconv.KindTime:
		return fmt.Sprintf("TO_TIMESTAMP('%s', '%s')", lit, fmtMask)
	}
	return quoted
}

// zeroDateDigitRe 预编译正则，避免每次调用 isZeroDate 时重新编译
var zeroDateDigitRe = regexp.MustCompile(`\d+`)

// isZeroDate 判断是否为日期零值（'0000-00-00' / '0000-00-00 00:00:00' 等）
func isZeroDate(lit string) bool {
	all := zeroDateDigitRe.FindAllString(lit, -1)
	if len(all) == 0 {
		return false
	}
	for _, seg := range all {
		if seg != "0000" && strings.TrimLeft(seg, "0") != "" {
			return false
		}
	}
	return true
}

// GenerateDropTableDDL 生成删表 SQL
func (a *Adapter) GenerateDropTableDDL(tableName string) (string, error) {
	return fmt.Sprintf(`DROP TABLE %s PURGE`, qualifyTable(tableName)), nil
}

// ReadData 按偏移量分页读取数据
// Oracle 11g 不支持 OFFSET/FETCH，使用 ROWNUM 子查询分页。
// 三层嵌套：最内层取数据 + ROWNUM，中间层限制上限，最外层过滤偏移并去掉 rn 列。
// 最外层显式列出列名（不含 rn），确保 rows.Scan 列数与 schema 一致。
func (a *Adapter) ReadData(ctx context.Context, tableName string, offset, limit int) ([]types.Row, error) {
	if _, err := pagination.OffsetFetchLimit(offset, limit); err != nil {
		return nil, fmt.Errorf("Oracle: 分页参数无效: %w", err)
	}
	if limit <= 0 {
		return []types.Row{}, nil
	}
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("Oracle: 获取表结构失败: %w", err)
	}
	cols := schemaColumnNames(schema)
	if len(cols) == 0 {
		return nil, fmt.Errorf("Oracle: 表 %s 无可读列", tableName)
	}
	// 构造最外层 SELECT 的列列表（显式列出，排除 rn）
	outerCols := make([]string, len(cols))
	for i, c := range cols {
		outerCols[i] = fmt.Sprintf(`%s`, oraIdent(c))
	}
	query := fmt.Sprintf(`SELECT %s FROM (
		SELECT t.*, ROWNUM rn FROM (
			SELECT * FROM %s ORDER BY 1
		) t WHERE ROWNUM <= %d
	) WHERE rn > %d`,
		strings.Join(outerCols, ", "), qualifyTable(tableName), offset+limit, offset)
	return a.scanRows(ctx, query, nil, cols)
}

// ReadDataKeyset 基于单列主键的游标分页读取
// Oracle 11g 不支持 FETCH FIRST，使用 ROWNUM 限制行数。
func (a *Adapter) ReadDataKeyset(ctx context.Context, tableName, keyColumn string, lastKey any, limit int) ([]types.Row, error) {
	if limit <= 0 {
		return []types.Row{}, nil
	}
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("Oracle: 获取表结构失败: %w", err)
	}
	cols := schemaColumnNames(schema)
	// 使用 ROWNUM 替代 FETCH FIRST（兼容 11g）
	var query string
	var args []any
	if lastKey != nil {
		query = fmt.Sprintf(`SELECT * FROM (
			SELECT * FROM %s WHERE %s > :1 ORDER BY %s ASC
		) WHERE ROWNUM <= %d`, qualifyTable(tableName), oraIdent(keyColumn), oraIdent(keyColumn), limit)
		args = append(args, lastKey)
	} else {
		query = fmt.Sprintf(`SELECT * FROM (
			SELECT * FROM %s ORDER BY %s ASC
		) WHERE ROWNUM <= %d`, qualifyTable(tableName), oraIdent(keyColumn), limit)
	}
	return a.scanRows(ctx, query, args, cols)
}

// WriteData 批量写入数据（多值 INSERT + 事务保证批次原子性）
// 使用 VALUES (:1,:2),(:3,:4),... 多值 INSERT 替代逐行 ExecContext，
// 大幅减少网络往返。Oracle 绑定变量上限 1000，动态计算批次大小。
func (a *Adapter) WriteData(ctx context.Context, tableName string, columns []string, rows []types.Row) error {
	if len(rows) == 0 {
		return nil
	}

	// 获取目标表 schema，识别日期时间列（使用 TO_DATE/TO_TIMESTAMP 显式转换）
	schema, _ := a.GetTableSchema(ctx, tableName)
	dateCols := make(map[string]bool, len(schema.Columns))
	tsCols := make(map[string]bool, len(schema.Columns))
	for _, c := range schema.Columns {
		baseType := strings.ToUpper(c.BaseType)
		if strings.Contains(baseType, "TIMESTAMP") {
			tsCols[c.Name] = true
		} else if strings.Contains(baseType, "DATE") || strings.Contains(baseType, "DATETIME") || strings.Contains(baseType, "TIME") {
			dateCols[c.Name] = true
		}
	}

	colCount := len(columns)

	// 预处理行数据（时间值规范化）
	processedRows := make([][]any, len(rows))
	for i, row := range rows {
		values := make([]any, colCount)
		for j, col := range columns {
			if val, ok := row[col]; ok {
				if dateCols[col] || tsCols[col] {
					val = normalizeTimestampValue(val, tsCols[col])
				}
				values[j] = val
			} else {
				values[j] = nil
			}
		}
		processedRows[i] = values
	}

	// Oracle 绑定变量上限 1000，每行 colCount 个参数
	// 同时限制不超过 500 行/批
	maxRowsByParams := 999 / colCount
	if maxRowsByParams < 1 {
		maxRowsByParams = 1
	}
	multiRowBatchSize := 500
	if maxRowsByParams < multiRowBatchSize {
		multiRowBatchSize = maxRowsByParams
	}

	tx, err := a.DB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("Oracle: 开启事务失败: %w", err)
	}

	for offset := 0; offset < len(processedRows); offset += multiRowBatchSize {
		end := offset + multiRowBatchSize
		if end > len(processedRows) {
			end = len(processedRows)
		}
		batch := processedRows[offset:end]

		valueParts := make([]string, len(batch))
		argIdx := 1
		for i := range batch {
			ph := make([]string, colCount)
			for j, col := range columns {
				switch {
				case tsCols[col]:
					ph[j] = fmt.Sprintf("TO_TIMESTAMP(:%d, 'YYYY-MM-DD HH24:MI:SS.FF6')", argIdx)
				case dateCols[col]:
					ph[j] = fmt.Sprintf("TO_DATE(:%d, 'YYYY-MM-DD HH24:MI:SS')", argIdx)
				default:
					ph[j] = fmt.Sprintf(":%d", argIdx)
				}
				argIdx++
			}
			valueParts[i] = "(" + strings.Join(ph, ", ") + ")"
		}

		query := fmt.Sprintf(`INSERT INTO %s (%s) VALUES %s`,
			qualifyTable(tableName), quoteIdentifiers(columns), strings.Join(valueParts, ", "))

		args := make([]any, 0, len(batch)*colCount)
		for _, vals := range batch {
			args = append(args, vals...)
		}

		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			tx.Rollback()
			return fmt.Errorf("Oracle: 写入数据失败 (offset=%d, batch=%d): %w", offset, len(batch), err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("Oracle: 提交事务失败: %w", err)
	}
	return nil
}

// normalizeTimestampValue 将日期/时间值统一规范化为 Oracle TO_DATE / TO_TIMESTAMP
// 能接受的字符串字面量。处理以下来源类型：
//   - string：MySQL/SQLite/PG 等源库导出的各种格式字符串
//   - time.Time：database/sql 驱动原生返回的时间类型
//   - []byte：Oracle go-ora 驱动返回的字节切片
//
// isTS 为 true 时目标列为 TIMESTAMP，输出含微秒部分（匹配 FF6 掩码）；
// 为 false 时目标列为 DATE，输出截断到秒（匹配 TO_DATE 的 YYYY-MM-DD HH24:MI:SS）。
func normalizeTimestampValue(val any, isTS bool) any {
	switch v := val.(type) {
	case time.Time:
		if isTS {
			return v.Format("2006-01-02 15:04:05.000000")
		}
		return v.Format("2006-01-02 15:04:05")
	case string:
		return normalizeTimestampString(v, isTS)
	case []byte:
		return normalizeTimestampString(string(v), isTS)
	default:
		return val
	}
}

// tsPatternRe 预编译正则匹配标准日期时间字符串的各种变体。
// 捕获组：year, month, day, hour, minute, second, fractional(可选), tz(可选)
var tsPatternRe = regexp.MustCompile(
	`^(\d{4})-(\d{1,2})-(\d{1,2})[T ](\d{1,2}):(\d{1,2}):(\d{1,2})(?:\.(\d{1,9}))?(?:[+-]\d{2}:?\d{2}|Z| .+)?$`)

// dateOnlyRe 匹配纯日期字符串（无时间部分）
var dateOnlyRe = regexp.MustCompile(`^(\d{4})-(\d{1,2})-(\d{1,2})$`)

// normalizeTimestampString 将源库导出的各种日期时间字符串规范化为
// Oracle TO_TIMESTAMP / TO_DATE 能接受的统一格式。
//
// 处理的场景：
//   - 纯日期："2024-01-15" → "2024-01-15 00:00:00" / "2024-01-15 00:00:00.000000"
//   - 标准日期时间："2024-01-15 10:30:00" → 保持/补全微秒
//   - 带时区："2024-01-15T10:30:00+08:00" → 去除时区，保留本地时间
//   - 带微秒："2024-01-15 10:30:00.123" → 补全为 6 位
//   - 带毫秒："2024-01-15 10:30:00.12" → 补全为 6 位
//   - Oracle 格式："15-JAN-24" → 不匹配（走 NLS 兜底，不应出现在此路径）
//
// isTS 为 true 时输出含 .FFFFFF 微秒后缀；为 false 时截断到秒。
func normalizeTimestampString(s string, isTS bool) string {
	s = strings.TrimSpace(s)

	// 纯日期：补全时间部分
	if m := dateOnlyRe.FindStringSubmatch(s); m != nil {
		if isTS {
			return fmt.Sprintf("%s-%s-%s 00:00:00.000000", m[1], m[2], m[3])
		}
		return fmt.Sprintf("%s-%s-%s 00:00:00", m[1], m[2], m[3])
	}

	// 完整日期时间（含可选的微秒和时区）
	if m := tsPatternRe.FindStringSubmatch(s); m != nil {
		base := fmt.Sprintf("%s-%s-%s %s:%s:%s", m[1], m[2], m[3], m[4], m[5], m[6])
		if !isTS {
			return base // DATE 列不需要微秒
		}
		// TIMESTAMP 列：补全微秒到 6 位
		frac := m[7]
		if frac == "" {
			frac = "0"
		}
		// 右填充到 6 位，超过 6 位截断（Oracle FF6 最大 9 位，统一到 6）
		if len(frac) < 6 {
			frac = frac + strings.Repeat("0", 6-len(frac))
		} else if len(frac) > 6 {
			frac = frac[:6]
		}
		return fmt.Sprintf("%s.%s", base, frac)
	}

	// 无法解析的格式：原样返回，让 Oracle 尝试隐式转换
	// （这种情况通常不应发生，因源库日期格式是标准的）
	return s
}

// ExecContext 执行原始 SQL
func (a *Adapter) ExecContext(ctx context.Context, sqlText string) error {
	_, err := a.DB().ExecContext(ctx, sqlText)
	return err
}

// MapType 将列类型映射为 Oracle 类型
func (a *Adapter) MapType(col types.ColumnMeta) string {
	return typeconv.ToOracle(typeconv.Normalize(col.BaseType), col)
}

// GetTriggers 获取触发器定义
func (a *Adapter) GetTriggers(ctx context.Context) ([]types.TriggerMeta, error) {
	rows, err := a.DB().QueryContext(ctx, `
		SELECT TRIGGER_NAME, TRIGGERING_EVENT, TRIGGER_TYPE, TABLE_NAME, TRIGGER_BODY
		FROM USER_TRIGGERS
		ORDER BY TRIGGER_NAME
	`)
	if err != nil {
		return nil, fmt.Errorf("Oracle: 查询触发器失败: %w", err)
	}
	defer rows.Close()

	var triggers []types.TriggerMeta
	for rows.Next() {
		var name, event, timing, table string
		var body sql.NullString
		if err := rows.Scan(&name, &event, &timing, &table, &body); err != nil {
			return nil, fmt.Errorf("Oracle: 读取触发器失败: %w", err)
		}
		triggers = append(triggers, types.TriggerMeta{
			Name: name, Event: event, Timing: timing, Table: table, Body: body.String,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("Oracle: 遍历触发器失败: %w", err)
	}
	return triggers, nil
}

// GetRoutines 获取存储过程和函数定义
func (a *Adapter) GetRoutines(ctx context.Context) ([]types.RoutineMeta, error) {
	rows, err := a.DB().QueryContext(ctx, `
		SELECT OBJECT_NAME, OBJECT_TYPE
		FROM USER_OBJECTS
		WHERE OBJECT_TYPE IN ('PROCEDURE', 'FUNCTION')
		ORDER BY OBJECT_NAME
	`)
	if err != nil {
		return nil, fmt.Errorf("Oracle: 查询存储过程失败: %w", err)
	}
	defer rows.Close()

	var routines []types.RoutineMeta
	for rows.Next() {
		var name, objType string
		if err := rows.Scan(&name, &objType); err != nil {
			return nil, fmt.Errorf("Oracle: 读取存储过程失败: %w", err)
		}
		routines = append(routines, types.RoutineMeta{
			Name: name, Type: strings.ToLower(objType),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("Oracle: 遍历存储过程失败: %w", err)
	}
	return routines, nil
}

// GenerateTriggerDDL 将触发器转换为目标方言的 DDL
func (a *Adapter) GenerateTriggerDDL(trigger types.TriggerMeta, targetDialect types.DatabaseType) (string, error) {
	switch targetDialect {
	case types.Oracle:
		return trigger.Body, nil
	default:
		return "", fmt.Errorf("Oracle: 暂不支持将触发器自动转换为 %s 方言，请手动迁移", targetDialect)
	}
}

// GenerateRoutineDDL 将存储过程转换为目标方言的 DDL
func (a *Adapter) GenerateRoutineDDL(routine types.RoutineMeta, targetDialect types.DatabaseType) (string, error) {
	switch targetDialect {
	case types.Oracle:
		return routine.Body, nil
	default:
		return "", fmt.Errorf("Oracle: 暂不支持将存储过程自动转换为 %s 方言，请手动迁移", targetDialect)
	}
}

// FixAutoIncrementSequences 修复自增种子。
//
// 目标列由 GenerateCreateTableDDL 生成为 IDENTITY（Oracle 12c+）。迁移期显式
// 插入已有 id 值后，IDENTITY 内部序列滞后于 MAX(id)，后续应用插入不传该列
// 会触发主键冲突，需用 START WITH LIMIT VALUE 将内部序列推进到 MAX(id)+1。
//
// 若目标库不支持 IDENTITY（11g）或列尚未是 IDENTITY（历史版本建表），
// 回退为 SEQUENCE + BEFORE INSERT 触发器方案（所有版本可用）。
func (a *Adapter) FixAutoIncrementSequences(ctx context.Context, tableName string, columns []types.ColumnMeta) error {
	for _, col := range columns {
		if !col.AutoIncrement {
			continue
		}
		alter := fmt.Sprintf(`ALTER TABLE %s MODIFY (%s GENERATED BY DEFAULT ON NULL AS IDENTITY (START WITH LIMIT VALUE))`,
			qualifyTable(tableName), oraIdent(col.Name))
		if _, err := a.DB().ExecContext(ctx, alter); err == nil {
			continue
		}
		if err := a.legacySequenceFallback(ctx, tableName, col); err != nil {
			return fmt.Errorf("Oracle: 修复自增列 %s.%s 失败: %w", tableName, col.Name, err)
		}
	}
	return nil
}

// legacySequenceFallback SEQUENCE + 触发器自增方案（Oracle 11g 回退路径）：
// 创建 表名_SEQ 序列（START WITH 当前 MAX(id)+1）和 BEFORE INSERT 触发器，
// 仅在自增列为 NULL 时取 NEXTVAL，不干扰迁移期显式插入。
func (a *Adapter) legacySequenceFallback(ctx context.Context, tableName string, col types.ColumnMeta) error {
	_, table := types.SplitQualified(tableName)
	// 11g 标识符上限 30 字节
	seqName := truncateIdent(strings.ToUpper(table), 26) + "_SEQ"
	trgName := "BI_" + truncateIdent(strings.ToUpper(table), 22) + "_" + truncateIdent(strings.ToUpper(col.Name), 4)

	// 序列不存在则创建（START WITH 为当前最大值+1，空表为 1）
	var seqCount int
	if err := a.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM user_sequences WHERE sequence_name = :1`, seqName).Scan(&seqCount); err != nil {
		return fmt.Errorf("查询序列失败: %w", err)
	}
	if seqCount == 0 {
		var maxVal sql.NullInt64
		if err := a.DB().QueryRowContext(ctx, fmt.Sprintf(`SELECT MAX(%s) FROM %s`, oraIdent(col.Name), qualifyTable(tableName))).Scan(&maxVal); err != nil {
			return fmt.Errorf("查询当前最大值失败: %w", err)
		}
		start := maxVal.Int64 + 1
		if !maxVal.Valid {
			start = 1
		}
		if _, err := a.DB().ExecContext(ctx, fmt.Sprintf(`CREATE SEQUENCE %s START WITH %d CACHE 20`, oraIdent(seqName), start)); err != nil {
			return fmt.Errorf("创建序列失败: %w", err)
		}
	}

	// 触发器不存在则创建（CREATE OR REPLACE 保证幂等）
	var trgCount int
	if err := a.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM user_triggers WHERE trigger_name = :1`, trgName).Scan(&trgCount); err != nil {
		return fmt.Errorf("查询触发器失败: %w", err)
	}
	if trgCount == 0 {
		body := fmt.Sprintf(`CREATE OR REPLACE TRIGGER %s
BEFORE INSERT ON %s
FOR EACH ROW
WHEN (NEW.%s IS NULL)
BEGIN
  :NEW.%s := %s.NEXTVAL;
END;`,
			oraIdent(trgName), qualifyTable(tableName), oraIdent(col.Name), oraIdent(col.Name), oraIdent(seqName))
		if _, err := a.DB().ExecContext(ctx, body); err != nil {
			return fmt.Errorf("创建自增触发器失败: %w", err)
		}
	}
	return nil
}

// truncateIdent 截断标识符到指定字节长度（Oracle 标识符按字节计）
func truncateIdent(name string, max int) string {
	if len(name) <= max {
		return name
	}
	return name[:max]
}

func (a *Adapter) scanRows(ctx context.Context, query string, args []any, cols []string) ([]types.Row, error) {
	rows, err := a.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("Oracle: 查询数据失败: %w", err)
	}
	defer rows.Close()

	// 获取列类型信息，区分文本和二进制列
	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return nil, fmt.Errorf("Oracle: 获取列类型失败: %w", err)
	}
	isBinary := make([]bool, len(cols))
	for i, ct := range colTypes {
		if i >= len(cols) {
			break
		}
		typeStr := strings.ToUpper(ct.DatabaseTypeName())
		isBinary[i] = typeStr == "BLOB" || typeStr == "RAW" || typeStr == "LONG RAW"
	}

	var result []types.Row
	for rows.Next() {
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("Oracle: 读取数据失败: %w", err)
		}
		row := make(types.Row)
		for i, col := range cols {
			// Oracle 驱动对 NUMBER/VARCHAR/BLOB 等类型均返回 []byte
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
		return nil, fmt.Errorf("Oracle: 遍历数据失败: %w", err)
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
		quoted[i] = oraIdent(c)
	}
	return strings.Join(quoted, ", ")
}

// escapeIdent 转义 Oracle 标识符中的双引号，防止 SQL 注入和语法错误
func escapeIdent(name string) string {
	return strings.ReplaceAll(name, `"`, `""`)
}

// safeIdentRe 匹配无需引号即可安全使用的 Oracle 标识符
var safeIdentRe = regexp.MustCompile(`^[A-Z][A-Z0-9_$#]*$`)

// oracleReservedWords Oracle 保留字（经典集）。保留字裸写做列名/表名会报
// ORA-00904/ORA-00971 等，带引号则允许（如 "LEVEL"），因此命中时保持引号。
var oracleReservedWords = map[string]bool{
	"ACCESS": true, "ADD": true, "ALL": true, "ALTER": true, "AND": true, "ANY": true,
	"AS": true, "ASC": true, "AUDIT": true, "BETWEEN": true, "BY": true, "CHAR": true,
	"CHECK": true, "CLUSTER": true, "COLUMN": true, "COMMENT": true, "COMPRESS": true,
	"CONNECT": true, "CREATE": true, "CURRENT": true, "DATE": true, "DECIMAL": true,
	"DEFAULT": true, "DELETE": true, "DESC": true, "DISTINCT": true, "DROP": true,
	"ELSE": true, "EXCLUSIVE": true, "EXISTS": true, "FILE": true, "FLOAT": true,
	"FOR": true, "FROM": true, "GRANT": true, "GROUP": true, "HAVING": true,
	"IDENTIFIED": true, "IMMEDIATE": true, "IN": true, "INCREMENT": true, "INDEX": true,
	"INITIAL": true, "INSERT": true, "INTEGER": true, "INTERSECT": true, "INTO": true,
	"IS": true, "LEVEL": true, "LIKE": true, "LOCK": true, "LONG": true, "MAXEXTENTS": true,
	"MINUS": true, "MLSLABEL": true, "MODE": true, "MODIFY": true, "NOAUDIT": true,
	"NOCOMPRESS": true, "NOT": true, "NOWAIT": true, "NULL": true, "NUMBER": true,
	"OF": true, "OFFLINE": true, "ON": true, "ONLINE": true, "OPTION": true, "OR": true,
	"ORDER": true, "PCTFREE": true, "PRIOR": true, "PUBLIC": true, "RAW": true,
	"RENAME": true, "RESOURCE": true, "REVOKE": true, "ROW": true, "ROWID": true,
	"ROWNUM": true, "ROWS": true, "SELECT": true, "SESSION": true, "SET": true,
	"SHARE": true, "SIZE": true, "SMALLINT": true, "START": true, "SUCCESSFUL": true,
	"SYNONYM": true, "SYSDATE": true, "TABLE": true, "THEN": true, "TO": true,
	"TRIGGER": true, "UID": true, "UNION": true, "UNIQUE": true, "UPDATE": true,
	"USER": true, "VALIDATE": true, "VALUES": true, "VARCHAR": true, "VARCHAR2": true,
	"VIEW": true, "WHENEVER": true, "WHERE": true, "WITH": true,
}

// oraIdent 将标识符规范化为 Oracle 惯例（大写，安全时不加引号）。
//
// 此前所有 DDL/查询都输出带双引号的原始大小写标识符（如 "customers"），
// Oracle 会按字面小写存储，而存在性判断（USER_TABLES 里 UPPER(:1)）
// 和后续读写用的都是大写预期，两边对不上：第二次迁移时 TableExists 误判
// 为不存在，不执行 DROP 直接 CREATE，报 ORA-00955 name is already used，
// 建表失败且报错里的 SQL 被截断难定位。
// 统一规范化为大写后，存储/判断/读写三处一致。
// 保留字（如 LEVEL、ORDER、COMMENT）带引号使用是合法的，命中时保持引号。
func oraIdent(name string) string {
	upper := strings.ToUpper(name)
	if safeIdentRe.MatchString(upper) && !oracleReservedWords[upper] {
		return upper
	}
	return `"` + escapeIdent(upper) + `"`
}

// ReadDataByPhysicalRowID 基于 Oracle ROWID 的物理行游标分页。
// ROWID 是 Oracle 内置的物理行标识符，即使无主键也可做 O(1) 游标分页。
// 返回的每行包含 _physrowid 列存储 ROWID 字符串，编排器用它推进游标并在写入前移除。
func (a *Adapter) ReadDataByPhysicalRowID(ctx context.Context, tableName string, lastRowID any, limit int) ([]types.Row, error) {
	if limit <= 0 {
		return []types.Row{}, nil
	}
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("Oracle: 获取表结构失败: %w", err)
	}
	cols := schemaColumnNames(schema)
	if len(cols) == 0 {
		return nil, fmt.Errorf("Oracle: 表 %s 无可读列", tableName)
	}

	outerCols := make([]string, len(cols))
	for i, c := range cols {
		outerCols[i] = fmt.Sprintf(`%s`, oraIdent(c))
	}
	var query string
	var args []any
	if lastRowID != nil {
		query = fmt.Sprintf(`SELECT %s, ROWIDTOCHAR(rowid) AS _physrowid FROM (
SELECT * FROM %s WHERE ROWID > CHARTOROWID(:1) ORDER BY ROWID
) WHERE ROWNUM <= %d`,
			strings.Join(outerCols, ", "), qualifyTable(tableName), limit)
		args = append(args, lastRowID)
	} else {
		query = fmt.Sprintf(`SELECT %s, ROWIDTOCHAR(rowid) AS _physrowid FROM (
			SELECT * FROM %s ORDER BY ROWID
		) WHERE ROWNUM <= %d`,
			strings.Join(outerCols, ", "), qualifyTable(tableName), limit)
	}

	allCols := append(append([]string{}, cols...), "_physrowid")
	return a.scanRows(ctx, query, args, allCols)
}
