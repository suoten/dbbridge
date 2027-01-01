// Package cassandra 注册 Cassandra 适配器（NoSQL 列族数据库）。
//
// Cassandra 是高可用分布式列族数据库，使用 CQL（Cassandra Query Language）。
// 本适配器将 Cassandra 的 table 映射为关系型表，列族字段映射为列。
// 使用 github.com/gocql/gocql 驱动。ScyllaDB 兼容 CQL，共用此实现。
package cassandra

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"dbbridge/internal/adapter/pagination"
	"dbbridge/internal/adapter/lifecycle"
	"dbbridge/internal/typeconv"
	types "dbbridge/pkg"

	"github.com/gocql/gocql"
)

// Adapter Cassandra 适配器
type Adapter struct {
	lifecycleMu sync.Mutex
	sessionMu   sync.RWMutex
	session     *gocql.Session
	operations  lifecycle.Gate
	brand       string
	keyspace    string
}

func init() {
	types.RegisterAdapter(types.Cassandra, func() types.DatabaseAdapter {
		return &Adapter{brand: "Cassandra"}
	})
}

func (a *Adapter) Connect(ctx context.Context, config types.ConnectionConfig) error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()

	port := config.Port
	if port == 0 {
		port = 9042
	}
	cluster := gocql.NewCluster(config.Host)
	cluster.Port = port
	if config.Username != "" {
		cluster.Authenticator = gocql.PasswordAuthenticator{
			Username: config.Username,
			Password: config.Password,
		}
	}
	// 先不指定 keyspace 连接，以便检查/创建目标 keyspace
	cluster.Timeout = 30 * time.Second

	session, err := cluster.CreateSession()
	if err != nil {
		return fmt.Errorf("Cassandra: 连接失败: %w", err)
	}

	if config.Database != "" {
		var ksCount int
		query := session.Query("SELECT COUNT(*) FROM system_schema.keyspaces WHERE keyspace_name = ?", config.Database).WithContext(ctx)
		if err := query.Consistency(gocql.One).Scan(&ksCount); err != nil {
			session.Close()
			return fmt.Errorf("Cassandra: 检查 keyspace %q 失败: %w", config.Database, err)
		}
		if ksCount == 0 {
			// SimpleStrategy, replication_factor=1，适合开发/测试环境。
			createKS := fmt.Sprintf("CREATE KEYSPACE IF NOT EXISTS %s WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1}", quoteCQLIdentifier(config.Database))
			if err := session.Query(createKS).WithContext(ctx).Exec(); err != nil {
				session.Close()
				return fmt.Errorf("Cassandra: 创建 keyspace %q 失败: %w", config.Database, err)
			}
		}
		session.Close()
		cluster.Keyspace = config.Database
		session, err = cluster.CreateSession()
		if err != nil {
			return fmt.Errorf("Cassandra: 连接 keyspace %q 失败: %w", config.Database, err)
		}
	}

	a.operations.BeginTransition()
	a.installSession(session, config.Database)
	a.operations.EndTransition(true)
	return nil
}

// quoteCQLIdentifier quotes a user-provided CQL identifier.
func quoteCQLIdentifier(identifier string) string {
	return "\"" + strings.ReplaceAll(identifier, "\"", "\"\"") + "\""
}

func (a *Adapter) sessionHandle() *gocql.Session {
	a.sessionMu.RLock()
	defer a.sessionMu.RUnlock()
	return a.session
}

func (a *Adapter) keyspaceName() string {
	a.sessionMu.RLock()
	defer a.sessionMu.RUnlock()
	return a.keyspace
}

func (a *Adapter) installSession(session *gocql.Session, keyspace string) {
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	old := a.session
	a.session = session
	a.keyspace = keyspace
	if old != nil {
		old.Close()
	}
}

func (a *Adapter) Close() error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	a.operations.BeginTransition()
	defer a.operations.EndTransition(false)
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	session := a.session
	a.session = nil
	a.keyspace = ""
	if session != nil {
		session.Close()
	}
	return nil
}

func (a *Adapter) GetVersion(ctx context.Context) (string, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return "", err
	}
	defer finishOperation()
	var version string
	if err := a.sessionHandle().Query("SELECT release_version FROM system.local").WithContext(ctx).Consistency(gocql.One).Scan(&version); err != nil {
		return "", fmt.Errorf("Cassandra: 获取版本失败: %w", err)
	}
	return "Cassandra " + version, nil
}

func (a *Adapter) GetTables(ctx context.Context) ([]types.TableMeta, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return nil, err
	}
	defer finishOperation()
	iter := a.sessionHandle().Query(`
		SELECT table_name FROM system_schema.tables WHERE keyspace_name = ?
	`, a.keyspaceName()).WithContext(ctx).Iter()

	var tables []types.TableMeta
	var name string
	for iter.Scan(&name) {
		tables = append(tables, types.TableMeta{Name: name})
	}
	if err := iter.Close(); err != nil {
		return nil, fmt.Errorf("Cassandra: 获取表列表失败: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return tables, nil
}

func (a *Adapter) GetTableSchema(ctx context.Context, tableName string) (types.TableSchema, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return types.TableSchema{}, err
	}
	defer finishOperation()
	schema := types.TableSchema{Name: tableName}

	// Cassandra schema 变更（CREATE/DROP TABLE）需要时间传播到系统表，
	// 立即查询 system_schema.columns 可能返回空结果。
	// 重试 3 次，每次间隔 1 秒。
	var columns []types.ColumnMeta
	var pkCols []string
	for attempt := 0; attempt < 3; attempt++ {
		// 每次重试都重新解析表名（schema 传播可能影响结果）
		actualName, err := a.resolveTableName(ctx, tableName)
		if err != nil {
			return schema, err
		}

		iter := a.sessionHandle().Query(`
		SELECT column_name, kind, type, position
		FROM system_schema.columns
		WHERE keyspace_name = ? AND table_name = ?
		ORDER BY position
		`, a.keyspaceName(), actualName).WithContext(ctx).Iter()

		columns = nil
		pkCols = nil
		for {
			var colName, kind, dataType string
			var position int
			if !iter.Scan(&colName, &kind, &dataType, &position) {
				break
			}
			col := types.ColumnMeta{
				Name:     colName,
				DataType: dataType,
				BaseType: strings.ToUpper(dataType),
				Nullable: kind != "partition_key" && kind != "clustering",
			}
			if kind == "partition_key" || kind == "clustering" {
				col.IsPrimaryKey = true
				col.Nullable = false
				pkCols = append(pkCols, colName)
			}
			columns = append(columns, col)
		}
		if err := iter.Close(); err != nil {
			return schema, fmt.Errorf("Cassandra: 读取表结构失败: %w", err)
		}
		if len(columns) > 0 {
			break
		}
		// 精确匹配失败，尝试大小写不敏感查询（Cassandra/ScyllaDB 表名大小写存储不一致）
		if attempt == 0 {
			lower := strings.ToLower(tableName)
			iter2 := a.sessionHandle().Query(`
				SELECT table_name, column_name, kind, type, position
				FROM system_schema.columns
				WHERE keyspace_name = ?
			`, a.keyspaceName()).WithContext(ctx).Iter()
			for {
				var tbl, colName, kind, dataType string
				var position int
				if !iter2.Scan(&tbl, &colName, &kind, &dataType, &position) {
					break
				}
				if strings.ToLower(tbl) == lower {
					col := types.ColumnMeta{
						Name:     colName,
						DataType: dataType,
						BaseType: strings.ToUpper(dataType),
						Nullable: kind != "partition_key" && kind != "clustering",
					}
					if kind == "partition_key" || kind == "clustering" {
						col.IsPrimaryKey = true
						col.Nullable = false
						pkCols = append(pkCols, colName)
					}
					columns = append(columns, col)
				}
			}
			if err := iter2.Close(); err != nil {
				return schema, fmt.Errorf("Cassandra: 大小写不敏感读取表结构失败: %w", err)
			}
			if len(columns) > 0 {
				break
			}
		}
		// 等待 schema agreement
		if attempt < 2 {
			if err := a.sessionHandle().AwaitSchemaAgreement(ctx); err != nil {
				return schema, fmt.Errorf("Cassandra: 等待 Schema 同步失败: %w", err)
			}
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return schema, ctx.Err()
			case <-timer.C:
			}
		}
	}
	schema.Columns = columns
	if len(pkCols) > 0 {
		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name: "PRIMARY", Columns: pkCols, IsUnique: true, IsPrimary: true,
		})
	}
	if len(columns) == 0 {
		return schema, fmt.Errorf("Cassandra: 表 %s 在 keyspace %s 中未找到列信息（可能表名大小写不匹配）", tableName, a.keyspaceName())
	}
	return schema, nil
}

// resolveTableName 大小写不敏感地解析 Cassandra 中的实际表名。
// Cassandra 系统表默认以小写存储表名，但迁移器可能传入大写表名。
// 如果精确匹配失败，尝试大小写不敏感查找。
func (a *Adapter) resolveTableName(ctx context.Context, tableName string) (string, error) {
	var count int
	if err := a.sessionHandle().Query(`
		SELECT COUNT(*) FROM system_schema.tables
		WHERE keyspace_name = ? AND table_name = ?
	`, a.keyspaceName(), tableName).WithContext(ctx).Scan(&count); err != nil {
		return "", fmt.Errorf("Cassandra: 精确解析表名 %q 失败: %w", tableName, err)
	}
	if count > 0 {
		return tableName, nil
	}

	lower := strings.ToLower(tableName)
	iter := a.sessionHandle().Query(`
		SELECT table_name FROM system_schema.tables
		WHERE keyspace_name = ?
	`, a.keyspaceName()).WithContext(ctx).Iter()
	var resolved string
	var name string
	for iter.Scan(&name) {
		if strings.ToLower(name) == lower {
			resolved = name
			break
		}
	}
	if err := iter.Close(); err != nil {
		return "", fmt.Errorf("Cassandra: 大小写不敏感解析表名 %q 失败: %w", tableName, err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if resolved != "" {
		return resolved, nil
	}
	// 未找到时保留原名，让调用方的目标查询返回明确的表不存在错误。
	return tableName, nil
}

func (a *Adapter) GetRowCount(ctx context.Context, tableName string) (int64, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return 0, err
	}
	defer finishOperation()
	actualName, err := a.resolveTableName(ctx, tableName)
	if err != nil {
		return 0, err
	}
	var count int64
	if err := a.sessionHandle().Query(fmt.Sprintf(`SELECT COUNT(*) FROM "%s"`, escapeIdent(actualName))).WithContext(ctx).Scan(&count); err != nil {
		return 0, fmt.Errorf("Cassandra: 获取行数失败: %w", err)
	}
	return count, nil
}

func (a *Adapter) TableExists(ctx context.Context, tableName string) (bool, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return false, err
	}
	defer finishOperation()
	// 大小写不敏感检查（Cassandra 系统表以小写存储表名）
	actual, err := a.resolveTableName(ctx, tableName)
	if err != nil {
		return false, err
	}
	var count int
	if err := a.sessionHandle().Query(`
		SELECT COUNT(*) FROM system_schema.tables WHERE keyspace_name = ? AND table_name = ?
	`, a.keyspaceName(), actual).WithContext(ctx).Scan(&count); err != nil {
		return false, fmt.Errorf("Cassandra: 检查表存在失败: %w", err)
	}
	return count > 0, nil
}

// BackupTable 创建备份表并复制数据。
// Cassandra 不支持 RENAME TABLE 也不支持 CTAS，必须手动建表+逐行复制。
func (a *Adapter) BackupTable(ctx context.Context, tableName string) (string, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return "", err
	}
	defer finishOperation()
	backupName := fmt.Sprintf("_bak_%s_%s", tableName, time.Now().Format("20060102_150405.000000000"))
	exists, err := a.TableExists(ctx, backupName)
	if err != nil {
		return "", fmt.Errorf("Cassandra: 检查备份表失败: %w", err)
	}
	if exists {
		return "", fmt.Errorf("Cassandra: 备份表 %q 已存在，拒绝覆盖", backupName)
	}
	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return "", fmt.Errorf("Cassandra: 备份时获取表结构失败: %w", err)
	}
	schema.Name = backupName
	ddl, err := a.GenerateCreateTableDDL(schema)
	if err != nil {
		return "", fmt.Errorf("Cassandra: 生成备份表 DDL 失败: %w", err)
	}
	if err := a.sessionHandle().Query(ddl).WithContext(ctx).Exec(); err != nil {
		return "", fmt.Errorf("Cassandra: 创建备份表失败: %w", err)
	}
	if err := a.copyTableRows(ctx, tableName, backupName, schemaColumnNames(schema)); err != nil {
		if cleanupErr := a.dropTableForCleanup(backupName); cleanupErr != nil {
			return backupName, fmt.Errorf("Cassandra: 备份复制失败: %w（清理部分备份也失败: %v）", err, cleanupErr)
		}
		return "", fmt.Errorf("Cassandra: 备份复制失败: %w", err)
	}
	return backupName, nil
}

// RestoreFromBackup 只恢复到不存在的目标表；失败时清理不完整目标并保留备份。
func (a *Adapter) RestoreFromBackup(ctx context.Context, backupName, originalName string) error {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return err
	}
	defer finishOperation()
	backupExists, err := a.TableExists(ctx, backupName)
	if err != nil {
		return fmt.Errorf("Cassandra: 检查备份表失败: %w", err)
	}
	targetExists, err := a.TableExists(ctx, originalName)
	if err != nil {
		return fmt.Errorf("Cassandra: 检查恢复目标失败: %w", err)
	}
	if err := validateRestoreTarget(backupExists, targetExists); err != nil {
		return fmt.Errorf("Cassandra: %w", err)
	}
	schema, err := a.GetTableSchema(ctx, backupName)
	if err != nil {
		return fmt.Errorf("Cassandra: 恢复时获取备份表结构失败: %w", err)
	}
	schema.Name = originalName
	ddl, err := a.GenerateCreateTableDDL(schema)
	if err != nil {
		return fmt.Errorf("Cassandra: 生成恢复表 DDL 失败: %w", err)
	}
	if err := a.sessionHandle().Query(ddl).WithContext(ctx).Exec(); err != nil {
		return fmt.Errorf("Cassandra: 创建恢复表失败: %w", err)
	}
	if err := a.copyTableRows(ctx, backupName, originalName, schemaColumnNames(schema)); err != nil {
		if cleanupErr := a.dropTableForCleanup(originalName); cleanupErr != nil {
			return fmt.Errorf("Cassandra: 恢复失败: %w（清理不完整目标也失败: %v）；备份仍保留", err, cleanupErr)
		}
		return fmt.Errorf("Cassandra: 恢复失败: %w；备份仍保留", err)
	}
	// 恢复成功后也保留备份，清理由调用方显式调用 DropBackup。
	return nil
}

// copyTableRows streams rows from source to destination and honors cancellation.
func validateRestoreTarget(backupExists, targetExists bool) error {
	if !backupExists {
		return fmt.Errorf("备份表不存在")
	}
	if targetExists {
		return fmt.Errorf("恢复目标已存在，拒绝覆盖")
	}
	return nil
}

func (a *Adapter) copyTableRows(ctx context.Context, sourceName, destinationName string, columns []string) error {
	if len(columns) == 0 {
		return nil
	}
	columnList := quoteIdentifiers(columns)
	placeholders := make([]string, len(columns))
	for i := range placeholders {
		placeholders[i] = "?"
	}
	insertSQL := fmt.Sprintf(`INSERT INTO "%s" (%s) VALUES (%s)`,
		escapeIdent(destinationName), columnList, strings.Join(placeholders, ", "))
	actualSource, err := a.resolveTableName(ctx, sourceName)
	if err != nil {
		return err
	}
	iter := a.sessionHandle().Query(fmt.Sprintf(`SELECT %s FROM "%s"`, columnList, escapeIdent(actualSource))).WithContext(ctx).Iter()

	batch := a.sessionHandle().NewBatch(gocql.UnloggedBatch)
	batchRows := 0
	totalRows := 0
	flush := func() error {
		if batchRows == 0 {
			return nil
		}
		if err := a.sessionHandle().ExecuteBatch(batch.WithContext(ctx)); err != nil {
			return fmt.Errorf("写入目标表失败（本批源数据行范围 %d-%d，共 %d 行；此前已确认提交 %d 行；当前 UnloggedBatch 可能部分成功，不保证原子回滚）: %w", totalRows+1, totalRows+batchRows, batchRows, totalRows, err)
		}
		batch = a.sessionHandle().NewBatch(gocql.UnloggedBatch)
		batchRows = 0
		totalRows += maxCassandraBatchSize
		return nil
	}

	rowData := make(map[string]any)
	for iter.MapScan(rowData) {
		if err := ctx.Err(); err != nil {
			if closeErr := iter.Close(); closeErr != nil {
				return errors.Join(err, fmt.Errorf("关闭源表迭代器失败: %w", closeErr))
			}
			return err
		}
		values := make([]any, len(columns))
		for i, column := range columns {
			values[i] = rowData[column]
		}
		batch.Query(insertSQL, values...)
		batchRows++
		if batchRows >= maxCassandraBatchSize {
			if err := flush(); err != nil {
				if closeErr := iter.Close(); closeErr != nil {
					return errors.Join(err, fmt.Errorf("关闭源表迭代器失败: %w", closeErr))
				}
				return err
			}
		}
		rowData = make(map[string]any)
	}
	if err := iter.Close(); err != nil {
		return fmt.Errorf("读取源表失败: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if batchRows > 0 {
		if err := a.sessionHandle().ExecuteBatch(batch.WithContext(ctx)); err != nil {
			return fmt.Errorf("写入目标表失败（最后一批源数据行范围 %d-%d，共 %d 行；此前已确认提交 %d 行；当前 UnloggedBatch 可能部分成功，不保证原子回滚）: %w", totalRows+1, totalRows+batchRows, batchRows, totalRows, err)
		}
		totalRows += batchRows
	}
	return nil
}
func (a *Adapter) dropTableForCleanup(tableName string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	query := fmt.Sprintf(`DROP TABLE IF EXISTS "%s"`, escapeIdent(tableName))
	return a.sessionHandle().Query(query).WithContext(ctx).Exec()
}

func (a *Adapter) DropBackup(ctx context.Context, backupName string) error {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return err
	}
	defer finishOperation()
	query := fmt.Sprintf(`DROP TABLE IF EXISTS "%s"`, escapeIdent(backupName))
	if err := a.sessionHandle().Query(query).WithContext(ctx).Exec(); err != nil {
		return fmt.Errorf("Cassandra: 删除备份表失败: %w", err)
	}
	return nil
}
func (a *Adapter) GenerateCreateTableDDL(table types.TableSchema) (string, error) {
	var sb strings.Builder
	// 禁止 IF NOT EXISTS：表已存在时静默跳过会掩盖前置判断失效导致数据重复
	sb.WriteString(fmt.Sprintf(`CREATE TABLE "%s" (
`, escapeIdent(table.Name)))

	for i, col := range table.Columns {
		if i > 0 {
			sb.WriteString(",\n")
		}
		sb.WriteString("  ")
		sb.WriteString(fmt.Sprintf(`"%s" %s`, escapeIdent(col.Name), a.MapType(col)))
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

	sb.WriteString("\n)")
	return sb.String(), nil
}

func (a *Adapter) GenerateDropTableDDL(tableName string) (string, error) {
	return fmt.Sprintf(`DROP TABLE IF EXISTS "%s"`, escapeIdent(tableName)), nil
}

// ReadData 读取数据。
// Cassandra 不支持 OFFSET，通过前 N+offset 行取后 limit 行的方式模拟分页。
// 对于大表建议使用 ReadDataKeyset（基于分区键游标分页）。
func (a *Adapter) ReadData(ctx context.Context, tableName string, offset, limit int) ([]types.Row, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return nil, err
	}
	defer finishOperation()
	totalFetch, err := pagination.OffsetFetchLimit(offset, limit)
	if err != nil {
		return nil, fmt.Errorf("Cassandra: invalid pagination: %w", err)
	}
	if totalFetch == 0 {
		return nil, nil
	}
	actualName, err := a.resolveTableName(ctx, tableName)
	if err != nil {
		return nil, err
	}
	query := fmt.Sprintf(`SELECT * FROM "%s" LIMIT %d`, escapeIdent(actualName), totalFetch)
	iter := a.sessionHandle().Query(query).WithContext(ctx).Iter()
	var result []types.Row
	rowData := make(map[string]any)
	skipped := 0
	for iter.MapScan(rowData) {
		if err := ctx.Err(); err != nil {
			if closeErr := iter.Close(); closeErr != nil {
				return nil, errors.Join(err, fmt.Errorf("关闭读取迭代器失败: %w", closeErr))
			}
			return nil, err
		}
		if skipped < offset {
			skipped++
			rowData = make(map[string]any)
			continue
		}
		row := make(types.Row)
		for key, value := range rowData {
			row[key] = value
		}
		result = append(result, row)
		if len(result) >= limit {
			break
		}
		rowData = make(map[string]any)
	}
	if err := iter.Close(); err != nil {
		return nil, fmt.Errorf("Cassandra: 读取数据失败: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func (a *Adapter) ReadDataKeyset(ctx context.Context, tableName, keyColumn string, lastKey any, limit int) ([]types.Row, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return nil, err
	}
	defer finishOperation()
	if limit <= 0 {
		return nil, nil
	}
	actualName, err := a.resolveTableName(ctx, tableName)
	if err != nil {
		return nil, err
	}
	query := fmt.Sprintf(`SELECT * FROM "%s" LIMIT %d`, escapeIdent(actualName), limit)
	var iter *gocql.Iter
	if lastKey != nil {
		query = fmt.Sprintf(`SELECT * FROM "%s" WHERE "%s" > ? LIMIT %d`, escapeIdent(actualName), escapeIdent(keyColumn), limit)
		iter = a.sessionHandle().Query(query, lastKey).WithContext(ctx).Iter()
	} else {
		iter = a.sessionHandle().Query(query).WithContext(ctx).Iter()
	}
	var result []types.Row
	rowData := make(map[string]any)
	for iter.MapScan(rowData) {
		if err := ctx.Err(); err != nil {
			if closeErr := iter.Close(); closeErr != nil {
				return nil, errors.Join(err, fmt.Errorf("关闭读取迭代器失败: %w", closeErr))
			}
			return nil, err
		}
		row := make(types.Row)
		for key, value := range rowData {
			row[key] = value
		}
		result = append(result, row)
		rowData = make(map[string]any)
	}
	if err := iter.Close(); err != nil {
		return nil, fmt.Errorf("Cassandra: keyset 读取失败: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

const maxCassandraBatchSize = 100

func (a *Adapter) WriteData(ctx context.Context, tableName string, columns []string, rows []types.Row) error {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return err
	}
	defer finishOperation()
	if len(rows) == 0 {
		return nil
	}
	if len(columns) == 0 {
		return fmt.Errorf("Cassandra: 写入列不能为空")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	schema, err := a.GetTableSchema(ctx, tableName)
	if err != nil {
		return fmt.Errorf("Cassandra: 获取目标表结构失败: %w", err)
	}
	colTypes := make(map[string]string, len(schema.Columns))
	for _, column := range schema.Columns {
		colTypes[strings.ToLower(column.Name)] = strings.ToLower(column.DataType)
	}

	placeholders := make([]string, len(columns))
	for i := range placeholders {
		placeholders[i] = "?"
	}
	actualTableName, err := a.resolveTableName(ctx, tableName)
	if err != nil {
		return err
	}
	query := fmt.Sprintf(`INSERT INTO "%s" (%s) VALUES (%s)`,
		escapeIdent(actualTableName), quoteIdentifiers(columns), strings.Join(placeholders, ", "))

	for start := 0; start < len(rows); start += maxCassandraBatchSize {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("Cassandra: 写入已取消（已提交 %d/%d 行）: %w", start, len(rows), err)
		}
		end := start + maxCassandraBatchSize
		if end > len(rows) {
			end = len(rows)
		}
		batch := a.sessionHandle().NewBatch(gocql.UnloggedBatch)
		for rowOffset, row := range rows[start:end] {
			values := make([]any, len(columns))
			for i, column := range columns {
				if value, ok := row[column]; ok {
					converted, err := convertCassandraValue(value, colTypes[strings.ToLower(column)])
					if err != nil {
						return fmt.Errorf("Cassandra: 第 %d 行列 %q 类型转换失败（此前已确认提交 %d/%d 行）: %w", start+rowOffset+1, column, start, len(rows), err)
					}
					values[i] = converted
				}
			}
			batch.Query(query, values...)
		}
		if err := a.sessionHandle().ExecuteBatch(batch.WithContext(ctx)); err != nil {
			return fmt.Errorf("Cassandra: 写入批次失败（行范围 %d-%d，共 %d 行；此前已确认提交 %d/%d 行；当前 UnloggedBatch 可能部分成功，不保证原子回滚）: %w",
				start+1, end, end-start, start, len(rows), err)
		}
	}
	return nil
}
func convertCassandraValue(val any, cassType string) (any, error) {
	if val == nil {
		return nil, nil
	}
	typ := strings.ToLower(strings.TrimSpace(cassType))
	if typ == "blob" {
		return val, nil
	}
	var textValue string
	isText := false
	switch value := val.(type) {
	case string:
		textValue, isText = value, true
	case []byte:
		textValue, isText = string(value), true
	}
	if !isText {
		return val, nil
	}
	parseError := func(target string, err error) (any, error) {
		return nil, fmt.Errorf("无法将 %q 转换为 Cassandra 类型 %s (%s): %w", textValue, typ, target, err)
	}
	switch typ {
	case "float":
		parsed, err := strconv.ParseFloat(textValue, 32)
		if err != nil {
			return parseError("float32", err)
		}
		return float32(parsed), nil
	case "double":
		parsed, err := strconv.ParseFloat(textValue, 64)
		if err != nil {
			return parseError("float64", err)
		}
		return parsed, nil
	case "tinyint":
		parsed, err := strconv.ParseInt(textValue, 10, 8)
		if err != nil {
			return parseError("int8", err)
		}
		return int8(parsed), nil
	case "smallint":
		parsed, err := strconv.ParseInt(textValue, 10, 16)
		if err != nil {
			return parseError("int16", err)
		}
		return int16(parsed), nil
	case "int":
		parsed, err := strconv.ParseInt(textValue, 10, 32)
		if err != nil {
			return parseError("int32", err)
		}
		return int32(parsed), nil
	case "bigint", "counter":
		parsed, err := strconv.ParseInt(textValue, 10, 64)
		if err != nil {
			return parseError("int64", err)
		}
		return parsed, nil
	case "boolean":
		if textValue == "1" {
			return true, nil
		}
		if textValue == "0" {
			return false, nil
		}
		parsed, err := strconv.ParseBool(textValue)
		if err != nil {
			return parseError("boolean", err)
		}
		return parsed, nil
	default:
		return val, nil
	}
}

func (a *Adapter) ExecContext(ctx context.Context, sqlText string) error {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return err
	}
	defer finishOperation()
	return a.sessionHandle().Query(sqlText).WithContext(ctx).Exec()
}

func (a *Adapter) MapType(col types.ColumnMeta) string {
	return typeconv.ToCassandra(typeconv.Normalize(col.BaseType), col)
}

func (a *Adapter) GetTriggers(ctx context.Context) ([]types.TriggerMeta, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return nil, err
	}
	defer finishOperation()
	return nil, nil
}

func (a *Adapter) GetRoutines(ctx context.Context) ([]types.RoutineMeta, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return nil, err
	}
	defer finishOperation()
	iter := a.sessionHandle().Query(`
		SELECT function_name, return_type
		FROM system_schema.functions
		WHERE keyspace_name = ?
	`, a.keyspaceName()).WithContext(ctx).Iter()

	var routines []types.RoutineMeta
	var name, returnType string
	for iter.Scan(&name, &returnType) {
		routines = append(routines, types.RoutineMeta{
			Name: name, Type: "function", Returns: returnType,
		})
	}
	if err := iter.Close(); err != nil {
		return nil, fmt.Errorf("Cassandra: 获取函数列表失败: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return routines, nil
}

func (a *Adapter) GenerateTriggerDDL(trigger types.TriggerMeta, targetDialect types.DatabaseType) (string, error) {
	return "", fmt.Errorf("Cassandra: 不支持触发器")
}

func (a *Adapter) GenerateRoutineDDL(routine types.RoutineMeta, targetDialect types.DatabaseType) (string, error) {
	switch targetDialect {
	case types.Cassandra, types.ScyllaDB:
		return routine.Body, nil
	default:
		return "", fmt.Errorf("Cassandra: 暂不支持将 UDF 自动转换为 %s 方言", targetDialect)
	}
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

// escapeIdent 转义 CQL 标识符中的双引号
func escapeIdent(name string) string {
	return strings.ReplaceAll(name, `"`, `""`)
}
