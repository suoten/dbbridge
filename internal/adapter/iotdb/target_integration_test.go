//go:build integration

package iotdb

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/apache/iotdb-client-go/v2/client"
)

const (
	backupIntegrationDatabase = "dbbridge_iotdb_adapter_backup_it"
	backupIntegrationPort     = 16667
	backupIntegrationTable    = "events"
)

type backupFaultSessionProvider struct {
	inner      sessionProvider
	beforeExec func(sql string) error
	afterExec  func(sql string, err error) error
}

func (p *backupFaultSessionProvider) GetSession() (clientSession, error) {
	session, err := p.inner.GetSession()
	if err != nil {
		return nil, err
	}
	return &backupFaultSession{
		inner:      session,
		beforeExec: p.beforeExec,
		afterExec:  p.afterExec,
	}, nil
}

func (p *backupFaultSessionProvider) Close() {
	p.inner.Close()
}

type backupFaultSession struct {
	inner      clientSession
	beforeExec func(sql string) error
	afterExec  func(sql string, err error) error
}

func (s *backupFaultSession) Query(sql string, timeoutMs int64) (rowSet, error) {
	return s.inner.Query(sql, timeoutMs)
}

func (s *backupFaultSession) Exec(sql string) error {
	if s.beforeExec != nil {
		if err := s.beforeExec(sql); err != nil {
			return err
		}
	}
	err := s.inner.Exec(sql)
	if s.afterExec != nil {
		if injected := s.afterExec(sql, err); injected != nil {
			return injected
		}
	}
	return err
}

func (s *backupFaultSession) Insert(tablet *client.Tablet) error {
	return s.inner.Insert(tablet)
}

func (s *backupFaultSession) Close() error {
	return s.inner.Close()
}

func prepareBackupIntegrationDatabase(t *testing.T) {
	t.Helper()
	admin, err := client.NewTableSession(&client.Config{
		Host:     "127.0.0.1",
		Port:     strconv.Itoa(backupIntegrationPort),
		UserName: "root",
		Password: "root",
		TimeZone: "UTC",
	}, false, 10000)
	if err != nil {
		t.Fatalf("连接 IoTDB 测试实例失败: %v", err)
	}
	quoted := `"` + backupIntegrationDatabase + `"`
	for _, sql := range []string{
		"DROP DATABASE IF EXISTS " + quoted,
		"CREATE DATABASE " + quoted,
	} {
		if err := admin.ExecuteNonQueryStatement(sql); err != nil {
			_ = admin.Close()
			t.Fatalf("准备 IoTDB 测试 database 失败: %v\nSQL: %s", err, sql)
		}
	}
	_ = admin.Close()
	t.Cleanup(func() {
		cleanup, err := client.NewTableSession(&client.Config{
			Host:     "127.0.0.1",
			Port:     strconv.Itoa(backupIntegrationPort),
			UserName: "root",
			Password: "root",
			TimeZone: "UTC",
		}, false, 10000)
		if err != nil {
			return
		}
		defer func() { _ = cleanup.Close() }()
		_ = cleanup.ExecuteNonQueryStatement("DROP DATABASE IF EXISTS " + quoted)
	})
}

func newBackupIntegrationAdapter(t *testing.T, before func(sql string) error, after func(sql string, err error) error) *Adapter {
	t.Helper()
	prepareBackupIntegrationDatabase(t)
	inner := newPoolSessionProvider("127.0.0.1", backupIntegrationPort, "root", "root",
		backupIntegrationDatabase, 10000)
	adapter := &Adapter{
		provider: &backupFaultSessionProvider{
			inner:      inner,
			beforeExec: before,
			afterExec:  after,
		},
		timePrecision: 3,
	}
	t.Cleanup(func() { _ = adapter.Close() })
	return adapter
}

func prepareBackupIntegrationTable(t *testing.T, adapter *Adapter) {
	t.Helper()
	ctx := context.Background()
	if err := adapter.ExecContext(ctx,
		`CREATE TABLE "events" ("ts" TIMESTAMP TIME, "site" STRING TAG, "v" INT32 FIELD)`); err != nil {
		t.Fatalf("创建待备份表失败: %v", err)
	}
	if err := adapter.ExecContext(ctx,
		`INSERT INTO "events" ("ts","site","v") VALUES ('2024-11-01T00:00:00.000Z','a',1)`); err != nil {
		t.Fatalf("写入待备份行失败: %v", err)
	}
}

// 以下用例在真实 IoTDB 上执行建表、备份复制、恢复暂存校验、原表存在性检查和清理，
// 仅通过 session 包装器注入指定语句的错误响应，以覆盖真实服务状态下的失败和歧义分支。
func TestBackupDropFailureIntegrationCleansBackup(t *testing.T) {
	const dropOriginal = `DROP TABLE IF EXISTS "events"`
	adapter := newBackupIntegrationAdapter(t, func(sql string) error {
		if sql == dropOriginal {
			return errors.New("simulated drop failure")
		}
		return nil
	}, nil)
	prepareBackupIntegrationTable(t, adapter)
	ctx := context.Background()

	backupName, err := adapter.BackupTable(ctx, backupIntegrationTable)
	if err == nil {
		t.Fatal("DROP 原表失败时 BackupTable 应返回错误")
	}
	if backupName != "" {
		t.Fatalf("原表仍存在且清理成功时不应返回备份名，got %q", backupName)
	}
	if !strings.Contains(err.Error(), "已清理备份表") {
		t.Fatalf("错误未说明已清理备份表: %v", err)
	}
	if exists, err := adapter.TableExists(ctx, backupIntegrationTable); err != nil || !exists {
		t.Fatalf("清理成功后原表应仍然存在: %v", err)
	}
	if rows, err := adapter.GetRowCount(ctx, backupIntegrationTable); err != nil || rows != 1 {
		t.Fatalf("清理后原表行数异常: rows=%d err=%v", rows, err)
	}
	tables, err := adapter.GetTables(ctx)
	if err != nil {
		t.Fatalf("读取表列表失败: %v", err)
	}
	for _, table := range tables {
		if strings.HasPrefix(strings.ToLower(table.Name), backupTablePrefix) {
			t.Fatalf("原表仍在时清理失败，遗留备份表 %s", table.Name)
		}
	}
}

func TestBackupDropAmbiguousIntegrationRetainsBackup(t *testing.T) {
	const dropOriginal = `DROP TABLE IF EXISTS "events"`
	adapter := newBackupIntegrationAdapter(t, nil, func(sql string, err error) error {
		if err == nil && sql == dropOriginal {
			return errors.New("simulated ambiguous drop response")
		}
		return nil
	})
	prepareBackupIntegrationTable(t, adapter)
	ctx := context.Background()

	backupName, err := adapter.BackupTable(ctx, backupIntegrationTable)
	if err == nil {
		t.Fatal("DROP 原表响应不确定时 BackupTable 应返回错误")
	}
	if backupName == "" || !regexp.MustCompile(`^_bak_events_\d{8}_\d{6}_\d{9}$`).MatchString(backupName) {
		t.Fatalf("应返回有效的备份表名，got %q", backupName)
	}
	if !strings.Contains(err.Error(), backupName) || !strings.Contains(err.Error(), "已保留") {
		t.Fatalf("错误未包含保留的备份表名: %v", err)
	}
	if exists, err := adapter.TableExists(ctx, backupIntegrationTable); err != nil || exists {
		t.Fatalf("原表已删除时不应仍存在: %v", err)
	}
	if exists, err := adapter.TableExists(ctx, backupName); err != nil || !exists {
		t.Fatalf("响应不确定时应保留备份表 %s: %v", backupName, err)
	}
	if rows, err := adapter.GetRowCount(ctx, backupName); err != nil || rows != 1 {
		t.Fatalf("保留的备份表数据不完整: rows=%d err=%v", rows, err)
	}
	if err := adapter.DropBackup(ctx, backupName); err != nil {
		t.Fatalf("清理测试备份表失败: %v", err)
	}
}

func setBackupIntegrationExecHooks(t *testing.T, adapter *Adapter, before func(sql string) error, after func(sql string, err error) error) {
	t.Helper()
	provider, ok := adapter.provider.(*backupFaultSessionProvider)
	if !ok {
		t.Fatal("测试适配器未使用故障注入 provider")
	}
	provider.beforeExec = before
	provider.afterExec = after
}

func assertIntegrationRowCount(t *testing.T, adapter *Adapter, tableName string, want int64) {
	t.Helper()
	rows, err := adapter.GetRowCount(context.Background(), tableName)
	if err != nil {
		t.Fatalf("读取 %q 行数失败: %v", tableName, err)
	}
	if rows != want {
		t.Fatalf("%q 行数 = %d, want %d", tableName, rows, want)
	}
}

func assertNoRestoreStagingTables(t *testing.T, adapter *Adapter) {
	t.Helper()
	tables, err := adapter.GetTables(context.Background())
	if err != nil {
		t.Fatalf("读取表列表失败: %v", err)
	}
	for _, table := range tables {
		if strings.HasPrefix(table.Name, restoreStagingTablePrefix) {
			t.Fatalf("恢复结束后不应遗留暂存表: %s", table.Name)
		}
	}
}

// prepareRestoreIntegrationFixture 先创建一张带 1 行数据的备份表，再重建
// 一张带 2 行数据的同名目标表，便于区分恢复是否真正发生。
func prepareRestoreIntegrationFixture(t *testing.T) (*Adapter, string) {
	t.Helper()
	ctx := context.Background()
	adapter := newBackupIntegrationAdapter(t, nil, nil)
	prepareBackupIntegrationTable(t, adapter)
	backupName, err := adapter.BackupTable(ctx, backupIntegrationTable)
	if err != nil {
		t.Fatalf("准备恢复用备份表失败: %v", err)
	}
	if !regexp.MustCompile(`^_bak_events_\d{8}_\d{6}_\d{9}$`).MatchString(backupName) {
		t.Fatalf("恢复用备份表名格式异常: %s", backupName)
	}
	if err := adapter.ExecContext(ctx,
		`CREATE TABLE "events" ("ts" TIMESTAMP TIME, "site" STRING TAG, "v" INT32 FIELD)`); err != nil {
		t.Fatalf("重建待恢复目标表失败: %v", err)
	}
	for _, sql := range []string{
		`INSERT INTO "events" ("ts","site","v") VALUES ('2024-11-02T00:00:00.000Z','a',2)`,
		`INSERT INTO "events" ("ts","site","v") VALUES ('2024-11-03T00:00:00.000Z','b',3)`,
	} {
		if err := adapter.ExecContext(ctx, sql); err != nil {
			t.Fatalf("写入待恢复目标行失败: %v", err)
		}
	}
	assertIntegrationRowCount(t, adapter, backupIntegrationTable, 2)
	assertIntegrationRowCount(t, adapter, backupName, 1)
	return adapter, backupName
}

func TestRestoreStagingCopyFailureIntegrationLeavesTargetUnchanged(t *testing.T) {
	ctx := context.Background()
	adapter, backupName := prepareRestoreIntegrationFixture(t)
	setBackupIntegrationExecHooks(t, adapter, func(sql string) error {
		if strings.HasPrefix(sql, `INSERT INTO "_rst_`) {
			return errors.New("simulated staging copy failure")
		}
		return nil
	}, nil)

	err := adapter.RestoreFromBackup(ctx, backupName, backupIntegrationTable)
	if err == nil {
		t.Fatal("暂存表复制失败时 RestoreFromBackup 应返回错误")
	}
	for _, want := range []string{"原目标表 events 未修改", backupName, "暂存表已清理"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误应包含 %q，got: %v", want, err)
		}
	}
	assertIntegrationRowCount(t, adapter, backupIntegrationTable, 2)
	assertIntegrationRowCount(t, adapter, backupName, 1)
	assertNoRestoreStagingTables(t, adapter)
}

func TestRestoreTargetCreateFailureIntegrationReportsMissingTarget(t *testing.T) {
	ctx := context.Background()
	adapter, backupName := prepareRestoreIntegrationFixture(t)
	setBackupIntegrationExecHooks(t, adapter, func(sql string) error {
		if strings.HasPrefix(sql, `CREATE TABLE "events" (`) {
			return errors.New("simulated target create failure")
		}
		return nil
	}, nil)

	err := adapter.RestoreFromBackup(ctx, backupName, backupIntegrationTable)
	if err == nil {
		t.Fatal("目标表创建失败时 RestoreFromBackup 应返回错误")
	}
	for _, want := range []string{"阶段: 创建目标表", "目标状态: 目标表不存在", backupName} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误应包含 %q，got: %v", want, err)
		}
	}
	if exists, err := adapter.TableExists(ctx, backupIntegrationTable); err != nil || exists {
		t.Fatalf("创建失败后目标表应不存在: err=%v exists=%v", err, exists)
	}
	assertIntegrationRowCount(t, adapter, backupName, 1)
	assertNoRestoreStagingTables(t, adapter)

	setBackupIntegrationExecHooks(t, adapter, nil, nil)
	if err := adapter.RestoreFromBackup(ctx, backupName, backupIntegrationTable); err != nil {
		t.Fatalf("备份与暂存校验完好时重试恢复失败: %v", err)
	}
	assertIntegrationRowCount(t, adapter, backupIntegrationTable, 1)
	assertIntegrationRowCount(t, adapter, backupName, 1)
}

func TestRestoreTargetCopyFailureIntegrationReportsPartialTarget(t *testing.T) {
	ctx := context.Background()
	adapter, backupName := prepareRestoreIntegrationFixture(t)
	setBackupIntegrationExecHooks(t, adapter, func(sql string) error {
		if strings.HasPrefix(sql, `INSERT INTO "events" (`) {
			return errors.New("simulated target copy failure")
		}
		return nil
	}, nil)

	err := adapter.RestoreFromBackup(ctx, backupName, backupIntegrationTable)
	if err == nil {
		t.Fatal("目标表复制失败时 RestoreFromBackup 应返回错误")
	}
	for _, want := range []string{"阶段: 复制目标表数据", "目标状态: 目标表存在", backupName} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误应包含 %q，got: %v", want, err)
		}
	}
	if exists, err := adapter.TableExists(ctx, backupIntegrationTable); err != nil || !exists {
		t.Fatalf("复制失败后目标表应存在以便诊断: err=%v exists=%v", err, exists)
	}
	assertIntegrationRowCount(t, adapter, backupIntegrationTable, 0)
	assertIntegrationRowCount(t, adapter, backupName, 1)
	assertNoRestoreStagingTables(t, adapter)

	setBackupIntegrationExecHooks(t, adapter, nil, nil)
	if err := adapter.RestoreFromBackup(ctx, backupName, backupIntegrationTable); err != nil {
		t.Fatalf("目标表部分恢复且备份完好时应能重新恢复: %v", err)
	}
	assertIntegrationRowCount(t, adapter, backupIntegrationTable, 1)
	assertIntegrationRowCount(t, adapter, backupName, 1)
}

func TestRestoreTargetCopyAmbiguousIntegrationReportsActualState(t *testing.T) {
	ctx := context.Background()
	adapter, backupName := prepareRestoreIntegrationFixture(t)
	setBackupIntegrationExecHooks(t, adapter, nil, func(sql string, err error) error {
		if err == nil && strings.HasPrefix(sql, `INSERT INTO "events" (`) {
			return errors.New("simulated ambiguous target copy response")
		}
		return nil
	})

	err := adapter.RestoreFromBackup(ctx, backupName, backupIntegrationTable)
	if err == nil {
		t.Fatal("COPY 响应不确定时 RestoreFromBackup 应返回错误")
	}
	for _, want := range []string{"阶段: 复制目标表数据", "目标状态: 目标表存在，当前 1 行", backupName} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误应包含 %q，got: %v", want, err)
		}
	}
	if exists, err := adapter.TableExists(ctx, backupIntegrationTable); err != nil || !exists {
		t.Fatalf("COPY 实际完成后目标表应存在: err=%v exists=%v", err, exists)
	}
	assertIntegrationRowCount(t, adapter, backupIntegrationTable, 1)
	assertIntegrationRowCount(t, adapter, backupName, 1)
	assertNoRestoreStagingTables(t, adapter)

	setBackupIntegrationExecHooks(t, adapter, nil, nil)
	if err := adapter.RestoreFromBackup(ctx, backupName, backupIntegrationTable); err != nil {
		t.Fatalf("目标表状态可确认时应能重试恢复: %v", err)
	}
	assertIntegrationRowCount(t, adapter, backupIntegrationTable, 1)
}
