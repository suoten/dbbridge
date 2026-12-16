package iotdb

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	types "dbbridge/pkg"
)

// ReadData 按主键顺序分页读取（OFFSET 兜底路径）。
func (a *Adapter) ReadData(ctx context.Context, tableName string, offset, limit int) ([]types.Row, error) {
	if offset < 0 {
		return nil, fmt.Errorf("IoTDB: offset 不能为负数: %d", offset)
	}
	if limit <= 0 {
		return []types.Row{}, nil
	}
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, err
	}
	columns := schemaColumnNames(schema)
	if len(columns) == 0 {
		return nil, fmt.Errorf("IoTDB: 表 %s 没有列", tableName)
	}
	query := selectSQL(tableName, columns)
	if pk := primaryKeyColumns(schema); len(pk) > 0 {
		query += " ORDER BY " + orderByNullsLast(pk)
	}
	query += fmt.Sprintf(" LIMIT %d OFFSET %d", limit, offset)

	rows, err := a.readRows(ctx, query, schema)
	if err != nil {
		return nil, fmt.Errorf("IoTDB: 读取表 %s 失败: %w", tableName, err)
	}
	return rows, nil
}

// ReadDataKeyset 按单列主键游标分页。IoTDB 表只在没有 TAG 时退化为单列主键（TIME）；
// 有 TAG 的表必须走 ReadDataKeysetComposite，否则会跳过同时间跨设备的行。
func (a *Adapter) ReadDataKeyset(ctx context.Context, tableName, keyColumn string, lastKey any, limit int) ([]types.Row, error) {
	if limit <= 0 {
		return []types.Row{}, nil
	}
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, err
	}
	pk := primaryKeyColumns(schema)
	if len(pk) != 1 {
		return nil, fmt.Errorf("IoTDB: 表 %s 的主键是 %v（TIME+TAG 复合主键），请使用复合主键游标", tableName, pk)
	}
	if !strings.EqualFold(pk[0], keyColumn) {
		return nil, fmt.Errorf("IoTDB: 表 %s 的单列主键是 %s，不是 %s", tableName, pk[0], keyColumn)
	}
	columns := schemaColumnNames(schema)
	if len(columns) == 0 {
		return nil, fmt.Errorf("IoTDB: 表 %s 没有列", tableName)
	}

	query := selectSQL(tableName, columns)
	if lastKey != nil {
		col, ok := schemaColumn(schema, pk[0])
		if !ok {
			return nil, fmt.Errorf("IoTDB: 表 %s 找不到主键列 %s", tableName, pk[0])
		}
		literal, err := primaryKeyLiteral(col, lastKey)
		if err != nil {
			return nil, fmt.Errorf("IoTDB: 表 %s: %w", tableName, err)
		}
		query += " WHERE " + quoteIdent(pk[0]) + " > " + literal
	}
	query += " ORDER BY " + orderByNullsLast(pk) + " LIMIT " + strconv.Itoa(limit)

	rows, err := a.readRows(ctx, query, schema)
	if err != nil {
		return nil, fmt.Errorf("IoTDB: 读取表 %s 失败: %w", tableName, err)
	}
	return rows, nil
}

// ReadDataKeysetComposite 以 (TIME, TAG...) 行值比较游标分页。
// 查询按主键升序返回 limit 行；SQL 使用 OR 展开字典序比较，IoTDB 表模型不支持元组比较。
func (a *Adapter) ReadDataKeysetComposite(ctx context.Context, tableName string, keyColumns []string, lastKeys []any, limit int) ([]types.Row, error) {
	if limit <= 0 {
		return []types.Row{}, nil
	}
	if len(keyColumns) == 0 {
		return nil, errors.New("IoTDB: 复合主键游标缺少 keyColumns")
	}
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return nil, err
	}
	pk := primaryKeyColumns(schema)
	if !equalColumnNames(pk, keyColumns) {
		return nil, fmt.Errorf("IoTDB: 表 %s 的主键是 %v，与请求的复合游标 %v 不一致", tableName, pk, keyColumns)
	}
	if len(lastKeys) > 0 && len(lastKeys) != len(keyColumns) {
		return nil, fmt.Errorf("IoTDB: 表 %s 的复合游标值数量 %d 与主键列数量 %d 不一致", tableName, len(lastKeys), len(keyColumns))
	}
	columns := schemaColumnNames(schema)
	if len(columns) == 0 {
		return nil, fmt.Errorf("IoTDB: 表 %s 没有列", tableName)
	}

	query := selectSQL(tableName, columns)
	if len(lastKeys) > 0 {
		// 按主键升序、NULLS LAST 的字典序构造续页条件：
		// (k1 > v1 OR k1 IS NULL) OR (k1 = v1 AND (k2 > v2 OR k2 IS NULL)) OR ...
		// 若漏掉 OR k IS NULL，同一时间后出现空 TAG 的行会被游标跳过，导致迁移“成功”但漏行。
		conditions := make([]string, 0, len(keyColumns))
		for i, key := range keyColumns {
			col, ok := schemaColumn(schema, key)
			if !ok {
				return nil, fmt.Errorf("IoTDB: 表 %s 找不到主键列 %s", tableName, key)
			}
			parts := make([]string, 0, i+1)
			for j := 0; j < i; j++ {
				prevCol, ok := schemaColumn(schema, keyColumns[j])
				if !ok {
					return nil, fmt.Errorf("IoTDB: 表 %s 找不到主键列 %s", tableName, keyColumns[j])
				}
				literal, err := primaryKeyLiteral(prevCol, lastKeys[j])
				if err != nil {
					return nil, fmt.Errorf("IoTDB: 表 %s: %w", tableName, err)
				}
				parts = append(parts, quoteIdent(keyColumns[j])+" = "+literal)
			}
			literal, err := primaryKeyLiteral(col, lastKeys[i])
			if err != nil {
				return nil, fmt.Errorf("IoTDB: 表 %s: %w", tableName, err)
			}
			parts = append(parts, "("+quoteIdent(key)+" > "+literal+" OR "+quoteIdent(key)+" IS NULL)")
			if i == 0 {
				conditions = append(conditions, strings.Join(parts, " AND "))
			} else {
				conditions = append(conditions, "("+strings.Join(parts, " AND ")+")")
			}
		}
		query += " WHERE (" + strings.Join(conditions, " OR ") + ")"
	}
	query += " ORDER BY " + orderByNullsLast(pk) + " LIMIT " + strconv.Itoa(limit)

	rows, err := a.readRows(ctx, query, schema)
	if err != nil {
		return nil, fmt.Errorf("IoTDB: 读取表 %s 失败: %w", tableName, err)
	}
	return rows, nil
}

// readRows 执行数据查询并构造行。所有主键列（TIME/TAG）出现 NULL 时立即失败：
// 空 TAG 在物联网场景常见，但无法映射为关系型目标的主键，必须显式报错而不是补值。
func (a *Adapter) readRows(ctx context.Context, query string, schema types.TableSchema) ([]types.Row, error) {
	var result []types.Row
	err := a.withRows(ctx, query, func(rows rowSet) error {
		for {
			ok, err := rows.Next()
			if err != nil {
				return fmt.Errorf("读取结果集失败: %w", err)
			}
			if !ok {
				break
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			row := make(types.Row, len(schema.Columns))
			for _, col := range schema.Columns {
				value, err := rows.Value(col.Name)
				if err != nil {
					return fmt.Errorf("读取列 %s 失败: %w", col.Name, err)
				}
				if col.IsPrimaryKey && value == nil {
					return errNullPrimaryKey(schema.Name, col.Name)
				}
				if data, ok := value.([]byte); ok {
					value = append([]byte(nil), data...)
				}
				row[col.Name] = value
			}
			result = append(result, row)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func selectSQL(tableName string, columns []string) string {
	return "SELECT " + quoteIdentList(columns) + " FROM " + quoteIdent(tableName)
}

// orderByNullsLast 保证空 TAG 一定排在非空 TAG 之后，与复合游标里 OR k IS NULL 的语义一致。
func orderByNullsLast(columns []string) string {
	parts := make([]string, len(columns))
	for i, column := range columns {
		parts[i] = quoteIdent(column) + " ASC NULLS LAST"
	}
	return strings.Join(parts, ", ")
}

func errNullPrimaryKey(tableName, column string) error {
	return fmt.Errorf("表 %s 的主键列 %s 存在 NULL；IoTDB 允许 NULL TAG，但当前适配器拒绝空 TAG 以避免向关系型主键写入空值", tableName, column)
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func quoteIdentList(columns []string) string {
	quoted := make([]string, len(columns))
	for i, column := range columns {
		quoted[i] = quoteIdent(column)
	}
	return strings.Join(quoted, ", ")
}

func schemaColumnNames(schema types.TableSchema) []string {
	columns := make([]string, len(schema.Columns))
	for i, column := range schema.Columns {
		columns[i] = column.Name
	}
	return columns
}

func equalColumnNames(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !strings.EqualFold(a[i], b[i]) {
			return false
		}
	}
	return true
}

// primaryKeyLiteral 把主键游标值格式化成 IoTDB SQL 字面量。
// 会话时区固定为 UTC：时间字面量不带时区后缀（IoTDB 2.0.10 不接受 Z/偏移后缀），
// 必须按 UTC 墙钟时间输出才能与存储的绝对时间比较。
func primaryKeyLiteral(col types.ColumnMeta, value any) (string, error) {
	if value == nil {
		return "", fmt.Errorf("主键列 %s 的游标值为 NULL", col.Name)
	}
	switch strings.ToUpper(strings.TrimSpace(col.DataType)) {
	case "TIMESTAMP", "DATETIME":
		t, ok := value.(time.Time)
		if !ok {
			return "", fmt.Errorf("TIMESTAMP 主键列 %s 的游标类型 %T 无法格式化", col.Name, value)
		}
		return t.UTC().Format(timestampLiteralLayout), nil
	case "STRING", "VARCHAR", "TEXT":
		s, ok := value.(string)
		if !ok {
			return "", fmt.Errorf("TAG 主键列 %s 的游标类型 %T 无法格式化", col.Name, value)
		}
		return sqlStringLiteral(s), nil
	default:
		return "", fmt.Errorf("主键列 %s 的类型 %s 不支持作为游标", col.Name, col.DataType)
	}
}

// sqlStringLiteral 按标准 SQL 单引号转义。IoTDB 2.0 的字符串字面量只把单引号当转义字符，
// 反斜杠按普通字符保留（真库验证：'A\B' 会原样存储）。
func sqlStringLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}
