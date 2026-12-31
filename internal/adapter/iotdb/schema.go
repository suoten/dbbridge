package iotdb

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// tableColumn 是 DESC 返回的原始列定义（名称、类型、类别）。
// 目标写入和备份需要保留类别，通用 ColumnMeta 不承载这一信息。
type tableColumn struct {
	Name     string
	DataType string
	Category string
}

// readTableColumns 读取表的 DESC 元数据。调用方负责按场景校验类别与约束。
func (a *Adapter) readTableColumns(ctx context.Context, tableName string) ([]tableColumn, error) {
	var columns []tableColumn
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
			if typeIdx >= len(row) || row[typeIdx] == nil {
				return fmt.Errorf("列 %s 的数据类型为空", name)
			}
			dataType, err := cellString(row[typeIdx])
			if err != nil {
				return fmt.Errorf("列 %s 的数据类型为空: %w", name, err)
			}
			if categoryIdx >= len(row) || row[categoryIdx] == nil {
				return fmt.Errorf("列 %s 的类别为空", name)
			}
			category, err := cellString(row[categoryIdx])
			if err != nil {
				return fmt.Errorf("列 %s 的类别为空: %w", name, err)
			}
			columns = append(columns, tableColumn{
				Name:     name,
				DataType: strings.ToUpper(strings.TrimSpace(dataType)),
				Category: strings.ToUpper(strings.TrimSpace(category)),
			})
		}
		if len(columns) == 0 {
			return fmt.Errorf("表 %s 没有列", tableName)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return columns, nil
}
