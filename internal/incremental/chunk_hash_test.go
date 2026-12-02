package incremental

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/lib/pq"
	embeddedpostgres "github.com/fergusstrange/embedded-postgres"

	_ "dbbridge/internal/adapter/postgres" // 注册 postgres 适配器
	types "dbbridge/pkg"
)

// TestChunkHashSync 无增量列表的块 hash 校验修复端到端验证：
// 表无时间戳列、无自增主键（复合主键 id+rev，增量列探测必然失败）→
// 自动降级块 hash；UPDATE 一行后触发修复，目标端与源端内容一致；
// 无主键表保持 skipped。
func TestChunkHashSync(t *testing.T) {
	if os.Getenv("DBBRIDGE_TEST_EMBEDDED_PG") != "1" {
		t.Skip("跳过：需要设 DBBRIDGE_TEST_EMBEDDED_PG=1")
	}
	runtimePath := filepath.Join(os.Getenv("ProgramData"), "DBBridgeEmbeddedPGChunkHash")
	_ = os.RemoveAll(runtimePath)

	ep := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		Username("postgres").Password("pgpass").Database("ck_src").
		Port(25442).Locale("C").RuntimePath(runtimePath))
	if err := ep.Start(); err != nil {
		t.Fatalf("启动嵌入式 PG 失败: %v", err)
	}
	dsn := fmt.Sprintf("host=127.0.0.1 port=%d user=postgres password=pgpass dbname=%%s sslmode=disable", 25442)
	admin, err := sql.Open("postgres", fmt.Sprintf(dsn, "postgres"))
	if err != nil {
		_ = ep.Stop()
		t.Fatalf("打开管理连接失败: %v", err)
	}
	if _, err := admin.ExecContext(context.Background(), `CREATE DATABASE "ck_tgt"`); err != nil {
		_ = admin.Close()
		_ = ep.Stop()
		t.Fatalf("创建目标库失败: %v", err)
	}
	src, _ := sql.Open("postgres", fmt.Sprintf(dsn, "ck_src"))
	tgt, _ := sql.Open("postgres", fmt.Sprintf(dsn, "ck_tgt"))
	defer func() {
		_ = src.Close()
		_ = tgt.Close()
		_ = admin.Close()
		_ = ep.Stop()
		_ = os.RemoveAll(runtimePath)
	}()
	ctx := context.Background()

	// 场景 1：无增量列但有复合主键的表（id 无序列属性、rev 为业务列——
	// 无时间戳列、id 非自增 → 探测失败 → 降级块 hash）
	stmts := []string{
		`CREATE TABLE recalc_data (
			id bigint NOT NULL,
			rev int NOT NULL,
			note text,
			PRIMARY KEY (id, rev)
		)`,
		`CREATE TABLE no_pk_data (note text)`, // 场景 3：无主键
	}
	for d := 1; d <= 50; d++ {
		stmts = append(stmts, fmt.Sprintf(
			`INSERT INTO recalc_data VALUES (%d, %d, 'note-%d')`, d, d%5, d))
	}
	stmts = append(stmts, `INSERT INTO no_pk_data VALUES ('x1'), ('x2')`)
	for _, s := range stmts {
		if _, err := src.ExecContext(ctx, s); err != nil {
			t.Fatalf("源库准备失败: %v", err)
		}
	}

	source := types.NewAdapter(types.PostgreSQL)
	target := types.NewAdapter(types.PostgreSQL)
	if err := source.Connect(ctx, types.ConnectionConfig{
		Type: types.PostgreSQL, Host: "127.0.0.1", Port: 25442,
		Username: "postgres", Password: "pgpass", Database: "ck_src", SSLMode: "disable",
	}); err != nil {
		t.Fatalf("连接源库失败: %v", err)
	}
	defer source.Close()
	if err := target.Connect(ctx, types.ConnectionConfig{
		Type: types.PostgreSQL, Host: "127.0.0.1", Port: 25442,
		Username: "postgres", Password: "pgpass", Database: "ck_tgt", SSLMode: "disable",
	}); err != nil {
		t.Fatalf("连接目标库失败: %v", err)
	}
	defer target.Close()

	config := types.MigrationConfig{
		Source: types.ConnectionConfig{
			Type: types.PostgreSQL, Host: "127.0.0.1", Port: 25442,
			Username: "postgres", Password: "pgpass", Database: "ck_src", SSLMode: "disable",
		},
		Target: types.ConnectionConfig{
			Type: types.PostgreSQL, Host: "127.0.0.1", Port: 25442,
			Username: "postgres", Password: "pgpass", Database: "ck_tgt", SSLMode: "disable",
		},
		Tables:    []string{"recalc_data", "no_pk_data"},
		BatchSize: 20, // 50 行 → 3 块，验证分块边界
	}
	syncer := New(source, target, config, nil, func(e types.LogEntry) {
		t.Logf("[%s]%s %s", e.Level, e.Table, e.Message)
	})

	// 第 1 轮：recalc_data 基线（块 hash 模式下首轮也是全量搬），no_pk_data 应 skipped
	report1, err := syncer.Run(ctx)
	if err != nil {
		t.Fatalf("第 1 轮同步失败: %v", err)
	}
	var recalcReport, noPkReport *types.TableReport
	for i := range report1.TableDetails {
		tr := &report1.TableDetails[i]
		switch tr.TableName {
		case "recalc_data":
			recalcReport = tr
		case "no_pk_data":
			noPkReport = tr
		}
	}
	if recalcReport == nil {
		t.Fatalf("recalc_data 无报告")
	}
	if recalcReport.Status != "success" || recalcReport.Rows != 50 {
		t.Errorf("recalc_data 首轮 = %s/%d 行, 期望 success/50", recalcReport.Status, recalcReport.Rows)
	}
	if noPkReport == nil || noPkReport.Status != "skipped" {
		t.Errorf("no_pk_data 应为 skipped（无主键），实际 %+v", noPkReport)
	}
	var n int
	if err := tgt.QueryRow(`SELECT COUNT(*) FROM recalc_data`).Scan(&n); err != nil || n != 50 {
		t.Fatalf("目标 recalc_data 行数 = %d (err=%v), 期望 50", n, err)
	}

	// 第 2 轮：源端 UPDATE 一行内容（无增量列，水位线无法感知——块 hash 的核心价值）
	if _, err := src.ExecContext(ctx, `UPDATE recalc_data SET note = 'note-10-FIXED' WHERE id = 10 AND rev = 0`); err != nil {
		t.Fatalf("源端 UPDATE 失败: %v", err)
	}
	if _, err := syncer.Run(ctx); err != nil {
		t.Fatalf("第 2 轮同步失败: %v", err)
	}
	var note string
	if err := tgt.QueryRow(`SELECT note FROM recalc_data WHERE id = 10 AND rev = 0`).Scan(&note); err != nil {
		t.Fatalf("读取修复行失败: %v", err)
	}
	if note != "note-10-FIXED" {
		t.Errorf("块 hash 修复未生效：目标仍为 %q, 期望 note-10-FIXED", note)
	}

	// 第 3 轮：无变化 → 0 行修复（幂等性）
	if _, err := syncer.Run(ctx); err != nil {
		t.Fatalf("第 3 轮同步失败: %v", err)
	}
	if err := tgt.QueryRow(`SELECT COUNT(*) FROM recalc_data`).Scan(&n); err != nil || n != 50 {
		t.Errorf("第 3 轮后行数 = %d (err=%v), 期望 50（无重复行）", n, err)
	}
}
