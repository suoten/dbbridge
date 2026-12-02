package pgcompat

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/lib/pq"
	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
)

// TestBuildCompositeKeysetCond "前缀骨架"游标条件的 SQL 形状。
// 该形式与字典序行值比较 (c1,c2,..) > (x1,x2,..) 数学等价，
// 且 "c1 >= x1" 可被所有 PG 版本提取为 btree 索引前缀条件。
func TestBuildCompositeKeysetCond(t *testing.T) {
	// 2 列（参数按从末列向前的组装顺序分配，语义与占位符一致）
	cond, args := buildCompositeKeysetCond([]string{"device_id", "seq"}, []any{"100", "200"})
	want := `"device_id" >= $2 AND ("device_id" > $2 OR ("seq" > $1))`
	if cond != want {
		t.Errorf("2 列条件 = %s\n期望 %s", cond, want)
	}
	if len(args) != 2 || args[0] != "200" || args[1] != "100" {
		t.Errorf("2 列参数错误: %v（$1=seq 200, $2=device_id 100）", args)
	}

	// 3 列
	cond, args = buildCompositeKeysetCond([]string{"a", "b", "c"}, []any{1, 2, 3})
	want = `"a" >= $3 AND ("a" > $3 OR ("b" >= $2 AND ("b" > $2 OR ("c" > $1))))`
	if cond != want {
		t.Errorf("3 列条件 = %s\n期望 %s", cond, want)
	}
	if len(args) != 3 {
		t.Errorf("3 列参数个数 = %d, 期望 3（同列引用共享占位符）", len(args))
	}
}

// TestCompositeKeysetCondEquivalence 随机数据穷举验证"前缀骨架"形式
// 与行值比较 (a,b) > (x,y) 的等价性（真实 PG 求值，杜绝推导错误）。
func TestCompositeKeysetCondEquivalence(t *testing.T) {
	if os.Getenv("DBBRIDGE_TEST_EMBEDDED_PG") != "1" {
		t.Skip("跳过：需要设 DBBRIDGE_TEST_EMBEDDED_PG=1")
	}
	runtimePath := filepath.Join(os.Getenv("ProgramData"), "DBBridgeEmbeddedPGCondEquiv")
	_ = os.RemoveAll(runtimePath)

	ep := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		Username("postgres").Password("pgpass").Database("cond_equiv").
		Port(25440).Locale("C").RuntimePath(runtimePath))
	if err := ep.Start(); err != nil {
		t.Fatalf("启动嵌入式 PG 失败: %v", err)
	}
	db, err := sql.Open("postgres", "host=127.0.0.1 port=25440 user=postgres password=pgpass dbname=cond_equiv sslmode=disable")
	if err != nil {
		_ = ep.Stop()
		t.Fatalf("打开连接失败: %v", err)
	}
	defer func() {
		_ = db.Close()
		_ = ep.Stop()
		_ = os.RemoveAll(runtimePath)
	}()
	ctx := context.Background()

	if _, err := db.ExecContext(ctx, `CREATE TABLE equiv (a int, b int, c int, v int)`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	// 0~3 全组合 + 游标点，覆盖字典序全部分支
	if _, err := db.ExecContext(ctx, `INSERT INTO equiv SELECT g%4, g%3, g%2, g FROM generate_series(0, 47) g`); err != nil {
		t.Fatalf("灌数据失败: %v", err)
	}

	cond, args := buildCompositeKeysetCond([]string{"a", "b", "c"}, []any{1, 1, 1})
	rowValue := `(a, b, c) > (1, 1, 1)`

	var n1, n2 int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM equiv WHERE `+rowValue).Scan(&n1); err != nil {
		t.Fatalf("行值比较查询失败: %v", err)
	}
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM equiv WHERE `+cond, args...).Scan(&n2); err != nil {
		t.Fatalf("前缀骨架查询失败: %v", err)
	}
	if n1 != n2 {
		t.Errorf("等价性破坏: 行值形式命中 %d 行, 前缀骨架形式命中 %d 行", n1, n2)
	}
	// 逐行比对命中集合（防数量巧合）
	setQuery := func(where string, a []any) map[string]bool {
		rows, err := db.QueryContext(ctx, `SELECT a, b, c FROM equiv WHERE `+where, a...)
		if err != nil {
			t.Fatalf("查询失败: %v", err)
		}
		defer rows.Close()
		m := map[string]bool{}
		for rows.Next() {
			var x, y, z int
			_ = rows.Scan(&x, &y, &z)
			m[strings.TrimSpace(itoa(x)+","+itoa(y)+","+itoa(z))] = true
		}
		return m
	}
	s1 := setQuery(rowValue, nil)
	s2 := setQuery(cond, args)
	for k := range s1 {
		if !s2[k] {
			t.Errorf("前缀骨架漏行: %s", k)
		}
	}
	for k := range s2 {
		if !s1[k] {
			t.Errorf("前缀骨架多行: %s", k)
		}
	}
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var b []byte
	neg := v < 0
	if neg {
		v = -v
	}
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	if neg {
		return "-" + string(b)
	}
	return string(b)
}

// TestCompositeKeysetUsesIndex PG 18 实测："前缀骨架"形式必须走索引而非全表扫描。
// 防回归断言：游标 SQL 出现 Seq Scan 时失败。
func TestCompositeKeysetUsesIndex(t *testing.T) {
	if os.Getenv("DBBRIDGE_TEST_EMBEDDED_PG") != "1" {
		t.Skip("跳过：需要设 DBBRIDGE_TEST_EMBEDDED_PG=1")
	}
	runtimePath := filepath.Join(os.Getenv("ProgramData"), "DBBridgeEmbeddedPGCursorIdx")
	_ = os.RemoveAll(runtimePath)

	ep := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		Username("postgres").Password("pgpass").Database("cursor_idx").
		Port(25441).Locale("C").RuntimePath(runtimePath))
	if err := ep.Start(); err != nil {
		t.Fatalf("启动嵌入式 PG 失败: %v", err)
	}
	db, err := sql.Open("postgres", "host=127.0.0.1 port=25441 user=postgres password=pgpass dbname=cursor_idx sslmode=disable")
	if err != nil {
		_ = ep.Stop()
		t.Fatalf("打开连接失败: %v", err)
	}
	defer func() {
		_ = db.Close()
		_ = ep.Stop()
		_ = os.RemoveAll(runtimePath)
	}()
	ctx := context.Background()

	if _, err := db.ExecContext(ctx, `CREATE TABLE cursor_idx (
		device_id bigint NOT NULL, seq bigint NOT NULL, payload text,
		PRIMARY KEY (device_id, seq))`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO cursor_idx
		SELECT g, g % 50000, repeat('x', 500) FROM generate_series(1, 200000) g`); err != nil {
		t.Fatalf("灌数据失败: %v", err)
	}
	if _, err := db.ExecContext(ctx, `ANALYZE cursor_idx`); err != nil {
		t.Fatalf("ANALYZE 失败: %v", err)
	}

	cond, args := buildCompositeKeysetCond([]string{"device_id", "seq"}, []any{"100000", "0"})
	var plan string
	rows, err := db.QueryContext(ctx, `EXPLAIN (ANALYZE, TIMING OFF) SELECT * FROM cursor_idx WHERE `+cond+
		` ORDER BY device_id, seq LIMIT 200`, args...)
	if err != nil {
		t.Fatalf("EXPLAIN 失败: %v", err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var l string
		_ = rows.Scan(&l)
		lines = append(lines, l)
	}
	plan = strings.Join(lines, "\n")
	t.Logf("执行计划:\n%s", plan)
	if strings.Contains(plan, "Seq Scan") {
		t.Errorf("游标条件走了全表扫描，复合主键索引未被利用:\n%s", plan)
	}
	if !strings.Contains(plan, "Index") {
		t.Errorf("执行计划未出现 Index Scan:\n%s", plan)
	}
}
