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

	"dbbridge/internal/service"
	types "dbbridge/pkg"
)

type committedRestoreWarningAdapter struct {
	types.DatabaseAdapter
	closeErr error
}

func (a *committedRestoreWarningAdapter) Connect(context.Context, types.ConnectionConfig) error {
	return nil
}

func (a *committedRestoreWarningAdapter) Close() error {
	return a.closeErr
}

func (a *committedRestoreWarningAdapter) DropBackup(context.Context, string) error {
	return nil
}

func (a *committedRestoreWarningAdapter) GetTables(context.Context) ([]types.TableMeta, error) {
	return []types.TableMeta{{Name: "_bak_users_20261229_101112"}}, nil
}

func (a *committedRestoreWarningAdapter) RestoreFromBackup(context.Context, string, string) error {
	return &types.RestoreCommittedError{Err: errors.New("post-commit connection cleanup failed")}
}

func TestHandleRestoreBackupReportsCommittedCleanupAsSuccess(t *testing.T) {
	const dbType types.DatabaseType = "web-restore-committed-warning-test"
	adapter := &committedRestoreWarningAdapter{}
	types.RegisterAdapter(dbType, func() types.DatabaseAdapter { return adapter })

	body, err := json.Marshal(map[string]any{
		"config":     map[string]any{"type": dbType},
		"backupName": "_bak_users_20261229_101112",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/backups/restore", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	server := &Server{backup: service.NewBackupService()}

	server.handleRestoreBackup(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var result struct {
		Success  bool   `json:"success"`
		Restored string `json:"restored"`
		Warning  string `json:"warning"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !result.Success || result.Restored != "users" {
		t.Fatalf("response = %+v, want successful restore of users", result)
	}
	if result.Warning == "" {
		t.Fatal("expected post-commit cleanup warning")
	}
}

func TestHandleBatchRestoreExposesCommittedCleanupWarning(t *testing.T) {
	const dbType types.DatabaseType = "web-batch-restore-committed-warning-test"
	adapter := &committedRestoreWarningAdapter{}
	types.RegisterAdapter(dbType, func() types.DatabaseAdapter { return adapter })

	body, err := json.Marshal(map[string]any{
		"config":      map[string]any{"type": dbType},
		"backupNames": []string{"_bak_users_20261229_101112"},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/backups/restore", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	server := &Server{backup: service.NewBackupService()}

	server.handleRestoreBackup(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var result service.RestoreResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if result.SuccessCount != 1 || result.FailedCount != 0 {
		t.Fatalf("restore result = %+v, want one successful restore and no failures", result)
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "post-commit connection cleanup failed") {
		t.Fatalf("post-commit warning missing from API response: %v", result.Warnings)
	}
}

func TestHandleDeleteBackupReportsCommittedDeletionAsSuccess(t *testing.T) {
	const dbType types.DatabaseType = "web-delete-backup-committed-warning-test"
	adapter := &committedRestoreWarningAdapter{
		closeErr: errors.New("post-delete connection cleanup failed"),
	}
	types.RegisterAdapter(dbType, func() types.DatabaseAdapter { return adapter })

	body, err := json.Marshal(map[string]any{
		"config":     map[string]any{"type": dbType},
		"backupName": "_bak_users_20261229_101112",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/backups/delete", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	server := &Server{backup: service.NewBackupService()}

	server.handleDeleteBackup(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var result struct {
		Success bool   `json:"success"`
		Warning string `json:"warning"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !result.Success {
		t.Fatalf("response = %+v, want successful deletion", result)
	}
	if !strings.Contains(result.Warning, "post-delete connection cleanup failed") {
		t.Fatalf("post-delete warning missing: %q", result.Warning)
	}
}

func TestHandleBackupsReturnsListWithCleanupWarning(t *testing.T) {
	const dbType types.DatabaseType = "web-backup-list-cleanup-warning-test"
	adapter := &committedRestoreWarningAdapter{
		closeErr: errors.New("post-query connection cleanup failed"),
	}
	types.RegisterAdapter(dbType, func() types.DatabaseAdapter { return adapter })

	body, err := json.Marshal(map[string]any{
		"config": map[string]any{"type": dbType},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/backups", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	server := &Server{backup: service.NewBackupService()}

	server.handleBackups(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var result struct {
		Backups []service.BackupTableItem `json:"backups"`
		Warning string                    `json:"warning"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(result.Backups) != 1 || result.Backups[0].BackupName != "_bak_users_20261229_101112" {
		t.Fatalf("backups = %+v, want the users backup retained", result.Backups)
	}
	if !strings.Contains(result.Warning, "post-query connection cleanup failed") {
		t.Fatalf("post-query warning missing: %q", result.Warning)
	}
}
