package iotdb

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	types "dbbridge/pkg"

	"github.com/apache/iotdb-client-go/v2/client"
)

type targetMeasurement struct {
	column       tableColumn
	providedName string
	dataType     client.TSDataType
	category     client.ColumnCategory
}

type preparedTargetRow struct {
	timestamp int64
	values    []any
}

// WriteData 通过 TableSession.Insert 写入数据。IoTDB 的写入接口没有事务语义，
// 因此失败时以返回错误为准，由编排器按备份/回滚策略处理。
func (a *Adapter) WriteData(ctx context.Context, tableName string, columns []string, rows []types.Row) error {
	if len(rows) == 0 {
		return nil
	}
	if len(columns) == 0 {
		return errors.New("IoTDB: 写入列不能为空")
	}

	definitions, err := a.readTableColumns(ctx, tableName)
	if err != nil {
		return fmt.Errorf("IoTDB: 写入表 %s 失败: %w", tableName, err)
	}
	targetColumns, timeColumn, err := normalizeTableColumns(definitions)
	if err != nil {
		return fmt.Errorf("IoTDB: 写入表 %s 失败: %w", tableName, err)
	}

	targetByName := make(map[string]tableColumn, len(targetColumns))
	for _, column := range targetColumns {
		targetByName[strings.ToLower(column.Name)] = column
	}
	providedNames := make(map[string]string, len(columns))
	for _, name := range columns {
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "" {
			return errors.New("IoTDB: 写入列名不能为空")
		}
		if _, ok := targetByName[key]; !ok {
			return fmt.Errorf("IoTDB: 目标表 %s 不存在列 %s", tableName, name)
		}
		if _, duplicate := providedNames[key]; duplicate {
			return fmt.Errorf("IoTDB: 写入列重复: %s", name)
		}
		providedNames[key] = name
	}
	timeKey := strings.ToLower(timeColumn)
	timeProvided, ok := providedNames[timeKey]
	if !ok {
		return fmt.Errorf("IoTDB: 写入表 %s 缺少 TIME 列 %s", tableName, timeColumn)
	}
	for _, column := range targetColumns {
		if column.Category != iotdbCategoryTag {
			continue
		}
		if _, ok := providedNames[strings.ToLower(column.Name)]; !ok {
			return fmt.Errorf("IoTDB: 写入表 %s 缺少 TAG 列 %s", tableName, column.Name)
		}
	}

	measurements := make([]targetMeasurement, 0, len(columns)-1)
	hasField := false
	for _, provided := range columns {
		key := strings.ToLower(strings.TrimSpace(provided))
		if key == timeKey {
			continue
		}
		column := targetByName[key]
		dataType, err := iotdbClientDataType(column.DataType)
		if err != nil {
			return fmt.Errorf("IoTDB: 写入表 %s 列 %s: %w", tableName, column.Name, err)
		}
		category, err := iotdbClientCategory(column.Category)
		if err != nil {
			return fmt.Errorf("IoTDB: 写入表 %s 列 %s: %w", tableName, column.Name, err)
		}
		if dataType == client.OBJECT {
			return fmt.Errorf("IoTDB: 写入表 %s 列 %s 的 OBJECT 类型不支持批量写入", tableName, column.Name)
		}
		if category == client.FIELD {
			hasField = true
		}
		measurements = append(measurements, targetMeasurement{
			column:       column,
			providedName: provided,
			dataType:     dataType,
			category:     category,
		})
	}
	if len(measurements) == 0 {
		return fmt.Errorf("IoTDB: 表 %s 除 TIME 列外没有可写入列，表模型无法写入仅含时间的数据", tableName)
	}
	if !hasField {
		return fmt.Errorf("IoTDB: 表 %s 没有 FIELD 列；IoTDB 表模型写入至少需要一个 FIELD 列", tableName)
	}

	prepared := make([]preparedTargetRow, len(rows))
	for rowIndex, row := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		rawTime, exists := row[timeProvided]
		if !exists || rawTime == nil {
			return fmt.Errorf("IoTDB: 写入表 %s 第 %d 行的 TIME 列 %s 为 NULL", tableName, rowIndex+1, timeColumn)
		}
		timestamp, err := a.timeToTargetUnits(timeColumn, rawTime)
		if err != nil {
			return fmt.Errorf("IoTDB: 写入表 %s 第 %d 行: %w", tableName, rowIndex+1, err)
		}
		values := make([]any, len(measurements))
		for valueIndex, measurement := range measurements {
			raw, exists := row[measurement.providedName]
			if !exists || raw == nil {
				if measurement.category == client.TAG {
					return fmt.Errorf("IoTDB: 写入表 %s 第 %d 行的 TAG 列 %s 为 NULL", tableName, rowIndex+1, measurement.column.Name)
				}
				values[valueIndex] = nil
				continue
			}
			value, err := a.convertTargetValue(measurement.column, raw)
			if err != nil {
				return fmt.Errorf("IoTDB: 写入表 %s 第 %d 行列 %s: %w", tableName, rowIndex+1, measurement.column.Name, err)
			}
			values[valueIndex] = value
		}
		prepared[rowIndex] = preparedTargetRow{
			timestamp: timestamp,
			values:    values,
		}
	}
	sort.SliceStable(prepared, func(i, j int) bool { return prepared[i].timestamp < prepared[j].timestamp })

	schemas := make([]*client.MeasurementSchema, len(measurements))
	categories := make([]client.ColumnCategory, len(measurements))
	for i, measurement := range measurements {
		schemas[i] = &client.MeasurementSchema{Measurement: measurement.column.Name, DataType: measurement.dataType}
		categories[i] = measurement.category
	}
	tablet, err := client.NewRelationalTablet(tableName, schemas, categories, len(prepared))
	if err != nil {
		return fmt.Errorf("IoTDB: 构造写入批量失败: %w", err)
	}
	tablet.RowSize = len(prepared)
	for rowIndex, row := range prepared {
		tablet.SetTimestamp(row.timestamp, rowIndex)
		for valueIndex, value := range row.values {
			if err := tablet.SetValueAt(value, valueIndex, rowIndex); err != nil {
				return fmt.Errorf("IoTDB: 设置写入值失败（第 %d 行列 %s）: %w", rowIndex+1, measurements[valueIndex].column.Name, err)
			}
		}
	}

	err = a.withSession(ctx, func(session clientSession) error {
		return session.Insert(tablet)
	})
	if err != nil {
		return fmt.Errorf("IoTDB: 写入表 %s 失败: %w", tableName, err)
	}
	return nil
}

func (a *Adapter) timeToTargetUnits(column string, value any) (int64, error) {
	precision := a.currentTimePrecision()
	switch precision {
	case 3, 6, 9:
	default:
		return 0, errors.New("无法确定 IoTDB 目标服务端时间精度")
	}
	parsed, err := parseTimeValue(value)
	if err != nil {
		return 0, fmt.Errorf("列 %s 的时间值无法解析: %w", column, err)
	}
	factor := int64(1)
	for i := 0; i < precision; i++ {
		factor *= 10
	}
	nsPerUnit := int64(1)
	for i := precision; i < 9; i++ {
		nsPerUnit *= 10
	}
	if int64(parsed.Nanosecond())%nsPerUnit != 0 {
		return 0, fmt.Errorf("列 %s 的时间值精度超过目标 IoTDB 服务端的 %d 位小数秒", column, precision)
	}
	return parsed.Unix()*factor + int64(parsed.Nanosecond())/nsPerUnit, nil
}

func parseTimeValue(value any) (time.Time, error) {
	switch v := value.(type) {
	case time.Time:
		return v, nil
	case *time.Time:
		if v == nil {
			return time.Time{}, errors.New("时间为 NULL")
		}
		return *v, nil
	case string:
		return parseTimeString(v)
	case []byte:
		return parseTimeString(string(v))
	default:
		return time.Time{}, fmt.Errorf("时间值类型 %T 不支持", value)
	}
}

var iotdbTimeLayouts = []string{
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04:05.999999999",
	time.RFC3339Nano,
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999 Z07:00",
	"2006-01-02 15:04:05.999999999 -0700 MST",
	"2006-01-02 15:04:05.999999999 -0700",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05",
	"2006-01-02",
}

func parseTimeString(value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, errors.New("时间为空")
	}
	for _, layout := range iotdbTimeLayouts {
		if parsed, err := time.ParseInLocation(layout, value, time.UTC); err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, fmt.Errorf("无法解析时间字符串 %q", value)
}

func (a *Adapter) convertTargetValue(column tableColumn, value any) (any, error) {
	switch strings.ToUpper(strings.TrimSpace(column.DataType)) {
	case "BOOLEAN":
		return convertToBool(value)
	case "INT32":
		parsed, err := convertToInt64(value)
		if err != nil {
			return nil, err
		}
		if parsed < math.MinInt32 || parsed > math.MaxInt32 {
			return nil, fmt.Errorf("值 %v 超出 INT32 范围", value)
		}
		return int32(parsed), nil
	case "INT64":
		return convertToInt64(value)
	case "FLOAT":
		parsed, err := convertToFloat64(value)
		if err != nil {
			return nil, err
		}
		if math.Abs(parsed) > math.MaxFloat32 {
			return nil, fmt.Errorf("值 %v 超出 FLOAT 范围", value)
		}
		return float32(parsed), nil
	case "DOUBLE":
		return convertToFloat64(value)
	case "TEXT", "STRING":
		return convertToString(value)
	case "BLOB":
		return convertToBytes(value)
	case "TIMESTAMP":
		return a.timeToTargetUnits(column.Name, value)
	case "DATE":
		return convertToDate(value)
	case "OBJECT":
		return nil, errors.New("OBJECT 类型不支持批量写入")
	default:
		return nil, fmt.Errorf("不支持的 IoTDB 数据类型 %s", column.DataType)
	}
}

func iotdbClientDataType(dataType string) (client.TSDataType, error) {
	switch strings.ToUpper(strings.TrimSpace(dataType)) {
	case "BOOLEAN":
		return client.BOOLEAN, nil
	case "INT32":
		return client.INT32, nil
	case "INT64":
		return client.INT64, nil
	case "FLOAT":
		return client.FLOAT, nil
	case "DOUBLE":
		return client.DOUBLE, nil
	case "TEXT":
		return client.TEXT, nil
	case "STRING":
		return client.STRING, nil
	case "BLOB":
		return client.BLOB, nil
	case "TIMESTAMP":
		return client.TIMESTAMP, nil
	case "DATE":
		return client.DATE, nil
	case "OBJECT":
		return client.OBJECT, nil
	default:
		return client.UNKNOWN, fmt.Errorf("不支持的 IoTDB 数据类型 %s", dataType)
	}
}

func iotdbClientCategory(category string) (client.ColumnCategory, error) {
	switch strings.ToUpper(strings.TrimSpace(category)) {
	case iotdbCategoryTag:
		return client.TAG, nil
	case iotdbCategoryAttribute:
		return client.ATTRIBUTE, nil
	case iotdbCategoryField:
		return client.FIELD, nil
	default:
		return client.FIELD, fmt.Errorf("不支持的写入列类别 %s", category)
	}
}

func convertToBool(value any) (bool, error) {
	switch v := value.(type) {
	case bool:
		return v, nil
	case string:
		return parseBoolString(v)
	case []byte:
		if b, err := parseBoolString(string(v)); err == nil {
			return b, nil
		}
		if len(v) == 1 {
			return v[0] != 0, nil
		}
		return false, fmt.Errorf("无法将 %q 转为 BOOLEAN", string(v))
	case int:
		return v != 0, nil
	case int8:
		return v != 0, nil
	case int16:
		return v != 0, nil
	case int32:
		return v != 0, nil
	case int64:
		return v != 0, nil
	case uint:
		return v != 0, nil
	case uint8:
		return v != 0, nil
	case uint16:
		return v != 0, nil
	case uint32:
		return v != 0, nil
	case uint64:
		return v != 0, nil
	case float32:
		return v != 0, nil
	case float64:
		return v != 0, nil
	default:
		return false, fmt.Errorf("值类型 %T 无法转为 BOOLEAN", value)
	}
}

func parseBoolString(value string) (bool, error) {
	trimmed := strings.TrimSpace(value)
	switch strings.ToLower(trimmed) {
	case "1", "true", "t":
		return true, nil
	case "0", "false", "f":
		return false, nil
	default:
		if parsed, err := strconv.ParseBool(trimmed); err == nil {
			return parsed, nil
		}
		return false, fmt.Errorf("无法将 %q 转为 BOOLEAN", value)
	}
}

func convertToInt64(value any) (int64, error) {
	switch v := value.(type) {
	case int:
		return int64(v), nil
	case int8:
		return int64(v), nil
	case int16:
		return int64(v), nil
	case int32:
		return int64(v), nil
	case int64:
		return v, nil
	case uint:
		if uint64(v) > math.MaxInt64 {
			return 0, fmt.Errorf("值 %v 超出 INT64 范围", value)
		}
		return int64(v), nil
	case uint8:
		return int64(v), nil
	case uint16:
		return int64(v), nil
	case uint32:
		return int64(v), nil
	case uint64:
		if v > math.MaxInt64 {
			return 0, fmt.Errorf("值 %v 超出 INT64 范围", value)
		}
		return int64(v), nil
	case string:
		trimmed := strings.TrimSpace(v)
		parsed, err := strconv.ParseInt(trimmed, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("无法将 %q 转为整数: %w", v, err)
		}
		return parsed, nil
	case []byte:
		return convertToInt64(string(v))
	default:
		return 0, fmt.Errorf("值类型 %T 无法转为整数", value)
	}
}

func convertToFloat64(value any) (float64, error) {
	switch v := value.(type) {
	case float64:
		return v, nil
	case float32:
		return float64(v), nil
	case int:
		return float64(v), nil
	case int8:
		return float64(v), nil
	case int16:
		return float64(v), nil
	case int32:
		return float64(v), nil
	case int64:
		return float64(v), nil
	case uint:
		return float64(v), nil
	case uint8:
		return float64(v), nil
	case uint16:
		return float64(v), nil
	case uint32:
		return float64(v), nil
	case uint64:
		return float64(v), nil
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0, fmt.Errorf("无法将 %q 转为浮点数: %w", v, err)
		}
		return parsed, nil
	case []byte:
		return convertToFloat64(string(v))
	default:
		return 0, fmt.Errorf("值类型 %T 无法转为浮点数", value)
	}
}

func convertToString(value any) (string, error) {
	switch v := value.(type) {
	case string:
		return v, nil
	case []byte:
		return string(v), nil
	case time.Time:
		return v.UTC().Format(time.RFC3339Nano), nil
	case *time.Time:
		if v == nil {
			return "", errors.New("时间为 NULL")
		}
		return v.UTC().Format(time.RFC3339Nano), nil
	case bool:
		return strconv.FormatBool(v), nil
	case int:
		return strconv.FormatInt(int64(v), 10), nil
	case int8:
		return strconv.FormatInt(int64(v), 10), nil
	case int16:
		return strconv.FormatInt(int64(v), 10), nil
	case int32:
		return strconv.FormatInt(int64(v), 10), nil
	case int64:
		return strconv.FormatInt(v, 10), nil
	case uint:
		return strconv.FormatUint(uint64(v), 10), nil
	case uint8:
		return strconv.FormatUint(uint64(v), 10), nil
	case uint16:
		return strconv.FormatUint(uint64(v), 10), nil
	case uint32:
		return strconv.FormatUint(uint64(v), 10), nil
	case uint64:
		return strconv.FormatUint(v, 10), nil
	case float32:
		return strconv.FormatFloat(float64(v), 'g', -1, 32), nil
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64), nil
	default:
		return "", fmt.Errorf("值类型 %T 无法转为字符串", value)
	}
}

func convertToBytes(value any) ([]byte, error) {
	switch v := value.(type) {
	case []byte:
		return v, nil
	case string:
		return []byte(v), nil
	default:
		return nil, fmt.Errorf("值类型 %T 无法转为 BLOB", value)
	}
}

func convertToDate(value any) (time.Time, error) {
	parsed, err := parseTimeValue(value)
	if err != nil {
		return time.Time{}, err
	}
	return time.Date(parsed.Year(), parsed.Month(), parsed.Day(), 0, 0, 0, 0, time.UTC), nil
}
