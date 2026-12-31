package pgcompat

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	types "dbbridge/pkg"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
)

// TestEmbeddedPGBackupRestoreAtomic exercises real PostgreSQL transactional
// backup/restore behavior, including rollback when a dependent view blocks DROP.
func TestEmbeddedPGBackupRestoreAtomic(t *testing.T) {
	if !strings.EqualFold(envOr("DBBRIDGE_TEST_EMBEDDED_PG", ""), "1") {
		t.Skip("跳过嵌入式 PG 测试（设置 DBBRIDGE_TEST_EMBEDDED_PG=1 启用）")
	}
	ctx := context.Background()
	runtimePath := filepath.Join(os.TempDir(), "dbbridge-pg-restore-atomic")
	_ = os.RemoveAll(runtimePath)

	ep := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		// Pin the current PostgreSQL 17 binary distribution explicitly.
		// embedded-postgres v1.34.0's V17 constant points to 17.5.0, which
		// is no longer reliably served by the default repo1 Maven endpoint.
		// 17.12.0 is published in Maven Central and keeps this E2E test on
		// the maintained PostgreSQL 17 minor release line.
		Version(embeddedpostgres.PostgresVersion("17.12.0")).
		BinaryRepositoryURL("https://repo.maven.apache.org/maven2").
		Username("postgres").
		Password("pgpass").
		Database("dbbridge_restore").
		Port(54330).
		Locale("C").
		RuntimePath(runtimePath))
	if err := ep.Start(); err != nil {
		t.Fatalf("启动嵌入式 PG 失败: %v", err)
	}
	defer func() {
		_ = ep.Stop()
		_ = os.RemoveAll(runtimePath)
	}()

	pg := New("postgres")
	if err := pg.Connect(ctx, types.ConnectionConfig{
		Host: "127.0.0.1", Port: 54330, Username: "postgres", Password: "pgpass",
		Database: "dbbridge_restore",
	}); err != nil {
		t.Fatalf("连接 PG 失败: %v", err)
	}
	defer pg.Close()

	exec := func(statement string) {
		t.Helper()
		if err := pg.ExecContext(ctx, statement); err != nil {
			t.Fatalf("执行 SQL 失败: %v (SQL: %s)", err, statement)
		}
	}

	exec(`CREATE TABLE restore_atomic (id INTEGER PRIMARY KEY, value TEXT NOT NULL)`)
	exec(`INSERT INTO restore_atomic VALUES (1, 'backup-value')`)
	backupName, err := pg.BackupTable(ctx, "restore_atomic")
	if err != nil {
		t.Fatalf("备份普通表失败: %v", err)
	}
	exec(`CREATE TABLE restore_atomic (id INTEGER PRIMARY KEY, value TEXT NOT NULL)`)
	exec(`INSERT INTO restore_atomic VALUES (1, 'replacement-value')`)
	exec(`CREATE VIEW restore_atomic_view AS SELECT * FROM restore_atomic`)

	if err := pg.RestoreFromBackup(ctx, backupName, "restore_atomic"); err == nil {
		t.Fatal("目标表存在依赖视图时，恢复应失败")
	}
	var currentValue string
	if err := pg.db.QueryRowContext(ctx, `SELECT value FROM restore_atomic WHERE id = 1`).Scan(&currentValue); err != nil {
		t.Fatalf("恢复失败后读取当前表失败: %v", err)
	}
	if currentValue != "replacement-value" {
		t.Fatalf("恢复失败后当前表数据 = %q，目标表应保持原状", currentValue)
	}
	if exists, err := pg.TableExists(ctx, backupName); err != nil || !exists {
		t.Fatalf("恢复失败后备份应保留，exists=%v err=%v", exists, err)
	}
	exec(`DROP VIEW restore_atomic_view`)
	if err := pg.RestoreFromBackup(ctx, backupName, "restore_atomic"); err != nil {
		t.Fatalf("解除依赖后恢复普通表失败: %v", err)
	}
	if err := pg.db.QueryRowContext(ctx, `SELECT value FROM restore_atomic WHERE id = 1`).Scan(&currentValue); err != nil {
		t.Fatalf("读取恢复后的表失败: %v", err)
	}
	if currentValue != "backup-value" {
		t.Fatalf("恢复后的值 = %q, want backup-value", currentValue)
	}

	exec(`CREATE TABLE restore_partitioned (id INTEGER, bucket INTEGER) PARTITION BY RANGE (bucket)`)
	exec(`CREATE TABLE restore_partitioned_p0 PARTITION OF restore_partitioned FOR VALUES FROM (0) TO (10)`)
	exec(`CREATE TABLE restore_partitioned_p1 PARTITION OF restore_partitioned FOR VALUES FROM (10) TO (20)`)
	exec(`INSERT INTO restore_partitioned VALUES (1, 1), (2, 11)`)
	partitionBackup, err := pg.BackupTable(ctx, "restore_partitioned")
	if err != nil {
		t.Fatalf("备份分区表失败: %v", err)
	}
	exec(`CREATE TABLE restore_partitioned (id INTEGER, bucket INTEGER) PARTITION BY RANGE (bucket)`)
	exec(`CREATE TABLE restore_partitioned_p0 PARTITION OF restore_partitioned FOR VALUES FROM (0) TO (10)`)
	exec(`CREATE TABLE restore_partitioned_p1 PARTITION OF restore_partitioned FOR VALUES FROM (10) TO (20)`)
	exec(`INSERT INTO restore_partitioned VALUES (9, 2)`)
	if err := pg.RestoreFromBackup(ctx, partitionBackup, "restore_partitioned"); err != nil {
		t.Fatalf("恢复分区表失败: %v", err)
	}
	var rows int
	if err := pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM restore_partitioned`).Scan(&rows); err != nil {
		t.Fatalf("统计恢复后的分区表失败: %v", err)
	}
	if rows != 2 {
		t.Fatalf("恢复后的分区表行数 = %d, want 2", rows)
	}
	for _, name := range []string{"restore_partitioned_p0", "restore_partitioned_p1"} {
		if exists, err := pg.TableExists(ctx, name); err != nil || !exists {
			t.Fatalf("恢复后分区 %s 不存在，exists=%v err=%v", name, exists, err)
		}
	}

	// Nested partition hierarchy: the backup and restore must preserve both
	// intermediate partitioned tables and their leaf partitions.
	exec(`CREATE TABLE restore_nested (id INTEGER, region INTEGER, bucket INTEGER) PARTITION BY RANGE (region)`)
	exec(`CREATE TABLE restore_nested_r0 PARTITION OF restore_nested FOR VALUES FROM (0) TO (100) PARTITION BY RANGE (bucket)`)
	exec(`CREATE TABLE restore_nested_r0_p0 PARTITION OF restore_nested_r0 FOR VALUES FROM (0) TO (10)`)
	exec(`CREATE TABLE restore_nested_r0_p1 PARTITION OF restore_nested_r0 FOR VALUES FROM (10) TO (20)`)
	exec(`INSERT INTO restore_nested VALUES (1, 1, 1), (2, 1, 11)`)
	nestedBackup, err := pg.BackupTable(ctx, "restore_nested")
	if err != nil {
		t.Fatalf("备份嵌套分区表失败: %v", err)
	}
	exec(`CREATE TABLE restore_nested (id INTEGER, region INTEGER, bucket INTEGER) PARTITION BY RANGE (region)`)
	exec(`CREATE TABLE restore_nested_r0 PARTITION OF restore_nested FOR VALUES FROM (0) TO (100) PARTITION BY RANGE (bucket)`)
	exec(`CREATE TABLE restore_nested_r0_p0 PARTITION OF restore_nested_r0 FOR VALUES FROM (0) TO (10)`)
	exec(`CREATE TABLE restore_nested_r0_p1 PARTITION OF restore_nested_r0 FOR VALUES FROM (10) TO (20)`)
	exec(`INSERT INTO restore_nested VALUES (9, 1, 2)`)
	if err := pg.RestoreFromBackup(ctx, nestedBackup, "restore_nested"); err != nil {
		t.Fatalf("恢复嵌套分区表失败: %v", err)
	}
	if err := pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM restore_nested`).Scan(&rows); err != nil {
		t.Fatalf("统计恢复后的嵌套分区表失败: %v", err)
	}
	if rows != 2 {
		t.Fatalf("恢复后的嵌套分区表行数 = %d, want 2", rows)
	}
	for _, name := range []string{"restore_nested_r0", "restore_nested_r0_p0", "restore_nested_r0_p1"} {
		if exists, err := pg.TableExists(ctx, name); err != nil || !exists {
			t.Fatalf("恢复后嵌套分区 %s 不存在，exists=%v err=%v", name, exists, err)
		}
	}

	// A mixed-batch partition tree must be rejected before the target is dropped.
	exec(`CREATE TABLE _bak_restore_malformed_20261229_101112_123456789 (id INTEGER, bucket INTEGER) PARTITION BY RANGE (bucket)`)
	exec(`CREATE TABLE _bak_wrong_20261229_101112_123456788 PARTITION OF _bak_restore_malformed_20261229_101112_123456789 FOR VALUES FROM (0) TO (10)`)
	exec(`CREATE TABLE restore_malformed (id INTEGER PRIMARY KEY, value TEXT)`)
	exec(`INSERT INTO restore_malformed VALUES (1, 'keep-current')`)
	if err := pg.RestoreFromBackup(ctx, "_bak_restore_malformed_20261229_101112_123456789", "restore_malformed"); err == nil {
		t.Fatal("批次不一致的分区备份应拒绝恢复")
	}
	var malformedTargetValue string
	if err := pg.db.QueryRowContext(ctx, `SELECT value FROM restore_malformed WHERE id = 1`).Scan(&malformedTargetValue); err != nil {
		t.Fatalf("校验失败后目标表不可读取: %v", err)
	}
	if malformedTargetValue != "keep-current" {
		t.Fatalf("校验失败后目标表数据被修改: %q", malformedTargetValue)
	}
	if exists, err := pg.TableExists(ctx, "_bak_restore_malformed_20261229_101112_123456789"); err != nil || !exists {
		t.Fatalf("校验失败后备份表应保留，exists=%v err=%v", exists, err)
	}
	exec(`DROP TABLE _bak_restore_malformed_20261229_101112_123456789`)
	exec(`DROP TABLE restore_malformed`)

	// Legacy partition backups used second-resolution timestamps. They must
	// remain restorable after upgrading to nanosecond batch names.
	exec(`CREATE TABLE _bak_restore_legacy_20261229_101112 (id INTEGER, bucket INTEGER) PARTITION BY RANGE (bucket)`)
	exec(`CREATE TABLE _bak_restore_legacy_p0_20261229_101112 PARTITION OF _bak_restore_legacy_20261229_101112 FOR VALUES FROM (0) TO (10)`)
	exec(`INSERT INTO _bak_restore_legacy_20261229_101112 VALUES (1, 1)`)
	exec(`CREATE TABLE restore_legacy (id INTEGER, bucket INTEGER) PARTITION BY RANGE (bucket)`)
	exec(`CREATE TABLE restore_legacy_p0 PARTITION OF restore_legacy FOR VALUES FROM (0) TO (10)`)
	exec(`INSERT INTO restore_legacy VALUES (9, 2)`)
	if err := pg.RestoreFromBackup(ctx, "_bak_restore_legacy_20261229_101112", "restore_legacy"); err != nil {
		t.Fatalf("恢复旧版秒级时间戳分区备份失败: %v", err)
	}
	if err := pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM restore_legacy`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("旧版分区备份恢复后行数异常: rows=%d err=%v", rows, err)
	}

	// Names that fit PostgreSQL's 63-byte relation limit may still be too long
	// after adding the reversible backup prefix and batch token. Reject these
	// before any rename, preserving both ordinary tables and partition trees.
	longTable := strings.Repeat("t", 35)
	exec(`CREATE TABLE ` + `"` + longTable + `" (id INTEGER PRIMARY KEY, value TEXT)`)
	exec(`INSERT INTO ` + `"` + longTable + `" VALUES (1, 'preserve-long-name')`)
	if _, err := pg.BackupTable(ctx, longTable); err == nil {
		t.Fatal("超长备份名称应在修改原表前被拒绝")
	}
	var longValue string
	if err := pg.db.QueryRowContext(ctx, `SELECT value FROM "`+longTable+`" WHERE id = 1`).Scan(&longValue); err != nil {
		t.Fatalf("超长名称备份失败后原表不可读取: %v", err)
	}
	if longValue != "preserve-long-name" {
		t.Fatalf("超长名称备份失败后原表数据改变: %q", longValue)
	}
	// A pre-existing generated backup name must be detected before the source
	// table is renamed. Use a fixed clock to make the collision deterministic.
	exec(`CREATE TABLE restore_collision (id INTEGER PRIMARY KEY, value TEXT)`)
	exec(`INSERT INTO restore_collision VALUES (1, 'source-stays-live')`)
	collisionToken := "20261229_101112_123456789"
	exec(`CREATE TABLE "_bak_restore_collision_20261229_101112_123456789" (id INTEGER)`)
	if _, err := pg.backupTableAt(ctx, "restore_collision", mustParseBackupTime(t, collisionToken)); err == nil {
		t.Fatal("已占用的备份名应在修改源表前被拒绝")
	}
	var collisionValue string
	if err := pg.db.QueryRowContext(ctx, `SELECT value FROM restore_collision WHERE id = 1`).Scan(&collisionValue); err != nil || collisionValue != "source-stays-live" {
		t.Fatalf("备份名称冲突后源表应保持原状: value=%q err=%v", collisionValue, err)
	}
	exec(`DROP TABLE "_bak_restore_collision_20261229_101112_123456789"`)
	exec(`DROP TABLE restore_collision`)

	longPartition := strings.Repeat("p", 35)
	exec(`CREATE TABLE restore_long_partition (id INTEGER, bucket INTEGER) PARTITION BY RANGE (bucket)`)
	exec(`CREATE TABLE "` + longPartition + `" PARTITION OF restore_long_partition FOR VALUES FROM (0) TO (10)`)
	exec(`INSERT INTO restore_long_partition VALUES (1, 1)`)
	if _, err := pg.BackupTable(ctx, "restore_long_partition"); err == nil {
		t.Fatal("超长分区备份名称应在修改分区树前被拒绝")
	}
	if err := pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM restore_long_partition`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("超长分区名称备份失败后父表数据异常: rows=%d err=%v", rows, err)
	}
	if exists, err := pg.TableExists(ctx, longPartition); err != nil || !exists {
		t.Fatalf("超长分区名称备份失败后原分区应保留: exists=%v err=%v", exists, err)
	}
	exec(`DROP TABLE "` + longTable + `"`)
	exec(`DROP TABLE restore_long_partition`)

	// A late partition rename failure must roll back the earlier target DROP
	// and preserve the entire backup tree for a subsequent retry.
	exec(`CREATE TABLE _bak_restore_rollback_20261229_101112_123456789 (id INTEGER, bucket INTEGER) PARTITION BY RANGE (bucket)`)
	exec(`CREATE TABLE _bak_restore_rollback_p0_20261229_101112_123456789 PARTITION OF _bak_restore_rollback_20261229_101112_123456789 FOR VALUES FROM (0) TO (10)`)
	exec(`INSERT INTO _bak_restore_rollback_20261229_101112_123456789 VALUES (1, 1)`)
	exec(`CREATE TABLE restore_rollback (id INTEGER PRIMARY KEY, value TEXT)`)
	exec(`INSERT INTO restore_rollback VALUES (1, 'must-survive-rollback')`)
	exec(`CREATE TABLE restore_rollback_p0 (id INTEGER)`)
	rollbackBackup := "_bak_restore_rollback_20261229_101112_123456789"
	if err := pg.RestoreFromBackup(ctx, rollbackBackup, "restore_rollback"); err == nil {
		t.Fatal("分区重命名目标冲突时恢复应失败")
	}
	var rollbackValue string
	if err := pg.db.QueryRowContext(ctx, `SELECT value FROM restore_rollback WHERE id = 1`).Scan(&rollbackValue); err != nil || rollbackValue != "must-survive-rollback" {
		t.Fatalf("分区恢复失败后目标表未完整回滚: value=%q err=%v", rollbackValue, err)
	}
	for _, name := range []string{rollbackBackup, "_bak_restore_rollback_p0_20261229_101112_123456789"} {
		if exists, err := pg.TableExists(ctx, name); err != nil || !exists {
			t.Fatalf("恢复失败后备份对象 %s 应保留: exists=%v err=%v", name, exists, err)
		}
	}
	exec(`DROP TABLE restore_rollback_p0`)
	if err := pg.RestoreFromBackup(ctx, rollbackBackup, "restore_rollback"); err != nil {
		t.Fatalf("解除分区名称冲突后重试恢复失败: %v", err)
	}
	if err := pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM restore_rollback`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("重试恢复后的分区数据异常: rows=%d err=%v", rows, err)
	}

	// Concurrent backup attempts against one source table must serialize. Exactly
	// one may rename the source; the other must fail without creating a second
	// partially named backup tree.
	exec(`CREATE TABLE restore_concurrent_backup (id INTEGER PRIMARY KEY, value TEXT)`)
	exec(`INSERT INTO restore_concurrent_backup VALUES (1, 'single-winner')`)
	concurrentTime := mustParseBackupTime(t, "20261229_101112_123456780")
	start := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := pg.backupTableAt(ctx, "restore_concurrent_backup", concurrentTime)
			results <- err
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	successes, failures := 0, 0
	for err := range results {
		if err == nil {
			successes++
		} else {
			failures++
		}
	}
	if successes != 1 || failures != 1 {
		t.Fatalf("并发备份结果不符合串行化预期: success=%d failure=%d", successes, failures)
	}
	if exists, err := pg.TableExists(ctx, "restore_concurrent_backup"); err != nil || exists {
		t.Fatalf("并发备份成功后源表应只被重命名一次: exists=%v err=%v", exists, err)
	}
	if exists, err := pg.TableExists(ctx, "_bak_restore_concurrent_backup_20261229_101112_123456780"); err != nil || !exists {
		t.Fatalf("并发备份应只留下一个完整备份: exists=%v err=%v", exists, err)
	}
	exec(`DROP TABLE "_bak_restore_concurrent_backup_20261229_101112_123456780"`)

	// DropBackup on a partitioned backup must remove the parent and all descendants.
	exec(`CREATE TABLE restore_drop_backup (id INTEGER, bucket INTEGER) PARTITION BY RANGE (bucket)`)
	exec(`CREATE TABLE restore_drop_backup_p0 PARTITION OF restore_drop_backup FOR VALUES FROM (0) TO (10)`)
	exec(`INSERT INTO restore_drop_backup VALUES (1, 1)`)
	dropBackup, err := pg.BackupTable(ctx, "restore_drop_backup")
	if err != nil {
		t.Fatalf("创建待删除的分区备份失败: %v", err)
	}
	if err := pg.DropBackup(ctx, dropBackup); err != nil {
		t.Fatalf("删除分区备份失败: %v", err)
	}
	// Recreate a live business table with the same name after deleting its
	// backup, then prove DropBackup refuses to treat that name as a backup.
	exec(`CREATE TABLE restore_drop_backup (id INTEGER PRIMARY KEY, value TEXT)`)
	exec(`INSERT INTO restore_drop_backup VALUES (1, 'business-data')`)
	if err := pg.DropBackup(ctx, "restore_drop_backup"); err == nil {
		t.Fatal("DropBackup 必须拒绝删除不带备份标识的业务表")
	}
	if exists, err := pg.TableExists(ctx, "restore_drop_backup"); err != nil || !exists {
		t.Fatalf("拒绝非法备份名后业务表应保留: exists=%v err=%v", exists, err)
	}
	if exists, err := pg.TableExists(ctx, dropBackup); err != nil || exists {
		t.Fatalf("删除备份后父表仍存在: exists=%v err=%v", exists, err)
	}
	var remaining int
	if err := pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relname LIKE '_bak_restore_drop_backup_p0_%'`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("删除备份后仍残留子分区: count=%d err=%v", remaining, err)
	}

	t.Logf("普通表备份 %s、分区表备份 %s 和嵌套分区表备份 %s 均已成功恢复", backupName, partitionBackup, nestedBackup)
}

func mustParseBackupTime(t *testing.T, token string) time.Time {
	t.Helper()
	layout := "20060102_150405"
	parseValue := token
	if len(token) == len("20060102_150405_000000000") {
		// Backup identifiers use an underscore as a separator, while Go's
		// fractional-second layout requires a decimal point.
		parseValue = token[:15] + "." + token[16:]
		layout = "20060102_150405.000000000"
	}
	parsed, err := time.Parse(layout, parseValue)
	if err != nil {
		t.Fatalf("解析测试备份时间失败: %v", err)
	}
	return parsed
}
