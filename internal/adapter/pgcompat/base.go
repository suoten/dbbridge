// Package pgcompat 提供基于 PostgreSQL 线协议的共享适配器基座。
//
// PostgreSQL、openGauss、KingbaseES、CockroachDB 共用本实现，
// 通过 Option 表达差异（注释支持、二进制类型等）。
package pgcompat

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"dbbridge/internal/typeconv"
	types "dbbridge/pkg"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib" // pgx stdlib：注册 driver 并提供底层连接桥接
	"github.com/lib/pq"              // openGauss/KingbaseES 等国产分支使用

	"io"
)

// Option 基座行为选项
type Option func(*Base)

// WithNoComments 禁用注释读写与 COMMENT ON 生成（如 CockroachDB）
func WithNoComments() Option {
	return func(b *Base) { b.noComments = true }
}

// WithBinaryType 自定义二进制类型名（默认 BYTEA，CockroachDB 为 BYTES）
func WithBinaryType(t string) Option {
	return func(b *Base) { b.binaryType = t }
}

// Base PostgreSQL 兼容协议适配器基座。
type Base struct {
	Brand      string // 品牌名，用于错误信息
	db         *sql.DB
	driver     string // "pgx"（postgres/CockroachDB/TimescaleDB）或 "postgres"（lib/pq：openGauss/KingbaseES），Connect 时确定
	noComments bool
	binaryType string
	tablespace string // 目标表空间（可选，CREATE TABLE 时追加 TABLESPACE 子句）
	runSuffix  string // 本次运行唯一后缀（索引命名去重，见 types.RunSuffixAware）
	filters    map[string]string // 按表 WHERE 过滤（源端读取生效，见 SetTableFilters）
}

// sqlDriver 按品牌选择底层驱动：
//   - pgx v5（二进制协议，速度快；原生 COPY/取消支持）：postgres 主线、
//     CockroachDB、TimescaleDB
//   - lib/pq：openGauss / KingbaseES 等国产分支——pgx 对其协议扩展与
//     认证方式的兼容性无法在本地验证，保守保留（行为与历史版本一致）
func (a *Base) sqlDriver() string {
	switch a.brand() {
	case "postgres", "CockroachDB", "TimescaleDB":
		return "pgx"
	default:
		return "postgres"
	}
}

// SetRunSuffix 注入本次运行唯一后缀（PG 索引名 schema 级唯一，
// 备份表会携带旧索引名存活，重跑迁移需去重）
func (a *Base) SetRunSuffix(suffix string) {
	a.runSuffix = suffix
}

// SetTableFilters 设置按表 WHERE 过滤条件（源端所有数据读取与行数统计生效）。
// 键为源表名（支持裸名与 schema 限定名）；值为 SQL 条件表达式（由具备
// 源库权限的操作者输入）。结构迁移不受过滤影响。
func (a *Base) SetTableFilters(filters map[string]string) {
	a.filters = filters
}

// whereFilterFor 返回表的过滤条件（裸名与限定名均匹配）
func (a *Base) whereFilterFor(tableName string) (string, bool) {
	if len(a.filters) == 0 {
		return "", false
	}
	if f, ok := a.filters[tableName]; ok && strings.TrimSpace(f) != "" {
		return f, true
	}
	_, bare := types.SplitQualified(tableName)
	if f, ok := a.filters[bare]; ok && strings.TrimSpace(f) != "" {
		return f, true
	}
	return "", false
}

// runIndexName 为索引名追加运行后缀（未注入后缀时原样返回）
func (a *Base) runIndexName(name string) string {
	if a.runSuffix == "" {
		return name
	}
	return name + "_" + a.runSuffix
}

// New 创建基座实例
func New(brand string, opts ...Option) *Base {
	b := &Base{Brand: brand, binaryType: "BYTEA"}
	for _, opt := range opts {
		opt(b)
	}
	return b
}

// Connect 连接 PostgreSQL 数据库
func (a *Base) Connect(ctx context.Context, config types.ConnectionConfig) error {
	sslmode := config.SSLMode
	if sslmode == "" {
		sslmode = "prefer"
	}
	// 通过 URL 形式构造连接串，url.UserPassword 会自动编码密码中的特殊字符
	query := url.Values{"sslmode": []string{sslmode}}
	// 支持通过环境变量传递 SSL 证书路径（CockroachDB 安全模式等场景）
	// lib/pq 也支持 PGSSLROOTCERT/PGSSLCERT/PGSSLKEY 环境变量，
	// 但通过 URL 参数更可靠（不依赖进程级环境变量）
	if cert := os.Getenv("PGSSLROOTCERT"); cert != "" {
		query.Set("sslrootcert", cert)
	}
	if cert := os.Getenv("PGSSLCERT"); cert != "" {
		query.Set("sslcert", cert)
	}
	if key := os.Getenv("PGSSLKEY"); key != "" {
		query.Set("sslkey", key)
	}
	dsn := &url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(config.Username, config.Password),
		Host:     fmt.Sprintf("%s:%d", config.Host, config.Port),
		Path:     config.Database,
		RawQuery: query.Encode(),
	}
	// 使用 sql.Open 而非 NewConnector：对 CockroachDB 等非标准 PG 后端的握手兼容性更好；
	// driver 按 brand 选择（见 sqlDriver）：postgres 主线走 pgx v5 stdlib，
	// openGauss/KingbaseES 等走 lib/pq
	a.driver = a.sqlDriver()
	db, err := sql.Open(a.driver, dsn.String())
	if err != nil {
		return fmt.Errorf("%s: 构造连接串失败: %w", a.brand(), err)
	}
	db.SetMaxOpenConns(10)
	// sql.Open 不实际建连，用 Ping 立刻暴露认证/网络/数据库不存在等错误
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return fmt.Errorf("%s: 连接失败: %w", a.brand(), err)
	}
	a.db = db
	return nil
}

// Close 关闭连接
func (a *Base) Close() error {
	if a.db != nil {
		return a.db.Close()
	}
	return nil
}

func (a *Base) brand() string {
	if a.Brand == "" {
		return "postgres"
	}
	return a.Brand
}

// GetVersion 获取数据库版本
func (a *Base) GetVersion(ctx context.Context) (string, error) {
	var version string
	err := a.db.QueryRowContext(ctx, "SELECT version()").Scan(&version)
	if err != nil {
		return "", fmt.Errorf("%s: 获取版本失败: %w", a.brand(), err)
	}
	return version, nil
}

// GetTables 获取所有表。
// 注意排除声明式分区的子表（relispartition）：它们由分区父表统一代表
// （SELECT 父表即覆盖全部分区数据），单独列出会导致父表+子分区各迁一遍
// 造成数据翻倍，且目标库分区结构无法保持。
func (a *Base) GetTables(ctx context.Context) ([]types.TableMeta, error) {
	commentExpr := `COALESCE(obj_description(c.oid, 'pg_class'), '')`
	if a.noComments {
		commentExpr = `''`
	}
	rows, err := a.db.QueryContext(ctx, `
		SELECT c.relname, `+commentExpr+`
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public'
		AND c.relkind IN ('r', 'p')
		AND NOT c.relispartition
		ORDER BY c.relname
	`)
	if err != nil {
		return nil, fmt.Errorf("%s: 查询表列表失败: %w", a.brand(), err)
	}
	defer rows.Close()

	var tables []types.TableMeta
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

// normalizePGDefault 规范化 information_schema.columns.column_default：
// PG 会在默认值后附加 ::类型 转换（如 'pending'::character varying、NULL::text、'0'::numeric、
// nextval('t_id_seq'::regclass)），原样迁移到 MySQL 等库会语法错误。
// 注意：字面量本身也可能含 ::（如 'a::b'::text），所以从最后一个 :: 剥离，
// 且只有剥离后是完整的引号字面量/NULL/函数调用才接受，否则保守保留原值。
func normalizePGDefault(def string) string {
	v := strings.TrimSpace(def)
	// 找位于顶层（括号深度 0 且不在字符串字面量内）的最后一个 "::<类型>"。
	// 不能简单 LastIndex：nextval('seq'::regclass) 的 :: 在括号内，
	// 剥掉会把函数调用切碎，只能整体保留（该列会同时被标记为 AutoIncrement，
	// DEFAULT 不会出现在生成的 DDL 中，所以保留是安全的）。
	i := -1
	depth := 0
	inStr := false
	for j := 0; j < len(v)-1; j++ {
		c := v[j]
		if inStr {
			if c == '\'' {
				inStr = false
			}
			continue
		}
		switch c {
		case '\'':
			inStr = true
		case '(':
			depth++
		case ')':
			depth--
		case ':':
			if v[j+1] == ':' && depth == 0 {
				i = j
			}
		}
	}
	if i < 0 {
		return v
	}
	left := strings.TrimSpace(v[:i])
	if strings.HasPrefix(left, "'") && strings.HasSuffix(left, "'") {
		return left
	}
	if strings.EqualFold(left, "NULL") || pgNumericPattern.MatchString(left) {
		return left
	}
	// 函数式默认值（如 now()::timestamp）剥掉尾部 cast 保留函数调用
	if strings.HasSuffix(left, ")") && strings.Contains(left, "(") {
		return left
	}
	// :: 语义不明（非常规形态），保守保留原值
	return v
}

var pgNumericPattern = regexp.MustCompile(`^-?\d+(\.\d+)?$`)

// GetTableSchema 获取表结构（支持 "schema.table" 限定名；未配置映射时查 public schema）
func (a *Base) GetTableSchema(ctx context.Context, tableName string) (types.TableSchema, error) {
	schema := types.TableSchema{
		Name: tableName,
	}
	schemaName, table := types.SplitQualified(tableName)
	schemaFilter := "table_schema = COALESCE(NULLIF($2, ''), 'public')"

	// 获取表注释（限定名需逐段拼出 regclass 引用；未配置 schema 时走 search_path）
	if !a.noComments {
		var comment sql.NullString
		ref := `"` + escapeIdent(table) + `"`
		if schemaName != "" {
			ref = `"` + escapeIdent(schemaName) + `".` + ref
		}
		err := a.db.QueryRowContext(ctx,
			`SELECT obj_description(`+ref+`::regclass, 'pg_class')`).Scan(&comment)
		if err == nil && comment.Valid {
			schema.Comment = comment.String
		}
	}

	// 获取分区信息：声明式分区父表（relkind='p'）捕获 PARTITION BY 与全部后代。
	// 查询失败静默降级（老版本 PG 无分区语法时 pg_get_partkeydef 不存在也不影响主流程）
	var relOid int64
	var relKind, partKey string
	err := a.db.QueryRowContext(ctx, `
		SELECT c.oid, c.relkind::text, COALESCE(pg_get_partkeydef(c.oid), '')
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		AND c.relkind IN ('r', 'p')
	`, table, schemaName).Scan(&relOid, &relKind, &partKey)
	if err == nil && relKind == "p" && partKey != "" {
		schema.PartitionBy = partKey
		if children, cerr := a.partitionDescendants(ctx, table, relOid); cerr == nil {
			schema.Partitions = children
		}
	}

	// 获取列信息
	rows, err := a.db.QueryContext(ctx, `
		SELECT column_name, data_type, character_maximum_length,
		       numeric_precision, numeric_scale, is_nullable,
		       column_default, ordinal_position, is_generated
		FROM information_schema.columns
		WHERE `+schemaFilter+` AND table_name = $1
		ORDER BY ordinal_position
	`, table, schemaName)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询列信息失败: %w", a.brand(), err)
	}
	defer rows.Close()

	var columns []types.ColumnMeta
	for rows.Next() {
		var name, dataType, nullable string
		var defVal sql.NullString
		var maxLen, numPrecision, numScale, ordinal sql.NullInt64
		var isGenerated string

		if err := rows.Scan(&name, &dataType, &maxLen, &numPrecision, &numScale, &nullable, &defVal, &ordinal, &isGenerated); err != nil {
			return schema, fmt.Errorf("%s: 读取列信息失败: %w", a.brand(), err)
		}

		col := types.ColumnMeta{
			Name:      name,
			DataType:  dataType,
			BaseType:  strings.ToUpper(dataType),
			Nullable:  nullable == "YES",
			Generated: isGenerated == "ALWAYS" || isGenerated == "YES",
		}

		if defVal.Valid && defVal.String != "" {
			val := normalizePGDefault(defVal.String)
			if val != "" {
				col.DefaultValue = &val
			}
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

		// 判断自增（SERIAL 或 nextval）
		if defVal.Valid && strings.Contains(defVal.String, "nextval") {
			col.AutoIncrement = true
		}

		columns = append(columns, col)
	}
	if err := rows.Err(); err != nil {
		return schema, fmt.Errorf("%s: 遍历列信息失败: %w", a.brand(), err)
	}
	schema.Columns = columns

	// 精确类型解析：information_schema 对不在 pg_catalog 的类型（PostGIS geometry/
	// geography 等扩展类型、枚举、复合类型）一律报 USER-DEFINED，数组报 ARRAY，
	// 原样写进建表 SQL 会语法错误，必须换成 pg_attribute + format_type 的精确类型名
	if err := a.resolveExactTypes(ctx, table, schemaName, columns); err != nil {
		return schema, err
	}

	// 获取主键
	pkRows, err := a.db.QueryContext(ctx, `
		SELECT kcu.column_name
		FROM information_schema.table_constraints tc
		JOIN information_schema.key_column_usage kcu
			ON tc.constraint_name = kcu.constraint_name
			AND tc.table_schema = kcu.table_schema
WHERE tc.table_schema = COALESCE(NULLIF($2, ''), 'public')
AND tc.table_name = $1
AND tc.constraint_type = 'PRIMARY KEY'
ORDER BY kcu.ordinal_position
`, table, schemaName)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询主键信息失败: %w", a.brand(), err)
	}
	var pkCols []string
	for pkRows.Next() {
		var colName string
		if err := pkRows.Scan(&colName); err != nil {
			pkRows.Close()
			return schema, fmt.Errorf("%s: 读取主键信息失败: %w", a.brand(), err)
		}
		pkCols = append(pkCols, colName)
	}
	if err := pkRows.Err(); err != nil {
		pkRows.Close()
		return schema, fmt.Errorf("%s: 遍历主键信息失败: %w", a.brand(), err)
	}
	pkRows.Close()
	if len(pkCols) > 0 {
		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name:      "PRIMARY",
			Columns:   pkCols,
			IsUnique:  true,
			IsPrimary: true,
		})
		// 标记列
		for i := range schema.Columns {
			for _, pk := range pkCols {
				if schema.Columns[i].Name == pk {
					schema.Columns[i].IsPrimaryKey = true
				}
			}
		}
	}

	// 获取外键（此前 PG 源库外键被完全丢弃，MySQL→PG 有延后添加而 PG 源无数据可延后）
	fkRows, err := a.db.QueryContext(ctx, `
		SELECT tc.constraint_name,
		       kcu.column_name,
		       ccu.table_name,
		       ccu.column_name,
		       COALESCE(rc.delete_rule, ''),
		       COALESCE(rc.update_rule, '')
		FROM information_schema.table_constraints tc
		JOIN information_schema.key_column_usage kcu
			ON tc.constraint_name = kcu.constraint_name
			AND tc.table_schema = kcu.table_schema
		JOIN information_schema.constraint_column_usage ccu
			ON ccu.constraint_name = tc.constraint_name
			AND ccu.table_schema = tc.table_schema
		LEFT JOIN information_schema.referential_constraints rc
			ON rc.constraint_name = tc.constraint_name
			AND rc.constraint_schema = tc.table_schema
		WHERE tc.table_schema = COALESCE(NULLIF($2, ''), 'public')
		AND tc.table_name = $1
		AND tc.constraint_type = 'FOREIGN KEY'
		ORDER BY tc.constraint_name, kcu.ordinal_position
	`, table, schemaName)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询外键信息失败: %w", a.brand(), err)
	}
	fkIndex := map[string]*types.ForeignKeyMeta{}
	var fkOrder []string
	for fkRows.Next() {
		var cname, colName, refTable, refCol, onDel, onUpd string
		if err := fkRows.Scan(&cname, &colName, &refTable, &refCol, &onDel, &onUpd); err != nil {
			fkRows.Close()
			return schema, fmt.Errorf("%s: 读取外键信息失败: %w", a.brand(), err)
		}
		fk, ok := fkIndex[cname]
		if !ok {
			fk = &types.ForeignKeyMeta{Name: cname, RefTable: refTable, OnDelete: onDel, OnUpdate: onUpd}
			fkIndex[cname] = fk
			fkOrder = append(fkOrder, cname)
		}
		fk.Columns = append(fk.Columns, colName)
		fk.RefColumns = append(fk.RefColumns, refCol)
	}
	if err := fkRows.Err(); err != nil {
		fkRows.Close()
		return schema, fmt.Errorf("%s: 遍历外键信息失败: %w", a.brand(), err)
	}
	fkRows.Close()
	for _, name := range fkOrder {
		schema.ForeignKeys = append(schema.ForeignKeys, *fkIndex[name])
	}

	// 获取索引（schema 过滤与列/主键查询一致，支持限定名）
	idxRows, err := a.db.QueryContext(ctx, `
		SELECT i.relname as index_name,
		       array_agg(a.attname ORDER BY x.n),
		       ix.indisunique
		FROM pg_index ix
		JOIN pg_class t ON t.oid = ix.indrelid
		JOIN pg_class i ON i.oid = ix.indexrelid
		JOIN pg_namespace n ON n.oid = t.relnamespace
		CROSS JOIN LATERAL (
			SELECT unnest(ix.indkey) AS attnum, generate_subscripts(ix.indkey, 1) AS n
		) x
		JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = x.attnum
		WHERE t.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		AND NOT ix.indisprimary
		GROUP BY i.relname, ix.indisunique
	`, table, schemaName)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询索引信息失败: %w", a.brand(), err)
	}
	defer idxRows.Close()
	for idxRows.Next() {
		var idxName string
		var colArray []string
		var isUnique bool
		// lib/pq 不能直接 Scan text[] 到 []string，需 pq.Array 包装，否则索引静默丢失
		if err := idxRows.Scan(&idxName, pq.Array(&colArray), &isUnique); err != nil {
			return schema, fmt.Errorf("%s: 读取索引信息失败: %w", a.brand(), err)
		}
		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name:     idxName,
			Columns:  colArray,
			IsUnique: isUnique,
		})
	}
	if err := idxRows.Err(); err != nil {
		return schema, fmt.Errorf("%s: 遍历索引信息失败: %w", a.brand(), err)
	}

	// 补充索引完整定义与访问方法（pg_get_indexdef 含 USING 方法/表达式列/操作符类/部分索引谓词）。
	// 仅供 PG 系重建保真索引用；查询失败（如 CockroachDB 无 pg_am/pg_get_indexdef）静默降级，
	// 回退到按列名重建 btree 的旧行为。
	defRows, err := a.db.QueryContext(ctx, `
		SELECT i.relname, am.amname, pg_get_indexdef(i.oid)
		FROM pg_index ix
		JOIN pg_class i ON i.oid = ix.indexrelid
		JOIN pg_class t ON t.oid = ix.indrelid
		JOIN pg_namespace n ON n.oid = t.relnamespace
		JOIN pg_am am ON am.oid = i.relam
		WHERE t.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		AND NOT ix.indisprimary
	`, table, schemaName)
	if err == nil {
		defs := map[string][2]string{}
		for defRows.Next() {
			var name, method, def string
			if err := defRows.Scan(&name, &method, &def); err == nil {
				defs[name] = [2]string{method, def}
			}
		}
		defRows.Close()
		for i := range schema.Indexes {
			if d, ok := defs[schema.Indexes[i].Name]; ok {
				schema.Indexes[i].Type = strings.ToUpper(d[0])
				schema.Indexes[i].Definition = d[1]
			}
		}
	} else {
		defRows.Close()
	}

	// CHECK 约束：pg_constraint.conbinode（二进制表达式）可用 pg_get_expr 还原为文本
	// 使用限定名构造 regclass，避免 search_path 不含目标 schema 时转型失败
	checkRef := `"` + escapeIdent(table) + `"`
	if schemaName != "" {
		checkRef = `"` + escapeIdent(schemaName) + `".` + checkRef
	}
	checkRows, err := a.db.QueryContext(ctx, `
		SELECT conname, pg_get_expr(conbinode, conrelid)
		FROM pg_constraint
		WHERE contype = 'c' AND conrelid = `+checkRef+`::regclass
		ORDER BY conname
	`)
	if err == nil {
		for checkRows.Next() {
			var name, def string
			if err := checkRows.Scan(&name, &def); err == nil {
				schema.Checks = append(schema.Checks, types.CheckMeta{
					Name:       name,
					Definition: def,
				})
			}
		}
		checkRows.Close()
	}

	return schema, nil
}

// GetRowCount 获取表的行数
// GetEstimatedRowCount 返回表行数估算值（pg_class.reltuples，毫秒级）。
// 依赖统计信息新鲜度：迁移后需 ANALYZE 更新；从未收集（-1）时归 0 返回
//（调用方应回退精确 COUNT，避免用不可靠估算造成误判）。
func (a *Base) GetEstimatedRowCount(ctx context.Context, tableName string) (int64, error) {
	schemaName, bare := types.SplitQualified(tableName)
	var regclass string
	if schemaName != "" {
		regclass = fmt.Sprintf(`"%s"."%s"`, escapeIdent(schemaName), escapeIdent(bare))
	} else {
		regclass = fmt.Sprintf(`"%s"`, escapeIdent(bare))
	}
	query := fmt.Sprintf(`SELECT GREATEST(reltuples, 0)::bigint FROM pg_class WHERE oid = to_regclass('%s')::oid`, regclass)
	var est int64
	err := a.db.QueryRowContext(ctx, query).Scan(&est)
	if err != nil {
		return 0, fmt.Errorf("%s: 获取估算行数失败: %w", a.brand(), err)
	}
	return est, nil
}

func (a *Base) GetRowCount(ctx context.Context, tableName string) (int64, error) {
	var count int64
	where, _ := a.whereFilterFor(tableName)
	whereSQL := ""
	if where != "" {
		whereSQL = ` WHERE ` + where
	}
	err := a.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s%s`, qualifyTable(tableName), whereSQL)).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("%s: 获取行数失败: %w", a.brand(), err)
	}
	return count, nil
}

// TableExists 检查表是否存在（支持 "schema.table" 限定名；未配置时查 public）
func (a *Base) TableExists(ctx context.Context, tableName string) (bool, error) {
	var count int
	schemaName, table := types.SplitQualified(tableName)
	err := a.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM information_schema.tables
		WHERE table_schema = COALESCE(NULLIF($1, ''), 'public') AND table_name = $2
	`, schemaName, table).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("%s: 检查表存在失败: %w", a.brand(), err)
	}
	return count > 0, nil
}

// PartitionChildren 实现 types.TableHierarchyAware：返回分区后代（深度升序父先子后）。
// 非分区表或表不存在时返回空切片。
func (a *Base) PartitionChildren(ctx context.Context, tableName string) ([]types.PartitionMeta, error) {
	schemaName, table := types.SplitQualified(tableName)
	var oid int64
	var relKind string
	err := a.db.QueryRowContext(ctx, `
		SELECT c.oid, c.relkind::text
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
	`, table, schemaName).Scan(&oid, &relKind)
	if err != nil {
		if err == sql.ErrNoRows {
			return []types.PartitionMeta{}, nil
		}
		return nil, fmt.Errorf("%s: 查询表失败: %w", a.brand(), err)
	}
	if relKind != "p" {
		return []types.PartitionMeta{}, nil
	}
	return a.partitionDescendants(ctx, table, oid)
}

// partitionDescendants 递归查询分区表全部后代（含多级分区，深度升序、父先子后）。
// Parent 字段按 oid→名字映射解析（根表名或先扫到的分区名）。
type partitionQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (a *Base) partitionDescendants(ctx context.Context, rootName string, rootOid int64) ([]types.PartitionMeta, error) {
	return a.partitionDescendantsWith(ctx, a.db, rootName, rootOid)
}

func (a *Base) partitionDescendantsWith(ctx context.Context, queryer partitionQueryer, rootName string, rootOid int64) ([]types.PartitionMeta, error) {
	rows, err := queryer.QueryContext(ctx, `
		WITH RECURSIVE parts AS (
			SELECT i.inhrelid AS oid, i.inhparent AS parent_oid, 1 AS depth
			FROM pg_inherits i
			WHERE i.inhparent = $1
			UNION ALL
			SELECT i.inhrelid, i.inhparent, parts.depth + 1
			FROM pg_inherits i
			JOIN parts ON i.inhparent = parts.oid
		)
		SELECT p.oid, p.parent_oid, p.depth, c.relname,
		       COALESCE(pg_get_expr(c.relpartbound, c.oid), ''),
		       c.relkind = 'p',
		       COALESCE(pg_get_partkeydef(c.oid), '')
		FROM parts p
		JOIN pg_class c ON c.oid = p.oid
		ORDER BY p.depth, c.relname
	`, rootOid)
	if err != nil {
		return nil, fmt.Errorf("%s: 查询分区后代失败: %w", a.brand(), err)
	}
	defer rows.Close()

	nameByOid := map[int64]string{rootOid: rootName}
	var out []types.PartitionMeta
	for rows.Next() {
		var oid, parentOid, depth int64
		var m types.PartitionMeta
		if err := rows.Scan(&oid, &parentOid, &depth, &m.Name, &m.Bound, &m.IsPartitioned, &m.PartitionBy); err != nil {
			return nil, fmt.Errorf("%s: 读取分区后代失败: %w", a.brand(), err)
		}
		_ = depth // 深度仅用于 SQL 层排序，保证父先子后
		m.Parent = nameByOid[parentOid]
		nameByOid[oid] = m.Name
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: 遍历分区后代失败: %w", a.brand(), err)
	}
	return out, nil
}

// PostgreSQL 标识符默认最多 63 字节。备份名不能依赖服务端静默截断，
// 否则恢复时无法可靠还原原始名称；遇到超长名称时必须在任何 DDL 前失败。
const pgMaxIdentifierBytes = 63

func pgBackupIdentifier(originalName, token string) (string, error) {
	name := fmt.Sprintf("_bak_%s_%s", originalName, token)
	if len([]byte(name)) > pgMaxIdentifierBytes {
		return "", fmt.Errorf("备份标识符 %q 长度为 %d 字节，超过 PostgreSQL %d 字节限制", name, len([]byte(name)), pgMaxIdentifierBytes)
	}
	return name, nil
}

// BackupTable 将表重命名为备份表名（支持 "schema.table" 限定名，
// ALTER TABLE ... RENAME TO 的目标不带 schema，重命名后留在原 Schema，
// 返回限定名便于后续恢复/删除定位）。
// 分区父表：附带后代一并改名为 _bak_<子表名>_<时间戳>——RENAME 父表不会
// 改子分区名，若不处理，重跑迁移建同名分区必然冲突。
func (a *Base) BackupTable(ctx context.Context, tableName string) (string, error) {
	schemaName, table := types.SplitQualified(tableName)
	// 纳秒级 UTC 批次令同一秒内连续备份拥有不同名称；名称超限时明确拒绝，
	// 不让 PostgreSQL 自动截断后造成备份覆盖或无法恢复。
	ts := time.Now().UTC().Format("20060102_150405_000000000")
	backupName, err := pgBackupIdentifier(table, ts)
	if err != nil {
		return "", fmt.Errorf("%s: 生成备份表名失败: %w", a.brand(), err)
	}
	qualifiedBackup := backupName
	if schemaName != "" {
		qualifiedBackup = schemaName + "." + backupName
	}

	// 父表和所有后代分区在同一事务内改名，避免只备份父表却遗漏子分区。
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("%s: 开始备份事务失败: %w", a.brand(), err)
	}
	defer tx.Rollback()

	var parentOID int64
	var relKind string
	if err := tx.QueryRowContext(ctx, `
		SELECT c.oid, c.relkind::text
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		  AND c.relkind IN ('r', 'p')
	`, table, schemaName).Scan(&parentOID, &relKind); err != nil {
		return "", fmt.Errorf("%s: 备份表失败（定位 %s 失败）: %w", a.brand(), tableName, err)
	}

	var children []types.PartitionMeta
	if relKind == "p" {
		children, err = a.partitionDescendantsWith(ctx, tx, table, parentOID)
		if err != nil {
			return "", fmt.Errorf("%s: 读取表 %s 的分区层级失败，未执行备份: %w", a.brand(), tableName, err)
		}
	}

	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s RENAME TO "%s"`,
		qualifyTable(tableName), escapeIdent(backupName))); err != nil {
		return "", fmt.Errorf("%s: 备份表失败 (%s→%s): %w", a.brand(), tableName, qualifiedBackup, err)
	}

	backupChildren := make(map[string]string, len(children))
	for _, child := range children {
		backupChild, nameErr := pgBackupIdentifier(child.Name, ts)
		if nameErr != nil {
			return "", fmt.Errorf("%s: 生成分区 %s 的备份名失败，未执行备份: %w", a.brand(), child.Name, nameErr)
		}
		backupChildren[child.Name] = backupChild
	}
	for _, child := range children {
		backupChild := backupChildren[child.Name]
		childRef := qualifyTable(child.Name)
		if schemaName != "" {
			childRef = qualifyTable(schemaName + "." + child.Name)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s RENAME TO "%s"`,
			childRef, escapeIdent(backupChild))); err != nil {
			return "", fmt.Errorf("%s: 备份分区 %s 失败，事务已回滚: %w", a.brand(), child.Name, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("%s: 提交备份事务失败: %w", a.brand(), err)
	}
	return qualifiedBackup, nil
}

// RestoreFromBackup 从备份表恢复（删除当前同名表，将备份表重命名回原表名）。
// 注意：RENAME TO 目标侧不能带 schema（PG 语法限制），
// 重命名后留在备份表所在 schema（与原表同 schema，语义正确）。
// 分区层级：备份的后代分区按 _bak_ 前缀+时间戳逆改名回原名，恢复完整层级。
func (a *Base) RestoreFromBackup(ctx context.Context, backupName, originalName string) error {
	backupSchema, backupBare := types.SplitQualified(backupName)
	originalSchema, originalBare := types.SplitQualified(originalName)
	if backupSchema != originalSchema {
		return fmt.Errorf("%s: 备份表 %s 与目标表 %s 不在同一 schema，拒绝恢复", a.brand(), backupName, originalName)
	}
	if backupBare == "" || originalBare == "" {
		return fmt.Errorf("%s: 备份表名或目标表名为空", a.brand())
	}

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: 开始备份恢复事务失败: %w", a.brand(), err)
	}
	defer tx.Rollback()

	var backupOID int64
	var relKind string
	if err := tx.QueryRowContext(ctx, `
		SELECT c.oid, c.relkind::text
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		  AND c.relkind IN ('r', 'p')
	`, backupBare, backupSchema).Scan(&backupOID, &relKind); err != nil {
		return fmt.Errorf("%s: 备份表 %s 不存在或不是可恢复的普通/分区表: %w", a.brand(), backupName, err)
	}

	var children []types.PartitionMeta
	backupTimestamp := ""
	if relKind == "p" {
		tsRe := regexp.MustCompile(`_(\d{8}_\d{6}_\d{9})// Package pgcompat 提供基于 PostgreSQL 线协议的共享适配器基座。
//
// PostgreSQL、openGauss、KingbaseES、CockroachDB 共用本实现，
// 通过 Option 表达差异（注释支持、二进制类型等）。
package pgcompat

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"dbbridge/internal/typeconv"
	types "dbbridge/pkg"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib" // pgx stdlib：注册 driver 并提供底层连接桥接
	"github.com/lib/pq"              // openGauss/KingbaseES 等国产分支使用

	"io"
)

// Option 基座行为选项
type Option func(*Base)

// WithNoComments 禁用注释读写与 COMMENT ON 生成（如 CockroachDB）
func WithNoComments() Option {
	return func(b *Base) { b.noComments = true }
}

// WithBinaryType 自定义二进制类型名（默认 BYTEA，CockroachDB 为 BYTES）
func WithBinaryType(t string) Option {
	return func(b *Base) { b.binaryType = t }
}

// Base PostgreSQL 兼容协议适配器基座。
type Base struct {
	Brand      string // 品牌名，用于错误信息
	db         *sql.DB
	driver     string // "pgx"（postgres/CockroachDB/TimescaleDB）或 "postgres"（lib/pq：openGauss/KingbaseES），Connect 时确定
	noComments bool
	binaryType string
	tablespace string // 目标表空间（可选，CREATE TABLE 时追加 TABLESPACE 子句）
	runSuffix  string // 本次运行唯一后缀（索引命名去重，见 types.RunSuffixAware）
	filters    map[string]string // 按表 WHERE 过滤（源端读取生效，见 SetTableFilters）
}

// sqlDriver 按品牌选择底层驱动：
//   - pgx v5（二进制协议，速度快；原生 COPY/取消支持）：postgres 主线、
//     CockroachDB、TimescaleDB
//   - lib/pq：openGauss / KingbaseES 等国产分支——pgx 对其协议扩展与
//     认证方式的兼容性无法在本地验证，保守保留（行为与历史版本一致）
func (a *Base) sqlDriver() string {
	switch a.brand() {
	case "postgres", "CockroachDB", "TimescaleDB":
		return "pgx"
	default:
		return "postgres"
	}
}

// SetRunSuffix 注入本次运行唯一后缀（PG 索引名 schema 级唯一，
// 备份表会携带旧索引名存活，重跑迁移需去重）
func (a *Base) SetRunSuffix(suffix string) {
	a.runSuffix = suffix
}

// SetTableFilters 设置按表 WHERE 过滤条件（源端所有数据读取与行数统计生效）。
// 键为源表名（支持裸名与 schema 限定名）；值为 SQL 条件表达式（由具备
// 源库权限的操作者输入）。结构迁移不受过滤影响。
func (a *Base) SetTableFilters(filters map[string]string) {
	a.filters = filters
}

// whereFilterFor 返回表的过滤条件（裸名与限定名均匹配）
func (a *Base) whereFilterFor(tableName string) (string, bool) {
	if len(a.filters) == 0 {
		return "", false
	}
	if f, ok := a.filters[tableName]; ok && strings.TrimSpace(f) != "" {
		return f, true
	}
	_, bare := types.SplitQualified(tableName)
	if f, ok := a.filters[bare]; ok && strings.TrimSpace(f) != "" {
		return f, true
	}
	return "", false
}

// runIndexName 为索引名追加运行后缀（未注入后缀时原样返回）
func (a *Base) runIndexName(name string) string {
	if a.runSuffix == "" {
		return name
	}
	return name + "_" + a.runSuffix
}

// New 创建基座实例
func New(brand string, opts ...Option) *Base {
	b := &Base{Brand: brand, binaryType: "BYTEA"}
	for _, opt := range opts {
		opt(b)
	}
	return b
}

// Connect 连接 PostgreSQL 数据库
func (a *Base) Connect(ctx context.Context, config types.ConnectionConfig) error {
	sslmode := config.SSLMode
	if sslmode == "" {
		sslmode = "prefer"
	}
	// 通过 URL 形式构造连接串，url.UserPassword 会自动编码密码中的特殊字符
	query := url.Values{"sslmode": []string{sslmode}}
	// 支持通过环境变量传递 SSL 证书路径（CockroachDB 安全模式等场景）
	// lib/pq 也支持 PGSSLROOTCERT/PGSSLCERT/PGSSLKEY 环境变量，
	// 但通过 URL 参数更可靠（不依赖进程级环境变量）
	if cert := os.Getenv("PGSSLROOTCERT"); cert != "" {
		query.Set("sslrootcert", cert)
	}
	if cert := os.Getenv("PGSSLCERT"); cert != "" {
		query.Set("sslcert", cert)
	}
	if key := os.Getenv("PGSSLKEY"); key != "" {
		query.Set("sslkey", key)
	}
	dsn := &url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(config.Username, config.Password),
		Host:     fmt.Sprintf("%s:%d", config.Host, config.Port),
		Path:     config.Database,
		RawQuery: query.Encode(),
	}
	// 使用 sql.Open 而非 NewConnector：对 CockroachDB 等非标准 PG 后端的握手兼容性更好；
	// driver 按 brand 选择（见 sqlDriver）：postgres 主线走 pgx v5 stdlib，
	// openGauss/KingbaseES 等走 lib/pq
	a.driver = a.sqlDriver()
	db, err := sql.Open(a.driver, dsn.String())
	if err != nil {
		return fmt.Errorf("%s: 构造连接串失败: %w", a.brand(), err)
	}
	db.SetMaxOpenConns(10)
	// sql.Open 不实际建连，用 Ping 立刻暴露认证/网络/数据库不存在等错误
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return fmt.Errorf("%s: 连接失败: %w", a.brand(), err)
	}
	a.db = db
	return nil
}

// Close 关闭连接
func (a *Base) Close() error {
	if a.db != nil {
		return a.db.Close()
	}
	return nil
}

func (a *Base) brand() string {
	if a.Brand == "" {
		return "postgres"
	}
	return a.Brand
}

// GetVersion 获取数据库版本
func (a *Base) GetVersion(ctx context.Context) (string, error) {
	var version string
	err := a.db.QueryRowContext(ctx, "SELECT version()").Scan(&version)
	if err != nil {
		return "", fmt.Errorf("%s: 获取版本失败: %w", a.brand(), err)
	}
	return version, nil
}

// GetTables 获取所有表。
// 注意排除声明式分区的子表（relispartition）：它们由分区父表统一代表
// （SELECT 父表即覆盖全部分区数据），单独列出会导致父表+子分区各迁一遍
// 造成数据翻倍，且目标库分区结构无法保持。
func (a *Base) GetTables(ctx context.Context) ([]types.TableMeta, error) {
	commentExpr := `COALESCE(obj_description(c.oid, 'pg_class'), '')`
	if a.noComments {
		commentExpr = `''`
	}
	rows, err := a.db.QueryContext(ctx, `
		SELECT c.relname, `+commentExpr+`
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public'
		AND c.relkind IN ('r', 'p')
		AND NOT c.relispartition
		ORDER BY c.relname
	`)
	if err != nil {
		return nil, fmt.Errorf("%s: 查询表列表失败: %w", a.brand(), err)
	}
	defer rows.Close()

	var tables []types.TableMeta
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

// normalizePGDefault 规范化 information_schema.columns.column_default：
// PG 会在默认值后附加 ::类型 转换（如 'pending'::character varying、NULL::text、'0'::numeric、
// nextval('t_id_seq'::regclass)），原样迁移到 MySQL 等库会语法错误。
// 注意：字面量本身也可能含 ::（如 'a::b'::text），所以从最后一个 :: 剥离，
// 且只有剥离后是完整的引号字面量/NULL/函数调用才接受，否则保守保留原值。
func normalizePGDefault(def string) string {
	v := strings.TrimSpace(def)
	// 找位于顶层（括号深度 0 且不在字符串字面量内）的最后一个 "::<类型>"。
	// 不能简单 LastIndex：nextval('seq'::regclass) 的 :: 在括号内，
	// 剥掉会把函数调用切碎，只能整体保留（该列会同时被标记为 AutoIncrement，
	// DEFAULT 不会出现在生成的 DDL 中，所以保留是安全的）。
	i := -1
	depth := 0
	inStr := false
	for j := 0; j < len(v)-1; j++ {
		c := v[j]
		if inStr {
			if c == '\'' {
				inStr = false
			}
			continue
		}
		switch c {
		case '\'':
			inStr = true
		case '(':
			depth++
		case ')':
			depth--
		case ':':
			if v[j+1] == ':' && depth == 0 {
				i = j
			}
		}
	}
	if i < 0 {
		return v
	}
	left := strings.TrimSpace(v[:i])
	if strings.HasPrefix(left, "'") && strings.HasSuffix(left, "'") {
		return left
	}
	if strings.EqualFold(left, "NULL") || pgNumericPattern.MatchString(left) {
		return left
	}
	// 函数式默认值（如 now()::timestamp）剥掉尾部 cast 保留函数调用
	if strings.HasSuffix(left, ")") && strings.Contains(left, "(") {
		return left
	}
	// :: 语义不明（非常规形态），保守保留原值
	return v
}

var pgNumericPattern = regexp.MustCompile(`^-?\d+(\.\d+)?$`)

// GetTableSchema 获取表结构（支持 "schema.table" 限定名；未配置映射时查 public schema）
func (a *Base) GetTableSchema(ctx context.Context, tableName string) (types.TableSchema, error) {
	schema := types.TableSchema{
		Name: tableName,
	}
	schemaName, table := types.SplitQualified(tableName)
	schemaFilter := "table_schema = COALESCE(NULLIF($2, ''), 'public')"

	// 获取表注释（限定名需逐段拼出 regclass 引用；未配置 schema 时走 search_path）
	if !a.noComments {
		var comment sql.NullString
		ref := `"` + escapeIdent(table) + `"`
		if schemaName != "" {
			ref = `"` + escapeIdent(schemaName) + `".` + ref
		}
		err := a.db.QueryRowContext(ctx,
			`SELECT obj_description(`+ref+`::regclass, 'pg_class')`).Scan(&comment)
		if err == nil && comment.Valid {
			schema.Comment = comment.String
		}
	}

	// 获取分区信息：声明式分区父表（relkind='p'）捕获 PARTITION BY 与全部后代。
	// 查询失败静默降级（老版本 PG 无分区语法时 pg_get_partkeydef 不存在也不影响主流程）
	var relOid int64
	var relKind, partKey string
	err := a.db.QueryRowContext(ctx, `
		SELECT c.oid, c.relkind::text, COALESCE(pg_get_partkeydef(c.oid), '')
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		AND c.relkind IN ('r', 'p')
	`, table, schemaName).Scan(&relOid, &relKind, &partKey)
	if err == nil && relKind == "p" && partKey != "" {
		schema.PartitionBy = partKey
		if children, cerr := a.partitionDescendants(ctx, table, relOid); cerr == nil {
			schema.Partitions = children
		}
	}

	// 获取列信息
	rows, err := a.db.QueryContext(ctx, `
		SELECT column_name, data_type, character_maximum_length,
		       numeric_precision, numeric_scale, is_nullable,
		       column_default, ordinal_position, is_generated
		FROM information_schema.columns
		WHERE `+schemaFilter+` AND table_name = $1
		ORDER BY ordinal_position
	`, table, schemaName)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询列信息失败: %w", a.brand(), err)
	}
	defer rows.Close()

	var columns []types.ColumnMeta
	for rows.Next() {
		var name, dataType, nullable string
		var defVal sql.NullString
		var maxLen, numPrecision, numScale, ordinal sql.NullInt64
		var isGenerated string

		if err := rows.Scan(&name, &dataType, &maxLen, &numPrecision, &numScale, &nullable, &defVal, &ordinal, &isGenerated); err != nil {
			return schema, fmt.Errorf("%s: 读取列信息失败: %w", a.brand(), err)
		}

		col := types.ColumnMeta{
			Name:      name,
			DataType:  dataType,
			BaseType:  strings.ToUpper(dataType),
			Nullable:  nullable == "YES",
			Generated: isGenerated == "ALWAYS" || isGenerated == "YES",
		}

		if defVal.Valid && defVal.String != "" {
			val := normalizePGDefault(defVal.String)
			if val != "" {
				col.DefaultValue = &val
			}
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

		// 判断自增（SERIAL 或 nextval）
		if defVal.Valid && strings.Contains(defVal.String, "nextval") {
			col.AutoIncrement = true
		}

		columns = append(columns, col)
	}
	if err := rows.Err(); err != nil {
		return schema, fmt.Errorf("%s: 遍历列信息失败: %w", a.brand(), err)
	}
	schema.Columns = columns

	// 精确类型解析：information_schema 对不在 pg_catalog 的类型（PostGIS geometry/
	// geography 等扩展类型、枚举、复合类型）一律报 USER-DEFINED，数组报 ARRAY，
	// 原样写进建表 SQL 会语法错误，必须换成 pg_attribute + format_type 的精确类型名
	if err := a.resolveExactTypes(ctx, table, schemaName, columns); err != nil {
		return schema, err
	}

	// 获取主键
	pkRows, err := a.db.QueryContext(ctx, `
		SELECT kcu.column_name
		FROM information_schema.table_constraints tc
		JOIN information_schema.key_column_usage kcu
			ON tc.constraint_name = kcu.constraint_name
			AND tc.table_schema = kcu.table_schema
WHERE tc.table_schema = COALESCE(NULLIF($2, ''), 'public')
AND tc.table_name = $1
AND tc.constraint_type = 'PRIMARY KEY'
ORDER BY kcu.ordinal_position
`, table, schemaName)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询主键信息失败: %w", a.brand(), err)
	}
	var pkCols []string
	for pkRows.Next() {
		var colName string
		if err := pkRows.Scan(&colName); err != nil {
			pkRows.Close()
			return schema, fmt.Errorf("%s: 读取主键信息失败: %w", a.brand(), err)
		}
		pkCols = append(pkCols, colName)
	}
	if err := pkRows.Err(); err != nil {
		pkRows.Close()
		return schema, fmt.Errorf("%s: 遍历主键信息失败: %w", a.brand(), err)
	}
	pkRows.Close()
	if len(pkCols) > 0 {
		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name:      "PRIMARY",
			Columns:   pkCols,
			IsUnique:  true,
			IsPrimary: true,
		})
		// 标记列
		for i := range schema.Columns {
			for _, pk := range pkCols {
				if schema.Columns[i].Name == pk {
					schema.Columns[i].IsPrimaryKey = true
				}
			}
		}
	}

	// 获取外键（此前 PG 源库外键被完全丢弃，MySQL→PG 有延后添加而 PG 源无数据可延后）
	fkRows, err := a.db.QueryContext(ctx, `
		SELECT tc.constraint_name,
		       kcu.column_name,
		       ccu.table_name,
		       ccu.column_name,
		       COALESCE(rc.delete_rule, ''),
		       COALESCE(rc.update_rule, '')
		FROM information_schema.table_constraints tc
		JOIN information_schema.key_column_usage kcu
			ON tc.constraint_name = kcu.constraint_name
			AND tc.table_schema = kcu.table_schema
		JOIN information_schema.constraint_column_usage ccu
			ON ccu.constraint_name = tc.constraint_name
			AND ccu.table_schema = tc.table_schema
		LEFT JOIN information_schema.referential_constraints rc
			ON rc.constraint_name = tc.constraint_name
			AND rc.constraint_schema = tc.table_schema
		WHERE tc.table_schema = COALESCE(NULLIF($2, ''), 'public')
		AND tc.table_name = $1
		AND tc.constraint_type = 'FOREIGN KEY'
		ORDER BY tc.constraint_name, kcu.ordinal_position
	`, table, schemaName)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询外键信息失败: %w", a.brand(), err)
	}
	fkIndex := map[string]*types.ForeignKeyMeta{}
	var fkOrder []string
	for fkRows.Next() {
		var cname, colName, refTable, refCol, onDel, onUpd string
		if err := fkRows.Scan(&cname, &colName, &refTable, &refCol, &onDel, &onUpd); err != nil {
			fkRows.Close()
			return schema, fmt.Errorf("%s: 读取外键信息失败: %w", a.brand(), err)
		}
		fk, ok := fkIndex[cname]
		if !ok {
			fk = &types.ForeignKeyMeta{Name: cname, RefTable: refTable, OnDelete: onDel, OnUpdate: onUpd}
			fkIndex[cname] = fk
			fkOrder = append(fkOrder, cname)
		}
		fk.Columns = append(fk.Columns, colName)
		fk.RefColumns = append(fk.RefColumns, refCol)
	}
	if err := fkRows.Err(); err != nil {
		fkRows.Close()
		return schema, fmt.Errorf("%s: 遍历外键信息失败: %w", a.brand(), err)
	}
	fkRows.Close()
	for _, name := range fkOrder {
		schema.ForeignKeys = append(schema.ForeignKeys, *fkIndex[name])
	}

	// 获取索引（schema 过滤与列/主键查询一致，支持限定名）
	idxRows, err := a.db.QueryContext(ctx, `
		SELECT i.relname as index_name,
		       array_agg(a.attname ORDER BY x.n),
		       ix.indisunique
		FROM pg_index ix
		JOIN pg_class t ON t.oid = ix.indrelid
		JOIN pg_class i ON i.oid = ix.indexrelid
		JOIN pg_namespace n ON n.oid = t.relnamespace
		CROSS JOIN LATERAL (
			SELECT unnest(ix.indkey) AS attnum, generate_subscripts(ix.indkey, 1) AS n
		) x
		JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = x.attnum
		WHERE t.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		AND NOT ix.indisprimary
		GROUP BY i.relname, ix.indisunique
	`, table, schemaName)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询索引信息失败: %w", a.brand(), err)
	}
	defer idxRows.Close()
	for idxRows.Next() {
		var idxName string
		var colArray []string
		var isUnique bool
		// lib/pq 不能直接 Scan text[] 到 []string，需 pq.Array 包装，否则索引静默丢失
		if err := idxRows.Scan(&idxName, pq.Array(&colArray), &isUnique); err != nil {
			return schema, fmt.Errorf("%s: 读取索引信息失败: %w", a.brand(), err)
		}
		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name:     idxName,
			Columns:  colArray,
			IsUnique: isUnique,
		})
	}
	if err := idxRows.Err(); err != nil {
		return schema, fmt.Errorf("%s: 遍历索引信息失败: %w", a.brand(), err)
	}

	// 补充索引完整定义与访问方法（pg_get_indexdef 含 USING 方法/表达式列/操作符类/部分索引谓词）。
	// 仅供 PG 系重建保真索引用；查询失败（如 CockroachDB 无 pg_am/pg_get_indexdef）静默降级，
	// 回退到按列名重建 btree 的旧行为。
	defRows, err := a.db.QueryContext(ctx, `
		SELECT i.relname, am.amname, pg_get_indexdef(i.oid)
		FROM pg_index ix
		JOIN pg_class i ON i.oid = ix.indexrelid
		JOIN pg_class t ON t.oid = ix.indrelid
		JOIN pg_namespace n ON n.oid = t.relnamespace
		JOIN pg_am am ON am.oid = i.relam
		WHERE t.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		AND NOT ix.indisprimary
	`, table, schemaName)
	if err == nil {
		defs := map[string][2]string{}
		for defRows.Next() {
			var name, method, def string
			if err := defRows.Scan(&name, &method, &def); err == nil {
				defs[name] = [2]string{method, def}
			}
		}
		defRows.Close()
		for i := range schema.Indexes {
			if d, ok := defs[schema.Indexes[i].Name]; ok {
				schema.Indexes[i].Type = strings.ToUpper(d[0])
				schema.Indexes[i].Definition = d[1]
			}
		}
	} else {
		defRows.Close()
	}

	// CHECK 约束：pg_constraint.conbinode（二进制表达式）可用 pg_get_expr 还原为文本
	// 使用限定名构造 regclass，避免 search_path 不含目标 schema 时转型失败
	checkRef := `"` + escapeIdent(table) + `"`
	if schemaName != "" {
		checkRef = `"` + escapeIdent(schemaName) + `".` + checkRef
	}
	checkRows, err := a.db.QueryContext(ctx, `
		SELECT conname, pg_get_expr(conbinode, conrelid)
		FROM pg_constraint
		WHERE contype = 'c' AND conrelid = `+checkRef+`::regclass
		ORDER BY conname
	`)
	if err == nil {
		for checkRows.Next() {
			var name, def string
			if err := checkRows.Scan(&name, &def); err == nil {
				schema.Checks = append(schema.Checks, types.CheckMeta{
					Name:       name,
					Definition: def,
				})
			}
		}
		checkRows.Close()
	}

	return schema, nil
}

// GetRowCount 获取表的行数
// GetEstimatedRowCount 返回表行数估算值（pg_class.reltuples，毫秒级）。
// 依赖统计信息新鲜度：迁移后需 ANALYZE 更新；从未收集（-1）时归 0 返回
//（调用方应回退精确 COUNT，避免用不可靠估算造成误判）。
func (a *Base) GetEstimatedRowCount(ctx context.Context, tableName string) (int64, error) {
	schemaName, bare := types.SplitQualified(tableName)
	var regclass string
	if schemaName != "" {
		regclass = fmt.Sprintf(`"%s"."%s"`, escapeIdent(schemaName), escapeIdent(bare))
	} else {
		regclass = fmt.Sprintf(`"%s"`, escapeIdent(bare))
	}
	query := fmt.Sprintf(`SELECT GREATEST(reltuples, 0)::bigint FROM pg_class WHERE oid = to_regclass('%s')::oid`, regclass)
	var est int64
	err := a.db.QueryRowContext(ctx, query).Scan(&est)
	if err != nil {
		return 0, fmt.Errorf("%s: 获取估算行数失败: %w", a.brand(), err)
	}
	return est, nil
}

func (a *Base) GetRowCount(ctx context.Context, tableName string) (int64, error) {
	var count int64
	where, _ := a.whereFilterFor(tableName)
	whereSQL := ""
	if where != "" {
		whereSQL = ` WHERE ` + where
	}
	err := a.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s%s`, qualifyTable(tableName), whereSQL)).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("%s: 获取行数失败: %w", a.brand(), err)
	}
	return count, nil
}

// TableExists 检查表是否存在（支持 "schema.table" 限定名；未配置时查 public）
func (a *Base) TableExists(ctx context.Context, tableName string) (bool, error) {
	var count int
	schemaName, table := types.SplitQualified(tableName)
	err := a.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM information_schema.tables
		WHERE table_schema = COALESCE(NULLIF($1, ''), 'public') AND table_name = $2
	`, schemaName, table).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("%s: 检查表存在失败: %w", a.brand(), err)
	}
	return count > 0, nil
}

// PartitionChildren 实现 types.TableHierarchyAware：返回分区后代（深度升序父先子后）。
// 非分区表或表不存在时返回空切片。
func (a *Base) PartitionChildren(ctx context.Context, tableName string) ([]types.PartitionMeta, error) {
	schemaName, table := types.SplitQualified(tableName)
	var oid int64
	var relKind string
	err := a.db.QueryRowContext(ctx, `
		SELECT c.oid, c.relkind::text
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
	`, table, schemaName).Scan(&oid, &relKind)
	if err != nil {
		if err == sql.ErrNoRows {
			return []types.PartitionMeta{}, nil
		}
		return nil, fmt.Errorf("%s: 查询表失败: %w", a.brand(), err)
	}
	if relKind != "p" {
		return []types.PartitionMeta{}, nil
	}
	return a.partitionDescendants(ctx, table, oid)
}

// partitionDescendants 递归查询分区表全部后代（含多级分区，深度升序、父先子后）。
// Parent 字段按 oid→名字映射解析（根表名或先扫到的分区名）。
type partitionQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (a *Base) partitionDescendants(ctx context.Context, rootName string, rootOid int64) ([]types.PartitionMeta, error) {
	return a.partitionDescendantsWith(ctx, a.db, rootName, rootOid)
}

func (a *Base) partitionDescendantsWith(ctx context.Context, queryer partitionQueryer, rootName string, rootOid int64) ([]types.PartitionMeta, error) {
	rows, err := queryer.QueryContext(ctx, `
		WITH RECURSIVE parts AS (
			SELECT i.inhrelid AS oid, i.inhparent AS parent_oid, 1 AS depth
			FROM pg_inherits i
			WHERE i.inhparent = $1
			UNION ALL
			SELECT i.inhrelid, i.inhparent, parts.depth + 1
			FROM pg_inherits i
			JOIN parts ON i.inhparent = parts.oid
		)
		SELECT p.oid, p.parent_oid, p.depth, c.relname,
		       COALESCE(pg_get_expr(c.relpartbound, c.oid), ''),
		       c.relkind = 'p',
		       COALESCE(pg_get_partkeydef(c.oid), '')
		FROM parts p
		JOIN pg_class c ON c.oid = p.oid
		ORDER BY p.depth, c.relname
	`, rootOid)
	if err != nil {
		return nil, fmt.Errorf("%s: 查询分区后代失败: %w", a.brand(), err)
	}
	defer rows.Close()

	nameByOid := map[int64]string{rootOid: rootName}
	var out []types.PartitionMeta
	for rows.Next() {
		var oid, parentOid, depth int64
		var m types.PartitionMeta
		if err := rows.Scan(&oid, &parentOid, &depth, &m.Name, &m.Bound, &m.IsPartitioned, &m.PartitionBy); err != nil {
			return nil, fmt.Errorf("%s: 读取分区后代失败: %w", a.brand(), err)
		}
		_ = depth // 深度仅用于 SQL 层排序，保证父先子后
		m.Parent = nameByOid[parentOid]
		nameByOid[oid] = m.Name
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: 遍历分区后代失败: %w", a.brand(), err)
	}
	return out, nil
}

// PostgreSQL 标识符默认最多 63 字节。备份名不能依赖服务端静默截断，
// 否则恢复时无法可靠还原原始名称；遇到超长名称时必须在任何 DDL 前失败。
const pgMaxIdentifierBytes = 63

func pgBackupIdentifier(originalName, token string) (string, error) {
	name := fmt.Sprintf("_bak_%s_%s", originalName, token)
	if len([]byte(name)) > pgMaxIdentifierBytes {
		return "", fmt.Errorf("备份标识符 %q 长度为 %d 字节，超过 PostgreSQL %d 字节限制", name, len([]byte(name)), pgMaxIdentifierBytes)
	}
	return name, nil
}

// BackupTable 将表重命名为备份表名（支持 "schema.table" 限定名，
// ALTER TABLE ... RENAME TO 的目标不带 schema，重命名后留在原 Schema，
// 返回限定名便于后续恢复/删除定位）。
// 分区父表：附带后代一并改名为 _bak_<子表名>_<时间戳>——RENAME 父表不会
// 改子分区名，若不处理，重跑迁移建同名分区必然冲突。
func (a *Base) BackupTable(ctx context.Context, tableName string) (string, error) {
	schemaName, table := types.SplitQualified(tableName)
	// 纳秒级 UTC 批次令同一秒内连续备份拥有不同名称；名称超限时明确拒绝，
	// 不让 PostgreSQL 自动截断后造成备份覆盖或无法恢复。
	ts := time.Now().UTC().Format("20060102_150405_000000000")
	backupName, err := pgBackupIdentifier(table, ts)
	if err != nil {
		return "", fmt.Errorf("%s: 生成备份表名失败: %w", a.brand(), err)
	}
	qualifiedBackup := backupName
	if schemaName != "" {
		qualifiedBackup = schemaName + "." + backupName
	}

	// 父表和所有后代分区在同一事务内改名，避免只备份父表却遗漏子分区。
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("%s: 开始备份事务失败: %w", a.brand(), err)
	}
	defer tx.Rollback()

	var parentOID int64
	var relKind string
	if err := tx.QueryRowContext(ctx, `
		SELECT c.oid, c.relkind::text
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		  AND c.relkind IN ('r', 'p')
	`, table, schemaName).Scan(&parentOID, &relKind); err != nil {
		return "", fmt.Errorf("%s: 备份表失败（定位 %s 失败）: %w", a.brand(), tableName, err)
	}

	var children []types.PartitionMeta
	if relKind == "p" {
		children, err = a.partitionDescendantsWith(ctx, tx, table, parentOID)
		if err != nil {
			return "", fmt.Errorf("%s: 读取表 %s 的分区层级失败，未执行备份: %w", a.brand(), tableName, err)
		}
	}

	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s RENAME TO "%s"`,
		qualifyTable(tableName), escapeIdent(backupName))); err != nil {
		return "", fmt.Errorf("%s: 备份表失败 (%s→%s): %w", a.brand(), tableName, qualifiedBackup, err)
	}

	backupChildren := make(map[string]string, len(children))
	for _, child := range children {
		backupChild, nameErr := pgBackupIdentifier(child.Name, ts)
		if nameErr != nil {
			return "", fmt.Errorf("%s: 生成分区 %s 的备份名失败，未执行备份: %w", a.brand(), child.Name, nameErr)
		}
		backupChildren[child.Name] = backupChild
	}
	for _, child := range children {
		backupChild := backupChildren[child.Name]
		childRef := qualifyTable(child.Name)
		if schemaName != "" {
			childRef = qualifyTable(schemaName + "." + child.Name)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s RENAME TO "%s"`,
			childRef, escapeIdent(backupChild))); err != nil {
			return "", fmt.Errorf("%s: 备份分区 %s 失败，事务已回滚: %w", a.brand(), child.Name, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("%s: 提交备份事务失败: %w", a.brand(), err)
	}
	return qualifiedBackup, nil
}

// RestoreFromBackup 从备份表恢复（删除当前同名表，将备份表重命名回原表名）。
// 注意：RENAME TO 目标侧不能带 schema（PG 语法限制），
// 重命名后留在备份表所在 schema（与原表同 schema，语义正确）。
// 分区层级：备份的后代分区按 _bak_ 前缀+时间戳逆改名回原名，恢复完整层级。
func (a *Base) RestoreFromBackup(ctx context.Context, backupName, originalName string) error {
	backupSchema, backupBare := types.SplitQualified(backupName)
	originalSchema, originalBare := types.SplitQualified(originalName)
	if backupSchema != originalSchema {
		return fmt.Errorf("%s: 备份表 %s 与目标表 %s 不在同一 schema，拒绝恢复", a.brand(), backupName, originalName)
	}
	if backupBare == "" || originalBare == "" {
		return fmt.Errorf("%s: 备份表名或目标表名为空", a.brand())
	}

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: 开始备份恢复事务失败: %w", a.brand(), err)
	}
	defer tx.Rollback()

	var backupOID int64
	var relKind string
	if err := tx.QueryRowContext(ctx, `
		SELECT c.oid, c.relkind::text
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		  AND c.relkind IN ('r', 'p')
	`, backupBare, backupSchema).Scan(&backupOID, &relKind); err != nil {
		return fmt.Errorf("%s: 备份表 %s 不存在或不是可恢复的普通/分区表: %w", a.brand(), backupName, err)
	}

	var children []types.PartitionMeta
	backupTimestamp := ""
	if relKind == "p" {
		tsRe := regexp.MustCompile(`_(\d{8}_\d{6}_\d{9})// Package pgcompat 提供基于 PostgreSQL 线协议的共享适配器基座。
//
// PostgreSQL、openGauss、KingbaseES、CockroachDB 共用本实现，
// 通过 Option 表达差异（注释支持、二进制类型等）。
package pgcompat

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"dbbridge/internal/typeconv"
	types "dbbridge/pkg"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib" // pgx stdlib：注册 driver 并提供底层连接桥接
	"github.com/lib/pq"              // openGauss/KingbaseES 等国产分支使用

	"io"
)

// Option 基座行为选项
type Option func(*Base)

// WithNoComments 禁用注释读写与 COMMENT ON 生成（如 CockroachDB）
func WithNoComments() Option {
	return func(b *Base) { b.noComments = true }
}

// WithBinaryType 自定义二进制类型名（默认 BYTEA，CockroachDB 为 BYTES）
func WithBinaryType(t string) Option {
	return func(b *Base) { b.binaryType = t }
}

// Base PostgreSQL 兼容协议适配器基座。
type Base struct {
	Brand      string // 品牌名，用于错误信息
	db         *sql.DB
	driver     string // "pgx"（postgres/CockroachDB/TimescaleDB）或 "postgres"（lib/pq：openGauss/KingbaseES），Connect 时确定
	noComments bool
	binaryType string
	tablespace string // 目标表空间（可选，CREATE TABLE 时追加 TABLESPACE 子句）
	runSuffix  string // 本次运行唯一后缀（索引命名去重，见 types.RunSuffixAware）
	filters    map[string]string // 按表 WHERE 过滤（源端读取生效，见 SetTableFilters）
}

// sqlDriver 按品牌选择底层驱动：
//   - pgx v5（二进制协议，速度快；原生 COPY/取消支持）：postgres 主线、
//     CockroachDB、TimescaleDB
//   - lib/pq：openGauss / KingbaseES 等国产分支——pgx 对其协议扩展与
//     认证方式的兼容性无法在本地验证，保守保留（行为与历史版本一致）
func (a *Base) sqlDriver() string {
	switch a.brand() {
	case "postgres", "CockroachDB", "TimescaleDB":
		return "pgx"
	default:
		return "postgres"
	}
}

// SetRunSuffix 注入本次运行唯一后缀（PG 索引名 schema 级唯一，
// 备份表会携带旧索引名存活，重跑迁移需去重）
func (a *Base) SetRunSuffix(suffix string) {
	a.runSuffix = suffix
}

// SetTableFilters 设置按表 WHERE 过滤条件（源端所有数据读取与行数统计生效）。
// 键为源表名（支持裸名与 schema 限定名）；值为 SQL 条件表达式（由具备
// 源库权限的操作者输入）。结构迁移不受过滤影响。
func (a *Base) SetTableFilters(filters map[string]string) {
	a.filters = filters
}

// whereFilterFor 返回表的过滤条件（裸名与限定名均匹配）
func (a *Base) whereFilterFor(tableName string) (string, bool) {
	if len(a.filters) == 0 {
		return "", false
	}
	if f, ok := a.filters[tableName]; ok && strings.TrimSpace(f) != "" {
		return f, true
	}
	_, bare := types.SplitQualified(tableName)
	if f, ok := a.filters[bare]; ok && strings.TrimSpace(f) != "" {
		return f, true
	}
	return "", false
}

// runIndexName 为索引名追加运行后缀（未注入后缀时原样返回）
func (a *Base) runIndexName(name string) string {
	if a.runSuffix == "" {
		return name
	}
	return name + "_" + a.runSuffix
}

// New 创建基座实例
func New(brand string, opts ...Option) *Base {
	b := &Base{Brand: brand, binaryType: "BYTEA"}
	for _, opt := range opts {
		opt(b)
	}
	return b
}

// Connect 连接 PostgreSQL 数据库
func (a *Base) Connect(ctx context.Context, config types.ConnectionConfig) error {
	sslmode := config.SSLMode
	if sslmode == "" {
		sslmode = "prefer"
	}
	// 通过 URL 形式构造连接串，url.UserPassword 会自动编码密码中的特殊字符
	query := url.Values{"sslmode": []string{sslmode}}
	// 支持通过环境变量传递 SSL 证书路径（CockroachDB 安全模式等场景）
	// lib/pq 也支持 PGSSLROOTCERT/PGSSLCERT/PGSSLKEY 环境变量，
	// 但通过 URL 参数更可靠（不依赖进程级环境变量）
	if cert := os.Getenv("PGSSLROOTCERT"); cert != "" {
		query.Set("sslrootcert", cert)
	}
	if cert := os.Getenv("PGSSLCERT"); cert != "" {
		query.Set("sslcert", cert)
	}
	if key := os.Getenv("PGSSLKEY"); key != "" {
		query.Set("sslkey", key)
	}
	dsn := &url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(config.Username, config.Password),
		Host:     fmt.Sprintf("%s:%d", config.Host, config.Port),
		Path:     config.Database,
		RawQuery: query.Encode(),
	}
	// 使用 sql.Open 而非 NewConnector：对 CockroachDB 等非标准 PG 后端的握手兼容性更好；
	// driver 按 brand 选择（见 sqlDriver）：postgres 主线走 pgx v5 stdlib，
	// openGauss/KingbaseES 等走 lib/pq
	a.driver = a.sqlDriver()
	db, err := sql.Open(a.driver, dsn.String())
	if err != nil {
		return fmt.Errorf("%s: 构造连接串失败: %w", a.brand(), err)
	}
	db.SetMaxOpenConns(10)
	// sql.Open 不实际建连，用 Ping 立刻暴露认证/网络/数据库不存在等错误
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return fmt.Errorf("%s: 连接失败: %w", a.brand(), err)
	}
	a.db = db
	return nil
}

// Close 关闭连接
func (a *Base) Close() error {
	if a.db != nil {
		return a.db.Close()
	}
	return nil
}

func (a *Base) brand() string {
	if a.Brand == "" {
		return "postgres"
	}
	return a.Brand
}

// GetVersion 获取数据库版本
func (a *Base) GetVersion(ctx context.Context) (string, error) {
	var version string
	err := a.db.QueryRowContext(ctx, "SELECT version()").Scan(&version)
	if err != nil {
		return "", fmt.Errorf("%s: 获取版本失败: %w", a.brand(), err)
	}
	return version, nil
}

// GetTables 获取所有表。
// 注意排除声明式分区的子表（relispartition）：它们由分区父表统一代表
// （SELECT 父表即覆盖全部分区数据），单独列出会导致父表+子分区各迁一遍
// 造成数据翻倍，且目标库分区结构无法保持。
func (a *Base) GetTables(ctx context.Context) ([]types.TableMeta, error) {
	commentExpr := `COALESCE(obj_description(c.oid, 'pg_class'), '')`
	if a.noComments {
		commentExpr = `''`
	}
	rows, err := a.db.QueryContext(ctx, `
		SELECT c.relname, `+commentExpr+`
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public'
		AND c.relkind IN ('r', 'p')
		AND NOT c.relispartition
		ORDER BY c.relname
	`)
	if err != nil {
		return nil, fmt.Errorf("%s: 查询表列表失败: %w", a.brand(), err)
	}
	defer rows.Close()

	var tables []types.TableMeta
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

// normalizePGDefault 规范化 information_schema.columns.column_default：
// PG 会在默认值后附加 ::类型 转换（如 'pending'::character varying、NULL::text、'0'::numeric、
// nextval('t_id_seq'::regclass)），原样迁移到 MySQL 等库会语法错误。
// 注意：字面量本身也可能含 ::（如 'a::b'::text），所以从最后一个 :: 剥离，
// 且只有剥离后是完整的引号字面量/NULL/函数调用才接受，否则保守保留原值。
func normalizePGDefault(def string) string {
	v := strings.TrimSpace(def)
	// 找位于顶层（括号深度 0 且不在字符串字面量内）的最后一个 "::<类型>"。
	// 不能简单 LastIndex：nextval('seq'::regclass) 的 :: 在括号内，
	// 剥掉会把函数调用切碎，只能整体保留（该列会同时被标记为 AutoIncrement，
	// DEFAULT 不会出现在生成的 DDL 中，所以保留是安全的）。
	i := -1
	depth := 0
	inStr := false
	for j := 0; j < len(v)-1; j++ {
		c := v[j]
		if inStr {
			if c == '\'' {
				inStr = false
			}
			continue
		}
		switch c {
		case '\'':
			inStr = true
		case '(':
			depth++
		case ')':
			depth--
		case ':':
			if v[j+1] == ':' && depth == 0 {
				i = j
			}
		}
	}
	if i < 0 {
		return v
	}
	left := strings.TrimSpace(v[:i])
	if strings.HasPrefix(left, "'") && strings.HasSuffix(left, "'") {
		return left
	}
	if strings.EqualFold(left, "NULL") || pgNumericPattern.MatchString(left) {
		return left
	}
	// 函数式默认值（如 now()::timestamp）剥掉尾部 cast 保留函数调用
	if strings.HasSuffix(left, ")") && strings.Contains(left, "(") {
		return left
	}
	// :: 语义不明（非常规形态），保守保留原值
	return v
}

var pgNumericPattern = regexp.MustCompile(`^-?\d+(\.\d+)?$`)

// GetTableSchema 获取表结构（支持 "schema.table" 限定名；未配置映射时查 public schema）
func (a *Base) GetTableSchema(ctx context.Context, tableName string) (types.TableSchema, error) {
	schema := types.TableSchema{
		Name: tableName,
	}
	schemaName, table := types.SplitQualified(tableName)
	schemaFilter := "table_schema = COALESCE(NULLIF($2, ''), 'public')"

	// 获取表注释（限定名需逐段拼出 regclass 引用；未配置 schema 时走 search_path）
	if !a.noComments {
		var comment sql.NullString
		ref := `"` + escapeIdent(table) + `"`
		if schemaName != "" {
			ref = `"` + escapeIdent(schemaName) + `".` + ref
		}
		err := a.db.QueryRowContext(ctx,
			`SELECT obj_description(`+ref+`::regclass, 'pg_class')`).Scan(&comment)
		if err == nil && comment.Valid {
			schema.Comment = comment.String
		}
	}

	// 获取分区信息：声明式分区父表（relkind='p'）捕获 PARTITION BY 与全部后代。
	// 查询失败静默降级（老版本 PG 无分区语法时 pg_get_partkeydef 不存在也不影响主流程）
	var relOid int64
	var relKind, partKey string
	err := a.db.QueryRowContext(ctx, `
		SELECT c.oid, c.relkind::text, COALESCE(pg_get_partkeydef(c.oid), '')
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		AND c.relkind IN ('r', 'p')
	`, table, schemaName).Scan(&relOid, &relKind, &partKey)
	if err == nil && relKind == "p" && partKey != "" {
		schema.PartitionBy = partKey
		if children, cerr := a.partitionDescendants(ctx, table, relOid); cerr == nil {
			schema.Partitions = children
		}
	}

	// 获取列信息
	rows, err := a.db.QueryContext(ctx, `
		SELECT column_name, data_type, character_maximum_length,
		       numeric_precision, numeric_scale, is_nullable,
		       column_default, ordinal_position, is_generated
		FROM information_schema.columns
		WHERE `+schemaFilter+` AND table_name = $1
		ORDER BY ordinal_position
	`, table, schemaName)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询列信息失败: %w", a.brand(), err)
	}
	defer rows.Close()

	var columns []types.ColumnMeta
	for rows.Next() {
		var name, dataType, nullable string
		var defVal sql.NullString
		var maxLen, numPrecision, numScale, ordinal sql.NullInt64
		var isGenerated string

		if err := rows.Scan(&name, &dataType, &maxLen, &numPrecision, &numScale, &nullable, &defVal, &ordinal, &isGenerated); err != nil {
			return schema, fmt.Errorf("%s: 读取列信息失败: %w", a.brand(), err)
		}

		col := types.ColumnMeta{
			Name:      name,
			DataType:  dataType,
			BaseType:  strings.ToUpper(dataType),
			Nullable:  nullable == "YES",
			Generated: isGenerated == "ALWAYS" || isGenerated == "YES",
		}

		if defVal.Valid && defVal.String != "" {
			val := normalizePGDefault(defVal.String)
			if val != "" {
				col.DefaultValue = &val
			}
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

		// 判断自增（SERIAL 或 nextval）
		if defVal.Valid && strings.Contains(defVal.String, "nextval") {
			col.AutoIncrement = true
		}

		columns = append(columns, col)
	}
	if err := rows.Err(); err != nil {
		return schema, fmt.Errorf("%s: 遍历列信息失败: %w", a.brand(), err)
	}
	schema.Columns = columns

	// 精确类型解析：information_schema 对不在 pg_catalog 的类型（PostGIS geometry/
	// geography 等扩展类型、枚举、复合类型）一律报 USER-DEFINED，数组报 ARRAY，
	// 原样写进建表 SQL 会语法错误，必须换成 pg_attribute + format_type 的精确类型名
	if err := a.resolveExactTypes(ctx, table, schemaName, columns); err != nil {
		return schema, err
	}

	// 获取主键
	pkRows, err := a.db.QueryContext(ctx, `
		SELECT kcu.column_name
		FROM information_schema.table_constraints tc
		JOIN information_schema.key_column_usage kcu
			ON tc.constraint_name = kcu.constraint_name
			AND tc.table_schema = kcu.table_schema
WHERE tc.table_schema = COALESCE(NULLIF($2, ''), 'public')
AND tc.table_name = $1
AND tc.constraint_type = 'PRIMARY KEY'
ORDER BY kcu.ordinal_position
`, table, schemaName)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询主键信息失败: %w", a.brand(), err)
	}
	var pkCols []string
	for pkRows.Next() {
		var colName string
		if err := pkRows.Scan(&colName); err != nil {
			pkRows.Close()
			return schema, fmt.Errorf("%s: 读取主键信息失败: %w", a.brand(), err)
		}
		pkCols = append(pkCols, colName)
	}
	if err := pkRows.Err(); err != nil {
		pkRows.Close()
		return schema, fmt.Errorf("%s: 遍历主键信息失败: %w", a.brand(), err)
	}
	pkRows.Close()
	if len(pkCols) > 0 {
		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name:      "PRIMARY",
			Columns:   pkCols,
			IsUnique:  true,
			IsPrimary: true,
		})
		// 标记列
		for i := range schema.Columns {
			for _, pk := range pkCols {
				if schema.Columns[i].Name == pk {
					schema.Columns[i].IsPrimaryKey = true
				}
			}
		}
	}

	// 获取外键（此前 PG 源库外键被完全丢弃，MySQL→PG 有延后添加而 PG 源无数据可延后）
	fkRows, err := a.db.QueryContext(ctx, `
		SELECT tc.constraint_name,
		       kcu.column_name,
		       ccu.table_name,
		       ccu.column_name,
		       COALESCE(rc.delete_rule, ''),
		       COALESCE(rc.update_rule, '')
		FROM information_schema.table_constraints tc
		JOIN information_schema.key_column_usage kcu
			ON tc.constraint_name = kcu.constraint_name
			AND tc.table_schema = kcu.table_schema
		JOIN information_schema.constraint_column_usage ccu
			ON ccu.constraint_name = tc.constraint_name
			AND ccu.table_schema = tc.table_schema
		LEFT JOIN information_schema.referential_constraints rc
			ON rc.constraint_name = tc.constraint_name
			AND rc.constraint_schema = tc.table_schema
		WHERE tc.table_schema = COALESCE(NULLIF($2, ''), 'public')
		AND tc.table_name = $1
		AND tc.constraint_type = 'FOREIGN KEY'
		ORDER BY tc.constraint_name, kcu.ordinal_position
	`, table, schemaName)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询外键信息失败: %w", a.brand(), err)
	}
	fkIndex := map[string]*types.ForeignKeyMeta{}
	var fkOrder []string
	for fkRows.Next() {
		var cname, colName, refTable, refCol, onDel, onUpd string
		if err := fkRows.Scan(&cname, &colName, &refTable, &refCol, &onDel, &onUpd); err != nil {
			fkRows.Close()
			return schema, fmt.Errorf("%s: 读取外键信息失败: %w", a.brand(), err)
		}
		fk, ok := fkIndex[cname]
		if !ok {
			fk = &types.ForeignKeyMeta{Name: cname, RefTable: refTable, OnDelete: onDel, OnUpdate: onUpd}
			fkIndex[cname] = fk
			fkOrder = append(fkOrder, cname)
		}
		fk.Columns = append(fk.Columns, colName)
		fk.RefColumns = append(fk.RefColumns, refCol)
	}
	if err := fkRows.Err(); err != nil {
		fkRows.Close()
		return schema, fmt.Errorf("%s: 遍历外键信息失败: %w", a.brand(), err)
	}
	fkRows.Close()
	for _, name := range fkOrder {
		schema.ForeignKeys = append(schema.ForeignKeys, *fkIndex[name])
	}

	// 获取索引（schema 过滤与列/主键查询一致，支持限定名）
	idxRows, err := a.db.QueryContext(ctx, `
		SELECT i.relname as index_name,
		       array_agg(a.attname ORDER BY x.n),
		       ix.indisunique
		FROM pg_index ix
		JOIN pg_class t ON t.oid = ix.indrelid
		JOIN pg_class i ON i.oid = ix.indexrelid
		JOIN pg_namespace n ON n.oid = t.relnamespace
		CROSS JOIN LATERAL (
			SELECT unnest(ix.indkey) AS attnum, generate_subscripts(ix.indkey, 1) AS n
		) x
		JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = x.attnum
		WHERE t.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		AND NOT ix.indisprimary
		GROUP BY i.relname, ix.indisunique
	`, table, schemaName)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询索引信息失败: %w", a.brand(), err)
	}
	defer idxRows.Close()
	for idxRows.Next() {
		var idxName string
		var colArray []string
		var isUnique bool
		// lib/pq 不能直接 Scan text[] 到 []string，需 pq.Array 包装，否则索引静默丢失
		if err := idxRows.Scan(&idxName, pq.Array(&colArray), &isUnique); err != nil {
			return schema, fmt.Errorf("%s: 读取索引信息失败: %w", a.brand(), err)
		}
		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name:     idxName,
			Columns:  colArray,
			IsUnique: isUnique,
		})
	}
	if err := idxRows.Err(); err != nil {
		return schema, fmt.Errorf("%s: 遍历索引信息失败: %w", a.brand(), err)
	}

	// 补充索引完整定义与访问方法（pg_get_indexdef 含 USING 方法/表达式列/操作符类/部分索引谓词）。
	// 仅供 PG 系重建保真索引用；查询失败（如 CockroachDB 无 pg_am/pg_get_indexdef）静默降级，
	// 回退到按列名重建 btree 的旧行为。
	defRows, err := a.db.QueryContext(ctx, `
		SELECT i.relname, am.amname, pg_get_indexdef(i.oid)
		FROM pg_index ix
		JOIN pg_class i ON i.oid = ix.indexrelid
		JOIN pg_class t ON t.oid = ix.indrelid
		JOIN pg_namespace n ON n.oid = t.relnamespace
		JOIN pg_am am ON am.oid = i.relam
		WHERE t.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		AND NOT ix.indisprimary
	`, table, schemaName)
	if err == nil {
		defs := map[string][2]string{}
		for defRows.Next() {
			var name, method, def string
			if err := defRows.Scan(&name, &method, &def); err == nil {
				defs[name] = [2]string{method, def}
			}
		}
		defRows.Close()
		for i := range schema.Indexes {
			if d, ok := defs[schema.Indexes[i].Name]; ok {
				schema.Indexes[i].Type = strings.ToUpper(d[0])
				schema.Indexes[i].Definition = d[1]
			}
		}
	} else {
		defRows.Close()
	}

	// CHECK 约束：pg_constraint.conbinode（二进制表达式）可用 pg_get_expr 还原为文本
	// 使用限定名构造 regclass，避免 search_path 不含目标 schema 时转型失败
	checkRef := `"` + escapeIdent(table) + `"`
	if schemaName != "" {
		checkRef = `"` + escapeIdent(schemaName) + `".` + checkRef
	}
	checkRows, err := a.db.QueryContext(ctx, `
		SELECT conname, pg_get_expr(conbinode, conrelid)
		FROM pg_constraint
		WHERE contype = 'c' AND conrelid = `+checkRef+`::regclass
		ORDER BY conname
	`)
	if err == nil {
		for checkRows.Next() {
			var name, def string
			if err := checkRows.Scan(&name, &def); err == nil {
				schema.Checks = append(schema.Checks, types.CheckMeta{
					Name:       name,
					Definition: def,
				})
			}
		}
		checkRows.Close()
	}

	return schema, nil
}

// GetRowCount 获取表的行数
// GetEstimatedRowCount 返回表行数估算值（pg_class.reltuples，毫秒级）。
// 依赖统计信息新鲜度：迁移后需 ANALYZE 更新；从未收集（-1）时归 0 返回
//（调用方应回退精确 COUNT，避免用不可靠估算造成误判）。
func (a *Base) GetEstimatedRowCount(ctx context.Context, tableName string) (int64, error) {
	schemaName, bare := types.SplitQualified(tableName)
	var regclass string
	if schemaName != "" {
		regclass = fmt.Sprintf(`"%s"."%s"`, escapeIdent(schemaName), escapeIdent(bare))
	} else {
		regclass = fmt.Sprintf(`"%s"`, escapeIdent(bare))
	}
	query := fmt.Sprintf(`SELECT GREATEST(reltuples, 0)::bigint FROM pg_class WHERE oid = to_regclass('%s')::oid`, regclass)
	var est int64
	err := a.db.QueryRowContext(ctx, query).Scan(&est)
	if err != nil {
		return 0, fmt.Errorf("%s: 获取估算行数失败: %w", a.brand(), err)
	}
	return est, nil
}

func (a *Base) GetRowCount(ctx context.Context, tableName string) (int64, error) {
	var count int64
	where, _ := a.whereFilterFor(tableName)
	whereSQL := ""
	if where != "" {
		whereSQL = ` WHERE ` + where
	}
	err := a.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s%s`, qualifyTable(tableName), whereSQL)).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("%s: 获取行数失败: %w", a.brand(), err)
	}
	return count, nil
}

// TableExists 检查表是否存在（支持 "schema.table" 限定名；未配置时查 public）
func (a *Base) TableExists(ctx context.Context, tableName string) (bool, error) {
	var count int
	schemaName, table := types.SplitQualified(tableName)
	err := a.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM information_schema.tables
		WHERE table_schema = COALESCE(NULLIF($1, ''), 'public') AND table_name = $2
	`, schemaName, table).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("%s: 检查表存在失败: %w", a.brand(), err)
	}
	return count > 0, nil
}

// PartitionChildren 实现 types.TableHierarchyAware：返回分区后代（深度升序父先子后）。
// 非分区表或表不存在时返回空切片。
func (a *Base) PartitionChildren(ctx context.Context, tableName string) ([]types.PartitionMeta, error) {
	schemaName, table := types.SplitQualified(tableName)
	var oid int64
	var relKind string
	err := a.db.QueryRowContext(ctx, `
		SELECT c.oid, c.relkind::text
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
	`, table, schemaName).Scan(&oid, &relKind)
	if err != nil {
		if err == sql.ErrNoRows {
			return []types.PartitionMeta{}, nil
		}
		return nil, fmt.Errorf("%s: 查询表失败: %w", a.brand(), err)
	}
	if relKind != "p" {
		return []types.PartitionMeta{}, nil
	}
	return a.partitionDescendants(ctx, table, oid)
}

// partitionDescendants 递归查询分区表全部后代（含多级分区，深度升序、父先子后）。
// Parent 字段按 oid→名字映射解析（根表名或先扫到的分区名）。
type partitionQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (a *Base) partitionDescendants(ctx context.Context, rootName string, rootOid int64) ([]types.PartitionMeta, error) {
	return a.partitionDescendantsWith(ctx, a.db, rootName, rootOid)
}

func (a *Base) partitionDescendantsWith(ctx context.Context, queryer partitionQueryer, rootName string, rootOid int64) ([]types.PartitionMeta, error) {
	rows, err := queryer.QueryContext(ctx, `
		WITH RECURSIVE parts AS (
			SELECT i.inhrelid AS oid, i.inhparent AS parent_oid, 1 AS depth
			FROM pg_inherits i
			WHERE i.inhparent = $1
			UNION ALL
			SELECT i.inhrelid, i.inhparent, parts.depth + 1
			FROM pg_inherits i
			JOIN parts ON i.inhparent = parts.oid
		)
		SELECT p.oid, p.parent_oid, p.depth, c.relname,
		       COALESCE(pg_get_expr(c.relpartbound, c.oid), ''),
		       c.relkind = 'p',
		       COALESCE(pg_get_partkeydef(c.oid), '')
		FROM parts p
		JOIN pg_class c ON c.oid = p.oid
		ORDER BY p.depth, c.relname
	`, rootOid)
	if err != nil {
		return nil, fmt.Errorf("%s: 查询分区后代失败: %w", a.brand(), err)
	}
	defer rows.Close()

	nameByOid := map[int64]string{rootOid: rootName}
	var out []types.PartitionMeta
	for rows.Next() {
		var oid, parentOid, depth int64
		var m types.PartitionMeta
		if err := rows.Scan(&oid, &parentOid, &depth, &m.Name, &m.Bound, &m.IsPartitioned, &m.PartitionBy); err != nil {
			return nil, fmt.Errorf("%s: 读取分区后代失败: %w", a.brand(), err)
		}
		_ = depth // 深度仅用于 SQL 层排序，保证父先子后
		m.Parent = nameByOid[parentOid]
		nameByOid[oid] = m.Name
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: 遍历分区后代失败: %w", a.brand(), err)
	}
	return out, nil
}

// PostgreSQL 标识符默认最多 63 字节。备份名不能依赖服务端静默截断，
// 否则恢复时无法可靠还原原始名称；遇到超长名称时必须在任何 DDL 前失败。
const pgMaxIdentifierBytes = 63

func pgBackupIdentifier(originalName, token string) (string, error) {
	name := fmt.Sprintf("_bak_%s_%s", originalName, token)
	if len([]byte(name)) > pgMaxIdentifierBytes {
		return "", fmt.Errorf("备份标识符 %q 长度为 %d 字节，超过 PostgreSQL %d 字节限制", name, len([]byte(name)), pgMaxIdentifierBytes)
	}
	return name, nil
}

// BackupTable 将表重命名为备份表名（支持 "schema.table" 限定名，
// ALTER TABLE ... RENAME TO 的目标不带 schema，重命名后留在原 Schema，
// 返回限定名便于后续恢复/删除定位）。
// 分区父表：附带后代一并改名为 _bak_<子表名>_<时间戳>——RENAME 父表不会
// 改子分区名，若不处理，重跑迁移建同名分区必然冲突。
func (a *Base) BackupTable(ctx context.Context, tableName string) (string, error) {
	schemaName, table := types.SplitQualified(tableName)
	// 纳秒级 UTC 批次令同一秒内连续备份拥有不同名称；名称超限时明确拒绝，
	// 不让 PostgreSQL 自动截断后造成备份覆盖或无法恢复。
	ts := time.Now().UTC().Format("20060102_150405_000000000")
	backupName, err := pgBackupIdentifier(table, ts)
	if err != nil {
		return "", fmt.Errorf("%s: 生成备份表名失败: %w", a.brand(), err)
	}
	qualifiedBackup := backupName
	if schemaName != "" {
		qualifiedBackup = schemaName + "." + backupName
	}

	// 父表和所有后代分区在同一事务内改名，避免只备份父表却遗漏子分区。
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("%s: 开始备份事务失败: %w", a.brand(), err)
	}
	defer tx.Rollback()

	var parentOID int64
	var relKind string
	if err := tx.QueryRowContext(ctx, `
		SELECT c.oid, c.relkind::text
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		  AND c.relkind IN ('r', 'p')
	`, table, schemaName).Scan(&parentOID, &relKind); err != nil {
		return "", fmt.Errorf("%s: 备份表失败（定位 %s 失败）: %w", a.brand(), tableName, err)
	}

	var children []types.PartitionMeta
	if relKind == "p" {
		children, err = a.partitionDescendantsWith(ctx, tx, table, parentOID)
		if err != nil {
			return "", fmt.Errorf("%s: 读取表 %s 的分区层级失败，未执行备份: %w", a.brand(), tableName, err)
		}
	}

	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s RENAME TO "%s"`,
		qualifyTable(tableName), escapeIdent(backupName))); err != nil {
		return "", fmt.Errorf("%s: 备份表失败 (%s→%s): %w", a.brand(), tableName, qualifiedBackup, err)
	}

	backupChildren := make(map[string]string, len(children))
	for _, child := range children {
		backupChild, nameErr := pgBackupIdentifier(child.Name, ts)
		if nameErr != nil {
			return "", fmt.Errorf("%s: 生成分区 %s 的备份名失败，未执行备份: %w", a.brand(), child.Name, nameErr)
		}
		backupChildren[child.Name] = backupChild
	}
	for _, child := range children {
		backupChild := backupChildren[child.Name]
		childRef := qualifyTable(child.Name)
		if schemaName != "" {
			childRef = qualifyTable(schemaName + "." + child.Name)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s RENAME TO "%s"`,
			childRef, escapeIdent(backupChild))); err != nil {
			return "", fmt.Errorf("%s: 备份分区 %s 失败，事务已回滚: %w", a.brand(), child.Name, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("%s: 提交备份事务失败: %w", a.brand(), err)
	}
	return qualifiedBackup, nil
}

// RestoreFromBackup 从备份表恢复（删除当前同名表，将备份表重命名回原表名）。
// 注意：RENAME TO 目标侧不能带 schema（PG 语法限制），
// 重命名后留在备份表所在 schema（与原表同 schema，语义正确）。
// 分区层级：备份的后代分区按 _bak_ 前缀+时间戳逆改名回原名，恢复完整层级。
func (a *Base) RestoreFromBackup(ctx context.Context, backupName, originalName string) error {
	backupSchema, backupBare := types.SplitQualified(backupName)
	originalSchema, originalBare := types.SplitQualified(originalName)
	if backupSchema != originalSchema {
		return fmt.Errorf("%s: 备份表 %s 与目标表 %s 不在同一 schema，拒绝恢复", a.brand(), backupName, originalName)
	}
	if backupBare == "" || originalBare == "" {
		return fmt.Errorf("%s: 备份表名或目标表名为空", a.brand())
	}

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: 开始备份恢复事务失败: %w", a.brand(), err)
	}
	defer tx.Rollback()

	var backupOID int64
	var relKind string
	if err := tx.QueryRowContext(ctx, `
		SELECT c.oid, c.relkind::text
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		  AND c.relkind IN ('r', 'p')
	`, backupBare, backupSchema).Scan(&backupOID, &relKind); err != nil {
		return fmt.Errorf("%s: 备份表 %s 不存在或不是可恢复的普通/分区表: %w", a.brand(), backupName, err)
	}

	var children []types.PartitionMeta
	backupTimestamp := ""
	if relKind == "p" {
		tsRe := regexp.MustCompile(`_(\d{8}_\d{6}_\d{9})// Package pgcompat 提供基于 PostgreSQL 线协议的共享适配器基座。
//
// PostgreSQL、openGauss、KingbaseES、CockroachDB 共用本实现，
// 通过 Option 表达差异（注释支持、二进制类型等）。
package pgcompat

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"dbbridge/internal/typeconv"
	types "dbbridge/pkg"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib" // pgx stdlib：注册 driver 并提供底层连接桥接
	"github.com/lib/pq"              // openGauss/KingbaseES 等国产分支使用

	"io"
)

// Option 基座行为选项
type Option func(*Base)

// WithNoComments 禁用注释读写与 COMMENT ON 生成（如 CockroachDB）
func WithNoComments() Option {
	return func(b *Base) { b.noComments = true }
}

// WithBinaryType 自定义二进制类型名（默认 BYTEA，CockroachDB 为 BYTES）
func WithBinaryType(t string) Option {
	return func(b *Base) { b.binaryType = t }
}

// Base PostgreSQL 兼容协议适配器基座。
type Base struct {
	Brand      string // 品牌名，用于错误信息
	db         *sql.DB
	driver     string // "pgx"（postgres/CockroachDB/TimescaleDB）或 "postgres"（lib/pq：openGauss/KingbaseES），Connect 时确定
	noComments bool
	binaryType string
	tablespace string // 目标表空间（可选，CREATE TABLE 时追加 TABLESPACE 子句）
	runSuffix  string // 本次运行唯一后缀（索引命名去重，见 types.RunSuffixAware）
	filters    map[string]string // 按表 WHERE 过滤（源端读取生效，见 SetTableFilters）
}

// sqlDriver 按品牌选择底层驱动：
//   - pgx v5（二进制协议，速度快；原生 COPY/取消支持）：postgres 主线、
//     CockroachDB、TimescaleDB
//   - lib/pq：openGauss / KingbaseES 等国产分支——pgx 对其协议扩展与
//     认证方式的兼容性无法在本地验证，保守保留（行为与历史版本一致）
func (a *Base) sqlDriver() string {
	switch a.brand() {
	case "postgres", "CockroachDB", "TimescaleDB":
		return "pgx"
	default:
		return "postgres"
	}
}

// SetRunSuffix 注入本次运行唯一后缀（PG 索引名 schema 级唯一，
// 备份表会携带旧索引名存活，重跑迁移需去重）
func (a *Base) SetRunSuffix(suffix string) {
	a.runSuffix = suffix
}

// SetTableFilters 设置按表 WHERE 过滤条件（源端所有数据读取与行数统计生效）。
// 键为源表名（支持裸名与 schema 限定名）；值为 SQL 条件表达式（由具备
// 源库权限的操作者输入）。结构迁移不受过滤影响。
func (a *Base) SetTableFilters(filters map[string]string) {
	a.filters = filters
}

// whereFilterFor 返回表的过滤条件（裸名与限定名均匹配）
func (a *Base) whereFilterFor(tableName string) (string, bool) {
	if len(a.filters) == 0 {
		return "", false
	}
	if f, ok := a.filters[tableName]; ok && strings.TrimSpace(f) != "" {
		return f, true
	}
	_, bare := types.SplitQualified(tableName)
	if f, ok := a.filters[bare]; ok && strings.TrimSpace(f) != "" {
		return f, true
	}
	return "", false
}

// runIndexName 为索引名追加运行后缀（未注入后缀时原样返回）
func (a *Base) runIndexName(name string) string {
	if a.runSuffix == "" {
		return name
	}
	return name + "_" + a.runSuffix
}

// New 创建基座实例
func New(brand string, opts ...Option) *Base {
	b := &Base{Brand: brand, binaryType: "BYTEA"}
	for _, opt := range opts {
		opt(b)
	}
	return b
}

// Connect 连接 PostgreSQL 数据库
func (a *Base) Connect(ctx context.Context, config types.ConnectionConfig) error {
	sslmode := config.SSLMode
	if sslmode == "" {
		sslmode = "prefer"
	}
	// 通过 URL 形式构造连接串，url.UserPassword 会自动编码密码中的特殊字符
	query := url.Values{"sslmode": []string{sslmode}}
	// 支持通过环境变量传递 SSL 证书路径（CockroachDB 安全模式等场景）
	// lib/pq 也支持 PGSSLROOTCERT/PGSSLCERT/PGSSLKEY 环境变量，
	// 但通过 URL 参数更可靠（不依赖进程级环境变量）
	if cert := os.Getenv("PGSSLROOTCERT"); cert != "" {
		query.Set("sslrootcert", cert)
	}
	if cert := os.Getenv("PGSSLCERT"); cert != "" {
		query.Set("sslcert", cert)
	}
	if key := os.Getenv("PGSSLKEY"); key != "" {
		query.Set("sslkey", key)
	}
	dsn := &url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(config.Username, config.Password),
		Host:     fmt.Sprintf("%s:%d", config.Host, config.Port),
		Path:     config.Database,
		RawQuery: query.Encode(),
	}
	// 使用 sql.Open 而非 NewConnector：对 CockroachDB 等非标准 PG 后端的握手兼容性更好；
	// driver 按 brand 选择（见 sqlDriver）：postgres 主线走 pgx v5 stdlib，
	// openGauss/KingbaseES 等走 lib/pq
	a.driver = a.sqlDriver()
	db, err := sql.Open(a.driver, dsn.String())
	if err != nil {
		return fmt.Errorf("%s: 构造连接串失败: %w", a.brand(), err)
	}
	db.SetMaxOpenConns(10)
	// sql.Open 不实际建连，用 Ping 立刻暴露认证/网络/数据库不存在等错误
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return fmt.Errorf("%s: 连接失败: %w", a.brand(), err)
	}
	a.db = db
	return nil
}

// Close 关闭连接
func (a *Base) Close() error {
	if a.db != nil {
		return a.db.Close()
	}
	return nil
}

func (a *Base) brand() string {
	if a.Brand == "" {
		return "postgres"
	}
	return a.Brand
}

// GetVersion 获取数据库版本
func (a *Base) GetVersion(ctx context.Context) (string, error) {
	var version string
	err := a.db.QueryRowContext(ctx, "SELECT version()").Scan(&version)
	if err != nil {
		return "", fmt.Errorf("%s: 获取版本失败: %w", a.brand(), err)
	}
	return version, nil
}

// GetTables 获取所有表。
// 注意排除声明式分区的子表（relispartition）：它们由分区父表统一代表
// （SELECT 父表即覆盖全部分区数据），单独列出会导致父表+子分区各迁一遍
// 造成数据翻倍，且目标库分区结构无法保持。
func (a *Base) GetTables(ctx context.Context) ([]types.TableMeta, error) {
	commentExpr := `COALESCE(obj_description(c.oid, 'pg_class'), '')`
	if a.noComments {
		commentExpr = `''`
	}
	rows, err := a.db.QueryContext(ctx, `
		SELECT c.relname, `+commentExpr+`
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public'
		AND c.relkind IN ('r', 'p')
		AND NOT c.relispartition
		ORDER BY c.relname
	`)
	if err != nil {
		return nil, fmt.Errorf("%s: 查询表列表失败: %w", a.brand(), err)
	}
	defer rows.Close()

	var tables []types.TableMeta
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

// normalizePGDefault 规范化 information_schema.columns.column_default：
// PG 会在默认值后附加 ::类型 转换（如 'pending'::character varying、NULL::text、'0'::numeric、
// nextval('t_id_seq'::regclass)），原样迁移到 MySQL 等库会语法错误。
// 注意：字面量本身也可能含 ::（如 'a::b'::text），所以从最后一个 :: 剥离，
// 且只有剥离后是完整的引号字面量/NULL/函数调用才接受，否则保守保留原值。
func normalizePGDefault(def string) string {
	v := strings.TrimSpace(def)
	// 找位于顶层（括号深度 0 且不在字符串字面量内）的最后一个 "::<类型>"。
	// 不能简单 LastIndex：nextval('seq'::regclass) 的 :: 在括号内，
	// 剥掉会把函数调用切碎，只能整体保留（该列会同时被标记为 AutoIncrement，
	// DEFAULT 不会出现在生成的 DDL 中，所以保留是安全的）。
	i := -1
	depth := 0
	inStr := false
	for j := 0; j < len(v)-1; j++ {
		c := v[j]
		if inStr {
			if c == '\'' {
				inStr = false
			}
			continue
		}
		switch c {
		case '\'':
			inStr = true
		case '(':
			depth++
		case ')':
			depth--
		case ':':
			if v[j+1] == ':' && depth == 0 {
				i = j
			}
		}
	}
	if i < 0 {
		return v
	}
	left := strings.TrimSpace(v[:i])
	if strings.HasPrefix(left, "'") && strings.HasSuffix(left, "'") {
		return left
	}
	if strings.EqualFold(left, "NULL") || pgNumericPattern.MatchString(left) {
		return left
	}
	// 函数式默认值（如 now()::timestamp）剥掉尾部 cast 保留函数调用
	if strings.HasSuffix(left, ")") && strings.Contains(left, "(") {
		return left
	}
	// :: 语义不明（非常规形态），保守保留原值
	return v
}

var pgNumericPattern = regexp.MustCompile(`^-?\d+(\.\d+)?$`)

// GetTableSchema 获取表结构（支持 "schema.table" 限定名；未配置映射时查 public schema）
func (a *Base) GetTableSchema(ctx context.Context, tableName string) (types.TableSchema, error) {
	schema := types.TableSchema{
		Name: tableName,
	}
	schemaName, table := types.SplitQualified(tableName)
	schemaFilter := "table_schema = COALESCE(NULLIF($2, ''), 'public')"

	// 获取表注释（限定名需逐段拼出 regclass 引用；未配置 schema 时走 search_path）
	if !a.noComments {
		var comment sql.NullString
		ref := `"` + escapeIdent(table) + `"`
		if schemaName != "" {
			ref = `"` + escapeIdent(schemaName) + `".` + ref
		}
		err := a.db.QueryRowContext(ctx,
			`SELECT obj_description(`+ref+`::regclass, 'pg_class')`).Scan(&comment)
		if err == nil && comment.Valid {
			schema.Comment = comment.String
		}
	}

	// 获取分区信息：声明式分区父表（relkind='p'）捕获 PARTITION BY 与全部后代。
	// 查询失败静默降级（老版本 PG 无分区语法时 pg_get_partkeydef 不存在也不影响主流程）
	var relOid int64
	var relKind, partKey string
	err := a.db.QueryRowContext(ctx, `
		SELECT c.oid, c.relkind::text, COALESCE(pg_get_partkeydef(c.oid), '')
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		AND c.relkind IN ('r', 'p')
	`, table, schemaName).Scan(&relOid, &relKind, &partKey)
	if err == nil && relKind == "p" && partKey != "" {
		schema.PartitionBy = partKey
		if children, cerr := a.partitionDescendants(ctx, table, relOid); cerr == nil {
			schema.Partitions = children
		}
	}

	// 获取列信息
	rows, err := a.db.QueryContext(ctx, `
		SELECT column_name, data_type, character_maximum_length,
		       numeric_precision, numeric_scale, is_nullable,
		       column_default, ordinal_position, is_generated
		FROM information_schema.columns
		WHERE `+schemaFilter+` AND table_name = $1
		ORDER BY ordinal_position
	`, table, schemaName)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询列信息失败: %w", a.brand(), err)
	}
	defer rows.Close()

	var columns []types.ColumnMeta
	for rows.Next() {
		var name, dataType, nullable string
		var defVal sql.NullString
		var maxLen, numPrecision, numScale, ordinal sql.NullInt64
		var isGenerated string

		if err := rows.Scan(&name, &dataType, &maxLen, &numPrecision, &numScale, &nullable, &defVal, &ordinal, &isGenerated); err != nil {
			return schema, fmt.Errorf("%s: 读取列信息失败: %w", a.brand(), err)
		}

		col := types.ColumnMeta{
			Name:      name,
			DataType:  dataType,
			BaseType:  strings.ToUpper(dataType),
			Nullable:  nullable == "YES",
			Generated: isGenerated == "ALWAYS" || isGenerated == "YES",
		}

		if defVal.Valid && defVal.String != "" {
			val := normalizePGDefault(defVal.String)
			if val != "" {
				col.DefaultValue = &val
			}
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

		// 判断自增（SERIAL 或 nextval）
		if defVal.Valid && strings.Contains(defVal.String, "nextval") {
			col.AutoIncrement = true
		}

		columns = append(columns, col)
	}
	if err := rows.Err(); err != nil {
		return schema, fmt.Errorf("%s: 遍历列信息失败: %w", a.brand(), err)
	}
	schema.Columns = columns

	// 精确类型解析：information_schema 对不在 pg_catalog 的类型（PostGIS geometry/
	// geography 等扩展类型、枚举、复合类型）一律报 USER-DEFINED，数组报 ARRAY，
	// 原样写进建表 SQL 会语法错误，必须换成 pg_attribute + format_type 的精确类型名
	if err := a.resolveExactTypes(ctx, table, schemaName, columns); err != nil {
		return schema, err
	}

	// 获取主键
	pkRows, err := a.db.QueryContext(ctx, `
		SELECT kcu.column_name
		FROM information_schema.table_constraints tc
		JOIN information_schema.key_column_usage kcu
			ON tc.constraint_name = kcu.constraint_name
			AND tc.table_schema = kcu.table_schema
WHERE tc.table_schema = COALESCE(NULLIF($2, ''), 'public')
AND tc.table_name = $1
AND tc.constraint_type = 'PRIMARY KEY'
ORDER BY kcu.ordinal_position
`, table, schemaName)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询主键信息失败: %w", a.brand(), err)
	}
	var pkCols []string
	for pkRows.Next() {
		var colName string
		if err := pkRows.Scan(&colName); err != nil {
			pkRows.Close()
			return schema, fmt.Errorf("%s: 读取主键信息失败: %w", a.brand(), err)
		}
		pkCols = append(pkCols, colName)
	}
	if err := pkRows.Err(); err != nil {
		pkRows.Close()
		return schema, fmt.Errorf("%s: 遍历主键信息失败: %w", a.brand(), err)
	}
	pkRows.Close()
	if len(pkCols) > 0 {
		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name:      "PRIMARY",
			Columns:   pkCols,
			IsUnique:  true,
			IsPrimary: true,
		})
		// 标记列
		for i := range schema.Columns {
			for _, pk := range pkCols {
				if schema.Columns[i].Name == pk {
					schema.Columns[i].IsPrimaryKey = true
				}
			}
		}
	}

	// 获取外键（此前 PG 源库外键被完全丢弃，MySQL→PG 有延后添加而 PG 源无数据可延后）
	fkRows, err := a.db.QueryContext(ctx, `
		SELECT tc.constraint_name,
		       kcu.column_name,
		       ccu.table_name,
		       ccu.column_name,
		       COALESCE(rc.delete_rule, ''),
		       COALESCE(rc.update_rule, '')
		FROM information_schema.table_constraints tc
		JOIN information_schema.key_column_usage kcu
			ON tc.constraint_name = kcu.constraint_name
			AND tc.table_schema = kcu.table_schema
		JOIN information_schema.constraint_column_usage ccu
			ON ccu.constraint_name = tc.constraint_name
			AND ccu.table_schema = tc.table_schema
		LEFT JOIN information_schema.referential_constraints rc
			ON rc.constraint_name = tc.constraint_name
			AND rc.constraint_schema = tc.table_schema
		WHERE tc.table_schema = COALESCE(NULLIF($2, ''), 'public')
		AND tc.table_name = $1
		AND tc.constraint_type = 'FOREIGN KEY'
		ORDER BY tc.constraint_name, kcu.ordinal_position
	`, table, schemaName)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询外键信息失败: %w", a.brand(), err)
	}
	fkIndex := map[string]*types.ForeignKeyMeta{}
	var fkOrder []string
	for fkRows.Next() {
		var cname, colName, refTable, refCol, onDel, onUpd string
		if err := fkRows.Scan(&cname, &colName, &refTable, &refCol, &onDel, &onUpd); err != nil {
			fkRows.Close()
			return schema, fmt.Errorf("%s: 读取外键信息失败: %w", a.brand(), err)
		}
		fk, ok := fkIndex[cname]
		if !ok {
			fk = &types.ForeignKeyMeta{Name: cname, RefTable: refTable, OnDelete: onDel, OnUpdate: onUpd}
			fkIndex[cname] = fk
			fkOrder = append(fkOrder, cname)
		}
		fk.Columns = append(fk.Columns, colName)
		fk.RefColumns = append(fk.RefColumns, refCol)
	}
	if err := fkRows.Err(); err != nil {
		fkRows.Close()
		return schema, fmt.Errorf("%s: 遍历外键信息失败: %w", a.brand(), err)
	}
	fkRows.Close()
	for _, name := range fkOrder {
		schema.ForeignKeys = append(schema.ForeignKeys, *fkIndex[name])
	}

	// 获取索引（schema 过滤与列/主键查询一致，支持限定名）
	idxRows, err := a.db.QueryContext(ctx, `
		SELECT i.relname as index_name,
		       array_agg(a.attname ORDER BY x.n),
		       ix.indisunique
		FROM pg_index ix
		JOIN pg_class t ON t.oid = ix.indrelid
		JOIN pg_class i ON i.oid = ix.indexrelid
		JOIN pg_namespace n ON n.oid = t.relnamespace
		CROSS JOIN LATERAL (
			SELECT unnest(ix.indkey) AS attnum, generate_subscripts(ix.indkey, 1) AS n
		) x
		JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = x.attnum
		WHERE t.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		AND NOT ix.indisprimary
		GROUP BY i.relname, ix.indisunique
	`, table, schemaName)
	if err != nil {
		return schema, fmt.Errorf("%s: 查询索引信息失败: %w", a.brand(), err)
	}
	defer idxRows.Close()
	for idxRows.Next() {
		var idxName string
		var colArray []string
		var isUnique bool
		// lib/pq 不能直接 Scan text[] 到 []string，需 pq.Array 包装，否则索引静默丢失
		if err := idxRows.Scan(&idxName, pq.Array(&colArray), &isUnique); err != nil {
			return schema, fmt.Errorf("%s: 读取索引信息失败: %w", a.brand(), err)
		}
		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name:     idxName,
			Columns:  colArray,
			IsUnique: isUnique,
		})
	}
	if err := idxRows.Err(); err != nil {
		return schema, fmt.Errorf("%s: 遍历索引信息失败: %w", a.brand(), err)
	}

	// 补充索引完整定义与访问方法（pg_get_indexdef 含 USING 方法/表达式列/操作符类/部分索引谓词）。
	// 仅供 PG 系重建保真索引用；查询失败（如 CockroachDB 无 pg_am/pg_get_indexdef）静默降级，
	// 回退到按列名重建 btree 的旧行为。
	defRows, err := a.db.QueryContext(ctx, `
		SELECT i.relname, am.amname, pg_get_indexdef(i.oid)
		FROM pg_index ix
		JOIN pg_class i ON i.oid = ix.indexrelid
		JOIN pg_class t ON t.oid = ix.indrelid
		JOIN pg_namespace n ON n.oid = t.relnamespace
		JOIN pg_am am ON am.oid = i.relam
		WHERE t.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		AND NOT ix.indisprimary
	`, table, schemaName)
	if err == nil {
		defs := map[string][2]string{}
		for defRows.Next() {
			var name, method, def string
			if err := defRows.Scan(&name, &method, &def); err == nil {
				defs[name] = [2]string{method, def}
			}
		}
		defRows.Close()
		for i := range schema.Indexes {
			if d, ok := defs[schema.Indexes[i].Name]; ok {
				schema.Indexes[i].Type = strings.ToUpper(d[0])
				schema.Indexes[i].Definition = d[1]
			}
		}
	} else {
		defRows.Close()
	}

	// CHECK 约束：pg_constraint.conbinode（二进制表达式）可用 pg_get_expr 还原为文本
	// 使用限定名构造 regclass，避免 search_path 不含目标 schema 时转型失败
	checkRef := `"` + escapeIdent(table) + `"`
	if schemaName != "" {
		checkRef = `"` + escapeIdent(schemaName) + `".` + checkRef
	}
	checkRows, err := a.db.QueryContext(ctx, `
		SELECT conname, pg_get_expr(conbinode, conrelid)
		FROM pg_constraint
		WHERE contype = 'c' AND conrelid = `+checkRef+`::regclass
		ORDER BY conname
	`)
	if err == nil {
		for checkRows.Next() {
			var name, def string
			if err := checkRows.Scan(&name, &def); err == nil {
				schema.Checks = append(schema.Checks, types.CheckMeta{
					Name:       name,
					Definition: def,
				})
			}
		}
		checkRows.Close()
	}

	return schema, nil
}

// GetRowCount 获取表的行数
// GetEstimatedRowCount 返回表行数估算值（pg_class.reltuples，毫秒级）。
// 依赖统计信息新鲜度：迁移后需 ANALYZE 更新；从未收集（-1）时归 0 返回
//（调用方应回退精确 COUNT，避免用不可靠估算造成误判）。
func (a *Base) GetEstimatedRowCount(ctx context.Context, tableName string) (int64, error) {
	schemaName, bare := types.SplitQualified(tableName)
	var regclass string
	if schemaName != "" {
		regclass = fmt.Sprintf(`"%s"."%s"`, escapeIdent(schemaName), escapeIdent(bare))
	} else {
		regclass = fmt.Sprintf(`"%s"`, escapeIdent(bare))
	}
	query := fmt.Sprintf(`SELECT GREATEST(reltuples, 0)::bigint FROM pg_class WHERE oid = to_regclass('%s')::oid`, regclass)
	var est int64
	err := a.db.QueryRowContext(ctx, query).Scan(&est)
	if err != nil {
		return 0, fmt.Errorf("%s: 获取估算行数失败: %w", a.brand(), err)
	}
	return est, nil
}

func (a *Base) GetRowCount(ctx context.Context, tableName string) (int64, error) {
	var count int64
	where, _ := a.whereFilterFor(tableName)
	whereSQL := ""
	if where != "" {
		whereSQL = ` WHERE ` + where
	}
	err := a.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s%s`, qualifyTable(tableName), whereSQL)).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("%s: 获取行数失败: %w", a.brand(), err)
	}
	return count, nil
}

// TableExists 检查表是否存在（支持 "schema.table" 限定名；未配置时查 public）
func (a *Base) TableExists(ctx context.Context, tableName string) (bool, error) {
	var count int
	schemaName, table := types.SplitQualified(tableName)
	err := a.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM information_schema.tables
		WHERE table_schema = COALESCE(NULLIF($1, ''), 'public') AND table_name = $2
	`, schemaName, table).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("%s: 检查表存在失败: %w", a.brand(), err)
	}
	return count > 0, nil
}

// PartitionChildren 实现 types.TableHierarchyAware：返回分区后代（深度升序父先子后）。
// 非分区表或表不存在时返回空切片。
func (a *Base) PartitionChildren(ctx context.Context, tableName string) ([]types.PartitionMeta, error) {
	schemaName, table := types.SplitQualified(tableName)
	var oid int64
	var relKind string
	err := a.db.QueryRowContext(ctx, `
		SELECT c.oid, c.relkind::text
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
	`, table, schemaName).Scan(&oid, &relKind)
	if err != nil {
		if err == sql.ErrNoRows {
			return []types.PartitionMeta{}, nil
		}
		return nil, fmt.Errorf("%s: 查询表失败: %w", a.brand(), err)
	}
	if relKind != "p" {
		return []types.PartitionMeta{}, nil
	}
	return a.partitionDescendants(ctx, table, oid)
}

// partitionDescendants 递归查询分区表全部后代（含多级分区，深度升序、父先子后）。
// Parent 字段按 oid→名字映射解析（根表名或先扫到的分区名）。
type partitionQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (a *Base) partitionDescendants(ctx context.Context, rootName string, rootOid int64) ([]types.PartitionMeta, error) {
	return a.partitionDescendantsWith(ctx, a.db, rootName, rootOid)
}

func (a *Base) partitionDescendantsWith(ctx context.Context, queryer partitionQueryer, rootName string, rootOid int64) ([]types.PartitionMeta, error) {
	rows, err := queryer.QueryContext(ctx, `
		WITH RECURSIVE parts AS (
			SELECT i.inhrelid AS oid, i.inhparent AS parent_oid, 1 AS depth
			FROM pg_inherits i
			WHERE i.inhparent = $1
			UNION ALL
			SELECT i.inhrelid, i.inhparent, parts.depth + 1
			FROM pg_inherits i
			JOIN parts ON i.inhparent = parts.oid
		)
		SELECT p.oid, p.parent_oid, p.depth, c.relname,
		       COALESCE(pg_get_expr(c.relpartbound, c.oid), ''),
		       c.relkind = 'p',
		       COALESCE(pg_get_partkeydef(c.oid), '')
		FROM parts p
		JOIN pg_class c ON c.oid = p.oid
		ORDER BY p.depth, c.relname
	`, rootOid)
	if err != nil {
		return nil, fmt.Errorf("%s: 查询分区后代失败: %w", a.brand(), err)
	}
	defer rows.Close()

	nameByOid := map[int64]string{rootOid: rootName}
	var out []types.PartitionMeta
	for rows.Next() {
		var oid, parentOid, depth int64
		var m types.PartitionMeta
		if err := rows.Scan(&oid, &parentOid, &depth, &m.Name, &m.Bound, &m.IsPartitioned, &m.PartitionBy); err != nil {
			return nil, fmt.Errorf("%s: 读取分区后代失败: %w", a.brand(), err)
		}
		_ = depth // 深度仅用于 SQL 层排序，保证父先子后
		m.Parent = nameByOid[parentOid]
		nameByOid[oid] = m.Name
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: 遍历分区后代失败: %w", a.brand(), err)
	}
	return out, nil
}

// PostgreSQL 标识符默认最多 63 字节。备份名不能依赖服务端静默截断，
// 否则恢复时无法可靠还原原始名称；遇到超长名称时必须在任何 DDL 前失败。
const pgMaxIdentifierBytes = 63

func pgBackupIdentifier(originalName, token string) (string, error) {
	name := fmt.Sprintf("_bak_%s_%s", originalName, token)
	if len([]byte(name)) > pgMaxIdentifierBytes {
		return "", fmt.Errorf("备份标识符 %q 长度为 %d 字节，超过 PostgreSQL %d 字节限制", name, len([]byte(name)), pgMaxIdentifierBytes)
	}
	return name, nil
}

// BackupTable 将表重命名为备份表名（支持 "schema.table" 限定名，
// ALTER TABLE ... RENAME TO 的目标不带 schema，重命名后留在原 Schema，
// 返回限定名便于后续恢复/删除定位）。
// 分区父表：附带后代一并改名为 _bak_<子表名>_<时间戳>——RENAME 父表不会
// 改子分区名，若不处理，重跑迁移建同名分区必然冲突。
func (a *Base) BackupTable(ctx context.Context, tableName string) (string, error) {
	schemaName, table := types.SplitQualified(tableName)
	// 纳秒级 UTC 批次令同一秒内连续备份拥有不同名称；名称超限时明确拒绝，
	// 不让 PostgreSQL 自动截断后造成备份覆盖或无法恢复。
	ts := time.Now().UTC().Format("20060102_150405_000000000")
	backupName, err := pgBackupIdentifier(table, ts)
	if err != nil {
		return "", fmt.Errorf("%s: 生成备份表名失败: %w", a.brand(), err)
	}
	qualifiedBackup := backupName
	if schemaName != "" {
		qualifiedBackup = schemaName + "." + backupName
	}

	// 父表和所有后代分区在同一事务内改名，避免只备份父表却遗漏子分区。
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("%s: 开始备份事务失败: %w", a.brand(), err)
	}
	defer tx.Rollback()

	var parentOID int64
	var relKind string
	if err := tx.QueryRowContext(ctx, `
		SELECT c.oid, c.relkind::text
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		  AND c.relkind IN ('r', 'p')
	`, table, schemaName).Scan(&parentOID, &relKind); err != nil {
		return "", fmt.Errorf("%s: 备份表失败（定位 %s 失败）: %w", a.brand(), tableName, err)
	}

	var children []types.PartitionMeta
	if relKind == "p" {
		children, err = a.partitionDescendantsWith(ctx, tx, table, parentOID)
		if err != nil {
			return "", fmt.Errorf("%s: 读取表 %s 的分区层级失败，未执行备份: %w", a.brand(), tableName, err)
		}
	}

	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s RENAME TO "%s"`,
		qualifyTable(tableName), escapeIdent(backupName))); err != nil {
		return "", fmt.Errorf("%s: 备份表失败 (%s→%s): %w", a.brand(), tableName, qualifiedBackup, err)
	}

	backupChildren := make(map[string]string, len(children))
	for _, child := range children {
		backupChild, nameErr := pgBackupIdentifier(child.Name, ts)
		if nameErr != nil {
			return "", fmt.Errorf("%s: 生成分区 %s 的备份名失败，未执行备份: %w", a.brand(), child.Name, nameErr)
		}
		backupChildren[child.Name] = backupChild
	}
	for _, child := range children {
		backupChild := backupChildren[child.Name]
		childRef := qualifyTable(child.Name)
		if schemaName != "" {
			childRef = qualifyTable(schemaName + "." + child.Name)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s RENAME TO "%s"`,
			childRef, escapeIdent(backupChild))); err != nil {
			return "", fmt.Errorf("%s: 备份分区 %s 失败，事务已回滚: %w", a.brand(), child.Name, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("%s: 提交备份事务失败: %w", a.brand(), err)
	}
	return qualifiedBackup, nil
}

// RestoreFromBackup 从备份表恢复（删除当前同名表，将备份表重命名回原表名）。
// 注意：RENAME TO 目标侧不能带 schema（PG 语法限制），
// 重命名后留在备份表所在 schema（与原表同 schema，语义正确）。
// 分区层级：备份的后代分区按 _bak_ 前缀+时间戳逆改名回原名，恢复完整层级。
func (a *Base) RestoreFromBackup(ctx context.Context, backupName, originalName string) error {
	backupSchema, backupBare := types.SplitQualified(backupName)
	originalSchema, originalBare := types.SplitQualified(originalName)
	if backupSchema != originalSchema {
		return fmt.Errorf("%s: 备份表 %s 与目标表 %s 不在同一 schema，拒绝恢复", a.brand(), backupName, originalName)
	}
	if backupBare == "" || originalBare == "" {
		return fmt.Errorf("%s: 备份表名或目标表名为空", a.brand())
	}

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: 开始备份恢复事务失败: %w", a.brand(), err)
	}
	defer tx.Rollback()

	var backupOID int64
	var relKind string
	if err := tx.QueryRowContext(ctx, `
		SELECT c.oid, c.relkind::text
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		  AND c.relkind IN ('r', 'p')
	`, backupBare, backupSchema).Scan(&backupOID, &relKind); err != nil {
		return fmt.Errorf("%s: 备份表 %s 不存在或不是可恢复的普通/分区表: %w", a.brand(), backupName, err)
	}

	var children []types.PartitionMeta
	backupTimestamp := ""
	)
		match := tsRe.FindStringSubmatch(backupBare)
		if match == nil {
			return fmt.Errorf("%s: 分区备份表 %s 缺少有效时间戳，拒绝恢复", a.brand(), backupName)
		}
		backupTimestamp = match[1]
		children, err = a.partitionDescendantsWith(ctx, tx, backupBare, backupOID)
		if err != nil {
			return fmt.Errorf("%s: 读取备份分区层级失败，未修改目标表: %w", a.brand(), err)
		}
		for _, child := range children {
			if !strings.HasPrefix(child.Name, "_bak_") || !strings.HasSuffix(child.Name, "_"+backupTimestamp) {
				return fmt.Errorf("%s: 备份分区 %s 与父表备份批次不一致，拒绝不完整恢复", a.brand(), child.Name)
			}
			if strings.TrimSuffix(strings.TrimPrefix(child.Name, "_bak_"), "_"+backupTimestamp) == "" {
				return fmt.Errorf("%s: 无法解析备份分区名 %s", a.brand(), child.Name)
			}
		}
	}

	var targetExists bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
			  AND c.relkind IN ('r', 'p')
		)
	`, originalBare, originalSchema).Scan(&targetExists); err != nil {
		return fmt.Errorf("%s: 检查目标表 %s 是否存在失败: %w", a.brand(), originalName, err)
	}
	if targetExists {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DROP TABLE %s`, qualifyTable(originalName))); err != nil {
			return fmt.Errorf("%s: 删除当前表失败（可能存在依赖视图/外键），事务已回滚: %w", a.brand(), err)
		}
	}

	for _, child := range children {
		originalChild := strings.TrimSuffix(strings.TrimPrefix(child.Name, "_bak_"), "_"+backupTimestamp)
		childRef := qualifyTable(child.Name)
		if backupSchema != "" {
			childRef = qualifyTable(backupSchema + "." + child.Name)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s RENAME TO "%s"`,
			childRef, escapeIdent(originalChild))); err != nil {
			return fmt.Errorf("%s: 恢复分区 %s 失败，事务已回滚: %w", a.brand(), child.Name, err)
		}
	}

	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s RENAME TO "%s"`,
		qualifyTable(backupName), escapeIdent(originalBare))); err != nil {
		return fmt.Errorf("%s: 恢复备份失败 (%s→%s)，事务已回滚: %w", a.brand(), backupName, originalName, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s: 提交备份恢复事务失败: %w", a.brand(), err)
	}
	return nil
}

// DropBackup 删除备份表
func (a *Base) DropBackup(ctx context.Context, backupName string) error {
	_, err := a.db.ExecContext(ctx, fmt.Sprintf(`DROP TABLE IF EXISTS %s`, qualifyTable(backupName)))
	if err != nil {
		return fmt.Errorf("%s: 删除备份表失败: %w", a.brand(), err)
	}
	return nil
}

// resolveExactTypes 把 information_schema 报为 USER-DEFINED/ARRAY 的列替换为
// format_type 的精确类型名（如 geometry(PointZ,4490)、mood、pair、text[]），
// 并标记 ExactType（PG 系目标原样使用，其他目标库退回通用类型）。
func (a *Base) resolveExactTypes(ctx context.Context, table, schemaName string, columns []types.ColumnMeta) error {
	var targets []int
	for i, c := range columns {
		if c.DataType == "USER-DEFINED" || c.DataType == "ARRAY" {
			targets = append(targets, i)
		}
	}
	if len(targets) == 0 {
		return nil
	}

	rows, err := a.db.QueryContext(ctx, `
		SELECT a.attname, format_type(a.atttypid, a.atttypmod)
		FROM pg_attribute a
		JOIN pg_class c ON c.oid = a.attrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND n.nspname = COALESCE(NULLIF($2, ''), 'public')
		AND a.attnum > 0 AND NOT a.attisdropped
	`, table, schemaName)
	if err != nil {
		return fmt.Errorf("%s: 查询列精确类型失败: %w", a.brand(), err)
	}
	defer rows.Close()

	exact := map[string]string{}
	for rows.Next() {
		var name, typ string
		if err := rows.Scan(&name, &typ); err != nil {
			return fmt.Errorf("%s: 读取列精确类型失败: %w", a.brand(), err)
		}
		exact[name] = typ
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("%s: 遍历列精确类型失败: %w", a.brand(), err)
	}

	for _, i := range targets {
		typ, ok := exact[columns[i].Name]
		if !ok || typ == "" {
			continue // 解析不到时保留原值，由后续建表报错暴露
		}
		typ = stripTypeSchema(typ)
		columns[i].DataType = typ
		columns[i].BaseType = strings.ToUpper(typ)
		columns[i].ExactType = true
	}
	return nil
}

// stripTypeSchema 去掉类型名的 schema 限定（"s1.mood" → "mood"）。
// 目标 DDL 统一引用裸名：类型随目标库默认 schema 创建，与表名映射策略一致。
// 带引号的标识符可能含点，不做处理；typmod/数组记号内的点也不是 schema 分隔符。
func stripTypeSchema(typ string) string {
	if strings.HasPrefix(typ, `"`) {
		return typ
	}
	i := strings.LastIndex(typ, ".")
	if i > 0 && !strings.ContainsAny(typ[:i], "()[]") {
		return typ[i+1:]
	}
	return typ
}

// EnumTypes 实现 types.EnumTypeAware：返回给定表的列引用的枚举类型及标签（去重）。
func (a *Base) EnumTypes(ctx context.Context, tables []string) ([]types.EnumTypeMeta, error) {
	if len(tables) == 0 {
		return []types.EnumTypeMeta{}, nil
	}
	schemas := make([]string, len(tables))
	names := make([]string, len(tables))
	for i, t := range tables {
		schemas[i], names[i] = types.SplitQualified(t)
	}
	rows, err := a.db.QueryContext(ctx, `
		SELECT DISTINCT t.typname,
		       ARRAY(SELECT e.enumlabel FROM pg_enum e WHERE e.enumtypid = t.oid ORDER BY e.enumsortorder)
		FROM unnest($1::text[], $2::text[]) AS tbl(schema, name)
		JOIN pg_namespace cn ON cn.nspname = COALESCE(NULLIF(tbl.schema, ''), 'public')
		JOIN pg_class c ON c.relnamespace = cn.oid AND c.relname = tbl.name
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		JOIN pg_type t ON t.oid = a.atttypid
		WHERE t.typtype = 'e'
		ORDER BY t.typname
	`, pq.Array(schemas), pq.Array(names))
	if err != nil {
		return nil, fmt.Errorf("%s: 查询枚举类型失败: %w", a.brand(), err)
	}
	defer rows.Close()

	var enums []types.EnumTypeMeta
	for rows.Next() {
		var e types.EnumTypeMeta
		if err := rows.Scan(&e.Name, pq.Array(&e.Labels)); err != nil {
			return nil, fmt.Errorf("%s: 读取枚举类型失败: %w", a.brand(), err)
		}
		enums = append(enums, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: 遍历枚举类型失败: %w", a.brand(), err)
	}
	return enums, nil
}

// EnsureEnumType 实现 types.EnumTypeAware：目标库缺该枚举类型则创建；
// 已存在则补齐源库有而目标库没有的标签（ALTER TYPE ADD VALUE，不改已有标签的顺序）。
// 类型名按裸名解析/创建，落在目标库默认 schema。
func (a *Base) EnsureEnumType(ctx context.Context, enum types.EnumTypeMeta) (bool, int, error) {
	if enum.Name == "" {
		return false, 0, fmt.Errorf("%s: 枚举类型名为空", a.brand())
	}
	quoted := `"` + escapeIdent(enum.Name) + `"`

	// to_regtype 对不存在的类型返回 NULL（::regtype 会直接报错）
	var oid sql.NullInt64
	if err := a.db.QueryRowContext(ctx, `SELECT to_regtype($1)::oid`, quoted).Scan(&oid); err != nil {
		return false, 0, fmt.Errorf("%s: 检查枚举类型 %s 失败: %w", a.brand(), enum.Name, err)
	}
	if !oid.Valid {
		if len(enum.Labels) == 0 {
			return false, 0, fmt.Errorf("%s: 枚举类型 %s 无标签，无法创建", a.brand(), enum.Name)
		}
		quotedLabels := make([]string, len(enum.Labels))
		for i, l := range enum.Labels {
			quotedLabels[i] = `'` + escapeSingleQuote(l) + `'`
		}
		if _, err := a.db.ExecContext(ctx, fmt.Sprintf(`CREATE TYPE %s AS ENUM (%s)`,
			quoted, strings.Join(quotedLabels, ", "))); err != nil {
			return false, 0, fmt.Errorf("%s: 创建枚举类型 %s 失败: %w", a.brand(), enum.Name, err)
		}
		return true, 0, nil
	}

	// 已存在：补齐缺失标签
	rows, err := a.db.QueryContext(ctx, `
		SELECT e.enumlabel FROM pg_enum e WHERE e.enumtypid = $1 ORDER BY e.enumsortorder
	`, int32(oid.Int64))
	if err != nil {
		return false, 0, fmt.Errorf("%s: 读取枚举类型 %s 标签失败: %w", a.brand(), enum.Name, err)
	}
	existing := map[string]bool{}
	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			rows.Close()
			return false, 0, fmt.Errorf("%s: 读取枚举类型 %s 标签失败: %w", a.brand(), enum.Name, err)
		}
		existing[label] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, 0, fmt.Errorf("%s: 遍历枚举类型 %s 标签失败: %w", a.brand(), enum.Name, err)
	}

	added := 0
	for _, l := range enum.Labels {
		if existing[l] {
			continue
		}
		if _, err := a.db.ExecContext(ctx, fmt.Sprintf(`ALTER TYPE %s ADD VALUE IF NOT EXISTS %s`,
			quoted, `'`+escapeSingleQuote(l)+`'`)); err != nil {
			return false, 0, fmt.Errorf("%s: 枚举类型 %s 补充标签 %q 失败: %w", a.brand(), enum.Name, l, err)
		}
		added++
	}
	return false, added, nil
}

// GenerateCreateTableDDL 生成建表 SQL（类型经 typeconv 映射，支持异构迁移）
// 注意：禁止使用 CREATE TABLE IF NOT EXISTS —— 目标表已存在时建表会被
// 数据库静默跳过，掩盖前置的备份/删除判断失效，导致数据重复追加。
// 表存在性由 orchestrator 通过 TableExists 显式判断并执行备份/删除/报错。
func (a *Base) GenerateCreateTableDDL(table types.TableSchema) (string, error) {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("CREATE TABLE %s (\n", qualifyTable(table.Name)))

	for i, col := range table.Columns {
		if i > 0 {
			sb.WriteString(",\n")
		}
		sb.WriteString("  ")
		sb.WriteString(fmt.Sprintf("\"%s\" ", escapeIdent(col.Name)))
		sb.WriteString(a.MapType(col))

		// 生成列在目标库创建为普通列（无法还原生成表达式），数据迁移时跳过写入。
		// 强制允许 NULL，避免 NOT NULL 约束导致 INSERT 失败。
		if !col.Nullable && !col.Generated {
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
			sb.WriteString(fmt.Sprintf("\"%s\"", escapeIdent(c)))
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

	// 分区键（PG 声明式分区，pg_get_partkeydef 已含 RANGE/LIST/HASH 关键字，
	// 如 "RANGE (year)"）。必须在建表语句内声明，否则分区结构丢失。
	if table.PartitionBy != "" {
		sb.WriteString("\nPARTITION BY " + table.PartitionBy)
	}

	// 表空间（可选；未配置时使用目标库默认值）
	if a.tablespace != "" {
		sb.WriteString(fmt.Sprintf("\nTABLESPACE \"%s\"", escapeIdent(a.tablespace)))
	}

	// 表注释与列注释
	if !a.noComments {
		if table.Comment != "" {
			sb.WriteString(fmt.Sprintf(";\nCOMMENT ON TABLE %s IS '%s'", qualifyTable(table.Name), escapeSingleQuote(table.Comment)))
		}
		for _, col := range table.Columns {
			if col.Comment != "" {
				sb.WriteString(fmt.Sprintf(";\nCOMMENT ON COLUMN %s.\"%s\" IS '%s'",
					qualifyTable(table.Name), escapeIdent(col.Name), escapeSingleQuote(col.Comment)))
			}
		}
	}

	// 分区子表：CREATE TABLE ... PARTITION OF ...（深度升序保证父先子后，支持多级分区）。
	// 数据写入父表时由 PG 按分区键自动路由，无需单独迁数据。
	// 子分区与父表同 schema（PG 约束），限定名从目标表名推导以兼容 Schema 映射。
	if len(table.Partitions) > 0 {
		pSchema, _ := types.SplitQualified(table.Name)
		qual := func(name string) string {
			if pSchema == "" {
				return `"` + escapeIdent(name) + `"`
			}
			return `"` + escapeIdent(pSchema) + `".` + `"` + escapeIdent(name) + `"`
		}
		for _, m := range table.Partitions {
			sb.WriteString(";\n")
			stmt := fmt.Sprintf("CREATE TABLE %s PARTITION OF %s", qual(m.Name), qual(m.Parent))
			if m.Bound != "" {
				stmt += " " + m.Bound
			}
			if m.IsPartitioned && m.PartitionBy != "" {
				stmt += " PARTITION BY " + m.PartitionBy
			}
			sb.WriteString(stmt)
		}
	}

	// 非主键索引
	for _, idx := range table.Indexes {
		if idx.IsPrimary {
			continue
		}
		// sqlite_autoindex_<table>_<n> 是 SQLite 源库内部索引名，目标库应使用语义化名称
		idxName := idx.Name
		if strings.HasPrefix(idxName, "sqlite_autoindex_") {
			idxName = fmt.Sprintf("idx_%s_%s", table.Name, strings.Join(idx.Columns, "_"))
		}
		sb.WriteString(";\n")
		uniquePrefix := ""
		if idx.IsUnique {
			uniquePrefix = "UNIQUE "
		}
		// 完整定义优先（GIN/GiST/表达式列/操作符类/部分索引保真，如 trgm、PostGIS 索引）。
		// 定义形如 "CREATE [UNIQUE] INDEX <源名> ON <源schema>.<源表> USING gin (...)"，
		// 取 "USING ..."（或无 USING 时的 "(...)"）之后的部分，替换为本次运行的去重索引名
		// 与目标侧限定表名，避免把源 schema 硬编码进目标 DDL。
		if tail, ok := indexDefTail(idx.Definition); ok {
			sb.WriteString(fmt.Sprintf("CREATE %sINDEX \"%s\" ON %s %s",
				uniquePrefix, escapeIdent(a.runIndexName(idxName)), qualifyTable(table.Name), tail))
			continue
		}
		if idx.IsUnique {
			sb.WriteString(fmt.Sprintf("CREATE UNIQUE INDEX \"%s\" ON %s (", escapeIdent(a.runIndexName(idxName)), qualifyTable(table.Name)))
		} else {
			sb.WriteString(fmt.Sprintf("CREATE INDEX \"%s\" ON %s (", escapeIdent(a.runIndexName(idxName)), qualifyTable(table.Name)))
		}
		for i, c := range idx.Columns {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(fmt.Sprintf("\"%s\"", escapeIdent(c)))
		}
		sb.WriteString(")")
	}

	return sb.String(), nil
}

// indexDefTail 从 pg_get_indexdef 的完整定义中截取 "USING ..."（或无 USING 时的
// "(...)" 列定义）之后的部分。解析失败返回 false，调用方回退到按列重建。
func indexDefTail(def string) (string, bool) {
	if def == "" {
		return "", false
	}
	on := strings.Index(def, " ON ")
	if on < 0 {
		return "", false
	}
	rest := def[on+len(" ON "):]
	if u := strings.Index(rest, " USING "); u >= 0 {
		return rest[u+1:], true
	}
	p := strings.Index(rest, " (")
	if p < 0 {
		return "", false
	}
	return rest[p+1:], true
}

// GenerateDropTableDDL 生成删表 SQL
func (a *Base) GenerateDropTableDDL(tableName string) (string, error) {
	return fmt.Sprintf("DROP TABLE IF EXISTS %s", qualifyTable(tableName)), nil
}

// ReadData 按偏移量分页读取数据
func (a *Base) ReadData(ctx context.Context, tableName string, offset, limit int) ([]types.Row, error) {
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("%s: 获取表结构失败: %w", a.brand(), err)
	}

	cols := schemaColumnNames(schema)
	where, _ := a.whereFilterFor(tableName)
	whereSQL := ""
	if where != "" {
		whereSQL = ` WHERE ` + where
	}
	query := fmt.Sprintf(`SELECT * FROM %s%s LIMIT %d OFFSET %d`, qualifyTable(tableName), whereSQL, limit, offset)
	return a.scanRows(ctx, query, nil, cols)
}

// ReadDataKeyset 基于单列主键的游标分页读取
func (a *Base) ReadDataKeyset(ctx context.Context, tableName, keyColumn string, lastKey any, limit int) ([]types.Row, error) {
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("%s: 获取表结构失败: %w", a.brand(), err)
	}

	cols := schemaColumnNames(schema)
	query := fmt.Sprintf(`SELECT * FROM %s`, qualifyTable(tableName))
	args := []any{}
	conds := []string{}
	if lastKey != nil {
		args = append(args, lastKey)
		conds = append(conds, fmt.Sprintf(`"%s" > $1`, escapeIdent(keyColumn)))
	}
	if where, _ := a.whereFilterFor(tableName); where != "" {
		conds = append(conds, where)
	}
	if len(conds) > 0 {
		query += ` WHERE ` + strings.Join(conds, " AND ")
	}
	query += fmt.Sprintf(` ORDER BY "%s" ASC LIMIT %d`, escapeIdent(keyColumn), limit)
	return a.scanRows(ctx, query, args, cols)
}

// ReadDataKeysetComposite 复合主键游标分页读取。
//
// 游标条件不用行值比较 (c1,c2) > (x1,x2)——其索引利用因 PG 版本而异
// （新版可用、旧版退化为全表扫），改用对所有版本都确定走索引的
// "前缀骨架"等价形式（数学上与字典序行值比较完全等价）：
//
//	2 列: c1 >= x1 AND (c1 > x1 OR c2 > x2)
//	3 列: c1 >= x1 AND (c1 > x1 OR (c2 >= x2 AND (c2 > x2 OR c3 > x3)))
//
// 优化器可提取 c1 >= x1 作为索引前缀条件（实测 btree Index Scan），
// 配合 ORDER BY c1,c2 LIMIT n 游标推进 O(log N)。
func (a *Base) ReadDataKeysetComposite(ctx context.Context, tableName string, keyColumns []string, lastKeys []any, limit int) ([]types.Row, error) {
	if len(keyColumns) == 0 {
		return nil, fmt.Errorf("%s: 复合主键列不能为空", a.brand())
	}
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("%s: 获取表结构失败: %w", a.brand(), err)
	}
	cols := schemaColumnNames(schema)

	query := fmt.Sprintf(`SELECT * FROM %s`, qualifyTable(tableName))
	args := []any{}
	conds := []string{}
	if lastKeys != nil {
		if len(lastKeys) != len(keyColumns) {
			return nil, fmt.Errorf("%s: 游标值数量 (%d) 与主键列数 (%d) 不一致", a.brand(), len(lastKeys), len(keyColumns))
		}
		cond, cargs := buildCompositeKeysetCond(keyColumns, lastKeys)
		conds = append(conds, cond)
		args = append(args, cargs...)
	}
	if where, _ := a.whereFilterFor(tableName); where != "" {
		conds = append(conds, where)
	}
	if len(conds) > 0 {
		query += ` WHERE ` + strings.Join(conds, " AND ")
	}
	orderCols := make([]string, len(keyColumns))
	for i, c := range keyColumns {
		orderCols[i] = `"` + escapeIdent(c) + `"`
	}
	query += fmt.Sprintf(` ORDER BY %s ASC LIMIT %d`, strings.Join(orderCols, ", "), limit)
	return a.scanRows(ctx, query, args, cols)
}

// buildCompositeKeysetCond 构建复合主键字典序游标的"前缀骨架"等价条件。
// 参数占位符从 $1 起顺序分配，返回条件 SQL 与对应参数。
//
// 递归定义（N 列，x 为游标值）：
//
//	cond(i) = "ci >= xi" AND ("ci > xi" OR cond(i+1))，末层 cond(N) = "cn > xn"
//	整列条件 = cond(1)
func buildCompositeKeysetCond(keyColumns []string, lastKeys []any) (string, []any) {
	var args []any

	// 从末列向前组装：inner = "cn > xn"
	// 每向前一列：inner = "ci >= xi" AND ("ci > xi" OR inner)
	var inner string
	for i := len(keyColumns) - 1; i >= 0; i-- {
		col := `"` + escapeIdent(keyColumns[i]) + `"`
		args = append(args, lastKeys[i])
		gt := fmt.Sprintf(`%s > $%d`, col, len(args))
		ge := fmt.Sprintf(`%s >= $%d`, col, len(args))
		if inner == "" {
			inner = gt // 末列：cn > xn
		} else {
			inner = fmt.Sprintf(`%s AND (%s OR (%s))`, ge, gt, inner)
		}
	}
	return inner, args
}

// WriteData 批量写入数据。
// 默认走 COPY FROM STDIN（PG 原生批量导入协议，比多值 INSERT 快 3-5 倍，
// 大字段/大表收益显著——实测 471 万行 LOB 表是迁移瓶颈）；
// 批内含二进制值（[]byte/bytea）时回退多值 INSERT：COPY 文本协议下
// bytea 编码有踩坑风险，二进制列交给参数化 INSERT 保真。
func (a *Base) WriteData(ctx context.Context, tableName string, columns []string, rows []types.Row) error {
	if len(rows) == 0 {
		return nil
	}

	// 预处理 time.Time 值，统一格式化为标准 datetime；同时探测二进制值
	hasBinary := false
	processedRows := make([][]any, len(rows))
	for i, row := range rows {
		values := make([]any, len(columns))
		for j, col := range columns {
			if val, ok := row[col]; ok {
				switch v := val.(type) {
				case time.Time:
					val = v.Format("2006-01-02 15:04:05.999999")
				case []byte:
					hasBinary = true // bytea 值：本批回退 INSERT 路径
				}
				values[j] = val
			} else {
				values[j] = nil
			}
		}
		processedRows[i] = values
	}

	// pgx 路径暂走多值 INSERT：pgx 高层 CopyFrom 对自定义类型列（枚举等）
	// 存在 binary/text 协议格式协商错位（wrong number of columns），低层
	// PgConn().CopyFrom 有死锁风险——pgx 二进制协议的多值 INSERT 仍快于
	// lib/pq 文本协议，稳定性优先；COPY 完整方案待类型映射注册后迭代
	if !hasBinary && a.driver == "postgres" {
		return a.writeDataCopy(ctx, tableName, columns, processedRows)
	}
	return a.writeDataMultiRowInsert(ctx, tableName, columns, processedRows)
}

// writeDataCopyPgx pgx 原生 CopyFrom 批量写入（单事务，整批一次 COPY）。
// 相比 pq.CopyIn：二进制/文本混合协议吞吐更高，且 context 取消在 COPY
// 期间生效（lib/pq 的 copyin 不响应取消——取消卡死类问题的根治项）。
// Schema 限定表名通过事务内 SET LOCAL search_path 解析（裸表名 COPY）；
// 通过 stdlib 的 Conn.Raw 桥接拿到底层 pgx 连接执行 CopyFrom，
// 事务由外层 sql.Tx 管理（CopyFrom 自身无事务语义）。
func (a *Base) writeDataCopyPgx(ctx context.Context, tableName string, columns []string, rows [][]any) error {
	schemaName, bareName := types.SplitQualified(tableName)

	// 列清单（表限定名 + 列引号）
	quotedCols := make([]string, len(columns))
	for i, c := range columns {
		quotedCols[i] = `"` + escapeIdent(c) + `"`
	}
	ident := pgx.Identifier{}
	if schemaName != "" {
		ident = append(ident, schemaName)
	}
	ident = append(ident, bareName)
	copySQL := fmt.Sprintf(`COPY %s (%s) FROM STDIN`, ident.Sanitize(), strings.Join(quotedCols, ", "))

	// 独占连接执行 COPY：文本格式（PG 文本 COPY 转义规则自己序列化，
	// 无 binary 协议格式协商问题，兼容枚举等自定义类型列）；
	// context 取消在 COPY 传输期间生效（lib/pq copyin 无此能力）
	conn, err := a.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("%s: 获取连接失败: %w", a.brand(), err)
	}
	defer conn.Close()

	pr, pw := io.Pipe()
	go func() {
		// 序列化 goroutine：把行转为 PG 文本 COPY 格式写入管道
		var buf []byte
		for _, vals := range rows {
			buf = buf[:0]
			for j, v := range vals {
				if j > 0 {
					buf = append(buf, '\t')
				}
				buf = appendCopyText(buf, v)
			}
			buf = append(buf, '\n')
			if _, err := pw.Write(buf); err != nil {
				pw.CloseWithError(err)
				return
			}
		}
	}()

	err = conn.Raw(func(driverConn any) error {
		pconn, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("底层连接不是 pgx 连接（driver=%s）", a.driver)
		}
		_, err := pconn.Conn().PgConn().CopyFrom(ctx, pr, copySQL)
		return err
	})
	closeErr := pw.Close() // 唤醒序列化 goroutine（若 COPY 中途出错）
	if closeErr != nil && err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("%s: COPY 写入失败: %w", a.brand(), err)
	}
	return nil
}

// appendCopyText 追加一个值的 PG 文本 COPY 表示（含转义）。
// NULL → \N；反斜杠/制表符/换行/回车按 COPY 文本格式转义。
func appendCopyText(buf []byte, v any) []byte {
	if v == nil {
		return append(buf, '\\', 'N')
	}
	var s string
	switch val := v.(type) {
	case string:
		s = val
	case []byte:
		s = string(val)
	case time.Time:
		s = val.Format("2006-01-02 15:04:05.999999")
	default:
		s = fmt.Sprintf("%v", val)
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			buf = append(buf, '\\', '\\')
		case '\t':
			buf = append(buf, '\\', 't')
		case '\n':
			buf = append(buf, '\\', 'n')
		case '\r':
			buf = append(buf, '\\', 'r')
		default:
			buf = append(buf, s[i])
		}
	}
	return buf
}

// writeDataCopy COPY FROM STDIN 批量写入（lib/pq 路径：openGauss/KingbaseES）。
// 单事务，整批一次 COPY；Schema 限定表名通过事务内 SET LOCAL search_path
// 解析（pq.CopyIn 只接受裸表名，且 SET LOCAL 仅作用于当前事务，无泄漏）。
func (a *Base) writeDataCopy(ctx context.Context, tableName string, columns []string, rows [][]any) error {
	schemaName, bareName := types.SplitQualified(tableName)

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: 开启事务失败: %w", a.brand(), err)
	}
	fail := func(err error) error {
		tx.Rollback()
		return fmt.Errorf("%s: COPY 写入失败: %w", a.brand(), err)
	}

	if schemaName != "" {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`SET LOCAL search_path = %q`, escapeIdent(schemaName))); err != nil {
			return fail(err)
		}
	}

	stmt, err := tx.PrepareContext(ctx, pq.CopyIn(bareName, columns...))
	if err != nil {
		return fail(err)
	}
	for i, vals := range rows {
		if _, err := stmt.ExecContext(ctx, vals...); err != nil {
			return fail(fmt.Errorf("第 %d 行: %w", i+1, err))
		}
	}
	// 空 Exec 触发 flush；stmt.Close 接收服务端 COPY 完成/报错
	if _, err := stmt.ExecContext(ctx); err != nil {
		return fail(err)
	}
	if err := stmt.Close(); err != nil {
		return fail(err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s: 提交事务失败: %w", a.brand(), err)
	}
	return nil
}

// writeDataMultiRowInsert 多值 INSERT 批量写入（二进制列回退路径，历史实现）。
// 使用 VALUES ($1,$2),($3,$4),... 多值 INSERT 替代逐行 ExecContext，
// 大幅减少网络往返。
func (a *Base) writeDataMultiRowInsert(ctx context.Context, tableName string, columns []string, processedRows [][]any) error {
	colCount := len(columns)

	// PG 参数无硬上限（但建议不超过 65535），每批不超过 500 行
	const multiRowBatchSize = 500

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: 开启事务失败: %w", a.brand(), err)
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
			for j := 0; j < colCount; j++ {
				ph[j] = fmt.Sprintf("$%d", argIdx)
				argIdx++
			}
			valueParts[i] = "(" + strings.Join(ph, ",") + ")"
		}

		query := fmt.Sprintf(
			`INSERT INTO %s (%s) VALUES %s`,
			qualifyTable(tableName),
			quoteIdentifiers(columns),
			strings.Join(valueParts, ","),
		)

		args := make([]any, 0, len(batch)*colCount)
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
	_, err := a.db.ExecContext(ctx, sqlText)
	return err
}

// ReadDataIncremental 按增量列区间 (lower, upper] 分页读取（水位线增量同步）。
//
// tieColumns 非空时用 PG 行值比较 (col, t1..tn) > (...) 做全序复合游标，
// 保证增量值相同的行不因分页边界被跳过（复合主键/分区表主键均适用）；
// 为空时退化为 col > lower 单列游标。
// 分区父表直接 SELECT，自动覆盖全部子分区。
func (a *Base) ReadDataIncremental(ctx context.Context, tableName, incrColumn string, tieColumns []string,
	lowerIncr any, lowerTie []any, upperIncr any, limit int) ([]types.Row, error) {
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("%s: 获取表结构失败: %w", a.brand(), err)
	}
	cols := schemaColumnNames(schema)

	args := []any{upperIncr}
	cond := fmt.Sprintf(`"%s" <= $1`, escapeIdent(incrColumn))

	if lowerIncr != nil {
		if len(tieColumns) > 0 {
			// 行值比较：增量列相同时按 tie 列组推进游标，边界行不丢
			left := make([]string, 0, len(tieColumns)+1)
			right := make([]string, 0, len(tieColumns)+1)
			left = append(left, `"`+escapeIdent(incrColumn)+`"`)
			right = append(right, "$2")
			args = append(args, lowerIncr)
			for i, tie := range tieColumns {
				left = append(left, `"`+escapeIdent(tie)+`"`)
				right = append(right, fmt.Sprintf("$%d", i+3))
				lowerTieVal := any(nil)
				if i < len(lowerTie) {
					lowerTieVal = lowerTie[i]
				}
				args = append(args, lowerTieVal)
			}
			cond += fmt.Sprintf(` AND (%s) > (%s)`, strings.Join(left, ", "), strings.Join(right, ", "))
		} else {
			args = append(args, lowerIncr)
			cond += ` AND "` + escapeIdent(incrColumn) + `" > $2`
		}
	}

	if where, _ := a.whereFilterFor(tableName); where != "" {
		cond = `(` + cond + `) AND (` + where + `)`
	}

	// ORDER BY 增量列 + tie 列（与游标比较项一致才能保证翻页不重不漏）
	orderCols := append([]string{incrColumn}, tieColumns...)
	quoted := make([]string, len(orderCols))
	for i, c := range orderCols {
		quoted[i] = `"` + escapeIdent(c) + `"`
	}
	cond += ` ORDER BY ` + strings.Join(quoted, ", ")

	query := fmt.Sprintf(`SELECT * FROM %s WHERE %s LIMIT %d`, qualifyTable(tableName), cond, limit)
	return a.scanRows(ctx, query, args, cols)
}

// MaxColumnValue 返回列的当前最大值（空表返回 nil, nil）。
// 供水位线同步器取每轮上界：本轮只搬 (水位线, 上界] 的数据，
// 轮内并发新写入留待下一轮，避免读游标与写入竞争。
func (a *Base) MaxColumnValue(ctx context.Context, tableName, column string) (any, error) {
	query := fmt.Sprintf(`SELECT MAX("%s") FROM %s`, escapeIdent(column), qualifyTable(tableName))
	var maxVal any
	if err := a.db.QueryRowContext(ctx, query).Scan(&maxVal); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("%s: 查询列最大值失败: %w", a.brand(), err)
	}
	if maxVal != nil {
		if b, ok := maxVal.([]byte); ok {
			maxVal = string(b) // 数值等类型 pq 返回 []byte，转字符串便于存储与参数绑定
		}
	}
	return maxVal, nil
}

// WriteDataUpsert 按 UPSERT 语义批量写入（ON CONFLICT）。
//
// pkColumns 非空：ON CONFLICT (pk...) DO UPDATE，非主键列用 EXCLUDED 覆盖，
// 重放同一批数据结果幂等（水位线回退重读安全）。分区父表可直接使用——
// PG 分区表的主键天然包含分区键，满足 ON CONFLICT 仲裁列要求。
// pkColumns 为空：ON CONFLICT DO NOTHING，避免重复键中断整批。
func (a *Base) WriteDataUpsert(ctx context.Context, tableName string, pkColumns, columns []string, rows []types.Row) error {
	if len(rows) == 0 {
		return nil
	}

	// 与 WriteData 相同的 time.Time 预处理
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

	colCount := len(columns)
	const multiRowBatchSize = 500

	// 冲突动作：有主键 DO UPDATE（仅更新非主键列），无主键 DO NOTHING
	conflictAction := "DO NOTHING"
	if len(pkColumns) > 0 {
		var sets []string
		for _, col := range columns {
			isPK := false
			for _, pk := range pkColumns {
				if col == pk {
					isPK = true
					break
				}
			}
			if !isPK {
				sets = append(sets, fmt.Sprintf(`"%s" = EXCLUDED."%s"`, escapeIdent(col), escapeIdent(col)))
			}
		}
		if len(sets) > 0 {
			conflictAction = "DO UPDATE SET " + strings.Join(sets, ", ")
		} else {
			// 所有列都是主键列，无列可更新，退化为 DO NOTHING
			conflictAction = "DO NOTHING"
		}
	}

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: 开启事务失败: %w", a.brand(), err)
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
			for j := 0; j < colCount; j++ {
				ph[j] = fmt.Sprintf("$%d", argIdx)
				argIdx++
			}
			valueParts[i] = "(" + strings.Join(ph, ",") + ")"
		}

		pkList := make([]string, len(pkColumns))
		for i, pk := range pkColumns {
			pkList[i] = `"` + escapeIdent(pk) + `"`
		}
		query := fmt.Sprintf(
			`INSERT INTO %s (%s) VALUES %s ON CONFLICT (%s) %s`,
			qualifyTable(tableName),
			quoteIdentifiers(columns),
			strings.Join(valueParts, ","),
			strings.Join(pkList, ","),
			conflictAction,
		)

		args := make([]any, 0, len(batch)*colCount)
		for _, vals := range batch {
			args = append(args, vals...)
		}

		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			tx.Rollback()
			return fmt.Errorf("%s: UPSERT 写入失败 (offset=%d, batch=%d): %w", a.brand(), offset, len(batch), err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s: 提交事务失败: %w", a.brand(), err)
	}
	return nil
}

// chunkHashSelectCols 构造指纹查询的列片段：主键列 + 整行指纹。
// 行指纹 = md5(row_to_json(t)::text)：服务端计算，网络只传指纹不传行数据；
// JSON 键序随列定义顺序稳定，NULL → null，源/目标同大版本 PG 输出一致。
func chunkHashSelectCols(keyColumns []string) string {
	pkList := make([]string, len(keyColumns))
	for i, c := range keyColumns {
		pkList[i] = `"` + escapeIdent(c) + `"`
	}
	return strings.Join(pkList, ", ") + `, md5(row_to_json(t)::text) AS "_row_hash"`
}

// ReadChunkHashes 按主键游标读取一批行的主键值与整行指纹（块 hash 校验用）
func (a *Base) ReadChunkHashes(ctx context.Context, tableName string, keyColumns []string, lastKeys []any, limit int) ([]types.ChunkRow, error) {
	query := fmt.Sprintf(`SELECT %s FROM %s t`, chunkHashSelectCols(keyColumns), qualifyTable(tableName))
	args := []any{}
	conds := []string{}
	if lastKeys != nil {
		if len(lastKeys) != len(keyColumns) {
			return nil, fmt.Errorf("%s: 游标值数量 (%d) 与主键列数 (%d) 不一致", a.brand(), len(lastKeys), len(keyColumns))
		}
		cond, cargs := buildCompositeKeysetCond(keyColumns, lastKeys)
		conds = append(conds, cond)
		args = append(args, cargs...)
	}
	if where, _ := a.whereFilterFor(tableName); where != "" {
		conds = append(conds, where)
	}
	if len(conds) > 0 {
		query += ` WHERE ` + strings.Join(conds, " AND ")
	}
	orderCols := make([]string, len(keyColumns))
	for i, c := range keyColumns {
		orderCols[i] = `"` + escapeIdent(c) + `"`
	}
	query += fmt.Sprintf(` ORDER BY %s ASC LIMIT %d`, strings.Join(orderCols, ", "), limit)

	rows, err := a.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: 读取行指纹失败: %w", a.brand(), err)
	}
	defer rows.Close()

	var out []types.ChunkRow
	for rows.Next() {
		vals := make([]any, len(keyColumns)+1)
		scanPtrs := make([]any, len(keyColumns)+1)
		for i := range vals {
			vals[i] = new(any)
			scanPtrs[i] = vals[i]
		}
		if err := rows.Scan(scanPtrs...); err != nil {
			return nil, fmt.Errorf("%s: 读取行指纹扫描失败: %w", a.brand(), err)
		}
		keys := make([]any, len(keyColumns))
		for i := 0; i < len(keyColumns); i++ {
			keys[i] = derefScalar(vals[i])
		}
		hash := derefScalar(vals[len(keyColumns)])
		out = append(out, types.ChunkRow{Keys: keys, Hash: toStringVal(hash)})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: 遍历行指纹失败: %w", a.brand(), err)
	}
	return out, nil
}

// ReadChunkHashesByKeys 按主键集合点查行指纹（目标端比对用）
func (a *Base) ReadChunkHashesByKeys(ctx context.Context, tableName string, keyColumns []string, keys [][]any) ([]types.ChunkRow, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	if len(keyColumns) == 1 {
		// 单列主键：普通 IN 列表
		ph := make([]string, len(keys))
		args := make([]any, len(keys))
		for i, k := range keys {
			ph[i] = fmt.Sprintf("$%d", i+1)
			args[i] = k[0]
		}
		query := fmt.Sprintf(`SELECT %s FROM %s t WHERE %s IN (%s)`,
			chunkHashSelectCols(keyColumns), qualifyTable(tableName),
			`"`+escapeIdent(keyColumns[0])+`"`, strings.Join(ph, ", "))
		return a.scanChunkRows(ctx, query, args, keyColumns)
	}
	// 复合主键：行值 IN 列表 (a,b) IN (($1,$2),($3,$4),...)
	valueParts := make([]string, len(keys))
	args := make([]any, 0, len(keys)*len(keyColumns))
	argIdx := 1
	for i, k := range keys {
		if len(k) != len(keyColumns) {
			return nil, fmt.Errorf("%s: 主键值数量 (%d) 与主键列数 (%d) 不一致", a.brand(), len(k), len(keyColumns))
		}
		tuple := make([]string, len(keyColumns))
		for j, v := range k {
			tuple[j] = fmt.Sprintf("$%d", argIdx)
			args = append(args, v)
			argIdx++
		}
		valueParts[i] = "(" + strings.Join(tuple, ",") + ")"
	}
	pkTuple := make([]string, len(keyColumns))
	for i, c := range keyColumns {
		pkTuple[i] = `"` + escapeIdent(c) + `"`
	}
	query := fmt.Sprintf(`SELECT %s FROM %s t WHERE (%s) IN (%s)`,
		chunkHashSelectCols(keyColumns), qualifyTable(tableName),
		strings.Join(pkTuple, ","), strings.Join(valueParts, ","))
	return a.scanChunkRows(ctx, query, args, keyColumns)
}

// ReadRowsByKeys 按主键集合读取完整行数据（差异行回读修复用）
func (a *Base) ReadRowsByKeys(ctx context.Context, tableName string, keyColumns []string, keys [][]any) ([]types.Row, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	// 分批构造（防参数过多），逐批 UNION 不必要——直接多次查询合并结果
	var out []types.Row
	const keysPerQuery = 500
	for start := 0; start < len(keys); start += keysPerQuery {
		end := start + keysPerQuery
		if end > len(keys) {
			end = len(keys)
		}
		batch := keys[start:end]

		var query string
		var args []any
		if len(keyColumns) == 1 {
			ph := make([]string, len(batch))
			args = make([]any, len(batch))
			for i, k := range batch {
				ph[i] = fmt.Sprintf("$%d", i+1)
				args[i] = k[0]
			}
			query = fmt.Sprintf(`SELECT * FROM %s WHERE %s IN (%s)`,
				qualifyTable(tableName), `"`+escapeIdent(keyColumns[0])+`"`, strings.Join(ph, ","))
		} else {
			valueParts := make([]string, len(batch))
			args = make([]any, 0, len(batch)*len(keyColumns))
			argIdx := 1
			for i, k := range batch {
				tuple := make([]string, len(keyColumns))
				for j, v := range k {
					tuple[j] = fmt.Sprintf("$%d", argIdx)
					args = append(args, v)
					argIdx++
				}
				valueParts[i] = "(" + strings.Join(tuple, ",") + ")"
			}
			pkTuple := make([]string, len(keyColumns))
			for i, c := range keyColumns {
				pkTuple[i] = `"` + escapeIdent(c) + `"`
			}
			query = fmt.Sprintf(`SELECT * FROM %s WHERE (%s) IN (%s)`,
				qualifyTable(tableName), strings.Join(pkTuple, ","), strings.Join(valueParts, ","))
		}

		schema, err := a.GetTableSchema(ctx, tableName)
		if err != nil {
			return nil, fmt.Errorf("%s: 获取表结构失败: %w", a.brand(), err)
		}
		cols := schemaColumnNames(schema)
		batchRows, err := a.scanRows(ctx, query, args, cols)
		if err != nil {
			return nil, fmt.Errorf("%s: 按主键回读行数据失败: %w", a.brand(), err)
		}
		out = append(out, batchRows...)
	}
	return out, nil
}

// scanChunkRows 执行指纹查询并组装 ChunkRow
func (a *Base) scanChunkRows(ctx context.Context, query string, args []any, keyColumns []string) ([]types.ChunkRow, error) {
	rows, err := a.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: 点查行指纹失败: %w", a.brand(), err)
	}
	defer rows.Close()

	var out []types.ChunkRow
	for rows.Next() {
		vals := make([]any, len(keyColumns)+1)
		scanPtrs := make([]any, len(keyColumns)+1)
		for i := range vals {
			vals[i] = new(any)
			scanPtrs[i] = vals[i]
		}
		if err := rows.Scan(scanPtrs...); err != nil {
			return nil, fmt.Errorf("%s: 点查行指纹扫描失败: %w", a.brand(), err)
		}
		keys := make([]any, len(keyColumns))
		for i := 0; i < len(keyColumns); i++ {
			keys[i] = derefScalar(vals[i])
		}
		hash := derefScalar(vals[len(keyColumns)])
		out = append(out, types.ChunkRow{Keys: keys, Hash: toStringVal(hash)})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: 遍历点查结果失败: %w", a.brand(), err)
	}
	return out, nil
}

// derefScalar 取 *any 指向的值（[]byte 转 string 便于比较与键拼接）
func derefScalar(p any) any {
	if bp, ok := p.(*any); ok {
		return derefScalar(*bp)
	}
	if b, ok := p.([]byte); ok {
		return string(b)
	}
	return p
}

// toStringVal 值转字符串（指纹统一文本形态）
func toStringVal(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

// SegmentBoundaries 将表按主键字典序均分为 segments 段，返回每段上界键。
// 一次索引扫描（NTILE 窗口）取每段末行；行数少于段数时实际段数收缩。
func (a *Base) SegmentBoundaries(ctx context.Context, tableName string, keyColumns []string, segments int) ([][]any, error) {
	if segments <= 0 {
		segments = 1
	}
	pkList := make([]string, len(keyColumns))
	orderCols := make([]string, len(keyColumns))
	for i, c := range keyColumns {
		pkList[i] = `"` + escapeIdent(c) + `"`
		orderCols[i] = `"` + escapeIdent(c) + `"`
	}
	// 每段末行：DISTINCT ON (bucket) + 桶内主键倒序取第一个
	inner := fmt.Sprintf(`SELECT %s, NTILE(%d) OVER (ORDER BY %s) AS _bucket FROM %s`,
		strings.Join(pkList, ", "), segments, strings.Join(orderCols, ", "), qualifyTable(tableName))
	// 每列独立附加 DESC——不能只在末列加（此前 "ORDER BY _bucket DESC, c1, c2 DESC"
	// 的 c1 是 ASC，组内排序错乱导致段边界错误、段范围交错，静默漏迁一半数据）
	orderColsDesc := make([]string, len(orderCols))
	for i, c := range orderCols {
		orderColsDesc[i] = c + ` DESC`
	}
	query := fmt.Sprintf(`SELECT DISTINCT ON (_bucket) _bucket, %s FROM (%s) x ORDER BY _bucket DESC, %s`,
		strings.Join(pkList, ", "), inner, strings.Join(orderColsDesc, ", "))

	rows, err := a.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("%s: 计算分段边界失败: %w", a.brand(), err)
	}
	defer rows.Close()

	// 倒序收集后反转为段序
	boundsRev := [][]any{}
	for rows.Next() {
		var bucket int
		keys := make([]any, len(keyColumns))
		scanPtrs := make([]any, len(keyColumns)+1)
		scanPtrs[0] = &bucket
		for i := range keys {
			keys[i] = new(any)
			scanPtrs[i+1] = keys[i]
		}
		if err := rows.Scan(scanPtrs...); err != nil {
			return nil, fmt.Errorf("%s: 读取分段边界失败: %w", a.brand(), err)
		}
		for i := range keys {
			keys[i] = derefScalar(keys[i])
		}
		boundsRev = append(boundsRev, keys)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: 遍历分段边界失败: %w", a.brand(), err)
	}
	bounds := make([][]any, len(boundsRev))
	for i, b := range boundsRev {
		bounds[len(boundsRev)-1-i] = b
	}
	return bounds, nil
}

// ReadDataSegment 按主键游标读取段内数据：范围 (start, end]，
// 条件为"索引友好骨架"形式（> lastKeys 游标推进 + <= endKeys 段上界），
// 两者均可提取复合主键索引前缀条件（v2.1.8 同款方案）。
func (a *Base) ReadDataSegment(ctx context.Context, tableName string, keyColumns []string, lastKeys, endKeys []any, limit int) ([]types.Row, error) {
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("%s: 获取表结构失败: %w", a.brand(), err)
	}
	cols := schemaColumnNames(schema)

	query := fmt.Sprintf(`SELECT * FROM %s`, qualifyTable(tableName))
	var args []any
	conds := []string{}
	if lastKeys != nil {
		if len(lastKeys) != len(keyColumns) {
			return nil, fmt.Errorf("%s: 游标值数量 (%d) 与主键列数 (%d) 不一致", a.brand(), len(lastKeys), len(keyColumns))
		}
		cond, cargs := buildCompositeKeysetCond(keyColumns, lastKeys)
		conds = append(conds, cond)
		args = append(args, cargs...)
	}
	if endKeys != nil {
		if len(endKeys) != len(keyColumns) {
			return nil, fmt.Errorf("%s: 段上界数量 (%d) 与主键列数 (%d) 不一致", a.brand(), len(endKeys), len(keyColumns))
		}
		cond, cargs := buildCompositeLECond(keyColumns, endKeys, len(args))
		conds = append(conds, cond)
		args = append(args, cargs...)
	}
	if where, _ := a.whereFilterFor(tableName); where != "" {
		conds = append(conds, where)
	}
	if len(conds) > 0 {
		query += ` WHERE ` + strings.Join(conds, " AND ")
	}
	orderCols := make([]string, len(keyColumns))
	for i, c := range keyColumns {
		orderCols[i] = `"` + escapeIdent(c) + `"`
	}
	query += fmt.Sprintf(` ORDER BY %s ASC LIMIT %d`, strings.Join(orderCols, ", "), limit)
	return a.scanRows(ctx, query, args, cols)
}

// buildCompositeLECond 构建字典序 <= end 的索引友好骨架条件（与
// buildCompositeKeysetCond 的 > 形式对称）：末层 "cn <= en"，向前一层
// "ci <= ei AND (ci < ei OR inner)"。占位符从 startIdx+1 起编号。
func buildCompositeLECond(keyColumns []string, endKeys []any, startIdx int) (string, []any) {
	var args []any
	var inner string
	for i := len(keyColumns) - 1; i >= 0; i-- {
		col := `"` + escapeIdent(keyColumns[i]) + `"`
		args = append(args, endKeys[i])
		le := fmt.Sprintf(`%s <= $%d`, col, startIdx+len(args))
		lt := fmt.Sprintf(`%s < $%d`, col, startIdx+len(args))
		if inner == "" {
			inner = le
		} else {
			inner = fmt.Sprintf(`%s AND (%s OR (%s))`, le, lt, inner)
		}
	}
	return inner, args
}

// QueryWatermark 读取增量同步水位线（增量同步器使用）
func (a *Base) QueryWatermark(ctx context.Context, tableName string) (string, error) {
	var wm sql.NullString
	err := a.db.QueryRowContext(ctx,
		`SELECT watermark FROM _dbbridge_sync_state WHERE table_name = $1`, tableName).Scan(&wm)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("%s: 查询水位线失败: %w", a.brand(), err)
	}
	return wm.String, nil
}

// WriteWatermark 写入增量同步水位线（UPSERT，增量同步器使用）
func (a *Base) WriteWatermark(ctx context.Context, tableName, incrColumn, watermark string, rows int64) error {
	_, err := a.db.ExecContext(ctx, `
		INSERT INTO _dbbridge_sync_state (table_name, incr_column, watermark, updated_at, synced_rows)
		VALUES ($1, $2, NULLIF($3, ''), now(), $4)
		ON CONFLICT (table_name) DO UPDATE SET
			incr_column = EXCLUDED.incr_column,
			watermark   = EXCLUDED.watermark,
			updated_at  = now(),
			synced_rows = _dbbridge_sync_state.synced_rows + EXCLUDED.synced_rows`,
		tableName, incrColumn, watermark, rows)
	if err != nil {
		return fmt.Errorf("%s: 写入水位线失败: %w", a.brand(), err)
	}
	return nil
}

// MapType 将源数据库的列类型映射为 PostgreSQL 类型
func (a *Base) MapType(col types.ColumnMeta) string {
	mapped := typeconv.ToPostgres(typeconv.Normalize(col.BaseType), col)
	// CockroachDB 等方言的二进制类型差异
	if a.binaryType != "BYTEA" && (mapped == "BYTEA") {
		return a.binaryType
	}
	return mapped
}

// scanRows 执行查询并按列名映射为 Row。
// pq 驱动对 integer/numeric/text/bytea 等类型均返回 []byte。
// 对 text/integer/numeric 转为 string 便于下游处理（NormalizeTimeValue 等），
// 对 bytea（二进制）列保留 []byte 避免非 UTF-8 字节被破坏。
func (a *Base) scanRows(ctx context.Context, query string, args []any, cols []string) ([]types.Row, error) {
	rows, err := a.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: 查询数据失败: %w", a.brand(), err)
	}
	defer rows.Close()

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
		// BYTEA 是 PG 的二进制类型；CockroachDB 用 BYTES
		isBinary[i] = typeStr == "BYTEA" || typeStr == "BYTES"
	}

	var result []types.Row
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

// GetTriggers 获取 PostgreSQL 触发器定义
func (a *Base) GetTriggers(ctx context.Context) ([]types.TriggerMeta, error) {
	rows, err := a.db.QueryContext(ctx, `
		SELECT t.tgname,
		       -- pg_trigger.tgtype 位定义（pg_trigger.h）：ROW=1, BEFORE=2, AFTER=4,
		       -- INSERT=8, DELETE=16, UPDATE=32, TRUNCATE=64, INSTEAD=128。
		       -- 旧实现位值全部错位，导致 INSERT 触发器被标成 UPDATE、BEFORE 被标成 AFTER。
		       COALESCE(NULLIF(BTRIM(
		           CASE WHEN (t.tgtype & 8) != 0 THEN 'INSERT ' ELSE '' END ||
		           CASE WHEN (t.tgtype & 16) != 0 THEN 'DELETE ' ELSE '' END ||
		           CASE WHEN (t.tgtype & 32) != 0 THEN 'UPDATE ' ELSE '' END ||
		           CASE WHEN (t.tgtype & 64) != 0 THEN 'TRUNCATE' ELSE '' END), ''), 'INSERT') AS event,
		       CASE WHEN (t.tgtype & 128) != 0 THEN 'INSTEAD OF'
		            WHEN (t.tgtype & 2) != 0 THEN 'BEFORE'
		            ELSE 'AFTER' END AS timing,
		       c.relname AS table_name,
		       pg_get_triggerdef(t.oid) AS body,
		       (t.tgtype & 1) != 0 AS for_each_row
		FROM pg_trigger t
		JOIN pg_class c ON c.oid = t.tgrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public'
		AND NOT t.tgisinternal
		ORDER BY t.tgname
	`)
	if err != nil {
		return nil, fmt.Errorf("%s: 查询触发器失败: %w", a.brand(), err)
	}
	defer rows.Close()

	var triggers []types.TriggerMeta
	for rows.Next() {
		var name, event, timing, table, body string
		var forEachRow bool
		if err := rows.Scan(&name, &event, &timing, &table, &body, &forEachRow); err != nil {
			return nil, fmt.Errorf("%s: 读取触发器失败: %w", a.brand(), err)
		}
		triggers = append(triggers, types.TriggerMeta{
			Name:       name,
			Event:      event,
			Timing:     timing,
			Table:      table,
			Body:       body,
			ForEachRow: forEachRow,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: 遍历触发器失败: %w", a.brand(), err)
	}
	return triggers, nil
}

// GetRoutines 获取 PostgreSQL 存储过程和函数定义
func (a *Base) GetRoutines(ctx context.Context) ([]types.RoutineMeta, error) {
	rows, err := a.db.QueryContext(ctx, `
		SELECT p.proname, 
		       CASE WHEN p.prokind = 'p' THEN 'procedure' ELSE 'function' END as type,
		       pg_get_functiondef(p.oid) as body,
		       pg_get_function_result(p.oid) as returns
		FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'public'
		ORDER BY p.proname
	`)
	if err != nil {
		return nil, fmt.Errorf("%s: 查询存储过程失败: %w", a.brand(), err)
	}
	defer rows.Close()

	var routines []types.RoutineMeta
	for rows.Next() {
		var name, rType, body string
		var returns sql.NullString
		if err := rows.Scan(&name, &rType, &body, &returns); err != nil {
			return nil, fmt.Errorf("%s: 读取存储过程失败: %w", a.brand(), err)
		}
		routine := types.RoutineMeta{
			Name: name,
			Type: rType,
			Body: body,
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
	case types.PostgreSQL, types.OpenGauss, types.KingbaseES, types.CockroachDB, types.TimescaleDB:
		return trigger.Body, nil // PG 系内原样输出
	default:
		// trigger.Body 是 pg_get_triggerdef 生成的完整 CREATE TRIGGER 语句，
		// 指向 PG 函数且函数体是 PL/pgSQL。旧实现直接在其前面拼接 MySQL 头部，
		// 产出必然语法错误的垃圾 SQL 还可能部分执行。跨方言触发器语义转换复杂，
		// 显式报错让用户手动迁移，绝不写入非法 SQL 污染目标库。
		return "", fmt.Errorf("%s: 暂不支持将触发器自动转换为 %s 方言（触发器体为 PL/pgSQL），请在目标库手动创建",
			a.brand(), targetDialect)
	}
}

// GenerateRoutineDDL 将存储过程/函数转换为目标方言的 DDL
func (a *Base) GenerateRoutineDDL(routine types.RoutineMeta, targetDialect types.DatabaseType) (string, error) {
	switch targetDialect {
	case types.PostgreSQL, types.OpenGauss, types.KingbaseES, types.CockroachDB, types.TimescaleDB:
		return routine.Body, nil // PG 系内原样输出
	default:
		// routine.Body 是 pg_get_functiondef 生成的完整 CREATE FUNCTION 语句，
		// 旧实现包装成 MySQL 的 CREATE FUNCTION/PROCEDURE 会产出垃圾 SQL。显式报错。
		return "", fmt.Errorf("%s: 暂不支持将存储过程/函数自动转换为 %s 方言（函数体为 PL/pgSQL），请在目标库手动创建",
			a.brand(), targetDialect)
	}
}

// ListPlugins 获取已安装的插件/扩展列表（如 PostGIS、pg_trgm）。
// plpgsql 是过程语言（每个库默认自带、随库存在），不属于需要迁移的业务插件。
func (a *Base) ListPlugins(ctx context.Context) ([]types.PluginMeta, error) {
	rows, err := a.db.QueryContext(ctx, `
		SELECT e.extname, e.extversion
		FROM pg_extension e
		WHERE e.extname NOT IN ('plpgsql')
		ORDER BY e.extname
	`)
	if err != nil {
		return nil, fmt.Errorf("%s: 查询插件列表失败: %w", a.brand(), err)
	}
	defer rows.Close()

	var plugins []types.PluginMeta
	for rows.Next() {
		var name, version string
		if err := rows.Scan(&name, &version); err != nil {
			return nil, fmt.Errorf("%s: 读取插件列表失败: %w", a.brand(), err)
		}
		plugins = append(plugins, types.PluginMeta{Name: name, Version: version})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: 遍历插件列表失败: %w", a.brand(), err)
	}
	return plugins, nil
}

// CreatePluginDDL 生成创建插件的 DDL。
// IF NOT EXISTS 保证幂等（目标库已存在时跳过）；不锁定 VERSION，
// 避免源/目标版本不一致时创建失败，由目标库装好的默认版本兜底。
// 插件名必须加引号：uuid-ossp 等含连字符的名字不加引号会被 PG
// 解析为表达式运算符，报 syntax error at or near "-"（实测踩坑）。
func (a *Base) CreatePluginDDL(plugin types.PluginMeta) (string, error) {
	if plugin.Name == "" {
		return "", fmt.Errorf("%s: 插件名为空", a.brand())
	}
	return fmt.Sprintf(`CREATE EXTENSION IF NOT EXISTS "%s";`, escapeIdent(plugin.Name)), nil
}

// GenerateAddForeignKeyDDL 生成 "ALTER TABLE ... ADD CONSTRAINT ..."（外键延后添加用）
func (a *Base) GenerateAddForeignKeyDDL(tableName string, fk types.ForeignKeyMeta) (string, error) {
	fkName := fk.Name
	if fkName == "" {
		fkName = fmt.Sprintf("FK_%s_%s", tableName, fk.RefTable)
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf(`ALTER TABLE %s ADD CONSTRAINT "%s" FOREIGN KEY (`,
		qualifyTable(tableName), escapeIdent(fkName)))
	for i, c := range fk.Columns {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(fmt.Sprintf(`"%s"`, escapeIdent(c)))
	}
	sb.WriteString(fmt.Sprintf(`) REFERENCES %s (`, qualifyTable(fk.RefTable)))
	for i, c := range fk.RefColumns {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(fmt.Sprintf(`"%s"`, escapeIdent(c)))
	}
	sb.WriteString(")")
	if fk.OnDelete != "" && !strings.EqualFold(strings.ReplaceAll(fk.OnDelete, "_", " "), "NO ACTION") {
		sb.WriteString(" ON DELETE " + strings.ToUpper(strings.ReplaceAll(fk.OnDelete, "_", " ")))
	}
	if fk.OnUpdate != "" && !strings.EqualFold(strings.ReplaceAll(fk.OnUpdate, "_", " "), "NO ACTION") {
		sb.WriteString(" ON UPDATE " + strings.ToUpper(strings.ReplaceAll(fk.OnUpdate, "_", " ")))
	}
	return sb.String(), nil
}

// FixAutoIncrementSequences 修复自增序列：显式插入 SERIAL/IDENTITY 列的值后，
// 序列不会自动推进，不 setval 的话目标库下一条自动 INSERT 会主键冲突。
func (a *Base) FixAutoIncrementSequences(ctx context.Context, tableName string, columns []types.ColumnMeta) error {
	for _, col := range columns {
		if !col.AutoIncrement {
			continue
		}
		// setval(seq, MAX(id), true)：有行则序列=MAX(id)，空表则=1
		query := fmt.Sprintf(
			`SELECT setval(pg_get_serial_sequence('%s', '%s'), COALESCE(MAX("%s"), 1), MAX("%s") IS NOT NULL) FROM %s`,
			escapeSingleQuote(tableName), escapeSingleQuote(col.Name), escapeIdent(col.Name), escapeIdent(col.Name), qualifyTable(tableName))
		if _, err := a.db.ExecContext(ctx, query); err != nil {
			return fmt.Errorf("%s: 修复序列失败 (%s.%s): %w", a.brand(), tableName, col.Name, err)
		}
	}
	return nil
}

// escapeIdent 转义 PostgreSQL 标识符
// qualifyTable 生成双引号包裹的表名片段，支持 "schema.table" 限定名
// （Schema 映射场景由 orchestrator 传入；未配置映射时为普通表名）
func qualifyTable(name string) string {
	schema, table := types.SplitQualified(name)
	if schema == "" {
		return `"` + escapeIdent(table) + `"`
	}
	return `"` + escapeIdent(schema) + `".` + `"` + escapeIdent(table) + `"`
}

// SetTablespace 设置目标表空间（生成 CREATE TABLE 时追加 TABLESPACE 子句，
// 索引不指定、跟随表所在表空间）
func (a *Base) SetTablespace(tablespace string) error {
	a.tablespace = tablespace
	return nil
}

func escapeIdent(name string) string {
	return strings.ReplaceAll(name, "\"", "\"\"")
}

// ReadDataByPhysicalRowID 基于 PostgreSQL ctid 的物理行游标分页。
// ctid 是 PostgreSQL 内置的物理行标识符（page号, 行号），即使无主键也可做 O(1) 游标分页。
// 返回的每行包含 _physrowid 列存储 ctid 字符串，编排器用它推进游标并在写入前移除。
func (a *Base) ReadDataByPhysicalRowID(ctx context.Context, tableName string, lastRowID any, limit int) ([]types.Row, error) {
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, fmt.Errorf("%s: 获取表结构失败: %w", a.brand(), err)
	}
	cols := schemaColumnNames(schema)
	if len(cols) == 0 {
		return nil, fmt.Errorf("%s: 表 %s 无可读列", a.brand(), tableName)
	}

	// 构造 SELECT 列列表 + ctid AS _physrowid
	colList := quoteIdentifiers(cols)
	var query string
	var args []any
	if lastRowID != nil {
		// ctid 是复合类型 (page,offset)，比较用 tid > '(page,offset)'::tid
		query = fmt.Sprintf(`SELECT %s, ctid::text AS _physrowid FROM %s WHERE ctid > $1::tid ORDER BY ctid LIMIT $2`,
			colList, qualifyTable(tableName))
		args = append(args, lastRowID, limit)
	} else {
		query = fmt.Sprintf(`SELECT %s, ctid::text AS _physrowid FROM %s ORDER BY ctid LIMIT $1`,
			colList, qualifyTable(tableName))
		args = append(args, limit)
	}

	// scanRows 需要包含 _physrowid 列
	allCols := append(append([]string{}, cols...), "_physrowid")
	return a.scanRows(ctx, query, args, allCols)
}

// escapeSingleQuote 转义单引号
func escapeSingleQuote(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

// quoteIdentifiers 给列名加双引号
func quoteIdentifiers(cols []string) string {
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = fmt.Sprintf("\"%s\"", escapeIdent(c))
	}
	return strings.Join(quoted, ", ")
}

// ListWatermarks 列出水位线状态表全部记录（按表名排序）
func (a *Base) ListWatermarks(ctx context.Context) ([]types.WatermarkRecord, error) {
	query := fmt.Sprintf(`SELECT table_name, incr_column, COALESCE(watermark, ''), COALESCE(updated_at::text, ''), COALESCE(synced_rows, 0)
		FROM %s ORDER BY table_name`, types.SyncStateTableName)
	rows, err := a.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("%s: 读取水位线失败: %w", a.brand(), err)
	}
	defer rows.Close()
	var out []types.WatermarkRecord
	for rows.Next() {
		var r types.WatermarkRecord
		if err := rows.Scan(&r.TableName, &r.IncrColumn, &r.Watermark, &r.UpdatedAt, &r.SyncedRows); err != nil {
			return nil, fmt.Errorf("%s: 读取水位线行失败: %w", a.brand(), err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SetWatermark 手工设置基线（无状态表记录依赖唯一约束的顾虑：
// 先删后插，兼容无唯一约束的历史状态表）
func (a *Base) SetWatermark(ctx context.Context, tableName, incrColumn, watermark string) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: 开启事务失败: %w", a.brand(), err)
	}
	fail := func(err error) error {
		tx.Rollback()
		return fmt.Errorf("%s: 设置水位线失败: %w", a.brand(), err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE table_name = $1`,
		types.SyncStateTableName), tableName); err != nil {
		return fail(err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s (table_name, incr_column, watermark, updated_at, synced_rows)
		VALUES ($1, $2, NULLIF($3, ''), now(), 0)`, types.SyncStateTableName),
		tableName, incrColumn, watermark); err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s: 提交失败: %w", a.brand(), err)
	}
	return nil
}

// DeleteWatermark 删除指定表的水位线记录（下次增量将重新做基线）
func (a *Base) DeleteWatermark(ctx context.Context, tableName string) error {
	if _, err := a.db.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE table_name = $1`,
		types.SyncStateTableName), tableName); err != nil {
		return fmt.Errorf("%s: 删除水位线失败: %w", a.brand(), err)
	}
	return nil
}
