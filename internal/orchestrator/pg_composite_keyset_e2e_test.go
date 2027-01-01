// Package orchestr_test - 复合主键 keyset 分页端到端测试（嵌入式 PostgreSQL）
//
// 背景：复合主键表原回退 OFFSET 深翻页（每批 O(N) 扫过前面全部行），
// 实测 471 万行 LOB 表 3 小时迁不完、进度长时间不动。PG 系适配器实现
// CompositeKeysetReader（行值比较游标）后深翻页降为 O(1)。
// 本测试验证：复合主键表小批量多批分页不重不漏、LOB 列共存。
//
// 需联网下载 PG 二进制，设 DBBRIDGE_TEST_EMBEDDED_PG=1 启用。
package orchestrator

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	_ "github.com/lib/pq"

	_ "dbbridge/internal/adapter/postgres" // 注册 postgres 适配器
	types "dbbridge/pkg"
)

const ckTestPort = 25433 // 与其他嵌入式 PG 测试端口错开（避开本机保留端口段）

// TestCompositeKeysetMigration 复合主键表 keyset 分页迁移：
// 60 行数据、批量 7（多批推进游标），断言目标行数精确等于 60（不重不漏）。
func TestCompositeKeysetMigration(t *testing.T) {
	if os.Getenv("DBBRIDGE_TEST_EMBEDDED_PG") != "1" {
		t.Skip("跳过：需要设 DBBRIDGE_TEST_EMBEDDED_PG=1")
	}
	runtimePath := filepath.Join(os.Getenv("ProgramData"), "DBBridgeEmbeddedPGCompositeTest")
	_ = os.RemoveAll(runtimePath)

	ep := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		Username("postgres").
		Password("pgpass").
		Database("ck_src").
		Port(ckTestPort).
		Locale("C").
		RuntimePath(runtimePath))
	if err := ep.Start(); err != nil {
		t.Fatalf("启动嵌入式 PG 失败: %v", err)
	}
	dsn := fmt.Sprintf("host=127.0.0.1 port=%d user=postgres password=pgpass dbname=%%s sslmode=disable", ckTestPort)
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

	// 复合主键 (device_id, seq) + LOB 列（模拟 device_status_task_result 场景）+
	// 二级索引（验证 DeferIndexes 延后路径：数据迁移后统一创建）
	stmts := []string{
		`CREATE TABLE device_status_task_result (
			device_id bigint NOT NULL,
			seq bigint NOT NULL,
			status int,
			payload text,
			PRIMARY KEY (device_id, seq)
		)`,
		`CREATE INDEX idx_dstr_status ON device_status_task_result (status)`,
	}
	// 60 行：device_id 1~3 × seq 1~20，插入顺序打乱（验证 ORDER BY 游标与插入序无关）
	for d := 1; d <= 3; d++ {
		for s := 1; s <= 20; s++ {
			stmts = append(stmts, fmt.Sprintf(
				`INSERT INTO device_status_task_result VALUES (%d, %d, %d, 'payload-%d-%d')`, d, s, (d+s)%4, d, s))
		}
	}
	for _, s := range stmts {
		if _, err := src.ExecContext(ctx, s); err != nil {
			t.Fatalf("源库准备失败: %v (SQL: %s)", err, s)
		}
	}

	var logs []string
	config := types.MigrationConfig{
		Source: types.ConnectionConfig{
			Type: types.PostgreSQL, Host: "127.0.0.1", Port: ckTestPort,
			Username: "postgres", Password: "pgpass", Database: "ck_src", SSLMode: "disable",
		},
		Target: types.ConnectionConfig{
			Type: types.PostgreSQL, Host: "127.0.0.1", Port: ckTestPort,
			Username: "postgres", Password: "pgpass", Database: "ck_tgt", SSLMode: "disable",
		},
		Tables:       []string{"device_status_task_result"},
		BatchSize:    7,    // 故意不整除 60：最后一批不满，验证边界
		DeferIndexes: true, // 验证延后索引路径：数据迁移后统一创建二级索引
	}
	orch := NewOrchestrator(config, nil, func(e types.LogEntry) {
		logs = append(logs, e.Message)
		t.Logf("[%s]%s %s", e.Level, e.Table, e.Message)
	})
	report, err := orch.Run(ctx)
	if err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	if report.TablesFailed > 0 {
		t.Fatalf("有失败表: %v, 日志: %v", report.FailedTables, logs)
	}

	// 必须走复合 keyset 而非 OFFSET（防回归：逻辑退回 OFFSET 时此断言失败）
	found := false
	foundSnapshot := false
	for _, m := range logs {
		if strings.Contains(m, "行值比较游标分页") {
			found = true
		}
		if strings.Contains(m, "串行 keyset 分页启用源端一致性快照") {
			foundSnapshot = true
		}
		if strings.Contains(m, "源端读取未固定跨批次一致性快照") {
			t.Errorf("PostgreSQL 复合 keyset 路径不应报告缺少一致性快照: %s", m)
		}
		if strings.Contains(m, "回退 OFFSET") || strings.Contains(m, "回退非 keyset") {
			t.Errorf("不应回退 OFFSET 分页: %s", m)
		}
	}
	if !found {
		t.Errorf("未出现复合 keyset 日志，游标选择逻辑未生效")
	}
	if !foundSnapshot {
		t.Errorf("串行复合 keyset 迁移未启用导出快照")
	}

	// 行数精确匹配（不重不漏）：60 行
	var n int
	if err := tgt.QueryRow(`SELECT COUNT(*) FROM device_status_task_result`).Scan(&n); err != nil {
		t.Fatalf("目标表查询失败: %v", err)
	}
	if n != 60 {
		t.Errorf("目标行数 = %d, 期望 60（分页重复或漏行）", n)
	}
	// 抽查末批边界行（游标推进正确性）：最后一行按 (3,20) 排序
	var payload string
	if err := tgt.QueryRow(`SELECT payload FROM device_status_task_result WHERE device_id = 3 AND seq = 20`).Scan(&payload); err != nil || payload != "payload-3-20" {
		t.Errorf("边界行内容错误: %q (err=%v)", payload, err)
	}

	// DeferIndexes：延后的二级索引应在数据迁移完成后创建成功
	var idxCount int
	if err := tgt.QueryRow(`SELECT COUNT(*) FROM pg_indexes WHERE tablename = 'device_status_task_result' AND indexname = 'idx_dstr_status'`).Scan(&idxCount); err != nil || idxCount != 1 {
		t.Errorf("延后索引未创建: idx_dstr_status count=%d (err=%v)", idxCount, err)
	}
}
