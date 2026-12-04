package orchestrator

import (
	"context"
	"time"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/lib/pq"
	embeddedpostgres "github.com/fergusstrange/embedded-postgres"

	_ "dbbridge/internal/adapter/postgres"
	_ "dbbridge/internal/adapter/pgcompat"
	pgcompat "dbbridge/internal/adapter/pgcompat"
	types "dbbridge/pkg"
)

// TestPartitionedCompositeParallel 复现雷诺生产问题：
// 分区表（RANGE 按年）+ 复合主键 + 分段并行 → 目标只有一半数据
// （段 2 静默空跑，迁移却报成功）。
func TestPartitionedCompositeParallel(t *testing.T) {
	if os.Getenv("DBBRIDGE_TEST_EMBEDDED_PG") != "1" {
		t.Skip("跳过：需要设 DBBRIDGE_TEST_EMBEDDED_PG=1")
	}
	runtimePath := filepath.Join(os.Getenv("ProgramData"), "DBBridgeEmbeddedPGPartComp")
	_ = os.RemoveAll(runtimePath)

	const port = 25445
	ep := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		Username("postgres").Password("pgpass").Database("pc_src").
		Port(port).Locale("C").RuntimePath(runtimePath))
	if err := ep.Start(); err != nil {
		t.Fatalf("启动嵌入式 PG 失败: %v", err)
	}
	dsn := fmt.Sprintf("host=127.0.0.1 port=%d user=postgres password=pgpass dbname=%%s sslmode=disable", port)
	admin, _ := sql.Open("postgres", fmt.Sprintf(dsn, "postgres"))
	if _, err := admin.ExecContext(context.Background(), `CREATE DATABASE "pc_tgt"`); err != nil {
		t.Fatalf("建目标库失败: %v", err)
	}
	src, _ := sql.Open("postgres", fmt.Sprintf(dsn, "pc_src"))
	tgt, _ := sql.Open("postgres", fmt.Sprintf(dsn, "pc_tgt"))
	defer func() {
		_ = src.Close()
		_ = tgt.Close()
		_ = admin.Close()
		_ = ep.Stop()
		_ = os.RemoveAll(runtimePath)
	}()
	ctx := context.Background()

	const totalRows = 60000
	stmts := []string{
		`CREATE TABLE pm_events (
			created_date date NOT NULL,
			seq bigint NOT NULL,
			payload text,
			PRIMARY KEY (created_date, seq)
		) PARTITION BY RANGE (created_date)`,
		`CREATE TABLE pm_events_2025 PARTITION OF pm_events FOR VALUES FROM ('2025-01-01') TO ('2026-01-01')`,
		`CREATE TABLE pm_events_2026 PARTITION OF pm_events FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`,
		// 6 万行跨两个年分区：2025 年 3 万、2026 年 3 万
		`INSERT INTO pm_events (created_date, seq, payload)
		 SELECT DATE '2025-01-01' + (g % 365), g, 'p-' || g FROM generate_series(1, 30000) g`,
		`INSERT INTO pm_events (created_date, seq, payload)
		 SELECT DATE '2026-01-01' + (g % 365), g + 30000, 'p-' || g FROM generate_series(1, 30000) g`,
	}
	for _, s := range stmts {
		if _, err := src.ExecContext(ctx, s); err != nil {
			t.Fatalf("源库准备失败: %v (SQL: %s)", err, s)
		}
	}

	// —— 单元级断言：分段边界必须两个不等且有序 ——
	srcAdapter := types.NewAdapter(types.PostgreSQL)
	if err := srcAdapter.Connect(ctx, types.ConnectionConfig{
		Type: types.PostgreSQL, Host: "127.0.0.1", Port: port,
		Username: "postgres", Password: "pgpass", Database: "pc_src", SSLMode: "disable",
	}); err != nil {
		t.Fatalf("连接源库失败: %v", err)
	}
	defer srcAdapter.Close()

	base := srcAdapter.(*pgcompat.Base)
	bounds, err := base.SegmentBoundaries(ctx, "pm_events", []string{"created_date", "seq"}, 2)
	if err != nil {
		t.Fatalf("SegmentBoundaries 失败: %v", err)
	}
	t.Logf("边界数量: %d", len(bounds))
	for i, b := range bounds {
		t.Logf("bounds[%d] = %v", i, b)
	}
	if len(bounds) != 2 {
		t.Fatalf("边界数 = %d, 期望 2", len(bounds))
	}
	if fmt.Sprint(bounds[0]) == fmt.Sprint(bounds[1]) {
		t.Errorf("段边界相等（段 2 将为空集，静默少迁一半）：bounds[0]=%v bounds[1]=%v", bounds[0], bounds[1])
	}
	// 边界必须按字典序单调递增——此前 DESC 拼接 bug 导致组内排序错乱，
	// 边界值落在字典序第 82 行（第 1 天末行）而非 NTILE 中点，段范围交错漏迁
	for i := 1; i < len(bounds); i++ {
		if fmt.Sprint(bounds[i-1]) >= fmt.Sprint(bounds[i]) {
			t.Errorf("段边界未单调递增：bounds[%d]=%v 应小于 bounds[%d]=%v", i-1, bounds[i-1], i, bounds[i])
		}
	}
	// 边界应落在 NTILE 中点附近（±1 天容差）——bucket1 末行应为字典序第 30000 行附近
	if b0, ok := bounds[0][0].(time.Time); ok {
		if b0.Format("2006-01-02") < "2025-12-30" || b0.Format("2006-01-02") > "2026-01-01" {
			t.Errorf("bucket1 末行日期 = %s，偏离 NTILE 中点（应接近 2025-12-31，数据 82 行/天）", b0.Format("2006-01-02"))
		}
	}

	// —— 段 2 读取诊断：ReadDataSegment vs 手写行值比较 SQL ——
	rows2, err := base.ReadDataSegment(ctx, "pm_events", []string{"created_date", "seq"}, bounds[0], bounds[1], 100)
	if err != nil {
		t.Logf("段2 ReadDataSegment 出错: %v", err)
	} else {
		t.Logf("段2 ReadDataSegment 第一批: %d 行", len(rows2))
	}
	var n2 int
	if err := src.QueryRow(`SELECT COUNT(*) FROM pm_events WHERE (created_date, seq) > ($1, $2) AND (created_date, seq) <= ($3, $4)`,
		bounds[0][0], bounds[0][1], bounds[1][0], bounds[1][1]).Scan(&n2); err == nil {
		t.Logf("段2 手写行值比较 SQL 行数: %d（期望约 30070）", n2)
	} else {
		t.Logf("段2 手写 SQL 出错: %v", err)
	}

	// —— 端到端：2 段并行迁移，断言行数完整 ——
	var logs []string
	config := types.MigrationConfig{
		Source: types.ConnectionConfig{
			Type: types.PostgreSQL, Host: "127.0.0.1", Port: port,
			Username: "postgres", Password: "pgpass", Database: "pc_src", SSLMode: "disable",
		},
		Target: types.ConnectionConfig{
			Type: types.PostgreSQL, Host: "127.0.0.1", Port: port,
			Username: "postgres", Password: "pgpass", Database: "pc_tgt", SSLMode: "disable",
		},
		Tables:      []string{"pm_events"},
		BatchSize:   5000,
		Concurrency: 2, // 2 段
	}
	orch := NewOrchestrator(config, nil, func(e types.LogEntry) {
		logs = append(logs, e.Message)
		t.Logf("[%s]%s %s", e.Level, e.Table, e.Message)
	})
	if _, err := orch.Run(ctx); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}

	var n int
	if err := tgt.QueryRow(`SELECT COUNT(*) FROM pm_events`).Scan(&n); err != nil {
		t.Fatalf("目标表查询失败: %v", err)
	}
	if n != totalRows {
		t.Errorf("目标行数 = %d, 期望 %d（段 2 静默空跑复现！）", n, totalRows)
	}
	found := false
	for _, m := range logs {
		if strings.Contains(m, "分段并行迁移") {
			found = true
		}
	}
	if !found {
		t.Errorf("未出现分段并行日志")
	}
}
