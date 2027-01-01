package sqlite

import (
	"database/sql"
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	types "dbbridge/pkg"
)

// newTestAdapter 创建内存库适配器并连接
func newTestAdapter(t *testing.T) *Adapter {
	t.Helper()
	a := &Adapter{}
	err := a.Connect(context.Background(), types.ConnectionConfig{Database: ":memory:"})
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

func testSchema() types.TableSchema {
	return types.TableSchema{
		Name: "users",
		Columns: []types.ColumnMeta{
			// 模拟从 MySQL 迁来的异构类型：应映射为 SQLite 类型
			{Name: "id", DataType: "INT UNSIGNED", BaseType: "INT", AutoIncrement: true, IsPrimaryKey: true},
			{Name: "name", DataType: "VARCHAR(128)", BaseType: "VARCHAR", Length: intPtr(128)},
			{Name: "score", DataType: "DECIMAL(10,2)", BaseType: "DECIMAL", Precision: intPtr(10), Scale: intPtr(2)},
			{Name: "active", DataType: "TINYINT(1)", BaseType: "TINYINT"},
			{Name: "created_at", DataType: "DATETIME", BaseType: "DATETIME"},
		},
		Indexes: []types.IndexMeta{
			{Name: "PRIMARY", Columns: []string{"id"}, IsUnique: true, IsPrimary: true},
		},
	}
}

func intPtr(i int) *int { return &i }

// TestEndToEnd 覆盖：DDL 生成(异构类型映射) → 建表 → 写入 → 读取(含 keyset) → 备份 → 恢复
func TestEndToEnd(t *testing.T) {
	ctx := context.Background()
	a := newTestAdapter(t)

	// 1. DDL 生成：验证类型经过 typeconv 映射
	ddl, err := a.GenerateCreateTableDDL(testSchema())
	if err != nil {
		t.Fatalf("生成 DDL 失败: %v", err)
	}
	if !strings.Contains(ddl, `"id" INTEGER`) {
		t.Errorf("id 应映射为 INTEGER, DDL: %s", ddl)
	}
	if !strings.Contains(ddl, `"name" TEXT`) {
		t.Errorf("name 应映射为 TEXT, DDL: %s", ddl)
	}
	if !strings.Contains(ddl, `"score" REAL`) {
		t.Errorf("score 应映射为 REAL, DDL: %s", ddl)
	}
	if strings.Contains(ddl, "INT UNSIGNED") || strings.Contains(ddl, "DECIMAL(10,2)") {
		t.Errorf("异构类型未被映射, DDL: %s", ddl)
	}

	// 2. 建表（DDL 含索引语句，逐条执行）
	for _, stmt := range strings.Split(ddl, ";\n") {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		if err := a.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("执行建表 SQL 失败: %v (SQL: %s)", err, stmt)
		}
	}

	// 3. 写入数据
	rows := make([]types.Row, 0, 10)
	for i := 1; i <= 10; i++ {
		rows = append(rows, types.Row{
			"id": int64(i), "name": "user" + string(rune('0'+i%10)),
			"score": 1.5, "active": int64(1), "created_at": "2026-08-30 12:00:00",
		})
	}
	if err := a.WriteData(ctx, "users", []string{"id", "name", "score", "active", "created_at"}, rows); err != nil {
		t.Fatalf("写入失败: %v", err)
	}

	count, err := a.GetRowCount(ctx, "users")
	if err != nil || count != 10 {
		t.Fatalf("行数 = %d, err = %v, want 10", count, err)
	}

	// 4. keyset 分页：两批读完，且无重复/遗漏
	batch1, err := a.ReadDataKeyset(ctx, "users", "id", nil, 6)
	if err != nil {
		t.Fatalf("keyset 第一批失败: %v", err)
	}
	if len(batch1) != 6 {
		t.Fatalf("第一批应 6 行, got %d", len(batch1))
	}
	lastKey := batch1[len(batch1)-1]["id"]
	batch2, err := a.ReadDataKeyset(ctx, "users", "id", lastKey, 6)
	if err != nil {
		t.Fatalf("keyset 第二批失败: %v", err)
	}
	if len(batch2) != 4 {
		t.Fatalf("第二批应 4 行, got %d", len(batch2))
	}
	if batch1[0]["id"] != int64(1) || batch2[3]["id"] != int64(10) {
		t.Errorf("keyset 顺序错误: first=%v last=%v", batch1[0]["id"], batch2[3]["id"])
	}

	// 5. OFFSET 分页兜底
	offRows, err := a.ReadData(ctx, "users", 8, 5)
	if err != nil {
		t.Fatalf("OFFSET 读取失败: %v", err)
	}
	if len(offRows) != 2 {
		t.Errorf("OFFSET(8,5) 应返回 2 行, got %d", len(offRows))
	}

	// 6. 备份 → 表名变化 → 恢复
	backupName, err := a.BackupTable(ctx, "users")
	if err != nil {
		t.Fatalf("备份失败: %v", err)
	}
	if !strings.HasPrefix(backupName, "_bak_users_") {
		t.Errorf("备份名格式错误: %s", backupName)
	}
	exists, _ := a.TableExists(ctx, "users")
	if exists {
		t.Error("备份后原表应不存在")
	}
	if err := a.RestoreFromBackup(ctx, backupName, "users"); err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	count, _ = a.GetRowCount(ctx, "users")
	if count != 10 {
		t.Errorf("恢复后行数 = %d, want 10", count)
	}

	// 7. 清理备份
	if err := a.DropBackup(ctx, backupName); err != nil {
		t.Fatalf("删除备份失败: %v", err)
	}
}

// TestCancelContext 取消的 context 应让查询快速失败
func TestCancelContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a := newTestAdapter(t)
	_, err := a.GetRowCount(ctx, "users")
	if err == nil {
		t.Error("取消后的查询应返回错误")
	}
}

// TestRowidAliasAutoIncrement 单列 INTEGER PRIMARY KEY 是 rowid 别名，
// GetTableSchema 应标记 AutoIncrement（否则 SQLite→MySQL 丢失自增）
func TestRowidAliasAutoIncrement(t *testing.T) {
	ctx := context.Background()
	a := newTestAdapter(t)

	// ① 列约束写法
	if err := a.ExecContext(ctx,
		`CREATE TABLE t1 (id INTEGER PRIMARY KEY, name TEXT NOT NULL DEFAULT 'x')`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	s1, err := a.GetTableSchema(ctx, "t1")
	if err != nil {
		t.Fatalf("读结构失败: %v", err)
	}
	if !s1.Columns[0].AutoIncrement {
		t.Error("INTEGER PRIMARY KEY 应识别为 AutoIncrement")
	}
	if s1.Columns[0].Nullable {
		t.Error("rowid 别名列应为 NOT NULL")
	}

	// ② 表约束写法（单列 PK 同样是 rowid 别名）
	if err := a.ExecContext(ctx,
		`CREATE TABLE t2 (id INTEGER, code TEXT, PRIMARY KEY (id))`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	s2, err := a.GetTableSchema(ctx, "t2")
	if err != nil {
		t.Fatalf("读结构失败: %v", err)
	}
	if !s2.Columns[0].AutoIncrement {
		t.Error("单列 INTEGER 表约束主键也应识别为 AutoIncrement")
	}

	// ③ 非 INTEGER 主键不是 rowid 别名
	if err := a.ExecContext(ctx,
		`CREATE TABLE t3 (id TEXT PRIMARY KEY, name TEXT)`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	s3, err := a.GetTableSchema(ctx, "t3")
	if err != nil {
		t.Fatalf("读结构失败: %v", err)
	}
	if s3.Columns[0].AutoIncrement {
		t.Error("TEXT PRIMARY KEY 不应标记 AutoIncrement")
	}

	// ④ 复合主键不是 rowid 别名
	if err := a.ExecContext(ctx,
		`CREATE TABLE t4 (sku TEXT, wh TEXT, qty INTEGER, PRIMARY KEY (sku, wh))`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	s4, err := a.GetTableSchema(ctx, "t4")
	if err != nil {
		t.Fatalf("读结构失败: %v", err)
	}
	for _, c := range s4.Columns {
		if c.AutoIncrement {
			t.Errorf("复合主键列 %s 不应标记 AutoIncrement", c.Name)
		}
	}
}

// TestSecondaryIndexesAndTemporalInference 二级索引读取（PRAGMA index_list 5 列兼容）
// 与 TEXT 列时间类型采样推断
func TestSecondaryIndexesAndTemporalInference(t *testing.T) {
	ctx := context.Background()
	a := newTestAdapter(t)

	if err := a.ExecContext(ctx, `CREATE TABLE t (id INTEGER PRIMARY KEY, email TEXT, created_at TEXT, note TEXT)`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	if err := a.ExecContext(ctx, `CREATE UNIQUE INDEX email ON t (email)`); err != nil {
		t.Fatalf("建索引失败: %v", err)
	}
	if err := a.ExecContext(ctx, `INSERT INTO t (email, created_at, note) VALUES ('a@x.com', '2026-08-30 10:00:00', 'text'), ('b@x.com', '2026-08-30 11:00:00', NULL)`); err != nil {
		t.Fatalf("写入失败: %v", err)
	}

	s, err := a.GetTableSchema(ctx, "t")
	if err != nil {
		t.Fatalf("读结构失败: %v", err)
	}

	// 二级索引：应读到 email UNIQUE（列数不匹配曾导致全部静默丢失）
	var foundEmail bool
	for _, idx := range s.Indexes {
		if idx.Name == "email" {
			foundEmail = true
			if !idx.IsUnique {
				t.Error("email 索引应为 UNIQUE")
			}
			if len(idx.Columns) != 1 || idx.Columns[0] != "email" {
				t.Errorf("email 索引列错误: %v", idx.Columns)
			}
		}
	}
	if !foundEmail {
		t.Error("未读到二级索引 email")
	}

	// 时间采样：created_at 全部样本都是 datetime → 推断为 DATETIME；email/note 保持 TEXT
	for _, c := range s.Columns {
		switch c.Name {
		case "created_at":
			if c.BaseType != "DATETIME" {
				t.Errorf("created_at 应推断为 DATETIME, got %s", c.BaseType)
			}
		case "email", "note":
			if c.BaseType != "TEXT" {
				t.Errorf("%s 应保持 TEXT, got %s", c.Name, c.BaseType)
			}
		}
	}
}

func TestRestoreFromBackupRollsBackWhenBackupIsMissing(t *testing.T) {
	ctx := context.Background()
	a := &Adapter{}
	if err := a.Connect(ctx, types.ConnectionConfig{Database: filepath.Join(t.TempDir(), "restore-rollback.db")}); err != nil {
		t.Fatalf("连接 SQLite 测试库失败: %v", err)
	}
	defer a.Close()

	if err := a.ExecContext(ctx, "CREATE TABLE restore_target (id INTEGER PRIMARY KEY, value TEXT NOT NULL)"); err != nil {
		t.Fatalf("创建目标表失败: %v", err)
	}
	if err := a.ExecContext(ctx, "INSERT INTO restore_target VALUES (1, 'must-survive')"); err != nil {
		t.Fatalf("写入目标表失败: %v", err)
	}

	if err := a.RestoreFromBackup(ctx, "_bak_missing_20261229_101112", "restore_target"); err == nil {
		t.Fatal("备份不存在时恢复应失败")
	}
	var value string
	if err := a.db.QueryRowContext(ctx, "SELECT value FROM restore_target WHERE id=1").Scan(&value); err != nil {
		t.Fatalf("恢复失败后目标表不可读取: %v", err)
	}
	if value != "must-survive" {
		t.Fatalf("恢复失败后目标表数据被破坏: %q", value)
	}
	var foreignKeys int
	if err := a.db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatalf("读取外键开关失败: %v", err)
	}
	if foreignKeys != 1 {
		t.Fatalf("恢复失败后外键检查未重新启用: %d", foreignKeys)
	}
}

func TestReadDataPreservesBlobAndGetTriggers(t *testing.T) {
	ctx := context.Background()
	a := newTestAdapter(t)

	if err := a.ExecContext(ctx, `CREATE TABLE binary_data (id INTEGER PRIMARY KEY, payload BLOB NOT NULL)`); err != nil {
		t.Fatalf("创建 BLOB 测试表失败: %v", err)
	}
	want := []byte{0x00, 0xff, 0x80, 0x41}
	if _, err := a.db.ExecContext(ctx, "INSERT INTO binary_data (id, payload) VALUES (?, ?)", 1, want); err != nil {
		t.Fatalf("写入 BLOB 测试数据失败: %v", err)
	}
	if err := a.ExecContext(ctx, `CREATE TRIGGER binary_data_noop AFTER INSERT ON binary_data BEGIN SELECT 1; END`); err != nil {
		t.Fatalf("创建测试触发器失败: %v", err)
	}

	rows, err := a.ReadData(ctx, "binary_data", 0, 10)
	if err != nil {
		t.Fatalf("读取 BLOB 数据失败: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("读取到 %d 行，期望 1 行", len(rows))
	}
	got, ok := rows[0]["payload"].([]byte)
	if !ok {
		t.Fatalf("BLOB 列类型为 %T，期望 []byte", rows[0]["payload"])
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("BLOB 数据不一致: got %v, want %v", got, want)
	}

	triggers, err := a.GetTriggers(ctx)
	if err != nil {
		t.Fatalf("读取触发器失败: %v", err)
	}
	if len(triggers) != 1 || triggers[0].Name != "binary_data_noop" {
		t.Fatalf("触发器读取结果异常: %+v", triggers)
	}
}


func TestWriteDataRejectsInvalidColumnLists(t *testing.T) {
	a := newTestAdapter(t)
	if err := a.ExecContext(context.Background(), "CREATE TABLE write_validation (id INTEGER, value TEXT)"); err != nil {
		t.Fatalf("创建测试表失败: %v", err)
	}
	rows := []types.Row{{"id": int64(1), "value": "one"}}
	for _, tc := range []struct {
		name    string
		columns []string
	}{
		{name: "empty", columns: nil},
		{name: "duplicate", columns: []string{"id", "id"}},
		{name: "blank", columns: []string{"id", " "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := a.WriteData(context.Background(), "write_validation", tc.columns, rows); err == nil {
				t.Fatal("WriteData() error = nil, want invalid column list error")
			}
		})
	}
	count, err := a.GetRowCount(context.Background(), "write_validation")
	if err != nil {
		t.Fatalf("读取测试表行数失败: %v", err)
	}
	if count != 0 {
		t.Fatalf("无效写入后行数 = %d, want 0", count)
	}
}

func TestWriteDataRollsBackEarlierBatchesWhenLaterBatchFails(t *testing.T) {
	ctx := context.Background()
	a := newTestAdapter(t)
	if err := a.ExecContext(ctx, `CREATE TABLE atomic_batch_write (id INTEGER PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		t.Fatalf("创建测试表失败: %v", err)
	}
	if err := a.ExecContext(ctx, `CREATE TRIGGER reject_late_batch BEFORE INSERT ON atomic_batch_write
		WHEN NEW.id = 501 BEGIN SELECT RAISE(ABORT, 'injected second-batch failure'); END`); err != nil {
		t.Fatalf("创建故障注入触发器失败: %v", err)
	}

	rows := make([]types.Row, 501)
	for i := range rows {
		rows[i] = types.Row{"id": int64(i + 1), "value": "value"}
	}
	err := a.WriteData(ctx, "atomic_batch_write", []string{"id", "value"}, rows)
	if err == nil {
		t.Fatal("第二批写入失败时 WriteData() 应返回错误")
	}
	count, countErr := a.GetRowCount(ctx, "atomic_batch_write")
	if countErr != nil {
		t.Fatalf("读取回滚后的行数失败: %v", countErr)
	}
	if count != 0 {
		t.Fatalf("第二批失败后仍残留 %d 行，事务应回滚首批写入", count)
	}
}

func TestConnectReplacesAndClosesPreviousPool(t *testing.T) {
	ctx := context.Background()
	config := types.ConnectionConfig{Database: filepath.Join(t.TempDir(), "lifecycle.db")}
	adapter := &Adapter{}

	if err := adapter.Connect(ctx, config); err != nil {
		t.Fatalf("first Connect() error = %v", err)
	}
	oldDB := adapter.DB()
	if oldDB == nil {
		t.Fatal("first Connect() did not install a pool")
	}

	if err := adapter.Connect(ctx, config); err != nil {
		t.Fatalf("second Connect() error = %v", err)
	}
	if oldDB.PingContext(ctx) != sql.ErrDBClosed {
		t.Fatal("second Connect() should close the previous pool")
	}
	if adapter.DB() == nil {
		t.Fatal("second Connect() did not install a new pool")
	}
	if err := adapter.DB().PingContext(ctx); err != nil {
		t.Fatalf("new pool PingContext() error = %v", err)
	}
	if err := adapter.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
}

func TestFailedConnectPreservesExistingPool(t *testing.T) {
	ctx := context.Background()
	adapter := &Adapter{}
	goodConfig := types.ConnectionConfig{Database: filepath.Join(t.TempDir(), "existing.db")}
	if err := adapter.Connect(ctx, goodConfig); err != nil {
		t.Fatalf("initial Connect() error = %v", err)
	}
	oldDB := adapter.DB()

	badConfig := types.ConnectionConfig{Database: filepath.Join(t.TempDir(), "missing", "database.db")}
	if err := adapter.Connect(ctx, badConfig); err == nil {
		t.Fatal("Connect() with an invalid parent directory should fail")
	}
	if adapter.DB() != oldDB {
		t.Fatal("failed Connect() should preserve the existing pool")
	}
	if err := adapter.DB().PingContext(ctx); err != nil {
		t.Fatalf("existing pool should remain usable after failed Connect(): %v", err)
	}
	if err := adapter.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
}

func TestCloseClearsPoolAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	adapter := &Adapter{}
	if err := adapter.Connect(ctx, types.ConnectionConfig{Database: filepath.Join(t.TempDir(), "close.db")}); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	oldDB := adapter.DB()
	if err := adapter.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if adapter.DB() != nil {
		t.Fatal("Close() should clear the pool reference")
	}
	if err := oldDB.PingContext(ctx); err != sql.ErrDBClosed {
		t.Fatalf("closed pool PingContext() error = %v, want sql.ErrDBClosed", err)
	}
	if err := adapter.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
}
