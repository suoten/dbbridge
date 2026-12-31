package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"

	types "dbbridge/pkg"
)

type partialBackupSourceAdapter struct {
	types.DatabaseAdapter
}

func (a *partialBackupSourceAdapter) GetTableSchema(context.Context, string) (types.TableSchema, error) {
	return types.TableSchema{
		Name: "events",
		Columns: []types.ColumnMeta{
			{Name: "event_ts", DataType: "TIMESTAMP", BaseType: "TIMESTAMP", IsPrimaryKey: true},
			{Name: "site", DataType: "STRING", BaseType: "VARCHAR"},
		},
	}, nil
}

type partialBackupTargetAdapter struct {
	types.DatabaseAdapter
	backupName string
	backupErr  error
}

func (a *partialBackupTargetAdapter) TableExists(context.Context, string) (bool, error) {
	return true, nil
}

func (a *partialBackupTargetAdapter) BackupTable(context.Context, string) (string, error) {
	return a.backupName, a.backupErr
}

func TestMigrateTableRecordsBackupReturnedWithError(t *testing.T) {
	const backupName = "_bak_events_20261231_120000_0123456789abcdef"
	var logs []types.LogEntry
	o := NewOrchestrator(types.MigrationConfig{BackupBefore: true}, nil, func(entry types.LogEntry) {
		logs = append(logs, entry)
	})
	o.sourceAdapter = &partialBackupSourceAdapter{}
	o.targetAdapter = &partialBackupTargetAdapter{
		backupName: backupName,
		backupErr:  errors.New("模拟删除原表失败"),
	}

	rows, err := o.migrateTable(context.Background(), "events", "events")
	if err == nil {
		t.Fatal("备份失败时 migrateTable 应返回错误")
	}
	if rows != 0 {
		t.Fatalf("备份失败时迁移行数 = %d, want 0", rows)
	}
	if len(o.backups) != 1 {
		t.Fatalf("备份记录数量 = %d, want 1", len(o.backups))
	}
	if got := o.backups[0]; got.OriginalTable != "events" || got.BackupTable != backupName || got.CreatedAt == "" {
		t.Fatalf("备份记录异常: %+v", got)
	}
	foundWarning := false
	for _, entry := range logs {
		if entry.Level == "WARN" && strings.Contains(entry.Message, backupName) {
			foundWarning = true
			break
		}
	}
	if !foundWarning {
		t.Fatalf("备份失败但备份表仍在时应输出包含备份名的告警日志: %+v", logs)
	}
}
