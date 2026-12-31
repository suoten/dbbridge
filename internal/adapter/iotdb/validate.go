package iotdb

import (
	"context"
	"fmt"
	"strings"

	types "dbbridge/pkg"
)

// ValidateSourceTable 在迁移开始前检查整张表是否存在 NULL TAG。
// 该校验由编排器在创建目标表/写入之前对所有选中的源表调用，因此批量大小不会改变结果：
// 含空 TAG 的表会在任何目标写入前统一失败，而不是被复合游标静默跳过。
func (a *Adapter) ValidateSourceTable(ctx context.Context, tableName string) error {
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return err
	}
	tags := tagColumns(schema)
	if len(tags) == 0 {
		return nil
	}

	where := make([]string, len(tags))
	for i, tag := range tags {
		where[i] = quoteIdent(tag) + " IS NULL"
	}
	query := "SELECT " + quoteIdentList(tags) +
		" FROM " + quoteIdent(tableName) +
		" WHERE " + strings.Join(where, " OR ") +
		" LIMIT 1"

	err = a.withRows(ctx, query, func(rows rowSet) error {
		ok, err := rows.Next()
		if err != nil {
			return fmt.Errorf("读取空 TAG 检查结果失败: %w", err)
		}
		if !ok {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, tag := range tags {
			value, err := rows.Value(tag)
			if err != nil {
				return fmt.Errorf("读取 TAG 列 %s 失败: %w", tag, err)
			}
			if value == nil {
				return errNullPrimaryKey(tableName, tag)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("IoTDB: 校验源表 %s 失败: %w", tableName, err)
	}
	return nil
}

// tagColumns 返回表的全部 TAG 列（主键中除 TIME 列以外的列）。
func tagColumns(schema types.TableSchema) []string {
	pk := primaryKeyColumns(schema)
	var tags []string
	for _, name := range pk {
		col, ok := schemaColumn(schema, name)
		if !ok {
			continue
		}
		if isTimestampType(col.DataType) {
			continue
		}
		tags = append(tags, name)
	}
	return tags
}
