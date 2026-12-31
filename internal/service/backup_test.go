// Package service - 备份服务安全回归测试
//
// 针对 P1 级安全修复的回归：
//   - RestoreTable/RestoreAllTables/DeleteBackup 必须校验备份表名格式，
//     防止任意表名触发 DROP/RENAME（旧实现可删除生产库任意表）
//   - FailedItems 必须携带失败原因
package service

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dbbridge/internal/adapter/sqlite"
	types "dbbridge/pkg"
)

// newTestAdapter 创建内存 SQLite 适配器并建一张业务表
func newTestAdapter(t *testing.T) types.DatabaseAdapter {
	t.Helper()
	a := &sqlite.Adapter{}
	if err := a.Connect(context.Background(), types.ConnectionConfig{Database: ":memory:"}); err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	if err := a.ExecContext(context.Background(),
		`CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT)`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	return a
}

// TestDeleteBackupRejectsNonBackupName 非备份表名必须被拒绝，绝不能 DROP 任意表
func TestDeleteBackupRejectsNonBackupName(t *testing.T) {
	s := NewBackupService()
	config := types.ConnectionConfig{Type: types.SQLite, Database: ":memory:"}

	// 连接层无法共享内存库，直接验证服务层的格式校验逻辑（不需要真实库连接）
	err := s.DeleteBackup(context.Background(), config, "users")
	if err == nil {
		t.Fatal("DeleteBackup('users') 应报错：不是合法备份表名")
	}
	if !strings.Contains(err.Error(), "非法的备份表名") {
		t.Errorf("错误信息应说明原因，got: %v", err)
	}

	// 恶意构造：试图让 RestoreFromBackup DROP 其他表
	err = s.DeleteBackup(context.Background(), config, "important_data")
	if err == nil {
		t.Fatal("DeleteBackup('important_data') 应报错")
	}

	// 合法格式（任意原表名 + 时间戳）应通过格式校验（不要求表真实存在）
	err = s.DeleteBackup(context.Background(), config, "_bak_users_20260915_120000")
	if err != nil && strings.Contains(err.Error(), "非法的备份表名") {
		t.Errorf("合法格式的备份名不应被格式校验拒绝: %v", err)
	}
}

// TestRestoreTableRejectsNonBackupName RestoreTable 同样必须校验
func TestBackupNameParsingSupportsNanosecondBatches(t *testing.T) {
	tests := []struct {
		name string
		want string
	}{
		{name: "_bak_users_20260915_120000", want: "users"},
		{name: "_bak_orders_archive_20261229_101112_123456789", want: "orders_archive"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if !isValidBackupName(tc.name) {
				t.Fatalf("generated backup name rejected: %q", tc.name)
			}
			if got := ParseBackupName(tc.name); got != tc.want {
				t.Fatalf("ParseBackupName(%q) = %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

func TestBackupNameParsingRejectsInvalidCalendarTimestamp(t *testing.T) {
	for _, name := range []string{
		"_bak_users_20261340_251199",
		"_bak_users_20261229_246000_123456789",
		"_bak_users_20261229_101112_1234567890",
	} {
		if isValidBackupName(name) {
			t.Errorf("invalid backup timestamp accepted: %q", name)
		}
	}
}

func TestBackupNameParsingRejectsMalformedNanosecondBatch(t *testing.T) {
	for _, name := range []string{
		"_bak_users_20261229_101112_123",
		"_bak_users_20261229_101112_1234567890",
		"_bak_users_20261229_101112_abcdefghi",
	} {
		if isValidBackupName(name) {
			t.Errorf("malformed backup name accepted: %q", name)
		}
	}
}

func TestRestoreTableRejectsNonBackupName(t *testing.T) {
	s := NewBackupService()
	config := types.ConnectionConfig{Type: types.SQLite, Database: ":memory:"}

	_, err := s.RestoreTable(context.Background(), config, "production_table")
	if err == nil || !strings.Contains(err.Error(), "非法的备份表名") {
		t.Fatalf("RestoreTable 应拒绝非法备份名, got: %v", err)
	}
}

// TestRestoreAllTablesReportsFailureReason 批量恢复的 FailedItems 必须带原因
func TestRestoreAllTablesReportsFailureReason(t *testing.T) {
	s := NewBackupService()
	config := types.ConnectionConfig{Type: types.SQLite, Database: ":memory:"}

	result := s.RestoreAllTables(context.Background(), config, []string{"not_a_backup"})
	if result.FailedCount != 1 {
		t.Fatalf("FailedCount = %d, want 1", result.FailedCount)
	}
	if len(result.FailedItems) != 1 || !strings.Contains(result.FailedItems[0], "非法的备份表名") {
		t.Fatalf("FailedItems 应包含失败原因, got: %v", result.FailedItems)
	}
}

// TestSQLiteBackupVisibleInTableList 备份表必须出现在 GetTables 结果中，
// 否则备份管理页面列表为空（旧实现 NOT LIKE '\_%' 把下划线开头表全部过滤掉了）
func TestRestoreAllTablesClassifiesCancelledAndInvalidItems(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	names := []string{
		"_bak_users_20261229_101112",
		"not_a_backup",
		"_bak_orders_20261229_101113_123456789",
		"_bak_orders_20261229_101113_123456789",
	}
	result := NewBackupService().RestoreAllTables(ctx, types.ConnectionConfig{Type: types.SQLite, Database: ":memory:"}, names)

	if result.SuccessCount != 0 {
		t.Fatalf("SuccessCount = %d, want 0", result.SuccessCount)
	}
	if result.CancelledCount != 2 || len(result.CancelledItems) != 2 {
		t.Fatalf("cancelled items = %d (%v), want 2", result.CancelledCount, result.CancelledItems)
	}
	if result.FailedCount != 2 || len(result.FailedItems) != 2 ||
		!strings.Contains(result.FailedItems[0], "非法的备份表名") ||
		!strings.Contains(result.FailedItems[1], "重复的备份表名") {
		t.Fatalf("invalid and duplicate items should remain failures, got count=%d items=%v", result.FailedCount, result.FailedItems)
	}
	if result.RestoredItems != nil {
		t.Fatalf("RestoredItems = %v, want nil", result.RestoredItems)
	}
}

func TestGetBackupTablesIgnoresMalformedBackupLikeTables(t *testing.T) {
	ctx := context.Background()
	database := filepath.Join(t.TempDir(), "backup-list.db")
	config := types.ConnectionConfig{Type: types.SQLite, Database: database}
	a := &sqlite.Adapter{}
	if err := a.Connect(ctx, config); err != nil {
		t.Fatalf("连接 SQLite 测试库失败: %v", err)
	}
	for _, statement := range []string{
		`CREATE TABLE users (id INTEGER PRIMARY KEY)`,
		`CREATE TABLE _bak_notes (id INTEGER)`,
		`CREATE TABLE _bak_orders_20261229_101112_123456789 (id INTEGER)`,
	} {
		if err := a.ExecContext(ctx, statement); err != nil {
			_ = a.Close()
			t.Fatalf("创建测试表失败: %v", err)
		}
	}
	if err := a.Close(); err != nil {
		t.Fatalf("关闭 SQLite 测试库失败: %v", err)
	}

	backups, err := NewBackupService().GetBackupTables(ctx, config)
	if err != nil {
		t.Fatalf("获取备份列表失败: %v", err)
	}
	if len(backups) != 1 {
		t.Fatalf("应只展示合法备份，got: %#v", backups)
	}
	if backups[0].BackupName != "_bak_orders_20261229_101112_123456789" ||
		backups[0].OriginalName != "orders" {
		t.Fatalf("合法备份信息解析错误: %#v", backups[0])
	}
}

func TestSQLiteBackupVisibleInTableList(t *testing.T) {
	a := newTestAdapter(t)
	ctx := context.Background()

	backupName, err := a.BackupTable(ctx, "users")
	if err != nil {
		t.Fatalf("备份失败: %v", err)
	}

	tables, err := a.GetTables(ctx)
	if err != nil {
		t.Fatalf("GetTables 失败: %v", err)
	}
	found := false
	for _, tb := range tables {
		if tb.Name == backupName {
			found = true
		}
	}
	if !found {
		t.Errorf("备份表 %s 未出现在 GetTables 结果中（备份管理页将看不到它）", backupName)
	}
}

type blockingRestoreAdapter struct {
	types.DatabaseAdapter
	started chan struct{}
	calls   atomic.Int32
}

func (a *blockingRestoreAdapter) Connect(context.Context, types.ConnectionConfig) error { return nil }
func (a *blockingRestoreAdapter) Close() error                                          { return nil }
func (a *blockingRestoreAdapter) RestoreFromBackup(ctx context.Context, _, _ string) error {
	a.calls.Add(1)
	select {
	case a.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestRestoreAllTablesStopsStartingWorkAfterInFlightCancellation(t *testing.T) {
	const testType types.DatabaseType = "backup-cancel-test"
	adapter := &blockingRestoreAdapter{started: make(chan struct{}, 1)}
	types.RegisterAdapter(testType, func() types.DatabaseAdapter { return adapter })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	names := []string{
		"_bak_users_20261229_101112",
		"_bak_orders_20261229_101113",
	}
	done := make(chan RestoreResult, 1)
	go func() {
		done <- NewBackupService().RestoreAllTables(ctx, types.ConnectionConfig{Type: testType}, names)
	}()

	select {
	case <-adapter.started:
	case <-time.After(2 * time.Second):
		t.Fatal("first restore did not start")
	}
	cancel()

	select {
	case result := <-done:
		if result.FailedCount != 1 || len(result.FailedItems) != 1 {
			t.Fatalf("in-flight restore should be reported as failed, got count=%d items=%v", result.FailedCount, result.FailedItems)
		}
		if result.CancelledCount != 1 || len(result.CancelledItems) != 1 {
			t.Fatalf("not-yet-started restore should be cancelled, got count=%d items=%v", result.CancelledCount, result.CancelledItems)
		}
		if got := adapter.calls.Load(); got != 1 {
			t.Fatalf("RestoreFromBackup calls = %d, want exactly 1", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("batch restore did not stop after cancellation")
	}
}

type committedCleanupRestoreAdapter struct {
	types.DatabaseAdapter
	calls     atomic.Int32
	closeErr  error
	restoreOK bool
	dropErr   error
}

func (a *committedCleanupRestoreAdapter) GetTables(context.Context) ([]types.TableMeta, error) {
	return []types.TableMeta{{Name: "_bak_users_20261229_101112"}}, nil
}

func (a *committedCleanupRestoreAdapter) DropBackup(context.Context, string) error {
	return a.dropErr
}

func (a *committedCleanupRestoreAdapter) Connect(context.Context, types.ConnectionConfig) error {
	return nil
}
func (a *committedCleanupRestoreAdapter) Close() error { return a.closeErr }
func (a *committedCleanupRestoreAdapter) RestoreFromBackup(context.Context, string, string) error {
	a.calls.Add(1)
	if a.restoreOK {
		return nil
	}
	return &types.RestoreCommittedError{Err: errors.New("foreign key pragma cleanup failed")}
}


func TestRestoreAllTablesRejectsDuplicateBackupNames(t *testing.T) {
	const testType types.DatabaseType = "backup-duplicate-name-test"
	adapter := &committedCleanupRestoreAdapter{restoreOK: true}
	types.RegisterAdapter(testType, func() types.DatabaseAdapter { return adapter })

	result := NewBackupService().RestoreAllTables(
		context.Background(),
		types.ConnectionConfig{Type: testType},
		[]string{
			"_bak_users_20261229_101112",
			"_bak_users_20261229_101112",
			"_bak_orders_20261229_101113",
		},
	)
	if result.SuccessCount != 2 || result.FailedCount != 1 {
		t.Fatalf("result counts = success %d, failed %d; want success 2, failed 1", result.SuccessCount, result.FailedCount)
	}
	if len(result.RestoredItems) != 2 || result.RestoredItems[0] != "users" || result.RestoredItems[1] != "orders" {
		t.Fatalf("restored items = %v, want [users orders]", result.RestoredItems)
	}
	if len(result.FailedItems) != 1 || !strings.Contains(result.FailedItems[0], "重复的备份表名") {
		t.Fatalf("duplicate input should be reported explicitly, got %v", result.FailedItems)
	}
	if got := adapter.calls.Load(); got != 2 {
		t.Fatalf("RestoreFromBackup calls = %d, want 2 (one per unique backup)", got)
	}
}

func TestRestoreAllTablesReportsCommittedCleanupAsSuccessWithWarning(t *testing.T) {
	const testType types.DatabaseType = "backup-committed-warning-test"
	adapter := &committedCleanupRestoreAdapter{}
	types.RegisterAdapter(testType, func() types.DatabaseAdapter { return adapter })

	result := NewBackupService().RestoreAllTables(
		context.Background(),
		types.ConnectionConfig{Type: testType},
		[]string{"_bak_users_20261229_101112"},
	)
	if result.SuccessCount != 1 || result.FailedCount != 0 {
		t.Fatalf("committed restore should count as success, got success=%d failed=%d", result.SuccessCount, result.FailedCount)
	}
	if len(result.RestoredItems) != 1 || result.RestoredItems[0] != "users" {
		t.Fatalf("restored items = %v, want [users]", result.RestoredItems)
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "foreign key pragma cleanup failed") {
		t.Fatalf("cleanup warning missing: %v", result.Warnings)
	}
	if got := adapter.calls.Load(); got != 1 {
		t.Fatalf("restore calls = %d, want 1", got)
	}
}

func TestRestoreTableReportsCommittedCleanupWithOriginalName(t *testing.T) {
	const testType types.DatabaseType = "backup-single-committed-warning-test"
	adapter := &committedCleanupRestoreAdapter{}
	types.RegisterAdapter(testType, func() types.DatabaseAdapter { return adapter })

	originalName, err := NewBackupService().RestoreTable(
		context.Background(),
		types.ConnectionConfig{Type: testType},
		"_bak_users_20261229_101112",
	)
	var committedErr *types.RestoreCommittedError
	if !errors.As(err, &committedErr) {
		t.Fatalf("expected committed cleanup warning, got original=%q err=%v", originalName, err)
	}
	if originalName != "users" {
		t.Fatalf("original name = %q, want users", originalName)
	}
	if got := adapter.calls.Load(); got != 1 {
		t.Fatalf("restore calls = %d, want 1", got)
	}
}

func TestRestoreTableReportsConnectionCloseFailureAfterCommit(t *testing.T) {
	const testType types.DatabaseType = "backup-close-warning-test"
	adapter := &committedCleanupRestoreAdapter{
		restoreOK: true,
		closeErr:  errors.New("database connection close failed"),
	}
	types.RegisterAdapter(testType, func() types.DatabaseAdapter { return adapter })

	originalName, err := NewBackupService().RestoreTable(
		context.Background(),
		types.ConnectionConfig{Type: testType},
		"_bak_users_20261229_101112",
	)
	var committedErr *types.RestoreCommittedError
	if !errors.As(err, &committedErr) {
		t.Fatalf("expected committed cleanup warning, got original=%q err=%v", originalName, err)
	}
	if originalName != "users" {
		t.Fatalf("original name = %q, want users", originalName)
	}
	if !strings.Contains(err.Error(), "database connection close failed") {
		t.Fatalf("connection close failure missing from error: %v", err)
	}
}

func TestRestoreAllTablesReportsConnectionCloseFailureAsWarning(t *testing.T) {
	const testType types.DatabaseType = "backup-batch-close-warning-test"
	adapter := &committedCleanupRestoreAdapter{
		restoreOK: true,
		closeErr:  errors.New("database connection close failed"),
	}
	types.RegisterAdapter(testType, func() types.DatabaseAdapter { return adapter })

	result := NewBackupService().RestoreAllTables(
		context.Background(),
		types.ConnectionConfig{Type: testType},
		[]string{"_bak_users_20261229_101112"},
	)
	if result.SuccessCount != 1 || result.FailedCount != 0 {
		t.Fatalf("restore should remain successful, got success=%d failed=%d", result.SuccessCount, result.FailedCount)
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "database connection close failed") {
		t.Fatalf("connection close warning missing: %v", result.Warnings)
	}
}

func TestGetBackupTablesReportsConnectionCloseFailure(t *testing.T) {
	const testType types.DatabaseType = "backup-list-close-warning-test"
	adapter := &committedCleanupRestoreAdapter{
		closeErr: errors.New("database connection close failed"),
	}
	types.RegisterAdapter(testType, func() types.DatabaseAdapter { return adapter })

	backups, err := NewBackupService().GetBackupTables(
		context.Background(),
		types.ConnectionConfig{Type: testType},
	)
	if len(backups) != 1 || backups[0].BackupName != "_bak_users_20261229_101112" {
		t.Fatalf("backups = %v, want the users backup", backups)
	}
	var listWarning *types.BackupListWarning
	if !errors.As(err, &listWarning) {
		t.Fatalf("expected backup list cleanup warning, got %v", err)
	}
	if !strings.Contains(err.Error(), "database connection close failed") {
		t.Fatalf("connection close failure missing from error: %v", err)
	}
}

func TestDeleteBackupReportsConnectionCloseFailure(t *testing.T) {
	const testType types.DatabaseType = "backup-delete-close-warning-test"
	adapter := &committedCleanupRestoreAdapter{
		closeErr: errors.New("database connection close failed"),
	}
	types.RegisterAdapter(testType, func() types.DatabaseAdapter { return adapter })

	err := NewBackupService().DeleteBackup(
		context.Background(),
		types.ConnectionConfig{Type: testType},
		"_bak_users_20261229_101112",
	)
	var deletedErr *types.BackupDeletedError
	if !errors.As(err, &deletedErr) {
		t.Fatalf("expected committed deletion warning, got %v", err)
	}
	if !strings.Contains(err.Error(), "database connection close failed") {
		t.Fatalf("connection close failure missing from error: %v", err)
	}
}
