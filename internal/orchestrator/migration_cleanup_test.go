package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	types "dbbridge/pkg"
)

type migrationCleanupSource struct {
	types.DatabaseAdapter
}

func (s *migrationCleanupSource) GetTableSchema(context.Context, string) (types.TableSchema, error) {
	return types.TableSchema{
		Columns: []types.ColumnMeta{{Name: "id", BaseType: "INTEGER"}},
	}, nil
}

func (s *migrationCleanupSource) GetRowCount(context.Context, string) (int64, error) {
	return 1, nil
}

func (s *migrationCleanupSource) ReadData(_ context.Context, _ string, offset, _ int) ([]types.Row, error) {
	if offset > 0 {
		return nil, nil
	}
	return []types.Row{{"id": int64(1)}}, nil
}

type migrationCleanupTarget struct {
	types.DatabaseAdapter
	tableExists  bool
	createCalls  int
	dropCalls    int
	writeErr     error
	dropErr      error
	backupErr    error
	restoreErr   error
	backupExists bool
}

func (a *migrationCleanupTarget) TableExists(context.Context, string) (bool, error) {
	return a.tableExists, nil
}

func (a *migrationCleanupTarget) BackupTable(_ context.Context, tableName string) (string, error) {
	a.backupExists = true
	if a.backupErr == nil {
		a.tableExists = false
	}
	return tableName + "_backup", a.backupErr
}

func (a *migrationCleanupTarget) RestoreFromBackup(_ context.Context, _, _ string) error {
	if a.restoreErr != nil {
		return a.restoreErr
	}
	if !a.backupExists {
		return errors.New("backup table is missing")
	}
	a.backupExists = false
	a.tableExists = true
	return nil
}

func (a *migrationCleanupTarget) GenerateCreateTableDDL(types.TableSchema) (string, error) {
	return "CREATE TABLE target_table (id INTEGER)", nil
}

func (a *migrationCleanupTarget) GenerateDropTableDDL(string) (string, error) {
	return "DROP TABLE target_table", nil
}

func (a *migrationCleanupTarget) ExecContext(_ context.Context, sql string) error {
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(sql)), "CREATE TABLE") {
		a.createCalls++
		a.tableExists = true
		return nil
	}
	a.dropCalls++
	if a.dropErr != nil {
		return a.dropErr
	}
	a.tableExists = false
	return nil
}

func (a *migrationCleanupTarget) WriteData(context.Context, string, []string, []types.Row) error {
	return a.writeErr
}

func (a *migrationCleanupTarget) GetTables(context.Context) ([]types.TableMeta, error) {
	if !a.tableExists {
		return nil, nil
	}
	return []types.TableMeta{{Name: "target_table"}}, nil
}

func newCleanupTestOrchestrator(config types.MigrationConfig, target *migrationCleanupTarget) *Orchestrator {
	o := NewOrchestrator(config, nil, nil)
	o.sourceAdapter = &migrationCleanupSource{}
	o.targetAdapter = target
	return o
}

func TestMigrateTableCleansNewTargetAfterWriteFailure(t *testing.T) {
	writeErr := errors.New("simulated batch write failure")
	target := &migrationCleanupTarget{writeErr: writeErr}
	o := newCleanupTestOrchestrator(types.MigrationConfig{}, target)

	_, err := o.migrateTable(context.Background(), "source_table", "target_table")
	if err == nil || !errors.Is(err, writeErr) {
		t.Fatalf("migrateTable() error = %v, want wrapped write error", err)
	}
	if target.createCalls != 1 || target.dropCalls != 1 || target.tableExists {
		t.Fatalf("create=%d drop=%d tableExists=%v, want created once, dropped once, absent",
			target.createCalls, target.dropCalls, target.tableExists)
	}
}

func TestMigrateTableReportsCleanupFailureAlongsideWriteFailure(t *testing.T) {
	writeErr := errors.New("simulated batch write failure")
	dropErr := errors.New("permission denied while dropping")
	target := &migrationCleanupTarget{writeErr: writeErr, dropErr: dropErr}
	o := newCleanupTestOrchestrator(types.MigrationConfig{}, target)

	_, err := o.migrateTable(context.Background(), "source_table", "target_table")
	if err == nil || !errors.Is(err, writeErr) || !errors.Is(err, dropErr) {
		t.Fatalf("migrateTable() error = %v, want both write and cleanup errors", err)
	}
	if !target.tableExists {
		t.Fatal("test fixture expected target table to remain after failed cleanup")
	}
}

func TestMigrateTableDoesNotDropExistingTableInDataOnlyMode(t *testing.T) {
	writeErr := errors.New("simulated data-only write failure")
	target := &migrationCleanupTarget{tableExists: true, writeErr: writeErr}
	o := newCleanupTestOrchestrator(types.MigrationConfig{DataOnly: true}, target)

	_, err := o.migrateTable(context.Background(), "source_table", "target_table")
	if err == nil || !errors.Is(err, writeErr) {
		t.Fatalf("migrateTable() error = %v, want wrapped write error", err)
	}
	if target.dropCalls != 0 || target.createCalls != 0 || !target.tableExists {
		t.Fatalf("create=%d drop=%d tableExists=%v, DataOnly must not create or drop the existing table",
			target.createCalls, target.dropCalls, target.tableExists)
	}
}

func TestMigrateTableCleansPartialTargetThenRestoresBackup(t *testing.T) {
	writeErr := errors.New("simulated batch write failure")
	target := &migrationCleanupTarget{tableExists: true, writeErr: writeErr}
	o := newCleanupTestOrchestrator(types.MigrationConfig{BackupBefore: true, AutoRollback: true}, target)

	_, err := o.migrateTable(context.Background(), "source_table", "target_table")
	if err == nil || !errors.Is(err, writeErr) {
		t.Fatalf("migrateTable() error = %v, want wrapped write error", err)
	}
	if target.tableExists || !target.backupExists || target.dropCalls != 1 {
		t.Fatalf("after cleanup: tableExists=%v backupExists=%v dropCalls=%d, want absent target, retained backup, one cleanup",
			target.tableExists, target.backupExists, target.dropCalls)
	}
	if err := o.tryRollback(context.Background(), "source_table", "target_table"); err != nil {
		t.Fatalf("tryRollback() error = %v, want nil", err)
	}
	if !target.tableExists || target.backupExists {
		t.Fatalf("after rollback: tableExists=%v backupExists=%v, want restored target and consumed backup",
			target.tableExists, target.backupExists)
	}
}

func TestMigrateTableRegistersBackupWhenOriginalDropFails(t *testing.T) {
	dropErr := errors.New("simulated failure dropping original table")
	target := &migrationCleanupTarget{tableExists: true, backupErr: &types.BackupCreatedError{BackupName: "target_table_backup", Err: dropErr}}
	o := newCleanupTestOrchestrator(types.MigrationConfig{BackupBefore: true}, target)

	_, err := o.migrateTable(context.Background(), "source_table", "target_table")
	if err == nil || !errors.Is(err, dropErr) {
		t.Fatalf("migrateTable() error = %v, want wrapped backup/drop error", err)
	}
	if target.tableExists != true || !target.backupExists {
		t.Fatalf("tableExists=%v backupExists=%v, want original and backup copy both retained",
			target.tableExists, target.backupExists)
	}
	if len(o.backups) != 1 || o.backups[0].BackupTable != "target_table_backup" {
		t.Fatalf("backup records = %+v, want retained partial backup registered", o.backups)
	}
	if !strings.Contains(err.Error(), "target_table_backup") {
		t.Fatalf("error = %v, want actionable backup name", err)
	}
}

func TestMigrateTableDoesNotRegisterUnverifiedBackupArtifact(t *testing.T) {
	partialErr := errors.New("copy failed; partial artifact retained")
	target := &migrationCleanupTarget{tableExists: true, backupErr: partialErr}
	o := newCleanupTestOrchestrator(types.MigrationConfig{BackupBefore: true}, target)

	_, err := o.migrateTable(context.Background(), "source_table", "target_table")
	if err == nil || !errors.Is(err, partialErr) {
		t.Fatalf("migrateTable() error = %v, want wrapped partial backup error", err)
	}
	if len(o.backups) != 0 {
		t.Fatalf("backup records = %+v, want no recoverable backup registration for an unverified artifact", o.backups)
	}
	if !strings.Contains(err.Error(), "target_table_backup") {
		t.Fatalf("error = %v, want retained artifact name", err)
	}
}

func TestBackupTableForReportsLatestBackup(t *testing.T) {
	o := NewOrchestrator(types.MigrationConfig{}, nil, nil)
	o.backups = []types.BackupInfo{
		{OriginalTable: "source_table", BackupTable: "source_table_backup_old"},
		{OriginalTable: "other_table", BackupTable: "other_table_backup"},
		{OriginalTable: "source_table", BackupTable: "source_table_backup_new"},
	}
	if got := o.backupTableFor("source_table"); got != "source_table_backup_new" {
		t.Fatalf("backupTableFor() = %q, want latest backup", got)
	}
	if got := o.backupTableFor("missing_table"); got != "" {
		t.Fatalf("backupTableFor(missing) = %q, want empty", got)
	}
}

func TestRollbackContextSurvivesMigrationCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rollbackCtx, rollbackCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer rollbackCancel()
	if err := rollbackCtx.Err(); err != nil {
		t.Fatalf("rollback context is already cancelled: %v", err)
	}
	if _, ok := rollbackCtx.Deadline(); !ok {
		t.Fatal("rollback context has no safety deadline")
	}
}

func TestTryRollbackReportsMissingBackup(t *testing.T) {
	o := NewOrchestrator(types.MigrationConfig{}, nil, nil)
	err := o.tryRollback(context.Background(), "missing_source", "target_table")
	if err == nil || !strings.Contains(err.Error(), "未找到") {
		t.Fatalf("tryRollback() error = %v, want actionable missing-backup error", err)
	}
}

func TestMigrateTablePreservesBackupWhenRestoreFails(t *testing.T) {
	writeErr := errors.New("simulated batch write failure")
	restoreErr := errors.New("restore permission denied")
	target := &migrationCleanupTarget{tableExists: true, writeErr: writeErr, restoreErr: restoreErr}
	o := newCleanupTestOrchestrator(types.MigrationConfig{BackupBefore: true, AutoRollback: true}, target)

	_, err := o.migrateTable(context.Background(), "source_table", "target_table")
	if err == nil || !errors.Is(err, writeErr) {
		t.Fatalf("migrateTable() error = %v, want wrapped write error", err)
	}
	if err := o.tryRollback(context.Background(), "source_table", "target_table"); !errors.Is(err, restoreErr) {
		t.Fatalf("tryRollback() error = %v, want wrapped restore error", err)
	}
	if !target.backupExists || target.tableExists {
		t.Fatalf("after failed rollback: tableExists=%v backupExists=%v, want backup retained and target absent",
			target.tableExists, target.backupExists)
	}
	if len(o.backups) != 1 || o.backups[0].Restored {
		t.Fatalf("backup records = %+v, want one unrestored backup record", o.backups)
	}
}
