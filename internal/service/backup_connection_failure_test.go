package service

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	types "dbbridge/pkg"
)

type failingConnectBackupAdapter struct {
	types.DatabaseAdapter
	connectErr error
	closeCalls atomic.Int32
}

func (a *failingConnectBackupAdapter) Connect(context.Context, types.ConnectionConfig) error {
	return a.connectErr
}

func (a *failingConnectBackupAdapter) Close() error { a.closeCalls.Add(1); return nil }

func TestRestoreAllTablesClassifiesInvalidAndDuplicateInputsWhenConnectFails(t *testing.T) {
	const testType types.DatabaseType = "backup-connect-failure-accounting-test"
	adapter := &failingConnectBackupAdapter{connectErr: errors.New("database unavailable")}
	types.RegisterAdapter(testType, func() types.DatabaseAdapter { return adapter })

	names := []string{
		"_bak_users_20261229_101112",
		"not_a_backup",
		"_bak_orders_20261229_101113",
		"_bak_orders_20261229_101113",
	}
	result := NewBackupService().RestoreAllTables(
		context.Background(),
		types.ConnectionConfig{Type: testType},
		names,
	)

	if result.SuccessCount != 0 || result.CancelledCount != 0 {
		t.Fatalf("unexpected success/cancellation: %+v", result)
	}
	if result.FailedCount != 4 || len(result.FailedItems) != 4 {
		t.Fatalf("failed = %d (%v), want all 4 submitted entries accounted for", result.FailedCount, result.FailedItems)
	}
	if !strings.Contains(result.FailedItems[0], "连接数据库失败") {
		t.Fatalf("first valid name should report connection failure, got %q", result.FailedItems[0])
	}
	if !strings.Contains(result.FailedItems[1], "非法的备份表名") {
		t.Fatalf("malformed name should retain input-validation reason, got %q", result.FailedItems[1])
	}
	if !strings.Contains(result.FailedItems[2], "连接数据库失败") {
		t.Fatalf("second valid name should report connection failure, got %q", result.FailedItems[2])
	}
	if !strings.Contains(result.FailedItems[3], "重复的备份表名") {
		t.Fatalf("duplicate name should retain duplicate-input reason, got %q", result.FailedItems[3])
	}
	if got := adapter.closeCalls.Load(); got != 1 {
		t.Fatalf("adapter Close calls = %d, want exactly 1 after connection failure", got)
	}
}

func TestRestoreAllTablesEmptyInputDoesNotCreateAdapter(t *testing.T) {
	result := NewBackupService().RestoreAllTables(
		context.Background(),
		types.ConnectionConfig{Type: "unsupported-empty-batch-test"},
		nil,
	)
	if result.SuccessCount != 0 || result.FailedCount != 0 || result.CancelledCount != 0 ||
		len(result.RestoredItems) != 0 || len(result.FailedItems) != 0 ||
		len(result.CancelledItems) != 0 || len(result.Warnings) != 0 {
		t.Fatalf("empty batch should be a no-op, got %+v", result)
	}
}

type restoreThenCancelBackupAdapter struct {
	types.DatabaseAdapter
	cancel context.CancelFunc
	restoreErr error
	closeErr error
}

func (a *restoreThenCancelBackupAdapter) Connect(context.Context, types.ConnectionConfig) error {
	return nil
}

func (a *restoreThenCancelBackupAdapter) RestoreFromBackup(context.Context, string, string) error {
	a.cancel()
	return a.restoreErr
}

func (a *restoreThenCancelBackupAdapter) Close() error { return a.closeErr }

func TestRestoreAllTablesKeepsCurrentFailureSeparateFromLaterCancellation(t *testing.T) {
	const testType types.DatabaseType = "backup-restore-failure-then-cancel-test"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	adapter := &restoreThenCancelBackupAdapter{cancel: cancel, restoreErr: errors.New("current restore failed")}
	types.RegisterAdapter(testType, func() types.DatabaseAdapter { return adapter })

	names := []string{
		"_bak_users_20261229_101112",
		"_bak_orders_20261229_101113",
		"not_a_backup",
		"_bak_products_20261229_101114",
	}
	result := NewBackupService().RestoreAllTables(ctx, types.ConnectionConfig{Type: testType}, names)

	if result.FailedCount != 2 || len(result.FailedItems) != 2 {
		t.Fatalf("failed = %d (%v), want current restore error and malformed input", result.FailedCount, result.FailedItems)
	}
	if !strings.Contains(result.FailedItems[0], "current restore failed") {
		t.Fatalf("in-flight item must remain a failure, got %q", result.FailedItems[0])
	}
	if !strings.Contains(result.FailedItems[1], "非法的备份表名") {
		t.Fatalf("malformed input must remain a validation failure, got %q", result.FailedItems[1])
	}
	if result.CancelledCount != 2 || len(result.CancelledItems) != 2 {
		t.Fatalf("cancelled = %d (%v), want the two later valid unique items", result.CancelledCount, result.CancelledItems)
	}
	if !strings.Contains(result.CancelledItems[0], "_bak_orders_") ||
		!strings.Contains(result.CancelledItems[1], "_bak_products_") {
		t.Fatalf("later items should be recorded in input order: %v", result.CancelledItems)
	}
}

func TestRestoreAllTablesReportsAdapterCloseFailureAsWarning(t *testing.T) {
	const testType types.DatabaseType = "backup-restore-close-warning-test"
	adapter := &restoreThenCancelBackupAdapter{cancel: func() {}, restoreErr: errors.New("unused"), closeErr: errors.New("close failed")}
	types.RegisterAdapter(testType, func() types.DatabaseAdapter { return adapter })

	result := NewBackupService().RestoreAllTables(
		context.Background(),
		types.ConnectionConfig{Type: testType},
		[]string{"_bak_users_20261229_101112"},
	)
	if result.SuccessCount != 1 {
		t.Fatalf("successful restore count = %d, want 1", result.SuccessCount)
	}
	if result.FailedCount != 0 {
		t.Fatalf("close failure must not turn committed restore into failure: %+v", result)
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "close failed") {
		t.Fatalf("close failure should be a warning: %v", result.Warnings)
	}
}
