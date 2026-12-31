//go:build integration

package integration

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	iotdbclient "github.com/apache/iotdb-client-go/v2/client"

	_ "dbbridge/internal/adapter/iotdb"
	_ "dbbridge/internal/adapter/mysql"
	_ "dbbridge/internal/adapter/sqlite"
	"dbbridge/internal/orchestrator"
	"dbbridge/internal/service"
	types "dbbridge/pkg"
)

const (
	iotdbITDatabase       = "dbbridge_iotdb_it"
	iotdbTargetITDatabase = "dbbridge_iotdb_target_it"
	iotdbITPort           = 16667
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

	// 复现复合游标漏 NULL TAG：同时间非空 TAG 后紧跟空 TAG，再接下一时间。
	exec(`CREATE TABLE "pagetest" ("ts" TIMESTAMP TIME, "site" STRING TAG, "v" INT32 FIELD)`)
	exec(`INSERT INTO "pagetest" ("ts", "site", "v") VALUES ('2024-11-01T00:00:00.123Z', 'a', 1)`)
	exec(`INSERT INTO "pagetest" ("ts", "site", "v") VALUES ('2024-11-01T00:00:00.123Z', null, 2)`)
	exec(`INSERT INTO "pagetest" ("ts", "site", "v") VALUES ('2024-11-01T00:00:00.124Z', 'b', 3)`)

	// MySQL 目标时间精度回归：毫秒时间列及"存在同名目标表"的 DataOnly 校验。
	exec(`CREATE TABLE "iotdb_precision_one" ("ts" TIMESTAMP TIME, "site" STRING TAG, "v" INT32 FIELD)`)
	exec(`INSERT INTO "iotdb_precision_one" ("ts", "site", "v") VALUES ('2024-11-01T00:00:00.123Z', 'a', 1)`)
	exec(`CREATE TABLE "iotdb_precision_two" ("ts" TIMESTAMP TIME, "site" STRING TAG, "v" INT32 FIELD)`)
	exec(`INSERT INTO "iotdb_precision_two" ("ts", "site", "v") VALUES ('2024-11-01T00:00:00.123Z', 'a', 1)`)
	exec(`INSERT INTO "iotdb_precision_two" ("ts", "site", "v") VALUES ('2024-11-01T00:00:00.124Z', 'a', 2)`)
	exec(`CREATE TABLE "iotdb_precision_existing" ("ts" TIMESTAMP TIME, "site" STRING TAG, "v" INT32 FIELD)`)
	exec(`INSERT INTO "iotdb_precision_existing" ("ts", "site", "v") VALUES ('2024-11-01T00:00:00.123Z', 'a', 1)`)
	exec(`CREATE TABLE "iotdb_precision_existing_ok" ("ts" TIMESTAMP TIME, "site" STRING TAG, "v" INT32 FIELD)`)
	exec(`INSERT INTO "iotdb_precision_existing_ok" ("ts", "site", "v") VALUES ('2024-11-01T00:00:00.123Z', 'a', 1)`)
}

// TestIoTDBTableModelSourceToSQLite 验证 IoTDB 2.0 表模型作为迁移源库：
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
	for _, col := range schema.Columns {
		if col.Name == "event_ts" {
			if col.TimePrecision == nil || *col.TimePrecision != 3 {
				t.Fatalf("IoTDB 默认毫秒精度应映射到源列 TimePrecision=3，实际 %v", col.TimePrecision)
			}
		}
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

// TestIoTDBTableModelNullTagPagination 锁定复合游标与 NULL TAG 的交互：
// 空 TAG 落在同一时间的非空 TAG 之后时，逐页读取和编排器迁移都必须报错，不能静默漏行。
func TestIoTDBTableModelNullTagPagination(t *testing.T) {
	ctx := context.Background()
	seedIoTDBTableModel(t)
	adapter := connectIoTDBTestAdapter(t)

	assertNullTagError := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("含 NULL TAG 的读取/迁移应失败")
		}
		for _, want := range []string{"pagetest", "site", "NULL"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("错误信息缺少 %q: %v", want, err)
			}
		}
	}

	// 整页/OFFSET 读取本来就会读到空 TAG。
	_, err := adapter.ReadData(ctx, "pagetest", 0, 10)
	assertNullTagError(t, err)

	// 复合主键游标：即使每页只取 1 行，第二页也必须读到空 TAG 行并报错。
	keys := []string{"ts", "site"}
	composite, ok := adapter.(types.CompositeKeysetReader)
	if !ok {
		t.Fatal("IoTDB 适配器未实现 CompositeKeysetReader")
	}
	if _, err := composite.ReadDataKeysetComposite(ctx, "pagetest", keys, nil, 10); err == nil {
		t.Fatal("整页复合游标读取应读空 TAG 并失败")
	} else {
		assertNullTagError(t, err)
	}
	first, err := composite.ReadDataKeysetComposite(ctx, "pagetest", keys, nil, 1)
	if err != nil {
		t.Fatalf("复合游标首页应成功返回非空 TAG 行: %v", err)
	}
	if len(first) != 1 || first[0]["site"] != "a" {
		t.Fatalf("复合游标首页不符合预期: %+v", first)
	}
	lastKeys := []any{first[0]["ts"], first[0]["site"]}
	if _, err := composite.ReadDataKeysetComposite(ctx, "pagetest", keys, lastKeys, 1); err == nil {
		t.Fatal("复合游标第二页应读到空 TAG 行并失败")
	} else {
		assertNullTagError(t, err)
	}

	// 编排器迁移的批量大小不能改变结果：1/2/整页都应在写入任何目标行前失败。
	for _, batch := range []int{1, 2, 10} {
		t.Run(fmt.Sprintf("batch-%d", batch), func(t *testing.T) {
			target := types.ConnectionConfig{Type: types.SQLite, Database: filepath.Join(t.TempDir(), "nulltag.db")}
			report, err := runIoTDBMigrationRaw(iotdbITConfig(), target, []string{"pagetest"}, func(c *types.MigrationConfig) {
				c.BatchSize = batch
			})
			if err == nil {
				t.Fatalf("批量 %d 迁移含 NULL TAG 的表应失败，report=%+v", batch, report)
			}
			assertNullTagError(t, err)
			raw := openRaw(t, "sqlite", target.Database)
			raw.mustZero("源表预检失败时不应创建目标表",
				raw.count("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='pagetest'"))
		})
	}
}

// TestIoTDBTableModelMySQLTimePrecision 覆盖毫秒时间的 MySQL 目标 DDL 与已有目标表的精度校验。
func TestIoTDBTableModelMySQLTimePrecision(t *testing.T) {
	seedIoTDBTableModel(t)
	mysql := mysqlRaw(t, "dbbridge")
	for _, table := range []string{
		"iotdb_precision_one", "iotdb_precision_two",
		"iotdb_precision_existing", "iotdb_precision_existing_ok",
	} {
		mysql.exec("DROP TABLE IF EXISTS " + table)
	}
	target := mysqlTargetCfg("dbbridge")

	// 两张新目标表：第一张验证单行毫秒精度；第二张验证同 TAG 下 .123/.124 不会主键冲突。
	runMigration(t, iotdbITConfig(), target,
		[]string{"iotdb_precision_one", "iotdb_precision_two"},
		func(c *types.MigrationConfig) { c.BatchSize = 2 })
	mysql.mustEqual("毫秒表行数", 1, mysql.countRows("iotdb_precision_one"))
	mysql.mustEqual("时间列小数秒精度", 1, mysql.count(
		`SELECT COUNT(*) FROM information_schema.COLUMNS
		 WHERE TABLE_SCHEMA = 'dbbridge' AND TABLE_NAME = 'iotdb_precision_one'
		   AND COLUMN_NAME = 'ts' AND DATETIME_PRECISION = 3`))
	var one int64
	if err := mysql.db.QueryRow(`SELECT MICROSECOND(ts) FROM iotdb_precision_one`).Scan(&one); err != nil {
		t.Fatalf("读取单行毫秒失败: %v", err)
	}
	if one != 123000 {
		t.Fatalf("MICROSECOND(ts) = %d, want 123000", one)
	}

	mysql.mustEqual("两行表行数", 2, mysql.countRows("iotdb_precision_two"))
	rows, err := mysql.db.Query(`SELECT MICROSECOND(ts) FROM iotdb_precision_two ORDER BY ts`)
	if err != nil {
		t.Fatalf("读取两行毫秒失败: %v", err)
	}
	defer rows.Close()
	var got []int64
	for rows.Next() {
		var us int64
		if err := rows.Scan(&us); err != nil {
			t.Fatalf("扫描 MICROSECOND 失败: %v", err)
		}
		got = append(got, us)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 MICROSECOND 失败: %v", err)
	}
	if len(got) != 2 || got[0] != 123000 || got[1] != 124000 {
		t.Fatalf("两行毫秒 = %v, want [123000 124000]", got)
	}

	// 目标已有表精度不足：DataOnly 写入前必须拒绝，且目标不能出现半写入数据。
	mysql.exec(`CREATE TABLE iotdb_precision_existing (
		ts TIMESTAMP NOT NULL,
		site VARCHAR(255) NOT NULL,
		v INT NULL,
		PRIMARY KEY (ts, site)
	)`)
	report, err := runIoTDBMigrationRaw(iotdbITConfig(), target, []string{"iotdb_precision_existing"}, func(c *types.MigrationConfig) {
		c.DataOnly = true
		c.BatchSize = 1
	})
	if err == nil {
		t.Fatalf("目标 TIMESTAMP(0) 精度不足时应拒绝写入，report=%+v", report)
	}
	if !strings.Contains(err.Error(), "精度") || !strings.Contains(err.Error(), "iotdb_precision_existing") || !strings.Contains(err.Error(), "ts") {
		t.Fatalf("目标精度不足的错误信息不完整: %v", err)
	}
	mysql.mustEqual("精度不足时未写入数据", 0, mysql.countRows("iotdb_precision_existing"))

	// 目标已有表精度足够：DataOnly 应通过并保持毫秒值。
	mysql.exec(`CREATE TABLE iotdb_precision_existing_ok (
		ts TIMESTAMP(3) NOT NULL,
		site VARCHAR(255) NOT NULL,
		v INT NULL,
		PRIMARY KEY (ts, site)
	)`)
	runMigration(t, iotdbITConfig(), target, []string{"iotdb_precision_existing_ok"}, func(c *types.MigrationConfig) {
		c.DataOnly = true
		c.BatchSize = 1
	})
	mysql.mustEqual("精度足够时 DataOnly 行数", 1, mysql.countRows("iotdb_precision_existing_ok"))
	if err := mysql.db.QueryRow(`SELECT MICROSECOND(ts) FROM iotdb_precision_existing_ok`).Scan(&one); err != nil {
		t.Fatalf("读取已有表毫秒失败: %v", err)
	}
	if one != 123000 {
		t.Fatalf("已有表 MICROSECOND(ts) = %d, want 123000", one)
	}
}

// TestIoTDBTableModelTargetFromIoTDB 验证 IoTDB 作为迁移目标：结构映射、批量写入与时间/标签语义。
func TestIoTDBTableModelTargetFromIoTDB(t *testing.T) {
	ctx := context.Background()
	seedIoTDBTableModel(t)
	prepareIoTDBTestDatabase(t, iotdbTargetITDatabase)

	targetConfig := iotdbITConfig()
	targetConfig.Database = iotdbTargetITDatabase
	runMigration(t, iotdbITConfig(), targetConfig, []string{"events"}, func(c *types.MigrationConfig) {
		c.BatchSize = 2
	})

	target := connectIoTDBAdapter(t, targetConfig)
	schema, err := target.GetTableSchema(ctx, "events")
	if err != nil {
		t.Fatalf("读取目标表结构失败: %v", err)
	}
	if len(schema.Indexes) != 1 || strings.Join(schema.Indexes[0].Columns, ",") != "event_ts,site,device" {
		t.Fatalf("目标复合主键不符合预期: %+v", schema.Indexes)
	}
	byName := map[string]types.ColumnMeta{}
	for _, col := range schema.Columns {
		byName[col.Name] = col
	}
	wantPrimary := map[string]bool{"event_ts": true, "site": true, "device": true}
	for name, col := range byName {
		if col.IsPrimaryKey != wantPrimary[name] {
			t.Errorf("目标列 %s 主键标记 = %v, want %v", name, col.IsPrimaryKey, wantPrimary[name])
		}
	}
	if !strings.EqualFold(byName["event_ts"].BaseType, "TIMESTAMP") ||
		byName["event_ts"].TimePrecision == nil || *byName["event_ts"].TimePrecision != 3 {
		t.Fatalf("目标 TIME 列元数据异常: %+v", byName["event_ts"])
	}
	if !strings.EqualFold(byName["site"].BaseType, "VARCHAR") || !strings.EqualFold(byName["device"].BaseType, "VARCHAR") {
		t.Fatalf("目标 TAG 列类型异常: site=%+v device=%+v", byName["site"], byName["device"])
	}
	if !strings.EqualFold(byName["model"].BaseType, "TEXT") || !strings.EqualFold(byName["raw"].BaseType, "BLOB") ||
		!strings.EqualFold(byName["day"].BaseType, "DATE") {
		t.Fatalf("目标 FIELD 列类型异常: model=%+v raw=%+v day=%+v", byName["model"], byName["raw"], byName["day"])
	}

	count, err := target.GetRowCount(ctx, "events")
	if err != nil {
		t.Fatalf("目标行数读取失败: %v", err)
	}
	if count != 5 {
		t.Fatalf("目标行数 = %d, want 5", count)
	}
	rows, err := target.ReadData(ctx, "events", 0, 20)
	if err != nil {
		t.Fatalf("目标数据读取失败: %v", err)
	}
	if len(rows) != 5 {
		t.Fatalf("目标读取行数 = %d, want 5", len(rows))
	}
	findRow := func(site, device string) types.Row {
		t.Helper()
		for _, row := range rows {
			if row["site"] == site && row["device"] == device {
				return row
			}
		}
		t.Fatalf("目标表缺少 site=%q device=%q 的行", site, device)
		return nil
	}
	row := findRow("Beijing", "d1")
	wantTS := time.Date(2024, 11, 26, 13, 37, 0, 123_000_000, time.UTC)
	if got, ok := row["event_ts"].(time.Time); !ok || !got.Equal(wantTS) {
		t.Fatalf("目标 event_ts = %#v, want %v", row["event_ts"], wantTS)
	}
	if got, ok := row["day"].(time.Time); !ok || got.Format("2006-01-02") != "2024-11-26" {
		t.Fatalf("目标 day = %#v, want 2024-11-26", row["day"])
	}
	if row["note"] != "hello" || string(row["raw"].([]byte)) != string([]byte{1, 2}) {
		t.Fatalf("目标字段值异常: note=%#v raw=%#v", row["note"], row["raw"])
	}
	if row := findRow("A\\B", "d4"); row["note"] != `back\slash` {
		t.Fatalf("目标字符串转义异常: note=%#v", row["note"])
	}
	if row := findRow("O'Reilly", "d3"); row["day"] == nil || row["raw"] == nil {
		t.Fatalf("目标 NULL 字段丢失: %#v", row)
	}

	// 在源表追加一行，使备份表与新目标表的数据可以区分。
	execIoTDBTestSQL(t, iotdbITConfig(), `INSERT INTO "events"
		("event_ts", "site", "device", "model", "temp", "hum", "ok", "note", "raw", "day")
		VALUES ('2024-11-27T13:37:00.123Z', 'Extra', 'd5', 'D', 5.5, 6.5, true, 'extra', X'0304', '2024-11-27')`)

	// 备份路径：目标表已存在时重新迁移，默认的备份策略会先复制旧表再写入新表。
	report := runMigration(t, iotdbITConfig(), targetConfig, []string{"events"}, func(c *types.MigrationConfig) {
		c.BatchSize = 2
		c.BackupBefore = true
	})
	if len(report.Backups) != 1 {
		t.Fatalf("备份记录数量 = %d, want 1", len(report.Backups))
	}
	backupName := report.Backups[0].BackupTable
	if !strings.HasPrefix(backupName, "_bak_events_") {
		t.Fatalf("备份表名格式异常: %s", backupName)
	}
	if ok, err := target.TableExists(ctx, backupName); err != nil || !ok {
		t.Fatalf("备份表 %s 不存在: %v", backupName, err)
	}
	backupRows, err := target.GetRowCount(ctx, backupName)
	if err != nil {
		t.Fatalf("备份表行数读取失败: %v", err)
	}
	if backupRows != 5 {
		t.Fatalf("备份表行数 = %d, want 5", backupRows)
	}
	newCount, err := target.GetRowCount(ctx, "events")
	if err != nil {
		t.Fatalf("重新迁移后目标行数读取失败: %v", err)
	}
	if newCount != 6 {
		t.Fatalf("重新迁移后目标行数 = %d, want 6", newCount)
	}

	// 恢复备份应回到追加源行之前的 5 行数据，并能清理备份表。
	backupService := service.NewBackupService()
	if _, err := backupService.RestoreTable(ctx, targetConfig, backupName); err != nil {
		t.Fatalf("从备份恢复失败: %v", err)
	}
	restored, err := target.ReadData(ctx, "events", 0, 20)
	if err != nil {
		t.Fatalf("恢复后读取目标表失败: %v", err)
	}
	if len(restored) != 5 {
		t.Fatalf("恢复后目标行数 = %d, want 5", len(restored))
	}
	for _, row := range restored {
		if row["site"] == "Extra" {
			t.Fatalf("恢复后仍存在备份生成后的源数据: %#v", row)
		}
	}
	if err := backupService.DeleteBackup(ctx, targetConfig, backupName); err != nil {
		t.Fatalf("删除备份表失败: %v", err)
	}
	if exists, err := target.TableExists(ctx, backupName); err != nil || exists {
		t.Fatalf("备份表 %s 清理后仍存在: %v", backupName, err)
	}
}

// TestIoTDBTableModelTargetFromSQLite 验证关系型源表的字符串时间、整数主键转 TAG 与字段写入。
func TestIoTDBTableModelTargetFromSQLite(t *testing.T) {
	ctx := context.Background()
	prepareIoTDBTestDatabase(t, iotdbTargetITDatabase)

	sourcePath := filepath.Join(t.TempDir(), "source.db")
	sourceRaw := openRaw(t, "sqlite", sourcePath)
	sourceRaw.exec(`CREATE TABLE "tag_events" (
		"event_ts" DATETIME NOT NULL,
		"site_id" INTEGER NOT NULL,
		"v" INTEGER,
		"note" TEXT,
		PRIMARY KEY ("event_ts", "site_id")
	)`)
	sourceRaw.exec(`INSERT INTO "tag_events" ("event_ts","site_id","v","note") VALUES
		('2024-11-01 00:00:00.123', 123, 1, 'O''Reilly'),
		('2024-11-01 00:00:00.123', 456, 2, 'back\slash'),
		('2024-11-01 00:00:00.124', 123, 3, NULL)`)

	sourceConfig := types.ConnectionConfig{Type: types.SQLite, Database: sourcePath}
	targetConfig := iotdbITConfig()
	targetConfig.Database = iotdbTargetITDatabase
	runMigration(t, sourceConfig, targetConfig, []string{"tag_events"}, func(c *types.MigrationConfig) {
		c.BatchSize = 2
	})

	target := connectIoTDBAdapter(t, targetConfig)
	schema, err := target.GetTableSchema(ctx, "tag_events")
	if err != nil {
		t.Fatalf("读取目标表结构失败: %v", err)
	}
	byName := map[string]types.ColumnMeta{}
	for _, col := range schema.Columns {
		byName[col.Name] = col
	}
	if !byName["event_ts"].IsPrimaryKey || !strings.EqualFold(byName["event_ts"].BaseType, "TIMESTAMP") {
		t.Fatalf("event_ts 目标列异常: %+v", byName["event_ts"])
	}
	if !byName["site_id"].IsPrimaryKey || !strings.EqualFold(byName["site_id"].BaseType, "VARCHAR") ||
		!strings.EqualFold(byName["site_id"].DataType, "STRING") {
		t.Fatalf("整数主键应转为 STRING TAG，实际: %+v", byName["site_id"])
	}
	if byName["v"].IsPrimaryKey || !strings.EqualFold(byName["v"].BaseType, "INT") {
		t.Fatalf("普通字段映射异常: %+v", byName["v"])
	}

	count, err := target.GetRowCount(ctx, "tag_events")
	if err != nil {
		t.Fatalf("目标行数读取失败: %v", err)
	}
	if count != 3 {
		t.Fatalf("目标行数 = %d, want 3", count)
	}
	rows, err := target.ReadData(ctx, "tag_events", 0, 10)
	if err != nil {
		t.Fatalf("目标数据读取失败: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("目标读取行数 = %d, want 3", len(rows))
	}
	for _, row := range rows {
		if _, ok := row["site_id"].(string); !ok {
			t.Fatalf("site_id 应读为 STRING，实际 %#v", row["site_id"])
		}
	}
	wantTS := func(ms int) time.Time {
		return time.Date(2024, 11, 1, 0, 0, 0, ms*1_000_000, time.UTC)
	}
	for _, tc := range []struct {
		siteID string
		ts     time.Time
		note   any
		v      int32
	}{
		{"123", wantTS(123), "O'Reilly", 1},
		{"456", wantTS(123), `back\slash`, 2},
		{"123", wantTS(124), nil, 3},
	} {
		var row types.Row
		for _, candidate := range rows {
			ts, _ := candidate["event_ts"].(time.Time)
			if candidate["site_id"] == tc.siteID && ts.Equal(tc.ts) {
				row = candidate
				break
			}
		}
		if row == nil {
			t.Fatalf("目标表缺少 site_id=%s ts=%s 的行", tc.siteID, tc.ts)
		}
		if row["note"] != tc.note {
			t.Fatalf("site_id=%s note = %#v, want %#v", tc.siteID, row["note"], tc.note)
		}
		if got, ok := row["v"].(int32); ok && got != tc.v {
			t.Fatalf("site_id=%s v = %d, want %d", tc.siteID, got, tc.v)
		}
	}
}

// TestIoTDBTableModelTargetDataOnly 验证预建 IoTDB 表的仅数据写入（含 ATTRIBUTE 类别）。
func TestIoTDBTableModelTargetDataOnly(t *testing.T) {
	ctx := context.Background()
	prepareIoTDBTestDatabase(t, iotdbTargetITDatabase)
	targetConfig := iotdbITConfig()
	targetConfig.Database = iotdbTargetITDatabase
	target := connectIoTDBAdapter(t, targetConfig)
	if err := target.ExecContext(ctx, `CREATE TABLE "attr_events" (
		"ts" TIMESTAMP TIME,
		"site_id" STRING TAG,
		"model" STRING ATTRIBUTE,
		"v" INT32 FIELD
	)`); err != nil {
		t.Fatalf("预建 IoTDB 目标表失败: %v", err)
	}

	sourcePath := filepath.Join(t.TempDir(), "dataonly.db")
	sourceRaw := openRaw(t, "sqlite", sourcePath)
	sourceRaw.exec(`CREATE TABLE "attr_events" (
		"ts" DATETIME NOT NULL,
		"site_id" INTEGER NOT NULL,
		"model" TEXT,
		"v" INTEGER,
		PRIMARY KEY ("ts", "site_id")
	)`)
	sourceRaw.exec(`INSERT INTO "attr_events" ("ts","site_id","model","v") VALUES
		('2024-11-01 00:00:00.123', 123, 'A', 1),
		('2024-11-01 00:00:00.123', 456, NULL, 2)`)

	sourceConfig := types.ConnectionConfig{Type: types.SQLite, Database: sourcePath}
	runMigration(t, sourceConfig, targetConfig, []string{"attr_events"}, func(c *types.MigrationConfig) {
		c.DataOnly = true
		c.BatchSize = 1
	})
	count, err := target.GetRowCount(ctx, "attr_events")
	if err != nil {
		t.Fatalf("读取 DataOnly 目标行数失败: %v", err)
	}
	if count != 2 {
		t.Fatalf("DataOnly 目标行数 = %d, want 2", count)
	}
	rows, err := target.ReadData(ctx, "attr_events", 0, 10)
	if err != nil {
		t.Fatalf("读取 DataOnly 目标数据失败: %v", err)
	}
	foundA := false
	for _, row := range rows {
		if _, ok := row["site_id"].(string); !ok {
			t.Fatalf("DataOnly 写入后 site_id 应为 STRING，实际 %#v", row["site_id"])
		}
		if row["site_id"] == "123" && row["model"] == "A" {
			foundA = true
		}
	}
	if !foundA {
		t.Fatalf("DataOnly 写入的行不符合预期: %+v", rows)
	}
}

// TestIoTDBTableModelTargetBackupNamesUnique 验证快速重复备份不会得到相同名称，且备份管理服务接受新格式。
func TestIoTDBTableModelTargetBackupNamesUnique(t *testing.T) {
	ctx := context.Background()
	prepareIoTDBTestDatabase(t, iotdbTargetITDatabase)
	targetConfig := iotdbITConfig()
	targetConfig.Database = iotdbTargetITDatabase
	target := connectIoTDBAdapter(t, targetConfig)
	const tableName = "backup_unique"
	createTable := func() {
		t.Helper()
		if err := target.ExecContext(ctx, `CREATE TABLE "backup_unique" ("ts" TIMESTAMP TIME, "site" STRING TAG, "v" INT32 FIELD)`); err != nil {
			t.Fatalf("创建待备份表失败: %v", err)
		}
		if err := target.ExecContext(ctx, `INSERT INTO "backup_unique" ("ts","site","v") VALUES ('2024-11-01T00:00:00.000Z','a',1)`); err != nil {
			t.Fatalf("写入待备份数据失败: %v", err)
		}
	}

	createTable()
	first, err := target.BackupTable(ctx, tableName)
	if err != nil {
		t.Fatalf("第一次备份失败: %v", err)
	}
	createTable()
	second, err := target.BackupTable(ctx, tableName)
	if err != nil {
		t.Fatalf("第二次备份失败: %v", err)
	}
	if first == second {
		t.Fatalf("快速重复备份生成了相同名称: %s", first)
	}
	pattern := regexp.MustCompile(`^_bak_backup_unique_\d{8}_\d{6}_\d{9}$`)
	for _, name := range []string{first, second} {
		if !pattern.MatchString(name) {
			t.Fatalf("备份表名格式异常: %s", name)
		}
	}

	backupService := service.NewBackupService()
	for _, name := range []string{first, second} {
		if err := backupService.DeleteBackup(ctx, targetConfig, name); err != nil {
			t.Fatalf("备份管理服务未接受新备份名 %s: %v", name, err)
		}
		if exists, err := target.TableExists(ctx, name); err != nil || exists {
			t.Fatalf("备份表 %s 删除后仍存在: %v", name, err)
		}
	}
}

// TestIoTDBTableModelTargetBackupSpecialTableName 验证含空格和双引号的真实表名可正确生成、引用和清理备份表。
func TestIoTDBTableModelTargetBackupSpecialTableName(t *testing.T) {
	ctx := context.Background()
	prepareIoTDBTestDatabase(t, iotdbTargetITDatabase)
	targetConfig := iotdbITConfig()
	targetConfig.Database = iotdbTargetITDatabase
	target := connectIoTDBAdapter(t, targetConfig)
	const tableName = `backup "quoted" name`
	if err := target.ExecContext(ctx, `CREATE TABLE "backup ""quoted"" name" ("ts" TIMESTAMP TIME, "site" STRING TAG, "v" INT32 FIELD)`); err != nil {
		t.Fatalf("创建特殊表名失败: %v", err)
	}
	backupName, err := target.BackupTable(ctx, tableName)
	if err != nil {
		t.Fatalf("特殊表名备份失败: %v", err)
	}
	if !strings.HasPrefix(backupName, `_bak_backup "quoted" name_`) {
		t.Fatalf("特殊表名生成的备份名异常: %s", backupName)
	}
	if exists, err := target.TableExists(ctx, backupName); err != nil || !exists {
		t.Fatalf("特殊表名备份表不存在: %v", err)
	}
	if err := target.DropBackup(ctx, backupName); err != nil {
		t.Fatalf("清理特殊表名备份失败: %v", err)
	}
}

func connectIoTDBTestAdapter(t *testing.T) types.DatabaseAdapter {
	t.Helper()
	return connectIoTDBAdapter(t, iotdbITConfig())
}

func connectIoTDBAdapter(t *testing.T, config types.ConnectionConfig) types.DatabaseAdapter {
	t.Helper()
	adapter := types.NewAdapter(types.IoTDB)
	if adapter == nil {
		t.Fatal("IoTDB 适配器未注册")
	}
	if err := adapter.Connect(context.Background(), config); err != nil {
		t.Fatalf("连接 IoTDB 失败: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })
	return adapter
}

func prepareIoTDBTestDatabase(t *testing.T, database string) {
	t.Helper()
	session, err := iotdbclient.NewTableSession(&iotdbclient.Config{
		Host:     "127.0.0.1",
		Port:     strconv.Itoa(iotdbITPort),
		UserName: "root",
		Password: "root",
		TimeZone: "UTC",
	}, false, 10000)
	if err != nil {
		t.Fatalf("连接 IoTDB 测试实例失败: %v", err)
	}
	defer func() { _ = session.Close() }()
	quoted := `"` + strings.ReplaceAll(database, `"`, `""`) + `"`
	for _, sql := range []string{
		"DROP DATABASE IF EXISTS " + quoted,
		"CREATE DATABASE " + quoted,
	} {
		if err := session.ExecuteNonQueryStatement(sql); err != nil {
			t.Fatalf("准备目标 database 失败: %v\nSQL: %s", err, sql)
		}
	}
}

func execIoTDBTestSQL(t *testing.T, config types.ConnectionConfig, sql string) {
	t.Helper()
	session, err := iotdbclient.NewTableSession(&iotdbclient.Config{
		Host:     config.Host,
		Port:     strconv.Itoa(config.Port),
		UserName: config.Username,
		Password: config.Password,
		Database: config.Database,
		TimeZone: "UTC",
	}, false, 10000)
	if err != nil {
		t.Fatalf("连接 IoTDB 失败: %v", err)
	}
	defer func() { _ = session.Close() }()
	if err := session.ExecuteNonQueryStatement(sql); err != nil {
		t.Fatalf("执行 IoTDB SQL 失败: %v\nSQL: %s", err, sql)
	}
}

func runIoTDBMigrationRaw(src, target types.ConnectionConfig, tables []string, mutate func(*types.MigrationConfig)) (*types.MigrationReport, error) {
	config := types.MigrationConfig{
		Source:    src,
		Target:    target,
		Tables:    tables,
		BatchSize: 2,
	}
	if mutate != nil {
		mutate(&config)
	}
	return orchestrator.NewOrchestrator(config, nil, nil).Run(context.Background())
}
