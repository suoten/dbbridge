// Package influxdb 注册 InfluxDB 适配器（时序数据库）。
//
// InfluxDB 是最流行的开源时序数据库，使用 InfluxQL 或 Flux 查询语言。
// 本适配器将 measurement 映射为"表"，tag/field 映射为"列"。
// 使用 github.com/influxdata/influxdb-client-go/v2 驱动。
package influxdb

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"dbbridge/internal/adapter/lifecycle"
	"dbbridge/internal/adapter/pagination"
	"dbbridge/internal/typeconv"
	types "dbbridge/pkg"

	influxdb2 "github.com/influxdata/influxdb-client-go/v2"
	"github.com/influxdata/influxdb-client-go/v2/api/write"
)

// Adapter InfluxDB 适配器
type Adapter struct {
	lifecycleMu sync.Mutex
	clientMu    sync.RWMutex
	client      influxdb2.Client
	operations  lifecycle.Gate
	org         string
	bucket      string
	brand       string
}

func init() {
	types.RegisterAdapter(types.InfluxDB, func() types.DatabaseAdapter {
		return &Adapter{brand: "InfluxDB"}
	})
}

func (a *Adapter) Connect(ctx context.Context, config types.ConnectionConfig) error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()

	port := config.Port
	if port == 0 {
		port = 8086
	}
	uri := fmt.Sprintf("http://%s:%d", config.Host, port)
	client := influxdb2.NewClient(uri, config.Password)
	// Verify connectivity before publishing the client on the adapter. Close
	// the temporary client on failure to release its HTTP resources.
	if _, err := client.Ping(ctx); err != nil {
		client.Close()
		return fmt.Errorf("InfluxDB: 连接失败: %w", err)
	}
	a.operations.BeginTransition()
	err := a.installClient(client, config.Username, config.Database)
	a.operations.EndTransition(err == nil)
	return err
}

func (a *Adapter) clientHandle() influxdb2.Client {
	a.clientMu.RLock()
	defer a.clientMu.RUnlock()
	return a.client
}

func (a *Adapter) orgName() string {
	a.clientMu.RLock()
	defer a.clientMu.RUnlock()
	return a.org
}

func (a *Adapter) bucketName() string {
	a.clientMu.RLock()
	defer a.clientMu.RUnlock()
	return a.bucket
}

func (a *Adapter) installClient(client influxdb2.Client, org, bucket string) error {
	a.clientMu.Lock()
	defer a.clientMu.Unlock()
	old := a.client
	a.client = client
	a.org = org
	a.bucket = bucket
	if old != nil {
		old.Close()
	}
	return nil
}

func (a *Adapter) Close() error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	a.operations.BeginTransition()
	defer a.operations.EndTransition(false)
	a.clientMu.Lock()
	defer a.clientMu.Unlock()
	client := a.client
	a.client = nil
	a.org = ""
	a.bucket = ""
	if client != nil {
		client.Close()
	}
	return nil
}

func (a *Adapter) GetVersion(ctx context.Context) (string, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return "", err
	}
	defer finishOperation()
	pingResult, err := a.clientHandle().Ping(ctx)
	if err != nil {
		return "", fmt.Errorf("InfluxDB: 获取版本失败: %w", err)
	}
	return fmt.Sprintf("InfluxDB (ping: %v)", pingResult), nil
}

// influxRecordString validates string-valued schema records instead of silently
// adding empty metadata when the server returns an unexpected value type.
func influxRecordString(value any, field string) (string, error) {
	name, ok := value.(string)
	if !ok || name == "" {
		return "", fmt.Errorf("InfluxDB: %s 类型或值无效: %T", field, value)
	}
	return name, nil
}

// GetTables 获取所有 measurement（通过 Flux 查询）
func (a *Adapter) GetTables(ctx context.Context) ([]types.TableMeta, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return nil, err
	}
	defer finishOperation()
	query := fmt.Sprintf(`import "influxdata/influxdb/schema"
schema.measurements(bucket: %s)`, fluxString(a.bucketName()))
	result, err := a.clientHandle().QueryAPI(a.orgName()).Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("InfluxDB: 查询 measurement 失败: %w", err)
	}

	var tables []types.TableMeta
	for result.Next() {
		name, err := influxRecordString(result.Record().Value(), "measurement name")
		if err != nil {
			return nil, err
		}
		tables = append(tables, types.TableMeta{Name: name})
	}
	if err := result.Err(); err != nil {
		return nil, fmt.Errorf("InfluxDB: 遍历 measurement 失败: %w", err)
	}
	return tables, nil
}

// GetTableSchema 获取 measurement 的结构（tag keys + fields）
func (a *Adapter) GetTableSchema(ctx context.Context, tableName string) (schema types.TableSchema, retErr error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return types.TableSchema{}, err
	}
	defer finishOperation()
	schema = types.TableSchema{Name: tableName}

	// 获取 tag keys
	tagQuery := fmt.Sprintf(`import "influxdata/influxdb/schema"
schema.tagKeys(bucket: %s, measurement: %s)`, fluxString(a.bucketName()), fluxString(tableName))
	result, err := a.clientHandle().QueryAPI(a.orgName()).Query(ctx, tagQuery)
	if err != nil {
		return schema, fmt.Errorf("InfluxDB: 查询 tag keys 失败: %w", err)
	}
	tagResultConsumed := false
	defer func() {
		if !tagResultConsumed {
			retErr = errors.Join(retErr, result.Close())
		}
	}()
	for result.Next() {
		record := result.Record()
		if record == nil {
			return schema, fmt.Errorf("InfluxDB: tag key 查询返回空记录")
		}
		name, err := influxRecordString(record.Value(), "tag key")
		if err != nil {
			return schema, err
		}
		if name == "" {
			return schema, fmt.Errorf("InfluxDB: tag key 查询返回空字段名")
		}
		schema.Columns = append(schema.Columns, types.ColumnMeta{
			Name: name, DataType: "TAG", BaseType: "VARCHAR", Nullable: false,
		})
	}
	tagResultConsumed = true // Next() closes the response when iteration ends.
	if err := result.Err(); err != nil {
		return schema, fmt.Errorf("InfluxDB: 遍历 tag keys 失败: %w", err)
	}

	// 获取 field keys
	fieldQuery := fmt.Sprintf(`import "influxdata/influxdb/schema"
schema.fieldKeys(bucket: %s, measurement: %s)`, fluxString(a.bucketName()), fluxString(tableName))
	result2, err := a.clientHandle().QueryAPI(a.orgName()).Query(ctx, fieldQuery)
	if err != nil {
		return schema, fmt.Errorf("InfluxDB: 查询 field keys 失败: %w", err)
	}
	fieldResultConsumed := false
	defer func() {
		if !fieldResultConsumed {
			retErr = errors.Join(retErr, result2.Close())
		}
	}()
	for result2.Next() {
		record := result2.Record()
		if record == nil {
			return schema, fmt.Errorf("InfluxDB: field key 查询返回空记录")
		}
		name := record.Field()
		if name == "" {
			return schema, fmt.Errorf("InfluxDB: field key 查询返回空字段名")
		}
		valueType, ok := record.Value().(string)
		if !ok || valueType == "" {
			return schema, fmt.Errorf("InfluxDB: field key %q 返回无效类型 %T", name, record.Value())
		}
		dataType := strings.ToUpper(valueType)
		schema.Columns = append(schema.Columns, types.ColumnMeta{
			Name: name, DataType: dataType, BaseType: dataType, Nullable: true,
		})
	}
	fieldResultConsumed = true // Next() closes the response when iteration ends.
	if err := result2.Err(); err != nil {
		return schema, fmt.Errorf("InfluxDB: 遍历 field keys 失败: %w", err)
	}

	// 时间列总是存在
	schema.Columns = append([]types.ColumnMeta{{
		Name: "time", DataType: "TIMESTAMP", BaseType: "TIMESTAMP",
		IsPrimaryKey: true, Nullable: false,
	}}, schema.Columns...)
	schema.Indexes = append(schema.Indexes, types.IndexMeta{
		Name: "PRIMARY", Columns: []string{"time"}, IsUnique: true, IsPrimary: true,
	})

	return schema, nil
}

func (a *Adapter) GetRowCount(ctx context.Context, tableName string) (int64, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return 0, err
	}
	defer finishOperation()
	// 使用 pivot 后的查询计数，避免每个 field 单独计数导致行数虚高
	query := fmt.Sprintf(`from(bucket: %s)
  |> range(start: 0)
  |> filter(fn: (r) => r._measurement == %s)
  |> group(columns: ["_time"])
  |> count()
  |> group()
  |> sum()`, fluxString(a.bucketName()), fluxString(tableName))
	result, err := a.clientHandle().QueryAPI(a.orgName()).Query(ctx, query)
	if err != nil {
		return 0, fmt.Errorf("InfluxDB: 获取行数失败: %w", err)
	}
	var count int64
	for result.Next() {
		if v, ok := result.Record().Value().(int64); ok {
			count += v
		}
	}
	return count, result.Err()
}

func (a *Adapter) TableExists(ctx context.Context, tableName string) (bool, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return false, err
	}
	defer finishOperation()
	tables, err := a.GetTables(ctx)
	if err != nil {
		return false, err
	}
	for _, t := range tables {
		if t.Name == tableName {
			return true, nil
		}
	}
	return false, nil
}

const influxBackupPageSize = 10000

// copyMeasurement copies every point in bounded pages. It deliberately does not
// delete the source; callers decide when the copy is complete and safe to promote.
func (a *Adapter) copyMeasurement(ctx context.Context, sourceName, destinationName string) (int, error) {
	schema, err := a.GetTableSchema(ctx, sourceName)
	if err != nil {
		return 0, fmt.Errorf("InfluxDB: read schema for %q: %w", sourceName, err)
	}
	tagCols := make(map[string]bool)
	for _, c := range schema.Columns {
		if c.DataType == "TAG" {
			tagCols[c.Name] = true
		}
	}

	writeAPI := a.clientHandle().WriteAPIBlocking(a.orgName(), a.bucketName())
	offset := 0
	copied := 0
	for {
		rows, err := a.ReadData(ctx, sourceName, offset, influxBackupPageSize)
		if err != nil {
			return copied, fmt.Errorf("InfluxDB: read %q at offset %d: %w", sourceName, offset, err)
		}
		for _, row := range rows {
			tags := map[string]string{}
			fields := map[string]any{}
			var ts time.Time
			for k, v := range row {
				if k == "time" {
					ts, err = influxTimestamp(v)
					if err != nil {
						return copied, fmt.Errorf("InfluxDB: source %q returned invalid timestamp: %w", sourceName, err)
					}
				} else if tagCols[k] || isTagColumn(k) {
					if v != nil {
						tags[k] = fmt.Sprint(v)
					}
				} else {
					fields[k] = v
				}
			}
			if ts.IsZero() {
				return copied, fmt.Errorf("InfluxDB: source %q row has no timestamp", sourceName)
			}
			if err := writeAPI.WritePoint(ctx, write.NewPoint(destinationName, tags, fields, ts)); err != nil {
				return copied, fmt.Errorf("InfluxDB: write %q point to %q: %w", sourceName, destinationName, err)
			}
			copied++
		}
		if len(rows) < influxBackupPageSize {
			return copied, nil
		}
		nextOffset, err := pagination.OffsetFetchLimit(offset, len(rows))
		if err != nil {
			return copied, fmt.Errorf("InfluxDB: advance copy offset: %w", err)
		}
		if nextOffset <= offset {
			return copied, fmt.Errorf("InfluxDB: copy offset did not advance")
		}
		offset = nextOffset
	}
}

func (a *Adapter) BackupTable(ctx context.Context, tableName string) (string, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return "", err
	}
	defer finishOperation()
	// InfluxDB has no RENAME operation, so copy all points before deleting the source.
	backupName := fmt.Sprintf("_bak_%s_%s", tableName, time.Now().Format("20060102_150405"))
	if _, err := a.copyMeasurement(ctx, tableName, backupName); err != nil {
		return backupName, fmt.Errorf("InfluxDB: backup copy failed; source was retained (partial backup may remain as %q): %w", backupName, err)
	}

	start := time.Unix(0, 0)
	stop := time.Now().Add(time.Hour)
	predicate := fmt.Sprintf(`_measurement=%s`, fluxString(tableName))
	if err := a.clientHandle().DeleteAPI().DeleteWithName(ctx, a.orgName(), a.bucketName(), start, stop, predicate); err != nil {
		return backupName, &types.BackupCreatedError{BackupName: backupName, Err: fmt.Errorf("InfluxDB: backup was created but source deletion failed: %w", err)}
	}
	return backupName, nil
}

func (a *Adapter) RestoreFromBackup(ctx context.Context, backupName, originalName string) error {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return err
	}
	defer finishOperation()
	if _, err := a.copyMeasurement(ctx, backupName, originalName); err != nil {
		return fmt.Errorf("InfluxDB: restore from %q to %q failed: %w", backupName, originalName, err)
	}
	return nil
}

func (a *Adapter) DropBackup(ctx context.Context, backupName string) error {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return err
	}
	defer finishOperation()
	// 删除备份 measurement 的所有数据
	start := time.Unix(0, 0)
	stop := time.Now().Add(time.Hour)
	predicate := fmt.Sprintf(`_measurement=%s`, fluxString(backupName))
	return a.clientHandle().DeleteAPI().DeleteWithName(ctx, a.orgName(), a.bucketName(), start, stop, predicate)
}

func (a *Adapter) GenerateCreateTableDDL(table types.TableSchema) (string, error) {
	// InfluxDB 无需建表 DDL，measurement 在写入时自动创建
	return fmt.Sprintf("-- InfluxDB: measurement %s 在写入时自动创建", table.Name), nil
}

func (a *Adapter) GenerateDropTableDDL(tableName string) (string, error) {
	return fmt.Sprintf(`from(bucket: %s) |> range(start: 0) |> filter(fn: (r) => r._measurement == %s) |> delete()`, fluxString(a.bucketName()), fluxString(tableName)), nil
}

// ReadData 读取数据。
// InfluxDB Flux 返回的是列式数据（每个 field 一条记录），
// 需要 pivot 为行式数据（每个时间点一行，field 作为列）。
func (a *Adapter) ReadData(ctx context.Context, tableName string, offset, limit int) (resultRows []types.Row, retErr error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return nil, err
	}
	defer finishOperation()
	if _, err := pagination.OffsetFetchLimit(offset, limit); err != nil {
		return nil, fmt.Errorf("InfluxDB: invalid pagination: %w", err)
	}
	if limit <= 0 {
		return nil, nil
	}
	query := buildReadQuery(a.bucketName(), tableName, offset, limit)
	result, err := a.clientHandle().QueryAPI(a.orgName()).Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("InfluxDB: 查询数据失败: %w", err)
	}

	defer func() { retErr = errors.Join(retErr, result.Close()) }()
	for result.Next() {
		row := make(types.Row)
		row["time"] = result.Record().Time()
		// pivot 后，所有字段都是列
		for k, v := range result.Record().Values() {
			if k == "_time" || k == "_value" || k == "_field" || k == "_measurement" || k == "_start" || k == "_stop" {
				continue
			}
			row[k] = v
		}
		resultRows = append(resultRows, row)
	}
	if err := result.Err(); err != nil {
		return nil, fmt.Errorf("InfluxDB: 遍历数据失败: %w", err)
	}
	return resultRows, nil
}

func (a *Adapter) ReadDataKeyset(ctx context.Context, tableName, keyColumn string, lastKey any, limit int) (resultRows []types.Row, retErr error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return nil, err
	}
	defer finishOperation()
	if limit <= 0 {
		return nil, nil
	}
	startTime := "0"
	if lastKey != nil {
		timestamp, err := influxTimestamp(lastKey)
		if err != nil {
			return nil, fmt.Errorf("InfluxDB: keyset 游标必须是有效时间戳: %w", err)
		}
		startTime = timestamp.Format(time.RFC3339Nano)
	}
	query := fmt.Sprintf(`from(bucket: %s)
  |> range(start: %s)
  |> filter(fn: (r) => r._measurement == %s)
  |> pivot(rowKey:["_time"], columnKey: ["_field"], valueColumn: "_value")
  |> drop(columns: ["_start", "_stop", "_measurement"])
  |> limit(n: %d)`, fluxString(a.bucketName()), startTime, fluxString(tableName), limit)
	result, err := a.clientHandle().QueryAPI(a.orgName()).Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("InfluxDB: 查询数据失败: %w", err)
	}

	defer func() { retErr = errors.Join(retErr, result.Close()) }()
	for result.Next() {
		row := make(types.Row)
		row["time"] = result.Record().Time()
		for k, v := range result.Record().Values() {
			if k == "_time" || k == "_value" || k == "_field" || k == "_measurement" || k == "_start" || k == "_stop" {
				continue
			}
			row[k] = v
		}
		resultRows = append(resultRows, row)
	}
	if err := result.Err(); err != nil {
		return nil, fmt.Errorf("InfluxDB: 遍历数据失败: %w", err)
	}
	return resultRows, nil
}

func (a *Adapter) WriteData(ctx context.Context, tableName string, columns []string, rows []types.Row) error {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return err
	}
	defer finishOperation()
	if len(rows) == 0 {
		return nil
	}
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return fmt.Errorf("InfluxDB: 获取目标 measurement %q 的 schema 失败: %w", tableName, err)
	}
	tagCols := make(map[string]bool)
	for _, column := range schema.Columns {
		if column.DataType == "TAG" {
			tagCols[column.Name] = true
		}
	}

	writeAPI := a.clientHandle().WriteAPIBlocking(a.orgName(), a.bucketName())
	for rowIndex, row := range rows {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("InfluxDB: 写入在第 %d/%d 行前取消，已确认写入 %d 行: %w", rowIndex+1, len(rows), rowIndex, err)
		}
		tags := map[string]string{}
		fields := map[string]any{}
		var ts time.Time
		for _, col := range columns {
			val, ok := row[col]
			if !ok {
				continue
			}
			if col == "time" {
				ts, err = influxTimestamp(val)
				if err != nil {
					return fmt.Errorf("InfluxDB: 第 %d/%d 行 time 字段无效，此前已确认写入 %d 行: %w", rowIndex+1, len(rows), rowIndex, err)
				}
			} else if tagCols[col] || isTagColumn(col) {
				if val != nil {
					tags[col] = fmt.Sprint(val)
				}
			} else {
				fields[col] = val
			}
		}
		if ts.IsZero() {
			ts = time.Now()
		}
		if len(fields) == 0 {
			return fmt.Errorf("InfluxDB: 第 %d/%d 行没有可写入的 field，此前已确认写入 %d 行", rowIndex+1, len(rows), rowIndex)
		}
		p := write.NewPoint(tableName, tags, fields, ts)
		if err := writeAPI.WritePoint(ctx, p); err != nil {
			return fmt.Errorf("InfluxDB: 写入第 %d/%d 行失败，此前已确认写入 %d 行；当前行是否已落库无法仅凭请求错误确定: %w", rowIndex+1, len(rows), rowIndex, err)
		}
	}
	return nil
}

// influxTimestamp accepts native timestamps and RFC3339 strings without silently
// replacing malformed source values with the current time.
func influxTimestamp(value any) (time.Time, error) {
	switch timestamp := value.(type) {
	case time.Time:
		return timestamp, nil
	case string:
		parsed, err := time.Parse(time.RFC3339Nano, timestamp)
		if err != nil {
			return time.Time{}, fmt.Errorf("解析时间戳 %q: %w", timestamp, err)
		}
		return parsed, nil
	default:
		return time.Time{}, fmt.Errorf("不支持的时间戳类型 %T", value)
	}
}

func (a *Adapter) ExecContext(ctx context.Context, sqlText string) (retErr error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return err
	}
	defer finishOperation()
	// InfluxDB 支持 Flux 查询语言
	result, err := a.clientHandle().QueryAPI(a.orgName()).Query(ctx, sqlText)
	if err != nil {
		return fmt.Errorf("InfluxDB: 执行查询失败: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, result.Close()) }()
	for result.Next() {
		// 消费结果
	}
	return result.Err()
}

func (a *Adapter) MapType(col types.ColumnMeta) string {
	return typeconv.ToInfluxDB(typeconv.Normalize(col.BaseType), col)
}

func (a *Adapter) GetTriggers(ctx context.Context) ([]types.TriggerMeta, error) {
	return nil, nil
}

func (a *Adapter) GetRoutines(ctx context.Context) ([]types.RoutineMeta, error) {
	return nil, nil
}

func (a *Adapter) GenerateTriggerDDL(trigger types.TriggerMeta, targetDialect types.DatabaseType) (string, error) {
	return "", fmt.Errorf("InfluxDB: 不支持触发器")
}

func (a *Adapter) GenerateRoutineDDL(routine types.RoutineMeta, targetDialect types.DatabaseType) (string, error) {
	return "", fmt.Errorf("InfluxDB: 不支持存储过程")
}

// isTagColumn 判断列是否为 tag 类型（InfluxDB 中 tag 为字符串索引列）
// fluxString quotes a Flux string literal to prevent query syntax injection.
func buildReadQuery(bucket, measurement string, offset, limit int) string {
	return fmt.Sprintf(`from(bucket: %s)
  |> range(start: 0)
  |> filter(fn: (r) => r._measurement == %s)
  |> pivot(rowKey:["_time"], columnKey: ["_field"], valueColumn: "_value")
  |> drop(columns: ["_start", "_stop", "_measurement"])
  |> group()
  |> sort(columns: ["_time"])
  |> limit(n: %d, offset: %d)`, fluxString(bucket), fluxString(measurement), limit, offset)
}

func fluxString(value string) string {
	return strconv.Quote(value)
}

func isTagColumn(colName string) bool {
	// 约定：列名以 _tag_ 开头或为常见 tag 名
	return strings.HasPrefix(colName, "tag_") || colName == "host" || colName == "region"
}
