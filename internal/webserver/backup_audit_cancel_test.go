package webserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dbbridge/internal/history"
	"dbbridge/internal/service"
	types "dbbridge/pkg"
)

func TestHandleBatchRestorePersistsCancelledItemsInAudit(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("HOME", configDir)
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("APPDATA", configDir)
	store, err := history.NewStore()
	if err != nil {
		t.Fatalf("create history store: %v", err)
	}
	defer store.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	body, err := json.Marshal(map[string]any{
		"config": map[string]any{"type": types.SQLite},
		"backupNames": []string{
			"_bak_users_20261229_101112",
			"not_a_backup",
			"_bak_users_20261229_101112",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/backups/restore", strings.NewReader(string(body))).WithContext(ctx)
	rec := httptest.NewRecorder()
	server := &Server{backup: service.NewBackupService(), store: store}

	server.handleRestoreBackup(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}

	records, err := store.QueryBackupAudit("restore_batch", "partial", 10)
	if err != nil {
		t.Fatalf("query backup audit: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("audit records = %d, want 1", len(records))
	}
	details := records[0].Details
	if !strings.Contains(details, "取消明细:") ||
		!strings.Contains(details, "_bak_users_20261229_101112") {
		t.Fatalf("cancelled item detail missing from audit: %q", details)
	}
	if !strings.Contains(details, "非法的备份表名") ||
		!strings.Contains(details, "重复的备份表名") {
		t.Fatalf("invalid and duplicate input details missing from audit: %q", details)
	}
}
