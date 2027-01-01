// Package mongodb 注册 MongoDB 适配器（NoSQL 文档数据库）。
//
// MongoDB 是最流行的文档数据库。本适配器将 MongoDB 的 collection 映射为"表"，
// document 字段映射为"列"。使用官方 Go Driver（go.mongodb.org/mongo-driver）。
// 类型映射将 BSON 类型与其他数据库的关系型类型做转换。
package mongodb

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"dbbridge/internal/adapter/lifecycle"
	"dbbridge/internal/adapter/pagination"
	"dbbridge/internal/typeconv"
	types "dbbridge/pkg"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Adapter MongoDB 适配器
type Adapter struct {
	lifecycleMu sync.Mutex
	operations  lifecycle.Gate
	stateMu     sync.RWMutex
	client      *mongo.Client
	db          *mongo.Database
	brand       string
}

// clientHandle returns the currently installed MongoDB client.
func (a *Adapter) clientHandle() *mongo.Client {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.client
}

// databaseHandle returns the currently installed MongoDB database handle.
func (a *Adapter) databaseHandle() *mongo.Database {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.db
}

// installClient replaces the active client only after the new client has passed Ping.
func (a *Adapter) installClient(client *mongo.Client, database *mongo.Database) error {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()

	oldClient := a.client
	if oldClient != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		closeErr := oldClient.Disconnect(ctx)
		cancel()
		if closeErr != nil {
			a.client = nil
			a.db = nil
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
			cleanupErr := client.Disconnect(cleanupCtx)
			cleanupCancel()
			return errors.Join(
				fmt.Errorf("MongoDB: 关闭旧连接失败: %w", closeErr),
				wrapMongoDisconnectError(cleanupErr),
			)
		}
	}
	a.client = client
	a.db = database
	return nil
}

func wrapMongoDisconnectError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("MongoDB: 清理新连接失败: %w", err)
}

func init() {
	types.RegisterAdapter(types.MongoDB, func() types.DatabaseAdapter {
		return &Adapter{brand: "MongoDB"}
	})
}

func (a *Adapter) Connect(ctx context.Context, config types.ConnectionConfig) error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()

	port := config.Port
	if port == 0 {
		port = 27017
	}
	// 构建连接 URI
	// 当指定了用户名时，默认使用 admin 库做认证（MongoDB 的 root 用户在 admin 库创建），
	// 除非连接串中已有 authSource 参数
	uri := fmt.Sprintf("mongodb://%s:%d/%s", config.Host, port, config.Database)
	if config.Username != "" {
		uri = fmt.Sprintf("mongodb://%s:%s@%s:%d/%s?authSource=admin",
			url.QueryEscape(config.Username), url.QueryEscape(config.Password),
			config.Host, port, config.Database)
	}
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		return fmt.Errorf("MongoDB: 连接失败: %w", err)
	}
	if err := client.Ping(ctx, nil); err != nil {
		// Ping failure must not leave the newly created client's monitoring
		// goroutines and connections running in the background.
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if cleanupErr := client.Disconnect(cleanupCtx); cleanupErr != nil {
			return fmt.Errorf("MongoDB: ping 失败: %w（断开失败: %v）", err, cleanupErr)
		}
		return fmt.Errorf("MongoDB: ping 失败: %w", err)
	}
	a.operations.BeginTransition()
	if err := a.installClient(client, client.Database(config.Database)); err != nil {
		a.operations.EndTransition(false)
		return err
	}
	a.operations.EndTransition(true)
	return nil
}

func (a *Adapter) Close() error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()

	a.operations.BeginTransition()
	defer a.operations.EndTransition(false)

	a.stateMu.Lock()
	client := a.client
	a.client = nil
	a.db = nil
	a.stateMu.Unlock()

	if client == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Disconnect(ctx); err != nil {
		return fmt.Errorf("MongoDB: 关闭连接失败: %w", err)
	}
	return nil
}

func (a *Adapter) GetVersion(ctx context.Context) (string, error) {
	release, err := a.operations.Acquire()
	if err != nil {
		return "", err
	}
	defer release()

	var result bson.M
	err := a.clientHandle().Database("admin").RunCommand(ctx, bson.D{{Key: "buildInfo", Value: 1}}).Decode(&result)
	if err != nil {
		return "", fmt.Errorf("MongoDB: 获取版本失败: %w", err)
	}
	version, _ := result["version"].(string)
	if version == "" {
		return "MongoDB (unknown version)", nil
	}
	return "MongoDB " + version, nil
}

func (a *Adapter) GetTables(ctx context.Context) ([]types.TableMeta, error) {
	release, err := a.operations.Acquire()
	if err != nil {
		return nil, err
	}
	defer release()

	collections, err := a.databaseHandle().ListCollectionNames(ctx, bson.D{})
	if err != nil {
		return nil, fmt.Errorf("MongoDB: 查询集合列表失败: %w", err)
	}
	var tables []types.TableMeta
	for _, name := range collections {
		tables = append(tables, types.TableMeta{Name: name})
	}
	return tables, nil
}

func (a *Adapter) GetTableSchema(ctx context.Context, tableName string) (schema types.TableSchema, resultErr error) {
	release, err := a.operations.Acquire()
	if err != nil {
		return types.TableSchema{Name: tableName}, err
	}
	defer release()

	schema = types.TableSchema{Name: tableName}

	// 采样前 100 个文档推断字段类型
	collection := a.databaseHandle().Collection(tableName)
	opts := options.Find().SetLimit(100)
	cursor, err := collection.Find(ctx, bson.D{}, opts)
	if err != nil {
		return schema, fmt.Errorf("MongoDB: 查询集合失败: %w", err)
	}
	defer func() {
		if closeErr := closeMongoCursor(cursor); closeErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("MongoDB: 关闭查询游标失败: %w", closeErr))
		}
	}()

	fieldTypes := map[string]string{}
	fieldOrder := make([]string, 0)
	for cursor.Next(ctx) {
		// bson.D preserves the document's field order. bson.M is a map and
		// would make generated schema column order nondeterministic.
		var doc bson.D
		if err := cursor.Decode(&doc); err != nil {
			return schema, fmt.Errorf("MongoDB: 解码 schema 采样文档失败: %w", err)
		}
		for _, element := range doc {
			appendMongoSchemaField(fieldTypes, &fieldOrder, element.Key, element.Value)
		}
	}

	if err := cursor.Err(); err != nil {
		return schema, fmt.Errorf("MongoDB: 遍历 schema 采样文档失败: %w", err)
	}

	// Convert fields in their first-seen order for stable generated DDL.
	idFirst := false
	for _, name := range fieldOrder {
		t := fieldTypes[name]
		if name == "_id" {
			idFirst = true
			schema.Columns = append([]types.ColumnMeta{{
				Name: "_id", DataType: "OBJECTID", BaseType: "VARCHAR",
				IsPrimaryKey: true, Nullable: false,
			}}, schema.Columns...)
			continue
		}
		schema.Columns = append(schema.Columns, types.ColumnMeta{
			Name: name, DataType: t, BaseType: t, Nullable: true,
		})
	}
	if idFirst {
		schema.Indexes = append(schema.Indexes, types.IndexMeta{
			Name: "_id_", Columns: []string{"_id"}, IsUnique: true, IsPrimary: true,
		})
	}
	return schema, nil
}

func appendMongoSchemaField(fieldTypes map[string]string, fieldOrder *[]string, name string, value any) {
	if _, exists := fieldTypes[name]; exists {
		return
	}
	if name == "_id" {
		fieldTypes[name] = "OBJECTID"
	} else {
		fieldTypes[name] = bsonTypeToSQL(value)
	}
	*fieldOrder = append(*fieldOrder, name)
}

func (a *Adapter) GetRowCount(ctx context.Context, tableName string) (int64, error) {
	release, err := a.operations.Acquire()
	if err != nil {
		return 0, err
	}
	defer release()

	count, err := a.databaseHandle().Collection(tableName).EstimatedDocumentCount(ctx)
	if err != nil {
		return 0, fmt.Errorf("MongoDB: 获取行数失败: %w", err)
	}
	return count, nil
}

func (a *Adapter) TableExists(ctx context.Context, tableName string) (bool, error) {
	release, err := a.operations.Acquire()
	if err != nil {
		return false, err
	}
	defer release()
	return a.tableExists(ctx, tableName)
}

func (a *Adapter) tableExists(ctx context.Context, tableName string) (bool, error) {
	collections, err := a.databaseHandle().ListCollectionNames(ctx, bson.D{{Key: "name", Value: tableName}})
	if err != nil {
		return false, fmt.Errorf("MongoDB: 检查集合存在失败: %w", err)
	}
	return len(collections) > 0, nil
}

const mongoCopyBatchSize = 500

func (a *Adapter) BackupTable(ctx context.Context, tableName string) (string, error) {
	release, err := a.operations.Acquire()
	if err != nil {
		return "", err
	}
	defer release()

	backupName := fmt.Sprintf("_bak_%s_%s", tableName, time.Now().Format("20060102_150405.000000000"))
	backupExists, err := a.tableExists(ctx, backupName)
	if err != nil {
		return "", fmt.Errorf("MongoDB: 检查备份集合失败: %w", err)
	}
	if backupExists {
		return "", fmt.Errorf("MongoDB: 备份集合 %q 已存在，拒绝覆盖", backupName)
	}
	sourceExists, err := a.tableExists(ctx, tableName)
	if err != nil {
		return "", fmt.Errorf("MongoDB: 检查源集合失败: %w", err)
	}
	if !sourceExists {
		return "", fmt.Errorf("MongoDB: 源集合 %q 不存在", tableName)
	}

	// renameCollection is a server-side namespace operation: unlike a
	// cursor-copy followed by Drop, it does not create a mixed-time snapshot
	// or lose writes committed while the copy is running. It also preserves
	// collection indexes and options without reconstructing them client-side.
	databaseName := a.databaseHandle().Name()
	sourceNamespace := databaseName + "." + tableName
	backupNamespace := databaseName + "." + backupName
	err = a.clientHandle().Database("admin").RunCommand(ctx, bson.D{
		{Key: "renameCollection", Value: sourceNamespace},
		{Key: "to", Value: backupNamespace},
		{Key: "dropTarget", Value: false},
	}).Err()
	if err == nil {
		return backupName, nil
	}

	// A network error can arrive after MongoDB committed the rename. Inspect
	// both namespaces before reporting the outcome; never delete either one.
	inspectCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sourceNow, sourceErr := a.tableExists(inspectCtx, tableName)
	backupNow, backupErr := a.tableExists(inspectCtx, backupName)
	if inspectErr := errors.Join(sourceErr, backupErr); inspectErr != nil {
		return backupName, errors.Join(
			fmt.Errorf("MongoDB: rename source %q to backup %q returned an ambiguous error: %w", tableName, backupName, err),
			fmt.Errorf("MongoDB: inspect source and backup namespaces failed: %w; preserve both names for manual inspection", inspectErr),
		)
	}
	switch classifyMongoRenameOutcome(sourceNow, backupNow) {
	case "renamed":
		return backupName, nil
	case "unchanged":
		return "", fmt.Errorf("MongoDB: rename source %q to backup %q failed; source remains unchanged: %w", tableName, backupName, err)
	default:
		return backupName, fmt.Errorf("MongoDB: rename source %q to backup %q has an ambiguous namespace state (source=%t backup=%t); preserve all data for manual inspection: %w", tableName, backupName, sourceNow, backupNow, err)
	}
}

func classifyMongoRenameOutcome(sourceExists, backupExists bool) string {
	if !sourceExists && backupExists {
		return "renamed"
	}
	if sourceExists && !backupExists {
		return "unchanged"
	}
	return "unknown"
}

func (a *Adapter) RestoreFromBackup(ctx context.Context, backupName, originalName string) error {
	release, err := a.operations.Acquire()
	if err != nil {
		return err
	}
	defer release()

	backupExists, err := a.TableExists(ctx, backupName)
	if err != nil {
		return fmt.Errorf("MongoDB: 检查备份集合失败: %w", err)
	}
	if !backupExists {
		return fmt.Errorf("MongoDB: 备份集合 %q 不存在", backupName)
	}
	targetExists, err := a.tableExists(ctx, originalName)
	if err != nil {
		return fmt.Errorf("MongoDB: 检查恢复目标失败: %w", err)
	}
	if targetExists {
		return fmt.Errorf("MongoDB: 恢复目标集合 %q 已存在，拒绝覆盖；请先显式处理目标集合", originalName)
	}
	if err := a.copyCollection(ctx, backupName, originalName); err != nil {
		// 目标集合可能在前置检查后由其他客户端创建。copyCollection
		// 失败并不能证明目标集合由本次恢复独占创建，因此禁止盲目 Drop。
		// 保留现场供调用方检查，同时保留备份以便安全重试。
		return fmt.Errorf("MongoDB: 恢复失败: %w；目标集合 %q 可能包含部分恢复数据，请检查后再处理；备份集合 %q 仍保留", err, originalName, backupName)
	}
	// 恢复成功也保留备份，清理由调用方通过 DropBackup 显式完成。
	return nil
}

// copyCollection 以有界批次复制文档，并在数据完整写入后重建源集合索引。
func (a *Adapter) copyCollection(ctx context.Context, sourceName, destinationName string) (resultErr error) {
	source := a.databaseHandle().Collection(sourceName)
	destination := a.databaseHandle().Collection(destinationName)
	if err := a.databaseHandle().CreateCollection(ctx, destinationName); err != nil {
		return fmt.Errorf("创建目标集合失败: %w", err)
	}
	cursor, err := source.Find(ctx, bson.D{})
	if err != nil {
		return fmt.Errorf("读取源集合失败: %w", err)
	}
	defer func() {
		if closeErr := closeMongoCursor(cursor); closeErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("关闭源集合游标失败: %w", closeErr))
		}
	}()

	batch := make([]any, 0, mongoCopyBatchSize)
	copied := 0
	for cursor.Next(ctx) {
		var document bson.M
		if err := cursor.Decode(&document); err != nil {
			return fmt.Errorf("解码源文档失败（复制序号 %d；此前完整批次成功写入 %d 个文档）: %w", copied+len(batch)+1, copied, err)
		}
		batch = append(batch, document)
		if len(batch) == mongoCopyBatchSize {
			if _, err := destination.InsertMany(ctx, batch); err != nil {
				return fmt.Errorf("写入目标集合失败（本批复制序号 %d-%d，共 %d 个文档；此前完整批次成功写入 %d 个文档；当前 InsertMany 失败批次可能部分写入，不能据此确认实际写入数）: %w",
					copied+1, copied+len(batch), len(batch), copied, err)
			}
			copied += len(batch)
			batch = batch[:0]
		}
	}
	if err := cursor.Err(); err != nil {
		return fmt.Errorf("遍历源集合失败（此前完整批次成功写入 %d 个文档；当前批次已读取 %d 个文档）: %w", copied, len(batch), err)
	}
	if len(batch) > 0 {
		if _, err := destination.InsertMany(ctx, batch); err != nil {
			return fmt.Errorf("写入目标集合失败（最后一批复制序号 %d-%d，共 %d 个文档；此前完整批次成功写入 %d 个文档；当前 InsertMany 失败批次可能部分写入，不能据此确认实际写入数）: %w",
				copied+1, copied+len(batch), len(batch), copied, err)
		}
		copied += len(batch)
	}
	if err := copyCollectionIndexes(ctx, source, destination); err != nil {
		return fmt.Errorf("重建集合索引失败: %w", err)
	}
	return nil
}

// closeMongoCursor closes server cursors even when the request context has
// already been cancelled, preventing early failures from leaking cursor resources.
func closeMongoCursor(cursor *mongo.Cursor) error {
	if cursor == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return cursor.Close(ctx)
}

func copyCollectionIndexes(ctx context.Context, source, destination *mongo.Collection) (resultErr error) {
	cursor, err := source.Indexes().List(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := closeMongoCursor(cursor); closeErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("关闭索引游标失败: %w", closeErr))
		}
	}()
	models := make([]mongo.IndexModel, 0)
	for cursor.Next(ctx) {
		// bson.D preserves compound-index key order. Decoding through bson.M
		// would turn nested documents into maps and lose that guarantee.
		var index bson.D
		if err := cursor.Decode(&index); err != nil {
			return err
		}
		nameValue, _ := mongoIndexDocumentValue(index, "name")
		name, _ := nameValue.(string)
		if name == "_id_" {
			continue // 每个 MongoDB 集合都会自动创建 _id 索引。
		}
		if err := validateMongoIndexOptions(index); err != nil {
			return fmt.Errorf("索引 %q 包含当前适配器无法无损复制的选项: %w", name, err)
		}
		keysValue, ok := mongoIndexDocumentValue(index, "key")
		if !ok {
			return fmt.Errorf("索引 %q 缺少 key 定义", name)
		}
		keys, ok := keysValue.(bson.D)
		if !ok {
			return fmt.Errorf("索引 %q 的 key 类型为 %T，无法保留复合键顺序", name, keysValue)
		}
		model := mongo.IndexModel{Keys: keys, Options: options.Index().SetName(name)}
		if unique, ok := mongoIndexDocumentValue(index, "unique"); ok {
			if value, valid := unique.(bool); valid {
				model.Options.SetUnique(value)
			}
		}
		if sparse, ok := mongoIndexDocumentValue(index, "sparse"); ok {
			if value, valid := sparse.(bool); valid {
				model.Options.SetSparse(value)
			}
		}
		if hidden, ok := mongoIndexDocumentValue(index, "hidden"); ok {
			if value, valid := hidden.(bool); valid {
				model.Options.Hidden = &value
			}
		}
		if expire, ok := mongoIndexDocumentValue(index, "expireAfterSeconds"); ok {
			if value, valid := expire.(int32); valid {
				model.Options.SetExpireAfterSeconds(value)
			}
		}
		if partial, ok := mongoIndexDocumentValue(index, "partialFilterExpression"); ok {
			model.Options.SetPartialFilterExpression(partial)
		}
		if collationDoc, ok := mongoIndexDocumentValue(index, "collation"); ok {
			raw, marshalErr := bson.Marshal(collationDoc)
			if marshalErr != nil {
				return fmt.Errorf("编码索引 %q 的 collation 失败: %w", name, marshalErr)
			}
			var collation options.Collation
			if unmarshalErr := bson.Unmarshal(raw, &collation); unmarshalErr != nil {
				return fmt.Errorf("解析索引 %q 的 collation 失败: %w", name, unmarshalErr)
			}
			model.Options.SetCollation(&collation)
		}
		models = append(models, model)
	}
	if err := cursor.Err(); err != nil {
		return err
	}
	if len(models) == 0 {
		return nil
	}
	_, err = destination.Indexes().CreateMany(ctx, models)
	return err
}

// validateMongoIndexOptions prevents a backup/restore from silently changing
// index semantics when the server reports options this adapter does not copy.
func validateMongoIndexOptions(index bson.D) error {
	preserved := map[string]struct{}{
		"name": {}, "key": {}, "unique": {}, "sparse": {}, "hidden": {},
		"expireAfterSeconds": {}, "partialFilterExpression": {}, "collation": {},
		"v": {}, "ns": {}, "background": {},
	}
	for _, element := range index {
		if _, ok := preserved[element.Key]; !ok {
			return fmt.Errorf("unsupported index option %q", element.Key)
		}
	}
	return nil
}

// mongoIndexDocumentValue reads a field from an ordered BSON document.
func mongoIndexDocumentValue(document bson.D, key string) (any, bool) {
	for _, element := range document {
		if element.Key == key {
			return element.Value, true
		}
	}
	return nil, false
}
func (a *Adapter) DropBackup(ctx context.Context, backupName string) error {
	release, err := a.operations.Acquire()
	if err != nil {
		return err
	}
	defer release()

	if err := a.databaseHandle().Collection(backupName).Drop(ctx); err != nil {
		return fmt.Errorf("MongoDB: 删除备份集合失败: %w", err)
	}
	return nil
}

func (a *Adapter) GenerateCreateTableDDL(table types.TableSchema) (string, error) {
	// MongoDB 无需建表 DDL，集合在首次写入时自动创建
	return fmt.Sprintf("-- MongoDB: 集合 %s 在首次写入时自动创建", table.Name), nil
}

func (a *Adapter) GenerateDropTableDDL(tableName string) (string, error) {
	// MongoDB 不是 SQL 数据库，返回 drop 命令的 JSON 表示
	// ExecContext 会识别这个格式并执行 collection.Drop()
	return fmt.Sprintf(`{"drop": "%s"}`, tableName), nil
}

func (a *Adapter) ReadData(ctx context.Context, tableName string, offset, limit int) (result []types.Row, resultErr error) {
	release, err := a.operations.Acquire()
	if err != nil {
		return nil, err
	}
	defer release()

	if _, err := pagination.OffsetFetchLimit(offset, limit); err != nil {
		return nil, fmt.Errorf("MongoDB: invalid pagination: %w", err)
	}
	if limit <= 0 {
		return nil, nil
	}
	collection := a.databaseHandle().Collection(tableName)
	opts := options.Find().SetSkip(int64(offset)).SetLimit(int64(limit))
	cursor, err := collection.Find(ctx, bson.D{}, opts)
	if err != nil {
		return nil, fmt.Errorf("MongoDB: 查询数据失败: %w", err)
	}
	defer func() {
		if closeErr := closeMongoCursor(cursor); closeErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("MongoDB: 关闭查询游标失败: %w", closeErr))
		}
	}()

	for cursor.Next(ctx) {
		var doc bson.M
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("MongoDB: 解码数据失败: %w", err)
		}
		row := make(types.Row)
		for k, v := range doc {
			row[k] = normalizeBSONValue(v)
		}
		result = append(result, row)
	}
	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("MongoDB: 遍历数据失败: %w", err)
	}
	return result, nil
}

func (a *Adapter) ReadDataKeyset(ctx context.Context, tableName, keyColumn string, lastKey any, limit int) (result []types.Row, resultErr error) {
	release, err := a.operations.Acquire()
	if err != nil {
		return nil, err
	}
	defer release()

	if limit <= 0 {
		return nil, nil
	}
	collection := a.databaseHandle().Collection(tableName)
	filter := bson.D{}
	if lastKey != nil {
		filter = bson.D{{Key: keyColumn, Value: bson.D{{Key: "$gt", Value: lastKey}}}}
	}
	opts := options.Find().SetSort(bson.D{{Key: keyColumn, Value: 1}}).SetLimit(int64(limit))
	cursor, err := collection.Find(ctx, filter, opts)
	if err != nil {
		return nil, fmt.Errorf("MongoDB: 查询数据失败: %w", err)
	}
	defer func() {
		if closeErr := closeMongoCursor(cursor); closeErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("MongoDB: 关闭查询游标失败: %w", closeErr))
		}
	}()

	for cursor.Next(ctx) {
		var doc bson.M
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("MongoDB: 解码数据失败: %w", err)
		}
		row := make(types.Row)
		for k, v := range doc {
			row[k] = normalizeBSONValue(v)
		}
		result = append(result, row)
	}
	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("MongoDB: 遍历数据失败: %w", err)
	}
	return result, nil
}

func (a *Adapter) WriteData(ctx context.Context, tableName string, columns []string, rows []types.Row) error {
	release, err := a.operations.Acquire()
	if err != nil {
		return err
	}
	defer release()

	if len(rows) == 0 {
		return nil
	}
	collection := a.databaseHandle().Collection(tableName)
	const batchSize = 500
	inserted := 0
	for start := 0; start < len(rows); start += batchSize {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("MongoDB: 写入已取消（已提交 %d/%d 行）: %w", inserted, len(rows), err)
		}
		end := min(start+batchSize, len(rows))
		docs := make([]any, 0, end-start)
		for rowIndex := start; rowIndex < end; rowIndex++ {
			row := rows[rowIndex]
			doc := make(bson.M)
			for _, col := range columns {
				if val, ok := row[col]; ok {
					// _id 列：如果是 24 位 hex 字符串，转回 ObjectID 以保持主键一致性
					if col == "_id" {
						if s, ok := val.(string); ok && len(s) == 24 {
							if oid, err := primitive.ObjectIDFromHex(s); err == nil {
								doc[col] = oid
								continue
							}
						}
					}
					// 尝试将 JSON 字符串还原为嵌套文档（关系型 → MongoDB 场景）
					if s, ok := val.(string); ok && len(s) > 1 && s[0] == '{' {
						var m map[string]any
						if err := json.Unmarshal([]byte(s), &m); err == nil {
							doc[col] = m
							continue
						}
					}
					// 还原 hex 编码的二进制数据
					if s, ok := val.(string); ok && strings.HasPrefix(s, "hex:") {
						if b, err := hex.DecodeString(s[4:]); err == nil {
							doc[col] = b
							continue
						}
					}
					doc[col] = val
				}
			}
			docs = append(docs, doc)
		}
		result, err := collection.InsertMany(ctx, docs)
		if err != nil {
			if result != nil {
				inserted += len(result.InsertedIDs)
			}
			return fmt.Errorf("MongoDB: 写入数据失败（当前批次输入行 %d-%d，至少已确认写入 %d/%d 行；失败批次可能存在部分成功）: %w",
				start+1, end, inserted, len(rows), err)
		}
		inserted += len(docs)
	}
	return nil
}

func (a *Adapter) ExecContext(ctx context.Context, sqlText string) error {
	release, err := a.operations.Acquire()
	if err != nil {
		return err
	}
	defer release()

	// MongoDB 不执行 SQL，支持 db.runCommand() 风格的 JSON 命令
	trimmed := strings.TrimSpace(sqlText)
	// 跳过注释（如 "-- MongoDB: 集合 xxx 在首次写入时自动创建"）
	if strings.HasPrefix(trimmed, "--") || trimmed == "" {
		return nil
	}
	var cmd bson.M
	if err := bson.UnmarshalExtJSON([]byte(trimmed), false, &cmd); err != nil {
		return fmt.Errorf("MongoDB: 无法解析命令: %w", err)
	}
	// 处理 drop 命令：使用 Collection.Drop() 而不是 RunCommand
	if dropName, ok := cmd["drop"].(string); ok {
		return a.databaseHandle().Collection(dropName).Drop(ctx)
	}
	if _, err := a.databaseHandle().RunCommand(ctx, cmd).DecodeBytes(); err != nil {
		return fmt.Errorf("MongoDB: 执行命令失败: %w", err)
	}
	return nil
}

func (a *Adapter) MapType(col types.ColumnMeta) string {
	return typeconv.ToMongoDB(typeconv.Normalize(col.BaseType), col)
}

func (a *Adapter) GetTriggers(ctx context.Context) ([]types.TriggerMeta, error) {
	return nil, nil
}

func (a *Adapter) GetRoutines(ctx context.Context) ([]types.RoutineMeta, error) {
	return nil, nil
}

func (a *Adapter) GenerateTriggerDDL(trigger types.TriggerMeta, targetDialect types.DatabaseType) (string, error) {
	return "", fmt.Errorf("MongoDB: 不支持触发器")
}

func (a *Adapter) GenerateRoutineDDL(routine types.RoutineMeta, targetDialect types.DatabaseType) (string, error) {
	return "", fmt.Errorf("MongoDB: 不支持存储过程")
}

// bsonTypeToSQL 将 BSON 值类型映射为 SQL 类型名
func bsonTypeToSQL(v any) string {
	switch v.(type) {
	case int32:
		return "INT"
	case int64:
		return "BIGINT"
	case float64:
		return "DOUBLE"
	case primitive.Decimal128:
		return "DECIMAL"
	case bool:
		return "BOOLEAN"
	case string:
		return "VARCHAR"
	case primitive.DateTime, time.Time:
		return "DATETIME"
	case primitive.ObjectID:
		return "OBJECTID"
	case bson.M, bson.D:
		return "JSON"
	case []byte:
		return "BLOB"
	default:
		return "TEXT"
	}
}

// normalizeBSONValue 将 BSON 特有类型转为可迁移的通用值。
// 嵌套文档递归转为 map[string]any（Go 原生类型），保留结构化语义：
//   - MongoDB → MongoDB：WriteData 中的 map 可直接被 bson.Marshal 编码为嵌套文档
//   - MongoDB → 关系型：map 被转为 JSON 字符串存储（由 typeconv 处理）
//   - 关系型 → MongoDB：JSON 字符串在 WriteData 中被解析回 map
func normalizeBSONValue(v any) any {
	switch val := v.(type) {
	case primitive.ObjectID:
		return val.Hex()
	case primitive.Decimal128:
		// Decimal128.String preserves the exact decimal representation; do not
		// convert through float64, which would lose significant digits.
		return val.String()
	case bson.M:
		// 递归转换嵌套文档为 map[string]any
		result := make(map[string]any, len(val))
		for k, v := range val {
			result[k] = normalizeBSONValue(v)
		}
		return result
	case bson.D:
		// bson.D 是有序文档，转为 map（丢失顺序但保留数据）
		result := make(map[string]any, len(val))
		for _, e := range val {
			result[e.Key] = normalizeBSONValue(e.Value)
		}
		return result
	case bson.A:
		// BSON 数组转为 []any
		result := make([]any, len(val))
		for i, v := range val {
			result[i] = normalizeBSONValue(v)
		}
		return result
	case primitive.DateTime:
		// BSON Date stores milliseconds; retain the fractional part when
		// converting to the shared row representation.
		return val.Time().Format("2006-01-02 15:04:05.999999999")
	case primitive.Timestamp:
		return fmt.Sprintf("%d:%d", val.T, val.I)
	case time.Time:
		return val.Format("2006-01-02 15:04:05.999999999")
	case []byte:
		// Binary data 转为 hex 字符串
		return fmt.Sprintf("hex:%x", val)
	default:
		return v
	}
}

func schemaColumnNames(schema types.TableSchema) []string {
	var cols []string
	for _, c := range schema.Columns {
		cols = append(cols, c.Name)
	}
	return cols
}

// 引用未使用的函数防止编译器警告
var _ = schemaColumnNames
var _ = strings.TrimSpace
var _ = time.Now
