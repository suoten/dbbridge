// Package sqlite 注册 SQLite 适配器（纯 Go 驱动，无需 CGO）。
package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"

	"dbbridge/internal/typeconv"
	types "dbbridge/pkg"

	_ "modernc.org/sqlite"
)

// 确保实现了接口
var _ types.DatabaseAdapter = (*Adapter)(nil)

// Adapter SQLite 适配器
type Adapter struct {
	db *sql.DB
}

func init() {
	types.RegisterAdapter(types.SQLite, func() types.DatabaseAdapter {
		return &Adapter{}
	})
}

// Connect 连接 SQLite 数据库
// SQLite 是文件型数据库，Database 字段存储文件路径
func (a *Adapter) Connect(ctx context.Context, config types.ConnectionConfig) error {
	dsn := config.Database
	if dsn == "" {
		// 旧实现空路径静默落 :memory:，迁移"成功"但数据在进程退出后消失，
		// 生产上等于静默丢失。这里显式报错让用户指定文件。
		return fmt.Errorf("sqlite: 请指定 SQLite 数据库文件路径")
	}

	// 添加 pragma 优化；用户可能传入带参数的 DSN（如 file:x.db?mode=ro），此时用 & 追加
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	dsn = fmt.Sprintf("%s%s_journal_mode=WAL&_foreign_keys=on&_busy_timeout=5000", dsn, sep)

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("sqlite: 打开数据库失败: %w", err)
	}
	db.SetMaxOpenConns(1) // SQLite 写入并发受限
	// sql.Open 不实际建连，用 Ping 立刻暴露路径/权限错误
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return fmt.Errorf("sqlite: 连接失败: %w", err)
	}
	a.db = db
	return nil
}

// Close 关闭连接
func (a *Adapter) Close() error {
	if a.db != nil {
		return a.db.Close()
	}
	return nil
}

// GetVersion 获取 SQLite 版本
func (a *Adapter) GetVersion(ctx context.Context) (string, error) {
	var version string
	err := a.db.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&version)
	if err != nil {
		return "", fmt.Errorf("sqlite: 获取版本失败: %w", err)
	}
	return "SQLite " + version, nil
}

// GetTables 获取所有表
func (a *Adapter) GetTables(ctx context.Context) ([]types.TableMeta, error) {
	rows, err := a.db.QueryContext(ctx, `
		SELECT name FROM sqlite_master
		WHERE type='table' AND name NOT LIKE 'sqlite_%'
		ORDER BY name
	`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: 查询表列表失败: %w", err)
	}
	defer rows.Close()

	var tables []types.TableMeta
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("sqlite: 读取表信息失败: %w", err)
		}
		tables = append(tables, types.TableMeta{Name: name})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: 遍历表列表失败: %w", err)
	}
	return tables, nil
}

// GetTableSchema 获取表结构
func (a *Adapter) GetTableSchema(ctx context.Context, tableName string) (types.TableSchema, error) {
	schema := types.TableSchema{
		Name: tableName,
	}

	// 获取列信息（使用 table_xinfo 而非 table_info，以检测生成列）
	// table_xinfo 是 SQLite 3.26.0+ 引入，额外返回 hidden 列：
	// 0=正常, 1=隐藏(OUT), 2=生成列(STORED), 3=生成列(VIRTUAL)
	rows, err := a.db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_xinfo(%s)", escapeIdent(tableName)))
	if err != nil {
		// 旧版 SQLite 不支持 table_xinfo，回退到 table_info
		rows, err = a.db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", escapeIdent(tableName)))
		if err != nil {
			return schema, fmt.Errorf("sqlite: 获取表结构失败: %w", err)
		}
	}
	defer rows.Close()

	// 检测返回列数：table_info=6 列，table_xinfo=7 列
	colTypes, _ := rows.ColumnTypes()
	hasHidden := len(colTypes) >= 7

	var columns []types.ColumnMeta
	var pkColumns []string

	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dfltValue sql.NullString
		var pk int
		var hidden int // table_xinfo 额外列；table_info 回退时默认 0

		var scanErr error
		if hasHidden {
			scanErr = rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk, &hidden)
		} else {
			scanErr = rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk)
		}
		if scanErr != nil {
			return schema, fmt.Errorf("sqlite: 读取列信息失败: %w", scanErr)
		}

		col := types.ColumnMeta{
			Name:         name,
			DataType:     ctype,
			BaseType:     strings.ToUpper(strings.SplitN(ctype, "(", 2)[0]),
			Nullable:     notnull == 0 && pk == 0,
			IsPrimaryKey: pk > 0,
			// hidden >= 2 表示生成列（STORED=2, VIRTUAL=3）
			Generated: hidden >= 2,
		}

		if dfltValue.Valid && dfltValue.String != "" {
			val := dfltValue.String
			col.DefaultValue = &val
		}

		if pk > 0 {
			pkColumns = append(pkColumns, name)
		}

		// 解析长度，如 VARCHAR(255)
		if openIdx := strings.Index(ctype, "("); openIdx >= 0 {
			closePart := ctype[openIdx+1:]
			if closeIdx := strings.Index(closePart, ")"); closeIdx >= 0 {
				lengthStr := closePart[:closeIdx]
				var length int
				if _, err := fmt.Sscanf(lengthStr, "%d", &length); err == nil {
					col.Length = &length
				}
			}
		}

		columns = append(columns, col)
	}

	schema.Columns = columns

	// 识别 rowid 别名：SQLite 中单列 INTEGER PRIMARY KEY（无论写成列约束还是表约束）
	// 等价于自增主键（MySQL AUTO_INCREMENT / PG SERIAL），迁移时需标记 AutoIncrement，
	// 否则反向迁移（SQLite→MySQL）会丢失自增属性。
	if len(pkColumns) == 1 {
		var ddl sql.NullString
		err := a.db.QueryRowContext(ctx,
			`SELECT sql FROM sqlite_master WHERE type='table' AND name = ?`, tableName,
		).Scan(&ddl)
		if err == nil && ddl.Valid {
			for i := range schema.Columns {
				c := &schema.Columns[i]
				if c.IsPrimaryKey && strings.EqualFold(strings.TrimSpace(c.DataType), "INTEGER") {
					c.AutoIncrement = true
					// MySQL 中自增列必须非空，显式补 NOT NULL
					c.Nullable = false
					break
				}
			}
		}
	}

	// TEXT 列值采样：SQLite 无原生日期时间类型，MySQL/PG 迁来时时间列都变成 TEXT，
	// 通过采样还原时间语义（全部非空样本都是 datetime 形态才推断），避免反向迁移丢失时间类型
	for i := range schema.Columns {
		col := &schema.Columns[i]
		if col.BaseType != "TEXT" || col.IsPrimaryKey {
			continue
		}
		srows, err := a.db.QueryContext(ctx, fmt.Sprintf(
			`SELECT %s FROM %s WHERE %s IS NOT NULL AND %s != '' LIMIT 50`,
			escapeIdent(col.Name), escapeIdent(tableName), escapeIdent(col.Name), escapeIdent(col.Name)))
		if err != nil {
			continue
		}
		total, temporal := 0, 0
		for srows.Next() {
			var v string
			if srows.Scan(&v) != nil {
				break
			}
			total++
			if typeconv.LooksLikeDateTime(v) {
				temporal++
			}
		}
		srows.Close()
		if total > 0 && temporal == total {
			col.BaseType = "DATETIME"
		}
	}

	// 如果有主键列，创建主键索引
	if len(pkColumns) > 0 {
		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name:      "PRIMARY",
			Columns:   pkColumns,
			IsUnique:  true,
			IsPrimary: true,
		})
	}

	// 获取索引信息：先收集索引名并关闭结果集，
	// 再逐个查询索引列（连接池有限，遍历时嵌套查询会死锁）
	type idxInfo struct {
		name   string
		unique bool
	}
	var idxList []idxInfo
	indexRows, err := a.db.QueryContext(ctx, fmt.Sprintf("PRAGMA index_list(%s)", escapeIdent(tableName)))
	if err == nil {
		for indexRows.Next() {
			// 现代 SQLite 返回 5 列 (seq,name,unique,origin,partial)，老版本 3 列；
			// 列数不匹配会导致 Scan 失败，此处做兼容，避免静默丢失全部二级索引
			var seq, unique, partial int
			var name, origin string
			if err := indexRows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
				if err := indexRows.Scan(&seq, &name, &unique); err != nil {
					continue
				}
			}
			// sqlite_autoindex_<table>_<n> 索引有两类来源：
			//   origin=pk → PRIMARY KEY 自动索引（已在主键处理，跳过避免冗余）
			//   origin=u  → 列级 UNIQUE 约束自动索引（必须保留，否则 UNIQUE 丢失）
			// 老版本 SQLite 无 origin 列（3 列模式）：保留 sqlite_autoindex_ 以防丢失 UNIQUE
			if name == "PRIMARY" {
				continue
			}
			if origin == "pk" {
				continue
			}
			if strings.HasPrefix(name, "sqlite_") && origin != "u" && origin != "" {
				continue
			}
			idxList = append(idxList, idxInfo{name: name, unique: unique == 1})
		}
		indexRows.Close()
	}

	for _, it := range idxList {
		// 获取索引列
		idxColRows, err := a.db.QueryContext(ctx, fmt.Sprintf("PRAGMA index_info(%s)", escapeIdent(it.name)))
		if err != nil {
			continue
		}
		var idxCols []string
		for idxColRows.Next() {
			var seqno, cid int
			var colName string
			if err := idxColRows.Scan(&seqno, &cid, &colName); err != nil {
				continue
			}
			idxCols = append(idxCols, colName)
		}
		idxColRows.Close()

		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name:     it.name,
			Columns:  idxCols,
			IsUnique: it.unique,
		})
	}

	// 外键：PRAGMA foreign_key_list 返回列 (id, seq, table, from, to, on_update, on_delete, match)，
	// 复合外键每个成员列一行（seq 递增），按 id 分组聚合。
	// 此前外键完全没有读取，SQLite→任意目标的外键约束会静默丢失。
	fkRows, err := a.db.QueryContext(ctx, fmt.Sprintf("PRAGMA foreign_key_list(%s)", escapeIdent(tableName)))
	if err == nil {
		type fkAcc struct {
			refTable           string
			cols, refCols      []string
			onUpdate, onDelete string
		}
		acc := map[int]*fkAcc{}
		var ids []int
		for fkRows.Next() {
			var id, seq int
			var refTable, from string
			var to sql.NullString
			var onUpdate, onDelete string
			var match any
			if err := fkRows.Scan(&id, &seq, &refTable, &from, &to, &onUpdate, &onDelete, &match); err != nil {
				break
			}
			f, ok := acc[id]
			if !ok {
				f = &fkAcc{refTable: refTable, onUpdate: onUpdate, onDelete: onDelete}
				acc[id] = f
				ids = append(ids, id)
			}
			f.cols = append(f.cols, from)
			if to.Valid && to.String != "" {
				f.refCols = append(f.refCols, to.String)
			} else {
				// 未显式指定引用列 = 引用父表主键；SQLite 只支持单列 rowid 主键场景，
				// 置空由生成端跳过（避免错误引用）
				f.refCols = append(f.refCols, "")
			}
		}
		fkRows.Close()
		for _, id := range ids {
			f := acc[id]
			if len(f.cols) == 0 || f.refTable == "" {
				continue
			}
			schema.ForeignKeys = append(schema.ForeignKeys, types.ForeignKeyMeta{
				Name:       fmt.Sprintf("FK_%d", id),
				Columns:    f.cols,
				RefTable:   f.refTable,
				RefColumns: f.refCols,
				OnDelete:   f.onDelete,
				OnUpdate:   f.onUpdate,
			})
		}
	}

	return schema, nil
}

// GetRowCount 获取表的行数
func (a *Adapter) GetRowCount(ctx context.Context, tableName string) (int64, error) {
	var count int64
	err := a.db.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s", escapeIdent(tableName))).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("sqlite: 获取行数失败: %w", err)
	}
	return count, nil
}

// TableExists 检查表是否存在（大小写不敏感，处理跨库表名大小写差异）
func (a *Adapter) TableExists(ctx context.Context, tableName string) (bool, error) {
	var count int
	err := a.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sqlite_master
		WHERE type='table' AND lower(name)=lower(?)
	`, tableName).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("sqlite: 检查表存在失败: %w", err)
	}
	return count > 0, nil
}

var sqliteBackupNamePattern = regexp.MustCompile(`^_bak_(.+)_(\d{8}_\d{6}(?:_\d{9})?)// Package sqlite 注册 SQLite 适配器（纯 Go 驱动，无需 CGO）。
package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"

	"dbbridge/internal/typeconv"
	types "dbbridge/pkg"

	_ "modernc.org/sqlite"
)

// 确保实现了接口
var _ types.DatabaseAdapter = (*Adapter)(nil)

// Adapter SQLite 适配器
type Adapter struct {
	db *sql.DB
}

func init() {
	types.RegisterAdapter(types.SQLite, func() types.DatabaseAdapter {
		return &Adapter{}
	})
}

// Connect 连接 SQLite 数据库
// SQLite 是文件型数据库，Database 字段存储文件路径
func (a *Adapter) Connect(ctx context.Context, config types.ConnectionConfig) error {
	dsn := config.Database
	if dsn == "" {
		// 旧实现空路径静默落 :memory:，迁移"成功"但数据在进程退出后消失，
		// 生产上等于静默丢失。这里显式报错让用户指定文件。
		return fmt.Errorf("sqlite: 请指定 SQLite 数据库文件路径")
	}

	// 添加 pragma 优化；用户可能传入带参数的 DSN（如 file:x.db?mode=ro），此时用 & 追加
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	dsn = fmt.Sprintf("%s%s_journal_mode=WAL&_foreign_keys=on&_busy_timeout=5000", dsn, sep)

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("sqlite: 打开数据库失败: %w", err)
	}
	db.SetMaxOpenConns(1) // SQLite 写入并发受限
	// sql.Open 不实际建连，用 Ping 立刻暴露路径/权限错误
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return fmt.Errorf("sqlite: 连接失败: %w", err)
	}
	a.db = db
	return nil
}

// Close 关闭连接
func (a *Adapter) Close() error {
	if a.db != nil {
		return a.db.Close()
	}
	return nil
}

// GetVersion 获取 SQLite 版本
func (a *Adapter) GetVersion(ctx context.Context) (string, error) {
	var version string
	err := a.db.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&version)
	if err != nil {
		return "", fmt.Errorf("sqlite: 获取版本失败: %w", err)
	}
	return "SQLite " + version, nil
}

// GetTables 获取所有表
func (a *Adapter) GetTables(ctx context.Context) ([]types.TableMeta, error) {
	rows, err := a.db.QueryContext(ctx, `
		SELECT name FROM sqlite_master
		WHERE type='table' AND name NOT LIKE 'sqlite_%'
		ORDER BY name
	`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: 查询表列表失败: %w", err)
	}
	defer rows.Close()

	var tables []types.TableMeta
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("sqlite: 读取表信息失败: %w", err)
		}
		tables = append(tables, types.TableMeta{Name: name})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: 遍历表列表失败: %w", err)
	}
	return tables, nil
}

// GetTableSchema 获取表结构
func (a *Adapter) GetTableSchema(ctx context.Context, tableName string) (types.TableSchema, error) {
	schema := types.TableSchema{
		Name: tableName,
	}

	// 获取列信息（使用 table_xinfo 而非 table_info，以检测生成列）
	// table_xinfo 是 SQLite 3.26.0+ 引入，额外返回 hidden 列：
	// 0=正常, 1=隐藏(OUT), 2=生成列(STORED), 3=生成列(VIRTUAL)
	rows, err := a.db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_xinfo(%s)", escapeIdent(tableName)))
	if err != nil {
		// 旧版 SQLite 不支持 table_xinfo，回退到 table_info
		rows, err = a.db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", escapeIdent(tableName)))
		if err != nil {
			return schema, fmt.Errorf("sqlite: 获取表结构失败: %w", err)
		}
	}
	defer rows.Close()

	// 检测返回列数：table_info=6 列，table_xinfo=7 列
	colTypes, _ := rows.ColumnTypes()
	hasHidden := len(colTypes) >= 7

	var columns []types.ColumnMeta
	var pkColumns []string

	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dfltValue sql.NullString
		var pk int
		var hidden int // table_xinfo 额外列；table_info 回退时默认 0

		var scanErr error
		if hasHidden {
			scanErr = rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk, &hidden)
		} else {
			scanErr = rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk)
		}
		if scanErr != nil {
			return schema, fmt.Errorf("sqlite: 读取列信息失败: %w", scanErr)
		}

		col := types.ColumnMeta{
			Name:         name,
			DataType:     ctype,
			BaseType:     strings.ToUpper(strings.SplitN(ctype, "(", 2)[0]),
			Nullable:     notnull == 0 && pk == 0,
			IsPrimaryKey: pk > 0,
			// hidden >= 2 表示生成列（STORED=2, VIRTUAL=3）
			Generated: hidden >= 2,
		}

		if dfltValue.Valid && dfltValue.String != "" {
			val := dfltValue.String
			col.DefaultValue = &val
		}

		if pk > 0 {
			pkColumns = append(pkColumns, name)
		}

		// 解析长度，如 VARCHAR(255)
		if openIdx := strings.Index(ctype, "("); openIdx >= 0 {
			closePart := ctype[openIdx+1:]
			if closeIdx := strings.Index(closePart, ")"); closeIdx >= 0 {
				lengthStr := closePart[:closeIdx]
				var length int
				if _, err := fmt.Sscanf(lengthStr, "%d", &length); err == nil {
					col.Length = &length
				}
			}
		}

		columns = append(columns, col)
	}

	schema.Columns = columns

	// 识别 rowid 别名：SQLite 中单列 INTEGER PRIMARY KEY（无论写成列约束还是表约束）
	// 等价于自增主键（MySQL AUTO_INCREMENT / PG SERIAL），迁移时需标记 AutoIncrement，
	// 否则反向迁移（SQLite→MySQL）会丢失自增属性。
	if len(pkColumns) == 1 {
		var ddl sql.NullString
		err := a.db.QueryRowContext(ctx,
			`SELECT sql FROM sqlite_master WHERE type='table' AND name = ?`, tableName,
		).Scan(&ddl)
		if err == nil && ddl.Valid {
			for i := range schema.Columns {
				c := &schema.Columns[i]
				if c.IsPrimaryKey && strings.EqualFold(strings.TrimSpace(c.DataType), "INTEGER") {
					c.AutoIncrement = true
					// MySQL 中自增列必须非空，显式补 NOT NULL
					c.Nullable = false
					break
				}
			}
		}
	}

	// TEXT 列值采样：SQLite 无原生日期时间类型，MySQL/PG 迁来时时间列都变成 TEXT，
	// 通过采样还原时间语义（全部非空样本都是 datetime 形态才推断），避免反向迁移丢失时间类型
	for i := range schema.Columns {
		col := &schema.Columns[i]
		if col.BaseType != "TEXT" || col.IsPrimaryKey {
			continue
		}
		srows, err := a.db.QueryContext(ctx, fmt.Sprintf(
			`SELECT %s FROM %s WHERE %s IS NOT NULL AND %s != '' LIMIT 50`,
			escapeIdent(col.Name), escapeIdent(tableName), escapeIdent(col.Name), escapeIdent(col.Name)))
		if err != nil {
			continue
		}
		total, temporal := 0, 0
		for srows.Next() {
			var v string
			if srows.Scan(&v) != nil {
				break
			}
			total++
			if typeconv.LooksLikeDateTime(v) {
				temporal++
			}
		}
		srows.Close()
		if total > 0 && temporal == total {
			col.BaseType = "DATETIME"
		}
	}

	// 如果有主键列，创建主键索引
	if len(pkColumns) > 0 {
		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name:      "PRIMARY",
			Columns:   pkColumns,
			IsUnique:  true,
			IsPrimary: true,
		})
	}

	// 获取索引信息：先收集索引名并关闭结果集，
	// 再逐个查询索引列（连接池有限，遍历时嵌套查询会死锁）
	type idxInfo struct {
		name   string
		unique bool
	}
	var idxList []idxInfo
	indexRows, err := a.db.QueryContext(ctx, fmt.Sprintf("PRAGMA index_list(%s)", escapeIdent(tableName)))
	if err == nil {
		for indexRows.Next() {
			// 现代 SQLite 返回 5 列 (seq,name,unique,origin,partial)，老版本 3 列；
			// 列数不匹配会导致 Scan 失败，此处做兼容，避免静默丢失全部二级索引
			var seq, unique, partial int
			var name, origin string
			if err := indexRows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
				if err := indexRows.Scan(&seq, &name, &unique); err != nil {
					continue
				}
			}
			// sqlite_autoindex_<table>_<n> 索引有两类来源：
			//   origin=pk → PRIMARY KEY 自动索引（已在主键处理，跳过避免冗余）
			//   origin=u  → 列级 UNIQUE 约束自动索引（必须保留，否则 UNIQUE 丢失）
			// 老版本 SQLite 无 origin 列（3 列模式）：保留 sqlite_autoindex_ 以防丢失 UNIQUE
			if name == "PRIMARY" {
				continue
			}
			if origin == "pk" {
				continue
			}
			if strings.HasPrefix(name, "sqlite_") && origin != "u" && origin != "" {
				continue
			}
			idxList = append(idxList, idxInfo{name: name, unique: unique == 1})
		}
		indexRows.Close()
	}

	for _, it := range idxList {
		// 获取索引列
		idxColRows, err := a.db.QueryContext(ctx, fmt.Sprintf("PRAGMA index_info(%s)", escapeIdent(it.name)))
		if err != nil {
			continue
		}
		var idxCols []string
		for idxColRows.Next() {
			var seqno, cid int
			var colName string
			if err := idxColRows.Scan(&seqno, &cid, &colName); err != nil {
				continue
			}
			idxCols = append(idxCols, colName)
		}
		idxColRows.Close()

		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name:     it.name,
			Columns:  idxCols,
			IsUnique: it.unique,
		})
	}

	// 外键：PRAGMA foreign_key_list 返回列 (id, seq, table, from, to, on_update, on_delete, match)，
	// 复合外键每个成员列一行（seq 递增），按 id 分组聚合。
	// 此前外键完全没有读取，SQLite→任意目标的外键约束会静默丢失。
	fkRows, err := a.db.QueryContext(ctx, fmt.Sprintf("PRAGMA foreign_key_list(%s)", escapeIdent(tableName)))
	if err == nil {
		type fkAcc struct {
			refTable           string
			cols, refCols      []string
			onUpdate, onDelete string
		}
		acc := map[int]*fkAcc{}
		var ids []int
		for fkRows.Next() {
			var id, seq int
			var refTable, from string
			var to sql.NullString
			var onUpdate, onDelete string
			var match any
			if err := fkRows.Scan(&id, &seq, &refTable, &from, &to, &onUpdate, &onDelete, &match); err != nil {
				break
			}
			f, ok := acc[id]
			if !ok {
				f = &fkAcc{refTable: refTable, onUpdate: onUpdate, onDelete: onDelete}
				acc[id] = f
				ids = append(ids, id)
			}
			f.cols = append(f.cols, from)
			if to.Valid && to.String != "" {
				f.refCols = append(f.refCols, to.String)
			} else {
				// 未显式指定引用列 = 引用父表主键；SQLite 只支持单列 rowid 主键场景，
				// 置空由生成端跳过（避免错误引用）
				f.refCols = append(f.refCols, "")
			}
		}
		fkRows.Close()
		for _, id := range ids {
			f := acc[id]
			if len(f.cols) == 0 || f.refTable == "" {
				continue
			}
			schema.ForeignKeys = append(schema.ForeignKeys, types.ForeignKeyMeta{
				Name:       fmt.Sprintf("FK_%d", id),
				Columns:    f.cols,
				RefTable:   f.refTable,
				RefColumns: f.refCols,
				OnDelete:   f.onDelete,
				OnUpdate:   f.onUpdate,
			})
		}
	}

	return schema, nil
}

// GetRowCount 获取表的行数
func (a *Adapter) GetRowCount(ctx context.Context, tableName string) (int64, error) {
	var count int64
	err := a.db.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s", escapeIdent(tableName))).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("sqlite: 获取行数失败: %w", err)
	}
	return count, nil
}

// TableExists 检查表是否存在（大小写不敏感，处理跨库表名大小写差异）
func (a *Adapter) TableExists(ctx context.Context, tableName string) (bool, error) {
	var count int
	err := a.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sqlite_master
		WHERE type='table' AND lower(name)=lower(?)
	`, tableName).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("sqlite: 检查表存在失败: %w", err)
	}
	return count > 0, nil
}

)

func isValidSQLiteBackupName(backupName string) bool {
	match := sqliteBackupNamePattern.FindStringSubmatch(backupName)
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

func validateSQLiteRestoreNames(backupName, originalName string) error {
	if !isValidSQLiteBackupName(backupName) {
		return fmt.Errorf("sqlite: invalid backup name %q", backupName)
	}
	match := sqliteBackupNamePattern.FindStringSubmatch(backupName)
	if originalName == "" || match[1] != originalName {
		return fmt.Errorf("sqlite: backup %q does not belong to target table %q", backupName, originalName)
	}
	return nil
}
// BackupTable 将表重命名为备份表名
func (a *Adapter) BackupTable(ctx context.Context, tableName string) (string, error) {
	backupName := fmt.Sprintf("_bak_%s_%s_%09d", tableName, time.Now().UTC().Format("20060102_150405"), time.Now().UTC().Nanosecond())
	_, err := a.db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s RENAME TO %s", escapeIdent(tableName), escapeIdent(backupName)))
	if err != nil {
		return "", fmt.Errorf("sqlite: 备份表失败 (%s→%s): %w", tableName, backupName, err)
	}
	return backupName, nil
}

// RestoreFromBackup 从备份表恢复
func (a *Adapter) RestoreFromBackup(ctx context.Context, backupName, originalName string) error {
	if err := validateSQLiteRestoreNames(backupName, originalName); err != nil {
		return err
	}
	// SQLite 外键开关是连接级设置，必须在事务外修改。Connect 将连接池限制为
	// 单连接，确保 PRAGMA、事务 DDL 和恢复外键检查都作用于同一连接。
	if _, err := a.db.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return fmt.Errorf("sqlite: 关闭外键检查失败: %w", err)
	}
	foreignKeysEnabled := false
	defer func() {
		if !foreignKeysEnabled {
			_, _ = a.db.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
		}
	}()

	// SQLite 支持事务性 DDL。先开启事务，再检查目标表，保证 DROP 成功而
	// 后续备份表重命名失败时，原目标表仍可由 rollback 完整恢复。
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: 开始恢复事务失败: %w", err)
	}
	rollback := func(cause error) error {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && rollbackErr != sql.ErrTxDone {
			return fmt.Errorf("%w；回滚恢复事务失败: %v", cause, rollbackErr)
		}
		return cause
	}

	var count int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND lower(name)=lower(?)", originalName).Scan(&count); err != nil {
		return rollback(fmt.Errorf("sqlite: 检查恢复目标是否存在失败: %w", err))
	}
	if count > 0 {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("DROP TABLE %s", escapeIdent(originalName))); err != nil {
			return rollback(fmt.Errorf("sqlite: 恢复备份时删除当前表失败: %w", err))
		}
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s RENAME TO %s", escapeIdent(backupName), escapeIdent(originalName))); err != nil {
		return rollback(fmt.Errorf("sqlite: 恢复备份失败 (%s→%s): %w", backupName, originalName, err))
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: 提交恢复事务失败: %w", err)
	}

	if _, err := a.db.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
		return fmt.Errorf("sqlite: 恢复完成但重新启用外键检查失败: %w", err)
	}
	foreignKeysEnabled = true
	return nil
}

// DropBackup 删除备份表
func (a *Adapter) DropBackup(ctx context.Context, backupName string) error {
	if !isValidSQLiteBackupName(backupName) {
		return fmt.Errorf("sqlite: refusing to drop non-backup table %q", backupName)
	}
	_, err := a.db.ExecContext(ctx, fmt.Sprintf("DROP TABLE IF EXISTS %s", escapeIdent(backupName)))
	if err != nil {
		return fmt.Errorf("sqlite: 删除备份表失败: %w", err)
	}
	return nil
}
// GenerateCreateTableDDL 生成建表 SQL（类型经 typeconv 映射，支持异构迁移）
// 注意：禁止使用 CREATE TABLE IF NOT EXISTS —— 目标表已存在时建表会被
// 静默跳过，掩盖前置的备份/删除判断失效，导致数据重复追加。
func (a *Adapter) GenerateCreateTableDDL(table types.TableSchema) (string, error) {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("CREATE TABLE %s (\n", escapeIdent(table.Name)))

	for i, col := range table.Columns {
		if i > 0 {
			sb.WriteString(",\n")
		}
		sb.WriteString("  ")
		sb.WriteString(escapeIdent(col.Name) + " ")

		// 类型映射
		sb.WriteString(a.MapType(col))

	// SQLite AUTOINCREMENT 必须写成列级 "INTEGER PRIMARY KEY AUTOINCREMENT"，
	// 不能写在表级 PRIMARY KEY(...) 里。单列自增主键在列定义中声明并标记跳过表级主键。
	if col.AutoIncrement && col.IsPrimaryKey && !col.Generated {
		sb.WriteString(" PRIMARY KEY AUTOINCREMENT")
	}

	if !col.Nullable && !col.Generated && !(col.AutoIncrement && col.IsPrimaryKey) {
		sb.WriteString(" NOT NULL")
	}

		if col.DefaultValue != nil && *col.DefaultValue != "" && !col.AutoIncrement && !col.Generated {
			if quoted := typeconv.FormatDefault(*col.DefaultValue); quoted != "" {
				sb.WriteString(" DEFAULT " + quoted)
			}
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
	// 也检查列上的 isPrimaryKey 标记
	if len(pkCols) == 0 {
		for _, col := range table.Columns {
			if col.IsPrimaryKey {
				pkCols = append(pkCols, col.Name)
			}
		}
	}
	// 如果主键是单列且已在列级声明 PRIMARY KEY AUTOINCREMENT，跳过表级 PRIMARY KEY
	hasInlineAutoIncPK := false
	if len(pkCols) == 1 {
		for _, col := range table.Columns {
			if col.Name == pkCols[0] && col.AutoIncrement && col.IsPrimaryKey {
				hasInlineAutoIncPK = true
				break
			}
		}
	}
	if len(pkCols) > 0 && !hasInlineAutoIncPK {
		sb.WriteString(",\n  PRIMARY KEY (")
		for i, c := range pkCols {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(escapeIdent(c))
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
		sb.WriteString(fmt.Sprintf("  CONSTRAINT %s CHECK %s", escapeIdent(ck.Name), def))
	}

	// 外键内联：SQLite 不支持 ALTER TABLE ADD CONSTRAINT，
	// 外键必须在建表时定义，否则静默丢失（此前外键完全没被迁移）
	for _, fk := range table.ForeignKeys {
		// 跳过引用列为空的外键：源库可能未显式指定引用列（RefColumns 含空字符串）
		if len(fk.Columns) == 0 || fk.RefTable == "" || len(fk.RefColumns) == 0 {
			continue
		}
		hasEmpty := false
		for _, c := range fk.RefColumns {
			if strings.TrimSpace(c) == "" {
				hasEmpty = true
				break
			}
		}
		if hasEmpty {
			continue
		}
		fkName := fk.Name
		if fkName == "" {
			fkName = fmt.Sprintf("FK_%s_%s", table.Name, fk.RefTable)
		}
		sb.WriteString(fmt.Sprintf(",\n  CONSTRAINT %s FOREIGN KEY (", escapeIdent(fkName)))
		for i, c := range fk.Columns {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(escapeIdent(c))
		}
		sb.WriteString(") REFERENCES " + escapeIdent(fk.RefTable) + " (")
		for i, c := range fk.RefColumns {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(escapeIdent(c))
		}
		sb.WriteString(")")
if fk.OnDelete != "" && !strings.EqualFold(strings.ReplaceAll(fk.OnDelete, "_", " "), "NO ACTION") {
	sb.WriteString(" ON DELETE " + strings.ToUpper(strings.ReplaceAll(fk.OnDelete, "_", " ")))
}
if fk.OnUpdate != "" && !strings.EqualFold(strings.ReplaceAll(fk.OnUpdate, "_", " "), "NO ACTION") {
	sb.WriteString(" ON UPDATE " + strings.ToUpper(strings.ReplaceAll(fk.OnUpdate, "_", " ")))
}
	}

	sb.WriteString("\n)")

	// 索引需要单独创建
	for _, idx := range table.Indexes {
		if idx.IsPrimary {
			continue
		}
		// sqlite_autoindex_<table>_<n> 是 SQLite 内部保留名，目标库 CREATE INDEX 使用会报
		// "object name reserved for internal use"，必须重命名为普通名称
		idxName := idx.Name
		if strings.HasPrefix(idxName, "sqlite_autoindex_") {
			idxName = fmt.Sprintf("idx_%s_%s", table.Name, strings.Join(idx.Columns, "_"))
		}
		sb.WriteString(";\n")
		if idx.IsUnique {
			sb.WriteString("CREATE UNIQUE INDEX ")
		} else {
			sb.WriteString("CREATE INDEX ")
		}
		sb.WriteString(fmt.Sprintf("IF NOT EXISTS %s ON %s (", escapeIdent(idxName), escapeIdent(table.Name)))
		for i, c := range idx.Columns {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(escapeIdent(c))
		}
		sb.WriteString(")")
	}

	return sb.String(), nil
}

// GenerateDropTableDDL 生成删表 SQL
func (a *Adapter) GenerateDropTableDDL(tableName string) (string, error) {
	return fmt.Sprintf("DROP TABLE IF EXISTS %s", escapeIdent(tableName)), nil
}

// resolveActualTableName 查找目标库中实际存储的表名（大小写不敏感）
// 跨库迁移时源库表名大小写可能与目标库不一致（如 PG 返回大写 USERS，SQLite 存储为 users）
func (a *Adapter) resolveActualTableName(ctx context.Context, tableName string) string {
	var actual string
	err := a.db.QueryRowContext(ctx, `
		SELECT name FROM sqlite_master
		WHERE type='table' AND lower(name)=lower(?)
		LIMIT 1
	`, tableName).Scan(&actual)
	if err == nil && actual != "" {
		return actual
	}
	return tableName
}

// ReadData 按偏移量分页读取数据
func (a *Adapter) ReadData(ctx context.Context, tableName string, offset, limit int) ([]types.Row, error) {
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("sqlite: 获取表结构失败: %w", err)
	}

	cols := schemaColumnNames(schema)
	query := fmt.Sprintf("SELECT * FROM %s LIMIT %d OFFSET %d", escapeIdent(tableName), limit, offset)
	return a.scanRows(ctx, query, nil, cols)
}

// ReadDataKeyset 基于单列主键的游标分页读取
func (a *Adapter) ReadDataKeyset(ctx context.Context, tableName, keyColumn string, lastKey any, limit int) ([]types.Row, error) {
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("sqlite: 获取表结构失败: %w", err)
	}

	cols := schemaColumnNames(schema)
	query := fmt.Sprintf("SELECT * FROM %s", escapeIdent(tableName))
	args := []any{}
	if lastKey != nil {
		args = append(args, lastKey)
		query += fmt.Sprintf(" WHERE %s > ?", escapeIdent(keyColumn))
	}
	query += fmt.Sprintf(" ORDER BY %s ASC LIMIT %d", escapeIdent(keyColumn), limit)
	return a.scanRows(ctx, query, args, cols)
}

// WriteData 批量写入数据（多值 INSERT + 事务保证批次原子性）
// 使用 VALUES (?,?),(?,?),... 多值 INSERT 替代逐行 ExecContext，
// 大幅减少系统调用，大表迁移性能提升 3-5 倍。
func (a *Adapter) WriteData(ctx context.Context, tableName string, columns []string, rows []types.Row) error {
	if len(rows) == 0 {
		return nil
	}

	// 预处理 time.Time 值，统一格式化为标准 datetime
	processedRows := make([][]any, len(rows))
	for i, row := range rows {
		values := make([]any, len(columns))
		for j, col := range columns {
			if val, ok := row[col]; ok {
				// time.Time 直写会以 Go 字符串形式落入 TEXT 列，统一转为标准 datetime 格式；
				// .999 在毫秒为零时省略小数部分，非零时保留毫秒，避免精度静默丢失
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

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: 开启事务失败: %w", err)
	}

	// SQLite 参数上限 32766，每批不超过 500 行（安全裕量）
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
			escapeIdent(tableName),
			quoteIdentifiers(columns),
			strings.Join(valueParts, ","),
		)

		args := make([]any, 0, len(batch)*len(columns))
		for _, vals := range batch {
			args = append(args, vals...)
		}

		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			tx.Rollback()
			return fmt.Errorf("sqlite: 写入数据失败 (offset=%d, batch=%d): %w", offset, len(batch), err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: 提交事务失败: %w", err)
	}

	return nil
}

// ExecContext 执行原始 SQL 语句
func (a *Adapter) ExecContext(ctx context.Context, sqlText string) error {
	_, err := a.db.ExecContext(ctx, sqlText)
	return err
}

// MapType 将源数据库的列类型映射为 SQLite 类型
func (a *Adapter) MapType(col types.ColumnMeta) string {
	return typeconv.ToSQLite(typeconv.Normalize(col.BaseType), col)
}

// scanRows 执行查询并按列名映射为 Row
// 二进制安全：通过 ColumnTypes 识别 BLOB 列，保留 []byte 不转 string，
// 防止 BLOB 数据被损坏（NULL 字节、非 UTF-8 字节丢失）。
func (a *Adapter) scanRows(ctx context.Context, query string, args []any, cols []string) ([]types.Row, error) {
	rows, err := a.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: 查询数据失败: %w", err)
	}
	defer rows.Close()

	// 检测二进制列（BLOB），保留 []byte 不转 string
	colTypes, _ := rows.ColumnTypes()
	isBinary := make([]bool, len(cols))
	for i, ct := range colTypes {
		if i >= len(cols) {
			break
		}
		// SQLite 驱动通过声明类型识别 BLOB 列
		typeName := strings.ToUpper(ct.DatabaseTypeName())
		if typeName == "BLOB" || strings.Contains(typeName, "BINARY") {
			isBinary[i] = true
		}
	}

	var result []types.Row
	for rows.Next() {
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("sqlite: 读取数据失败: %w", err)
		}
		row := make(types.Row)
		for i, col := range cols {
			if b, ok := values[i].([]byte); ok {
				if isBinary[i] {
					// BLOB 列保留原始字节，防止二进制数据被损坏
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
		return nil, fmt.Errorf("sqlite: 遍历数据失败: %w", err)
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

// GetTriggers 获取 SQLite 触发器定义
func (a *Adapter) GetTriggers(ctx context.Context) ([]types.TriggerMeta, error) {
	rows, err := a.db.QueryContext(ctx, `
		SELECT name, sql FROM sqlite_master
		WHERE type='trigger' AND name NOT LIKE 'sqlite_%'
		ORDER BY name
	`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: 查询触发器失败: %w", err)
	}
	defer rows.Close()

	var triggers []types.TriggerMeta
	for rows.Next() {
		var name, sqlText sql.NullString
		if err := rows.Scan(&name, &sqlText); err != nil {
			return nil, fmt.Errorf("sqlite: 读取触发器失败: %w", err)
		}
		if !name.Valid || !sqlText.Valid {
			continue
		}
		trigger := types.TriggerMeta{
			Name: name.String,
			Body: sqlText.String,
		}
		triggers = append(triggers, trigger)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: 遍历触发器失败: %w", err)
	}
	return triggers, nil
}

// GetRoutines SQLite 不支持存储过程，返回空切片
func (a *Adapter) GetRoutines(ctx context.Context) ([]types.RoutineMeta, error) {
	return nil, nil
}

// GenerateTriggerDDL 将触发器转换为目标方言的 DDL
func (a *Adapter) GenerateTriggerDDL(trigger types.TriggerMeta, targetDialect types.DatabaseType) (string, error) {
	switch targetDialect {
	case types.SQLite:
		return trigger.Body, nil // SQLite 原样输出（Body 本身是完整 CREATE TRIGGER 语句）
	case types.PostgreSQL, types.OpenGauss, types.KingbaseES, types.CockroachDB, types.MySQL,
		types.MariaDB, types.TiDB, types.OceanBase:
		// trigger.Body 是 SQLite 的完整 CREATE TRIGGER 语句（含 FOR EACH ROW EXECUTE 语义差异、
		// RAISE() 等专有语法）。旧实现在 MySQL 目标上前面拼接 MySQL 头部、在 PG 目标上原样执行，
		// 两者都会产出语法错误或错误语义的 SQL。跨方言触发器转换复杂，显式报错。
		return "", fmt.Errorf("sqlite: 暂不支持将触发器自动转换为 %s 方言，请手动迁移（触发器 %s）", targetDialect, trigger.Name)
	default:
		return "", fmt.Errorf("sqlite: 不支持的目标方言 %s", targetDialect)
	}
}

// GenerateRoutineDDL SQLite 不支持存储过程，直接返回错误
func (a *Adapter) GenerateRoutineDDL(routine types.RoutineMeta, targetDialect types.DatabaseType) (string, error) {
	return "", fmt.Errorf("sqlite: 不支持存储过程/函数迁移")
}

// escapeIdent 以 SQL 方式转义标识符（双写引号），不能用 Go 的 %q——
// 那会对 " 产生 \" 转义，在 SQL 里是字面反斜杠
func escapeIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// ReadDataByPhysicalRowID 基于 SQLite rowid 的物理行游标分页。
// SQLite 的 rowid 是内置的物理行标识符（整数自增），即使无主键也可用。
// 返回的每行包含 _physrowid 列存储 rowid，编排器用它推进游标并在写入前移除。
func (a *Adapter) ReadDataByPhysicalRowID(ctx context.Context, tableName string, lastRowID any, limit int) ([]types.Row, error) {
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("sqlite: 获取表结构失败: %w", err)
	}
	cols := schemaColumnNames(schema)
	if len(cols) == 0 {
		return nil, fmt.Errorf("sqlite: 表 %s 无可读列", tableName)
	}

	colList := quoteIdentifiers(cols)
	var query string
	var args []any
	if lastRowID != nil {
		query = fmt.Sprintf("SELECT %s, rowid AS _physrowid FROM %s WHERE rowid > ? ORDER BY rowid LIMIT ?",
			colList, escapeIdent(tableName))
		args = append(args, lastRowID, limit)
	} else {
		query = fmt.Sprintf("SELECT %s, rowid AS _physrowid FROM %s ORDER BY rowid LIMIT ?",
			colList, escapeIdent(tableName))
		args = append(args, limit)
	}

	allCols := append(append([]string{}, cols...), "_physrowid")
	return a.scanRows(ctx, query, args, allCols)
}

// quoteIdentifiers 给列名加引号
func quoteIdentifiers(cols []string) string {
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = escapeIdent(c)
	}
	return strings.Join(quoted, ", ")
}
