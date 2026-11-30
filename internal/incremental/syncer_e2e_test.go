// Package incremental - PG 增量同步端到端测试（嵌入式 PostgreSQL）
//
// 覆盖：分区父表基线同步（父表读写自动路由分区）、水位线推进、
// 增量行同步（INSERT + 触碰时间戳列的 UPDATE）、UPSERT 幂等、
// 自增主键表增量、水位线状态表落库。
//
// 需联网下载 PG 二进制，设 DBBRIDGE_TEST_EMBEDDED_PG=1 启用。
package incremental

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/lib/pq"
	embeddedpostgres "github.com/fergusstrange/embedded-postgres"

	_ "dbbridge/internal/adapter/postgres" // 注册 postgres 适配器
	types "dbbridge/pkg"
)

const (
	incrTestPort = 25432 // 与其他嵌入式 PG 测试端口错开（避开本机保留/占用端口）
	srcDB        = "incr_src"
	tgtDB        = "incr_tgt"
)

func setupIncrPG(t *testing.T) (*sql.DB, *sql.DB, func()) {
	t.Helper()
	if os.Getenv("DBBRIDGE_TEST_EMBEDDED_PG") != "1" {
		t.Skip("跳过：需要设 DBBRIDGE_TEST_EMBEDDED_PG=1（测试需联网下载 PG 二进制）")
	}
	runtimePath := filepath.Join(os.Getenv("ProgramData"), "DBBridgeEmbeddedPGIncrTest")
	_ = os.RemoveAll(runtimePath)

	ep := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		Username("postgres").
		Password("pgpass").
		Database(srcDB).
		Port(incrTestPort).
		Locale("C").
		RuntimePath(runtimePath))
	if err := ep.Start(); err != nil {
		t.Fatalf("启动嵌入式 PG 失败: %v", err)
	}
	dsn := fmt.Sprintf("host=127.0.0.1 port=%d user=postgres password=pgpass dbname=%%s sslmode=disable", incrTestPort)
	admin, err := sql.Open("postgres", fmt.Sprintf(dsn, "postgres"))
	if err != nil {
		_ = ep.Stop()
		t.Fatalf("打开管理连接失败: %v", err)
	}
	if _, err := admin.ExecContext(context.Background(), fmt.Sprintf(`CREATE DATABASE %q`, tgtDB)); err != nil {
		_ = admin.Close()
		_ = ep.Stop()
		t.Fatalf("创建目标库失败: %v", err)
	}
	src, err := sql.Open("postgres", fmt.Sprintf(dsn, srcDB))
	if err != nil {
		_ = admin.Close()
		_ = ep.Stop()
		t.Fatalf("打开源库连接失败: %v", err)
	}
	tgt, err := sql.Open("postgres", fmt.Sprintf(dsn, tgtDB))
	if err != nil {
		_ = src.Close()
		_ = admin.Close()
		_ = ep.Stop()
		t.Fatalf("打开目标库连接失败: %v", err)
	}
	cleanup := func() {
		_ = src.Close()
		_ = tgt.Close()
		_ = admin.Close()
		_ = ep.Stop()
		_ = os.RemoveAll(runtimePath)
	}
	return src, tgt, cleanup
}

func incrConnConfig(db string) types.ConnectionConfig {
	return types.ConnectionConfig{
		Type:     types.PostgreSQL,
		Host:     "127.0.0.1",
		Port:     incrTestPort,
		Username: "postgres",
		Password: "pgpass",
		Database: db,
		SSLMode:  "disable",
	}
}

func mustExec(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := db.ExecContext(context.Background(), s); err != nil {
			t.Fatalf("SQL 执行失败: %v (SQL: %s)", err, s)
		}
	}
}

func countRows(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("计数查询失败: %v (%s)", err, query)
	}
	return n
}

// TestIncrementalSyncE2E 全流程：基线 → 增量 INSERT/UPDATE → 水位线校验
func TestIncrementalSyncE2E(t *testing.T) {
	srcDBH, tgtDBH, cleanup := setupIncrPG(t)
	defer cleanup()
	ctx := context.Background()

	// 源库：RANGE 分区父表（主键含分区键）+ 普通自增表
	mustExec(t, srcDBH,
		`CREATE TABLE events (
			id bigint GENERATED ALWAYS AS IDENTITY,
			updated_at timestamp NOT NULL,
			payload text,
			PRIMARY KEY (id, updated_at)
		) PARTITION BY RANGE (updated_at)`,
		`CREATE TABLE events_2024 PARTITION OF events FOR VALUES FROM ('2024-01-01') TO ('2025-01-01')`,
		`CREATE TABLE events_2025 PARTITION OF events FOR VALUES FROM ('2025-01-01') TO ('2026-01-01')`,
		`CREATE TABLE items (
			id serial PRIMARY KEY,
			name text,
			updated_at timestamp NOT NULL DEFAULT '2026-01-01 00:00:00'
		)`,
	)
	// 2024 分区 20 行 + 2025 分区 20 行；items 用不同秒的时间戳
	// （时间戳列每轮回看 1 秒窗口重读边界行，相同秒的批量行会被整批重放）
	for i := 1; i <= 40; i++ {
		ts := fmt.Sprintf("2024-03-%02d 10:%02d:00", 1+i%28, i%60)
		if i > 20 {
			ts = fmt.Sprintf("2025-06-%02d 10:%02d:00", i-20, i%60)
		}
		mustExec(t, srcDBH, fmt.Sprintf(
			`INSERT INTO events (updated_at, payload) VALUES ('%s', 'msg-%d')`, ts, i))
	}
	mustExec(t, srcDBH,
		`INSERT INTO items (name, updated_at) VALUES
			('n1', '2026-01-01 00:00:01'),
			('n2', '2026-01-01 00:00:02'),
			('n3', '2026-01-01 00:00:03')`)

	source := types.NewAdapter(types.PostgreSQL)
	target := types.NewAdapter(types.PostgreSQL)
	if err := source.Connect(ctx, incrConnConfig(srcDB)); err != nil {
		t.Fatalf("连接源库失败: %v", err)
	}
	defer source.Close()
	if err := target.Connect(ctx, incrConnConfig(tgtDB)); err != nil {
		t.Fatalf("连接目标库失败: %v", err)
	}
	defer target.Close()

	var lastLog string
	config := types.MigrationConfig{
		Source: incrConnConfig(srcDB),
		Target: incrConnConfig(tgtDB),
		Tables: []string{"events", "items"},
	}
	syncer := New(source, target, config, nil, func(e types.LogEntry) {
		lastLog = e.Message
		t.Logf("[%s]%s %s", e.Level, e.Table, e.Message)
	})

	// ---------- 第 1 轮：全量基线 ----------
	report, err := syncer.Run(ctx)
	if err != nil {
		t.Fatalf("基线同步失败: %v (最后日志: %s)", err, lastLog)
	}
	if report.TablesFailed > 0 {
		t.Fatalf("基线同步有失败表: %v", report.FailedTables)
	}
	if got := countRows(t, tgtDBH, `SELECT COUNT(*) FROM events`); got != 40 {
		t.Errorf("目标 events 基线行数 = %d, 期望 40", got)
	}
	if got := countRows(t, tgtDBH, `SELECT COUNT(*) FROM items`); got != 3 {
		t.Errorf("目标 items 基线行数 = %d, 期望 3", got)
	}
	// 分区结构保真：目标库应为分区父表 + 2 个子分区
	var relkind string
	if err := tgtDBH.QueryRow(`SELECT c.relkind FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = 'events'`).Scan(&relkind); err != nil || relkind != "p" {
		t.Errorf("目标 events relkind = %q (err=%v), 期望 'p'（分区父表）", relkind, err)
	}
	if got := countRows(t, tgtDBH, `SELECT COUNT(*) FROM pg_inherits
		WHERE inhparent = 'public.events'::regclass`); got != 2 {
		t.Errorf("目标 events 子分区数 = %d, 期望 2", got)
	}
	// 数据落进了正确的分区
	if got := countRows(t, tgtDBH, `SELECT COUNT(*) FROM events_2024`); got != 20 {
		t.Errorf("目标 events_2024 分区行数 = %d, 期望 20", got)
	}
	// 水位线已落库
	if got := countRows(t, tgtDBH, `SELECT COUNT(*) FROM _dbbridge_sync_state WHERE table_name = 'events' AND watermark IS NOT NULL`); got != 1 {
		t.Errorf("events 水位线记录 = %d, 期望 1", got)
	}

	// ---------- 第 2 轮：无变更 ----------
	// 时间戳列每轮回看 1 秒窗口（水位线-1s, 上界]，防晚提交丢行；
	// 上一轮恰好落在窗口边界的最后 1 行会被幂等重放（UPSERT 无副作用）
	report2, err := syncer.Run(ctx)
	if err != nil {
		t.Fatalf("第 2 轮同步失败: %v", err)
	}
	for _, tr := range report2.TableDetails {
		if tr.Rows != 1 {
			t.Errorf("第 2 轮 %s 同步 %d 行, 期望 1（仅回看窗口重放最后 1 行）", tr.TableName, tr.Rows)
		}
	}

	// ---------- 第 3 轮：INSERT 新增 + UPDATE 既有（触碰时间戳） ----------
	// 注意：UPDATE 的 updated_at 新值必须落在水位线之后（真实业务即刷成当前时间）；
	// events 的主键含分区键，改 updated_at 等于改主键，目标端旧键行会残留——
	// 这是水位线方案的固有限制（改分区键的场景本就极少），按新键断言更新已生效
	mustExec(t, srcDBH,
		`INSERT INTO events (updated_at, payload) VALUES ('2025-08-15 09:30:00', 'new-msg')`,
		`UPDATE events SET payload = 'updated-1', updated_at = '2025-08-14 09:00:00' WHERE id = 1 AND updated_at = '2024-03-02 10:01:00'`,
		`INSERT INTO items (name, updated_at) VALUES ('n4', '2026-05-05 05:05:05')`,
		`UPDATE items SET name = 'n1-updated', updated_at = '2026-06-01 01:02:03' WHERE id = 1`,
	)
	report3, err := syncer.Run(ctx)
	if err != nil {
		t.Fatalf("第 3 轮同步失败: %v", err)
	}
	if report3.TablesFailed > 0 {
		t.Fatalf("第 3 轮有失败表: %v", report3.FailedTables)
	}
	// 目标 42 行 = 40 基线 + 1 新增 + 1 更新后的新键元组；旧键元组
	// （id=1, 2024-03-02）残留是改分区键场景的已知限制（真实业务不更新时间戳主键）
	if got := countRows(t, tgtDBH, `SELECT COUNT(*) FROM events`); got != 42 {
		t.Errorf("目标 events 行数 = %d, 期望 42（含 1 行改主键残留）", got)
	}
	var payload string
	if err := tgtDBH.QueryRow(`SELECT payload FROM events WHERE id = 1 AND updated_at = '2025-08-14 09:00:00'`).Scan(&payload); err != nil {
		t.Errorf("UPDATE 未同步到目标（按新键查询失败）: %v", err)
	} else if payload != "updated-1" {
		t.Errorf("UPDATE 值 = %q, 期望 'updated-1'", payload)
	}
	if got := countRows(t, tgtDBH, `SELECT COUNT(*) FROM items WHERE name = 'n4'`); got != 1 {
		t.Errorf("items 新增行未同步, 查到 %d", got)
	}
	var name string
	if err := tgtDBH.QueryRow(`SELECT name FROM items WHERE id = 1`).Scan(&name); err != nil || name != "n1-updated" {
		t.Errorf("items UPDATE 未生效: name=%q err=%v", name, err)
	}
	// 水位线持续推进
	var wm string
	if err := tgtDBH.QueryRow(`SELECT watermark FROM _dbbridge_sync_state WHERE table_name = 'events'`).Scan(&wm); err != nil || wm == "" {
		t.Errorf("events 水位线为空: %q err=%v", wm, err)
	}
}

// TestIncrementalSyncByID 自增主键作增量列（用户问"增量列用 id 不行吗"的验证）：
// 自动探测落到 id（表无时间戳列），INSERT 增量正常；UPDATE 行为符合预期——
// id 不变所以改过的行不会被同步（这是 id 作增量列的固有边界，非缺陷）。
func TestIncrementalSyncByID(t *testing.T) {
	srcDBH, tgtDBH, cleanup := setupIncrPG(t)
	defer cleanup()
	ctx := context.Background()

	// 无时间戳列的只追加型表：id serial 主键
	mustExec(t, srcDBH,
		`CREATE TABLE append_log (id serial PRIMARY KEY, note text)`,
		`INSERT INTO append_log (note) VALUES ('a1'), ('a2'), ('a3')`)

	source := types.NewAdapter(types.PostgreSQL)
	target := types.NewAdapter(types.PostgreSQL)
	if err := source.Connect(ctx, incrConnConfig(srcDB)); err != nil {
		t.Fatalf("连接源库失败: %v", err)
	}
	defer source.Close()
	if err := target.Connect(ctx, incrConnConfig(tgtDB)); err != nil {
		t.Fatalf("连接目标库失败: %v", err)
	}
	defer target.Close()

	config := types.MigrationConfig{
		Source: incrConnConfig(srcDB),
		Target: incrConnConfig(tgtDB),
		Tables: []string{"append_log"},
	}
	syncer := New(source, target, config, nil, func(e types.LogEntry) {
		t.Logf("[%s]%s %s", e.Level, e.Table, e.Message)
	})

	// 第 1 轮：基线
	if _, err := syncer.Run(ctx); err != nil {
		t.Fatalf("基线同步失败: %v", err)
	}
	if got := countRows(t, tgtDBH, `SELECT COUNT(*) FROM append_log`); got != 3 {
		t.Errorf("目标基线行数 = %d, 期望 3", got)
	}

	// 第 2 轮：INSERT 2 行新数据 → 应同步
	mustExec(t, srcDBH, `INSERT INTO append_log (note) VALUES ('a4'), ('a5')`)
	if _, err := syncer.Run(ctx); err != nil {
		t.Fatalf("增量同步失败: %v", err)
	}
	if got := countRows(t, tgtDBH, `SELECT COUNT(*) FROM append_log`); got != 5 {
		t.Errorf("目标行数 = %d, 期望 5", got)
	}

	// 第 3 轮：UPDATE 旧行 → 预期不同步（id 不变），目标端保持旧值
	mustExec(t, srcDBH, `UPDATE append_log SET note = 'a1-changed' WHERE id = 1`)
	if _, err := syncer.Run(ctx); err != nil {
		t.Fatalf("同步失败: %v", err)
	}
	var note string
	if err := tgtDBH.QueryRow(`SELECT note FROM append_log WHERE id = 1`).Scan(&note); err != nil || note != "a1" {
		t.Errorf("UPDATE 行为目标异常: 目标应为旧值 'a1'，实际 %q (err=%v)", note, err)
	}
}

// TestCursorFromWatermark 纯函数单测：水位线文本还原与时间戳回看窗口
func TestCursorFromWatermark(t *testing.T) {
	if lower, _ := cursorFromWatermark("", 0); lower != nil {
		t.Errorf("空水位线应返回 nil, 实际 %v", lower)
	}
	// 普通还原
	lower, _ := cursorFromWatermark("2026-01-02 03:04:05", 0)
	if s, ok := lower.(string); !ok || s != "2026-01-02 03:04:05" {
		t.Errorf("普通还原失败: %v", lower)
	}
	// 回看窗口：前移 1 秒
	lower, _ = cursorFromWatermark("2026-01-02 03:04:05", -time.Second)
	if s, ok := lower.(string); !ok || s != "2026-01-02 03:04:04" {
		t.Errorf("回看窗口计算失败: %v", lower)
	}
	// 非时间戳文本不受回看窗口影响
	lower, _ = cursorFromWatermark("42", -time.Second)
	if s, ok := lower.(string); !ok || s != "42" {
		t.Errorf("数值水位线不应受回看窗口影响: %v", lower)
	}
}
