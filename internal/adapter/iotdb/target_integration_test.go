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

// 以下两个用例在真实 IoTDB 上执行建表、备份复制、原表存在性检查和备份清理，
// 仅通过 session 包装器注入 DROP 原表的错误响应，以覆盖真实服务状态下的失败和歧义分支。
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
