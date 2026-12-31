package service

import (
	"context"
	"strings"
	"testing"
	"time"

	types "dbbridge/pkg"
)

type connectCancellationAdapter struct {
	types.DatabaseAdapter
	connectStarted chan struct{}
}

func (a *connectCancellationAdapter) Connect(ctx context.Context, _ types.ConnectionConfig) error {
	close(a.connectStarted)
	<-ctx.Done()
	return ctx.Err()
}

func (a *connectCancellationAdapter) Close() error { return nil }

func TestRestoreAllTablesClassifiesInputsWhenConnectIsCancelled(t *testing.T) {
	const testType types.DatabaseType = "backup-connect-cancel-test"
	adapter := &connectCancellationAdapter{connectStarted: make(chan struct{})}
	types.RegisterAdapter(testType, func() types.DatabaseAdapter { return adapter })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan RestoreResult, 1)
	go func() {
		done <- NewBackupService().RestoreAllTables(ctx, types.ConnectionConfig{Type: testType}, []string{
			"_bak_users_20261229_101112",
			"not_a_backup",
			"_bak_orders_20261229_101113",
			"_bak_orders_20261229_101113",
			"_bak_products_20261229_101114",
		})
	}()

	select {
	case <-adapter.connectStarted:
		cancel()
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("database connection did not start")
	}

	select {
	case result := <-done:
		if result.SuccessCount != 0 {
			t.Fatalf("SuccessCount = %d, want 0", result.SuccessCount)
		}
		if result.CancelledCount != 3 || len(result.CancelledItems) != 3 {
			t.Fatalf("cancelled = %d (%v), want 3 unique valid names", result.CancelledCount, result.CancelledItems)
		}
		if result.FailedCount != 2 || len(result.FailedItems) != 2 {
			t.Fatalf("failed = %d (%v), want malformed and duplicate inputs", result.FailedCount, result.FailedItems)
		}
		if !strings.Contains(result.FailedItems[0], "非法的备份表名") {
			t.Fatalf("malformed input should remain a failure, got %v", result.FailedItems[0])
		}
		if !strings.Contains(result.FailedItems[1], "重复的备份表名") {
			t.Fatalf("duplicate input should remain a failure, got %v", result.FailedItems[1])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("batch restore did not return after connection cancellation")
	}
}
