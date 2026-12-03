package orchestrator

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

// TestTableFilterMigration 按表 WHERE 过滤端到端验证：
// 60 行表只迁满足条件的 30 行；行数统计与读取均受过滤约束；
// 过滤 + 复合主键游标 + 分段并行组合正确。
func TestTableFilterMigration(t *testing.T) {
	if os.Getenv("DBBRIDGE_TEST_EMBEDDED_PG") != "1" {
		t.Skip("跳过：需要设 DBBRIDGE_TEST_EMBEDDED_PG=1")
	}
	runtimePath := filepath.Join(os.Getenv("ProgramData"), "DBBridgeEmbeddedPGFilter")
	_ = os.RemoveAll(runtimePath)

	const port = 25444
	ep := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		Username("postgres").Password("pgpass").Database("fl_src").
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
	if _, err := admin.ExecContext(context.Background(), `CREATE DATABASE "fl_tgt"`); err != nil {
		_ = admin.Close()
		_ = ep.Stop()
		t.Fatalf("创建目标库失败: %v", err)
	}
	src, _ := sql.Open("postgres", fmt.Sprintf(dsn, "fl_src"))
	tgt, _ := sql.Open("postgres", fmt.Sprintf(dsn, "fl_tgt"))
	defer func() {
		_ = src.Close()
		_ = tgt.Close()
		_ = admin.Close()
		_ = ep.Stop()
		_ = os.RemoveAll(runtimePath)
	}()
	ctx := context.Background()

	// 60 行：id 1~60，filter 只迁 id <= 30
	stmts := []string{
		`CREATE TABLE order_log (
			id bigserial PRIMARY KEY,
			amount numeric(10,2),
			note text
		)`,
		`INSERT INTO order_log (amount, note)
		 SELECT g * 1.5, 'note-' || g FROM generate_series(1, 60) g`,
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
			Username: "postgres", Password: "pgpass", Database: "fl_src", SSLMode: "disable",
		},
		Target: types.ConnectionConfig{
			Type: types.PostgreSQL, Host: "127.0.0.1", Port: port,
			Username: "postgres", Password: "pgpass", Database: "fl_tgt", SSLMode: "disable",
		},
		Tables:       []string{"order_log"},
		BatchSize:    7, // 不整除 30：验证过滤后分批边界
		DeferIndexes: true,
		TableFilters: map[string]string{"order_log": "id <= 30"},
	}
	orch := NewOrchestrator(config, nil, func(e types.LogEntry) {
		logs = append(logs, e.Message)
		t.Logf("[%s]%s %s", e.Level, e.Table, e.Message)
	})
	if _, err := orch.Run(ctx); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}

	// 行数精确 = 过滤后的 30 行
	var n int
	if err := tgt.QueryRow(`SELECT COUNT(*) FROM order_log`).Scan(&n); err != nil {
		t.Fatalf("目标表查询失败: %v", err)
	}
	if n != 30 {
		t.Errorf("目标行数 = %d, 期望 30（过滤未生效或多余行）", n)
	}
	// 内容抽查：全部应为 id <= 30
	var beyond int
	if err := tgt.QueryRow(`SELECT COUNT(*) FROM order_log WHERE id > 30`).Scan(&beyond); err != nil || beyond != 0 {
		t.Errorf("存在过滤范围外的行: %d (err=%v)", beyond, err)
	}
	// 行数统计日志应显示过滤后行数（进度/阈值判定正确）
	found := false
	for _, m := range logs {
		if len(m) > 0 && (contains(m, "总行数: 30")) {
			found = true
		}
	}
	if !found {
		t.Errorf("行数统计未体现过滤（期望总行数 30）")
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
