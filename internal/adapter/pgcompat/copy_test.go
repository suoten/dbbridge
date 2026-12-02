package pgcompat

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	"testing"

	_ "github.com/lib/pq"
	embeddedpostgres "github.com/fergusstrange/embedded-postgres"

	types "dbbridge/pkg"
)

// TestWriteDataCopySpecialChars COPY 写入路径的转义正确性：
// 反斜杠、换行、制表符、引号、中文、emoji 在 COPY 文本协议下不损坏。
// 失败案例背景：COPY 转义是 text format 特有逻辑，与参数化 INSERT 不同。
func TestWriteDataCopySpecialChars(t *testing.T) {
	if os.Getenv("DBBRIDGE_TEST_EMBEDDED_PG") != "1" {
		t.Skip("跳过：需要设 DBBRIDGE_TEST_EMBEDDED_PG=1")
	}
	runtimePath := filepath.Join(os.Getenv("ProgramData"), "DBBridgeEmbeddedPGCopyTest")
	_ = os.RemoveAll(runtimePath)

	ep := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		Username("postgres").Password("pgpass").Database("copy_test").
		Port(25434).Locale("C").RuntimePath(runtimePath))
	if err := ep.Start(); err != nil {
		t.Fatalf("启动嵌入式 PG 失败: %v", err)
	}
	db, err := sql.Open("postgres", "host=127.0.0.1 port=25434 user=postgres password=pgpass dbname=copy_test sslmode=disable")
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

	a := New("postgres")
	if err := a.Connect(ctx, types.ConnectionConfig{
		Type: types.PostgreSQL, Host: "127.0.0.1", Port: 25434,
		Username: "postgres", Password: "pgpass", Database: "copy_test", SSLMode: "disable",
	}); err != nil {
		t.Fatalf("适配器连接失败: %v", err)
	}
	defer a.Close()

	if _, err := db.ExecContext(ctx, `CREATE TABLE copy_esc (
		id int PRIMARY KEY,
		note text,
		val numeric,
		created timestamp
	)`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}

	// 特殊字符全集 + 空值混排（多行触发多批 COPY 流）
	tricky := []string{
		`反斜杠\尾随`,
		"换行\n第二行\r\n回车",
		`制表符	分隔`,
		`双引号"与'单引号`,
		"中文内容, emoji 🚀, 分号; 波浪~",
		`反斜杠序列\n\t\"`,
	}
	rows := make([]types.Row, 0, len(tricky))
	for i, note := range tricky {
		rows = append(rows, types.Row{
			"id":      fmt.Sprintf("%d", i+1),
			"note":    note,
			"val":     nil,
			"created": "2026-12-02 09:00:00",
		})
	}
	rows = append(rows, types.Row{"id": "99", "note": nil, "val": "3.14", "created": nil})

	if err := a.WriteData(ctx, "copy_esc", []string{"id", "note", "val", "created"}, rows); err != nil {
		t.Fatalf("COPY 写入失败: %v", err)
	}

	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM copy_esc`).Scan(&n); err != nil || n != len(tricky)+1 {
		t.Fatalf("行数 = %d (err=%v), 期望 %d", n, err, len(tricky)+1)
	}
	for i, want := range tricky {
		var got string
		if err := db.QueryRow(`SELECT note FROM copy_esc WHERE id = $1`, i+1).Scan(&got); err != nil {
			t.Fatalf("读取第 %d 行失败: %v", i+1, err)
		}
		if got != want {
			t.Errorf("第 %d 行内容损坏:\n  期望 %q\n  实际 %q", i+1, want, got)
		}
	}
	var val sql.NullString
	if err := db.QueryRow(`SELECT val FROM copy_esc WHERE id = 99`).Scan(&val); err != nil || !val.Valid || val.String != "3.14" {
		t.Errorf("数值行错误: %v (err=%v)", val, err)
	}
}

// TestWriteDataBinaryFallsBackToInsert 含 bytea 值的批回退参数化 INSERT，
// 二进制内容不被 COPY 文本协议破坏。
func TestWriteDataBinaryFallsBackToInsert(t *testing.T) {
	if os.Getenv("DBBRIDGE_TEST_EMBEDDED_PG") != "1" {
		t.Skip("跳过：需要设 DBBRIDGE_TEST_EMBEDDED_PG=1")
	}
	runtimePath := filepath.Join(os.Getenv("ProgramData"), "DBBridgeEmbeddedPGCopyBinTest")
	_ = os.RemoveAll(runtimePath)

	ep := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		Username("postgres").Password("pgpass").Database("copy_bin").
		Port(25436).Locale("C").RuntimePath(runtimePath))
	if err := ep.Start(); err != nil {
		t.Fatalf("启动嵌入式 PG 失败: %v", err)
	}
	db, err := sql.Open("postgres", "host=127.0.0.1 port=25436 user=postgres password=pgpass dbname=copy_bin sslmode=disable")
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

	a := New("postgres")
	if err := a.Connect(ctx, types.ConnectionConfig{
		Type: types.PostgreSQL, Host: "127.0.0.1", Port: 25436,
		Username: "postgres", Password: "pgpass", Database: "copy_bin", SSLMode: "disable",
	}); err != nil {
		t.Fatalf("适配器连接失败: %v", err)
	}
	defer a.Close()

	if _, err := db.ExecContext(ctx, `CREATE TABLE bin_test (
		id int PRIMARY KEY,
		data bytea
	)`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}

	// 非法 UTF-8 二进制内容（0x00-0xFF 全量一小段），检验保真
	payload := make([]byte, 256)
	for i := range payload {
		payload[i] = byte(i)
	}
	rows := []types.Row{
		{"id": 1, "data": payload},
		{"id": 2, "data": nil},
	}
	if err := a.WriteData(ctx, "bin_test", []string{"id", "data"}, rows); err != nil {
		t.Fatalf("写入失败（应回退 INSERT 路径）: %v", err)
	}

	var got []byte
	if err := db.QueryRow(`SELECT data FROM bin_test WHERE id = 1`).Scan(&got); err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if len(got) != 256 {
		t.Fatalf("二进制长度 = %d, 期望 256", len(got))
	}
	for i := range payload {
		if got[i] != payload[i] {
			t.Fatalf("二进制内容在第 %d 字节不一致", i)
		}
	}
	var isNull sql.NullString
	if err := db.QueryRow(`SELECT data FROM bin_test WHERE id = 2`).Scan(&isNull); err != nil || isNull.Valid {
		t.Errorf("NULL bytea 行错误: %v (err=%v)", isNull, err)
	}
}
