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
