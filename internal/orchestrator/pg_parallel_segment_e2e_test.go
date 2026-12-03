package orchestrator

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/lib/pq"
	embeddedpostgres "github.com/fergusstrange/embedded-postgres"

	_ "dbbridge/internal/adapter/postgres" // 注册 postgres 适配器
	types "dbbridge/pkg"
)

// TestParallelSegmentMigration 单表并行分段迁移端到端验证：
// 6 万行复合主键表（超过并行阈值）切 4 段并行"读+写"，
// 断言行数精确（不重不漏）、分段日志出现、延后索引创建成功。
func TestParallelSegmentMigration(t *testing.T) {
	if os.Getenv("DBBRIDGE_TEST_EMBEDDED_PG") != "1" {
		t.Skip("跳过：需要设 DBBRIDGE_TEST_EMBEDDED_PG=1")
	}
	runtimePath := filepath.Join(os.Getenv("ProgramData"), "DBBridgeEmbeddedPGParallelSeg")
	_ = os.RemoveAll(runtimePath)

	const port = 25443
	ep := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		Username("postgres").Password("pgpass").Database("ps_src").
		Port(port).Locale("C").RuntimePath(runtimePath))
	if err := ep.Start(); err != nil {
		t.Fatalf("启动嵌入式 PG 失败: %v", err)
	}
	dsn := fmt.Sprintf("host=127.0.0.1 port=%d user=postgres password=pgpass dbname=%%s sslmode=disable", port)
	admin, err := sql.Open("postgres", fmt.Sprintf(dsn, "postgres"))
	if err != nil {
		_ = ep.Stop()
		t.Fatalf("打开管理连接失败: %v", err)
	}
	if _, err := admin.ExecContext(context.Background(), `CREATE DATABASE "ps_tgt"`); err != nil {
		_ = admin.Close()
		_ = ep.Stop()
		t.Fatalf("创建目标库失败: %v", err)
	}
	src, _ := sql.Open("postgres", fmt.Sprintf(dsn, "ps_src"))
	tgt, _ := sql.Open("postgres", fmt.Sprintf(dsn, "ps_tgt"))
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
		`CREATE TABLE big_events (
			device_id bigint NOT NULL,
			seq bigint NOT NULL,
			val int,
			note text,
			PRIMARY KEY (device_id, seq)
		)`,
		`CREATE INDEX idx_big_events_val ON big_events (val)`,
		// device_id 1~3 × seq 1~20000 = 60000 行，复合主键字典序与插入序不同
		`INSERT INTO big_events
		 SELECT d, s, (d + s) % 97, 'note-' || d || '-' || s
		 FROM generate_series(1, 3) d, generate_series(1, 20000) s`,
	}
	for _, s := range stmts {
		if _, err := src.ExecContext(ctx, s); err != nil {
			t.Fatalf("源库准备失败: %v (SQL: %s)", err, s)
		}
	}

	var logs []string
	config := types.MigrationConfig{
		Source: types.ConnectionConfig{
			Type: types.PostgreSQL, Host: "127.0.0.1", Port: port,
			Username: "postgres", Password: "pgpass", Database: "ps_src", SSLMode: "disable",
		},
		Target: types.ConnectionConfig{
			Type: types.PostgreSQL, Host: "127.0.0.1", Port: port,
			Username: "postgres", Password: "pgpass", Database: "ps_tgt", SSLMode: "disable",
		},
		Tables:       []string{"big_events"},
		BatchSize:    1000,
		Concurrency:  4, // 段数
		DeferIndexes: true,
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
		t.Fatalf("有失败表: %v", report.FailedTables)
	}

	// 必须走分段并行（防回归：阈值/判定逻辑回退时此断言失败）
	found := false
	for _, m := range logs {
		if strings.Contains(m, "分段并行迁移") {
			found = true
		}
	}
	if !found {
		t.Errorf("未出现分段并行日志")
	}

	// 行数精确匹配（段间无缝无重叠）
	var n int
	if err := tgt.QueryRow(`SELECT COUNT(*) FROM big_events`).Scan(&n); err != nil {
		t.Fatalf("目标表查询失败: %v", err)
	}
	if n != totalRows {
		t.Errorf("目标行数 = %d, 期望 %d（分段重复或漏行）", n, totalRows)
	}
	// 唯一性断言：分段并行最怕重复行
	var dup int
	if err := tgt.QueryRow(`SELECT COUNT(*) FROM (SELECT device_id, seq FROM big_events GROUP BY device_id, seq HAVING COUNT(*) > 1) x`).Scan(&dup); err != nil {
		t.Fatalf("唯一性查询失败: %v", err)
	}
	if dup != 0 {
		t.Errorf("存在 %d 组重复主键行", dup)
	}
	// 内容抽查（跨段边界：段 1 末尾 device_id=1 seq=20000、段 2 起点 device_id=1 之后）
	var note string
	if err := tgt.QueryRow(`SELECT note FROM big_events WHERE device_id = 1 AND seq = 20000`).Scan(&note); err != nil || note != "note-1-20000" {
		t.Errorf("段边界行内容错误: %q (err=%v)", note, err)
	}
	// 延后索引创建成功
	var idxCount int
	if err := tgt.QueryRow(`SELECT COUNT(*) FROM pg_indexes WHERE tablename = 'big_events' AND indexname = 'idx_big_events_val'`).Scan(&idxCount); err != nil || idxCount != 1 {
		t.Errorf("延后索引未创建: count=%d (err=%v)", idxCount, err)
	}
}
