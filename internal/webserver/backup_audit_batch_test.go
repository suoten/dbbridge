package webserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dbbridge/internal/history"
	"dbbridge/internal/service"
	types "dbbridge/pkg"
)

type auditBatchRestoreAdapter struct {
	types.DatabaseAdapter
	restoreErrors map[string]error
}

func (a *auditBatchRestoreAdapter) Connect(context.Context, types.ConnectionConfig) error {
	return nil
}

func (a *auditBatchRestoreAdapter) Close() error { return nil }

func (a *auditBatchRestoreAdapter) RestoreFromBackup(_ context.Context, backupName, _ string) error {
	return a.restoreErrors[backupName]
}

func TestHandleBatchRestoreAuditsSuccessFailureAndCleanupWarning(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("HOME", configDir)
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("APPDATA", configDir)
	store, err := history.NewStore()
	if err != nil {
		t.Fatalf("create history store: %v", err)
	}
	defer store.Close()

	const dbType types.DatabaseType = "web-batch-audit-details-test"
	adapter := &auditBatchRestoreAdapter{restoreErrors: map[string]error{
		"_bak_orders_20261229_101113": &types.RestoreCommittedError{Err: errors.New("post-commit cleanup warning")},
		"_bak_products_20261229_101114": errors.New("restore failed"),
	}}
	types.RegisterAdapter(dbType, func() types.DatabaseAdapter { return adapter })

	names := []string{
		"_bak_users_20261229_101112",
		"_bak_orders_20261229_101113",
		"_bak_products_20261229_101114",
	}
	body, err := json.Marshal(map[string]any{
		"config": map[string]any{"type": dbType},
		"backupNames": names,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/backups/restore", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	server := &Server{backup: service.NewBackupService(), store: store}

	server.handleRestoreBackup(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var result service.RestoreResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if result.SuccessCount != 2 || result.FailedCount != 1 || result.CancelledCount != 0 {
		t.Fatalf("unexpected batch result: %+v", result)
	}

	records, err := store.QueryBackupAudit("restore_batch", "partial", 10)
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("audit records = %d, want 1", len(records))
	}
	details := records[0].Details
	for _, expected := range []string{
		"恢复明细: users；orders",
		"警告: _bak_orders_20261229_101113: post-commit cleanup warning",
		"失败明细: _bak_products_20261229_101114: restore failed",
		"成功 2，失败 1，取消 0",
	} {
		if !strings.Contains(details, expected) {
			t.Errorf("audit details missing %q: %s", expected, details)
		}
	}
}
