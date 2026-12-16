//go:build integration

package integration

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	iotdbclient "github.com/apache/iotdb-client-go/v2/client"

	_ "dbbridge/internal/adapter/iotdb"
	_ "dbbridge/internal/adapter/sqlite"
	types "dbbridge/pkg"
)

const (
	iotdbITDatabase = "dbbridge_iotdb_it"
	iotdbITPort     = 16667
)

func iotdbITConfig() types.ConnectionConfig {
	return types.ConnectionConfig{
		Type:     types.IoTDB,
		Host:     "127.0.0.1",
		Port:     iotdbITPort,
		Username: "root",
		Password: "root",
		Database: iotdbITDatabase,
	}
}

// seedIoTDBTableModel 用官方客户端准备表模型测试数据，覆盖自定义时间列、多 TAG、
// 同一时间跨设备、NULL 字段、NULL TAG、字符串引号/反斜杠等容易出错的边界。
func seedIoTDBTableModel(t *testing.T) {
	t.Helper()
	session, err := iotdbclient.NewTableSession(&iotdbclient.Config{
		Host:     "127.0.0.1",
		Port:     strconv.Itoa(iotdbITPort),
		UserName: "root",
		Password: "root",
		TimeZone: "UTC",
	}, false, 10000)
	if err != nil {
		t.Fatalf("连接 IoTDB 测试实例失败（请先启动 scripts/integration-env.ps1 或端口 16667 的 IoTDB）：%v", err)
	}
	defer func() { _ = session.Close() }()

	exec := func(sql string) {
		t.Helper()
		if err := session.ExecuteNonQueryStatement(sql); err != nil {
			t.Fatalf("IoTDB 初始化失败: %v\nSQL: %s", err, sql)
		}
	}
	exec("DROP DATABASE IF EXISTS " + iotdbITDatabase)
	exec("CREATE DATABASE " + iotdbITDatabase)
	exec("USE " + iotdbITDatabase)

	exec(`CREATE TABLE "events" (
		"event_ts" TIMESTAMP TIME,
		"site" STRING TAG,
		"device" STRING TAG,
		"model" STRING ATTRIBUTE,
		"temp" FLOAT FIELD,
		"hum" DOUBLE FIELD,
		"ok" BOOLEAN FIELD,
		"note" TEXT FIELD,
		"raw" BLOB FIELD,
		"day" DATE FIELD
	)`)
	for _, sql := range []string{
		`INSERT INTO "events" ("event_ts", "site", "device", "model", "temp", "hum", "ok", "note", "raw", "day") VALUES
			('2024-11-26T13:37:00.123Z', 'Beijing', 'd1', 'A', 90.5, 35.1, true, 'hello', X'0102', '2024-11-26')`,
		`INSERT INTO "events" ("event_ts", "site", "device", "model", "temp", "hum", "ok", "note", "raw", "day") VALUES
			('2024-11-26T13:37:00.123Z', 'Beijing', 'd2', null, null, null, false, null, null, null)`,
		`INSERT INTO "events" ("event_ts", "site", "device", "model", "temp", "hum", "ok", "note", "raw", "day") VALUES
			('2024-11-26T13:37:00.123Z', 'Shanghai', 'd1', 'B', 1.25, 2.5, null, 'o''reilly', null, null)`,
		`INSERT INTO "events" ("event_ts", "site", "device", "model", "temp", "hum", "ok", "note", "raw", "day") VALUES
			('2024-11-27T13:37:00.123Z', 'O''Reilly', 'd3', null, 12.5, null, true, null, X'00', '2024-11-27')`,
		`INSERT INTO "events" ("event_ts", "site", "device", "model", "temp", "hum", "ok", "note", "raw", "day") VALUES
			('2024-11-27T13:37:00.123Z', 'A\B', 'd4', 'C', 3.5, 4.5, false, 'back\slash', null, null)`,
	} {
		exec(sql)
	}

	exec(`CREATE TABLE "simple" ("ts" TIMESTAMP TIME, "v" INT64 FIELD)`)
	exec(`INSERT INTO "simple" ("ts", "v") VALUES ('2024-11-01T00:00:00Z', 10)`)
	exec(`INSERT INTO "simple" ("ts", "v") VALUES ('2024-11-01T00:00:01Z', 20)`)

	exec(`CREATE TABLE "nullable_tags" ("ts" TIMESTAMP TIME, "site" STRING TAG, "v" FLOAT FIELD)`)
	exec(`INSERT INTO "nullable_tags" ("ts", "site", "v") VALUES ('2024-11-01T00:00:00Z', null, 1.0)`)
	exec(`INSERT INTO "nullable_tags" ("ts", "site", "v") VALUES ('2024-11-01T00:00:01Z', 'x', 2.0)`)
}

// TestIoTDBTableModelSourceToSQLite 验证 IoTDB 2.0 表模型作为只读源库：
// 元数据、单列游标、OFFSET、NULL TAG 拒绝，以及经 orchestrator 用复合游标迁移到 SQLite。
func TestIoTDBTableModelSourceToSQLite(t *testing.T) {
	ctx := context.Background()
	seedIoTDBTableModel(t)

	adapter := types.NewAdapter(types.IoTDB)
	if adapter == nil {
		t.Fatal("IoTDB 适配器未注册")
	}
	if err := adapter.Connect(ctx, iotdbITConfig()); err != nil {
		t.Fatalf("连接 IoTDB 失败: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })

	// 不存在的 database 必须在连接阶段失败（官方客户端允许在空库名下完成会话打开）。
	badConfig := iotdbITConfig()
	badConfig.Database = "dbbridge_iotdb_missing"
	badAdapter := types.NewAdapter(types.IoTDB)
	if err := badAdapter.Connect(ctx, badConfig); err == nil {
		t.Fatal("不存在的 IoTDB database 应导致 Connect 失败")
	} else if !strings.Contains(err.Error(), "连接失败") {
		t.Fatalf("缺少 database 的错误信息不明确: %v", err)
	}
	_ = badAdapter.Close()

	version, err := adapter.GetVersion(ctx)
	if err != nil {
		t.Fatalf("GetVersion 失败: %v", err)
	}
	if !strings.HasPrefix(version, "IoTDB 2.") {
		t.Fatalf("版本信息不符合预期: %q", version)
	}

	tables, err := adapter.GetTables(ctx)
	if err != nil {
		t.Fatalf("GetTables 失败: %v", err)
	}
	names := make(map[string]bool)
	for _, table := range tables {
		names[table.Name] = true
	}
	for _, want := range []string{"events", "simple", "nullable_tags"} {
		if !names[want] {
			t.Fatalf("GetTables 缺少 %s，实际: %v", want, tables)
		}
	}

	schema, err := adapter.GetTableSchema(ctx, "events")
	if err != nil {
		t.Fatalf("GetTableSchema 失败: %v", err)
	}
	if len(schema.Indexes) != 1 || strings.Join(schema.Indexes[0].Columns, ",") != "event_ts,site,device" {
		t.Fatalf("复合主键不符合预期: %+v", schema.Indexes)
	}

	// OFFSET 兜底读取路径。
	offsetRows, err := adapter.ReadData(ctx, "simple", 1, 1)
	if err != nil {
		t.Fatalf("ReadData(OFFSET) 失败: %v", err)
	}
	if len(offsetRows) != 1 || offsetRows[0]["v"] != int64(20) {
		t.Fatalf("OFFSET 读取结果不正确: %+v", offsetRows)
	}

	// 无 TAG 表的单列时间游标。
	first, err := adapter.ReadData(ctx, "simple", 0, 1)
	if err != nil {
		t.Fatalf("读取首个时间点失败: %v", err)
	}
	firstTime, ok := first[0]["ts"].(time.Time)
	if !ok {
		t.Fatalf("时间列类型不是 time.Time: %T", first[0]["ts"])
	}
	next, err := adapter.ReadDataKeyset(ctx, "simple", "ts", firstTime, 1)
	if err != nil {
		t.Fatalf("ReadDataKeyset 失败: %v", err)
	}
	if len(next) != 1 {
		t.Fatalf("ReadDataKeyset 期望 1 行，实际 %d", len(next))
	}
	nextTime, ok := next[0]["ts"].(time.Time)
	if !ok || !nextTime.After(firstTime) {
		t.Fatalf("keyset 下一行时间不正确: %#v", next[0]["ts"])
	}

	// IoTDB 物理上允许空 TAG，但适配器必须显式拒绝，不能向目标主键写空值。
	if _, err := adapter.ReadData(ctx, "nullable_tags", 0, 10); err == nil {
		t.Fatal("含 NULL TAG 的表应读取失败")
	} else if !strings.Contains(err.Error(), "NULL") || !strings.Contains(err.Error(), "site") {
		t.Fatalf("NULL TAG 错误信息不明确: %v", err)
	}

	// 连接池并发：接口约定适配器可安全并发使用。
	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := adapter.ReadData(context.Background(), "events", 0, 2)
			errCh <- err
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("并发读取 IoTDB 失败: %v", err)
		}
	}

	// 经生产编排器迁移（批量 2，覆盖复合游标翻页）；目标用 SQLite 做值核对。
	target := types.ConnectionConfig{Type: types.SQLite, Database: filepath.Join(t.TempDir(), "iotdb-target.db")}
	runMigration(t, iotdbITConfig(), target, []string{"events"}, func(c *types.MigrationConfig) {
		c.BatchSize = 2
	})

	raw := openRaw(t, "sqlite", target.Database)
	raw.mustEqual("events 行数", 5, raw.countRows("events"))
	raw.mustEqual("带单引号 TAG 的行数", 1,
		raw.count("SELECT COUNT(*) FROM events WHERE site = ? AND device = ?", "O'Reilly", "d3"))
	raw.mustEqual("带反斜杠 TAG 的行数", 1,
		raw.count("SELECT COUNT(*) FROM events WHERE site = ? AND device = ?", `A\B`, "d4"))

	var storedTS string
	if err := raw.db.QueryRow(`SELECT event_ts FROM events WHERE site = 'Beijing' AND device = 'd1'`).Scan(&storedTS); err != nil {
		t.Fatalf("读取目标时间列失败: %v", err)
	}
	wantTS := time.Date(2024, 11, 26, 13, 37, 0, 123_000_000, time.UTC).
		In(time.Local).Format("2006-01-02 15:04:05.999999")
	if storedTS != wantTS {
		t.Fatalf("目标时间值 = %q，期望 %q", storedTS, wantTS)
	}

	raw.mustEqual("同时间跨设备行数", 3,
		raw.count("SELECT COUNT(*) FROM events WHERE device IN ('d1','d2') AND site IN ('Beijing','Shanghai')"))
}
