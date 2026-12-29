package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"

	types "dbbridge/pkg"
)

const (
	rollbackTestSourceType types.DatabaseType = "orchestrator-rollback-test-source"
	rollbackTestTargetType types.DatabaseType = "orchestrator-rollback-test-target"
)

type runRollbackSource struct {
	types.DatabaseAdapter
	cancel context.CancelFunc
}

func (s *runRollbackSource) Connect(context.Context, types.ConnectionConfig) error { return nil }
func (s *runRollbackSource) Close() error { return nil }
func (s *runRollbackSource) GetVersion(context.Context) (string, error) { return "test-source", nil }
func (s *runRollbackSource) GetTables(context.Context) ([]types.TableMeta, error) {
	return []types.TableMeta{{Name: "users"}}, nil
}
func (s *runRollbackSource) GetTableSchema(context.Context, string) (types.TableSchema, error) {
	return types.TableSchema{
		Name:    "users",
		Columns: []types.ColumnMeta{{Name: "id", BaseType: "INTEGER", IsPrimaryKey: true}},
		Indexes: []types.IndexMeta{{Name: "users_pkey", Columns: []string{"id"}, IsPrimary: true, IsUnique: true}},
	}, nil
}
func (s *runRollbackSource) GetRowCount(context.Context, string) (int64, error) { return 1, nil }
func (s *runRollbackSource) ReadDataKeyset(ctx context.Context, _, _ string, _ any, _ int) ([]types.Row, error) {
	s.cancel()
	<-ctx.Done()
	return nil, ctx.Err()
}

type runRollbackTarget struct {
	types.DatabaseAdapter
	tableExists   bool
	backupExists  bool
	restored      bool
	restoreCtxErr error
	restoreErr    error
}

func (t *runRollbackTarget) Connect(context.Context, types.ConnectionConfig) error { return nil }
func (t *runRollbackTarget) Close() error { return nil }
func (t *runRollbackTarget) GetVersion(context.Context) (string, error) { return "test-target", nil }
func (t *runRollbackTarget) TableExists(context.Context, string) (bool, error) {
	return t.tableExists, nil
}
func (t *runRollbackTarget) BackupTable(context.Context, string) (string, error) {
	if !t.tableExists {
		return "", errors.New("expected pre-existing target table")
	}
	t.tableExists = false
	t.backupExists = true
	return "_bak_users_test", nil
}
func (t *runRollbackTarget) RestoreFromBackup(ctx context.Context, _, _ string) error {
	t.restoreCtxErr = ctx.Err()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !t.backupExists {
		return errors.New("backup is missing")
	}
	if t.restoreErr != nil {
		return t.restoreErr
	}
	t.backupExists = false
	t.tableExists = true
	t.restored = true
	return nil
}
func (t *runRollbackTarget) GenerateCreateTableDDL(types.TableSchema) (string, error) {
	return "CREATE TABLE users (id INTEGER PRIMARY KEY)", nil
}
func (t *runRollbackTarget) GenerateDropTableDDL(string) (string, error) {
	return "DROP TABLE users", nil
}
func (t *runRollbackTarget) ExecContext(_ context.Context, statement string) error {
	upper := strings.ToUpper(strings.TrimSpace(statement))
	switch {
	case strings.HasPrefix(upper, "CREATE TABLE"):
		t.tableExists = true
	case strings.HasPrefix(upper, "DROP TABLE"):
		t.tableExists = false
	}
	return nil
}
func (t *runRollbackTarget) GetTables(context.Context) ([]types.TableMeta, error) {
	if !t.tableExists {
		return nil, nil
	}
	return []types.TableMeta{{Name: "users"}}, nil
}

func runCancelledMigration(t *testing.T, target *runRollbackTarget) (*types.MigrationReport, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	source := &runRollbackSource{cancel: cancel}
	types.RegisterAdapter(rollbackTestSourceType, func() types.DatabaseAdapter { return source })
	types.RegisterAdapter(rollbackTestTargetType, func() types.DatabaseAdapter { return target })

	o := NewOrchestrator(types.MigrationConfig{
		Source:       types.ConnectionConfig{Type: rollbackTestSourceType},
		Target:       types.ConnectionConfig{Type: rollbackTestTargetType},
		Tables:       []string{"users"},
		Concurrency:  1,
		BatchSize:    1,
		BackupBefore: true,
		AutoRollback: true,
	}, nil, nil)
	return o.Run(ctx)
}

func TestRunCancellationRestoresBackupAndReportsOutcome(t *testing.T) {
	target := &runRollbackTarget{tableExists: true}
	report, err := runCancelledMigration(t, target)
	if err == nil || !strings.Contains(err.Error(), "取消") {
		t.Fatalf("Run() error = %v, want cancellation error", err)
	}
	if report == nil {
		t.Fatal("Run() returned nil report")
	}
	if !target.restored || target.backupExists || !target.tableExists {
		t.Fatalf("target state after cancellation: restored=%v backupExists=%v tableExists=%v",
			target.restored, target.backupExists, target.tableExists)
	}
	if target.restoreCtxErr != nil {
		t.Fatalf("rollback received cancelled context: %v", target.restoreCtxErr)
	}
	if report.TablesCancelled != 1 || report.RollbackCount != 1 {
		t.Fatalf("summary cancelled=%d rollbackCount=%d, want 1 and 1",
			report.TablesCancelled, report.RollbackCount)
	}
	if len(report.TableDetails) != 1 {
		t.Fatalf("table details = %d, want 1", len(report.TableDetails))
	}
	detail := report.TableDetails[0]
	if detail.Status != "cancelled" || !detail.RolledBack {
		t.Fatalf("table outcome = status:%q rolledBack:%v, want cancelled and rolled back",
			detail.Status, detail.RolledBack)
	}
	if detail.BackupTable != "_bak_users_test" {
		t.Fatalf("reported backup table = %q, want _bak_users_test", detail.BackupTable)
	}
}

func TestRunCancellationReportsRollbackFailureAndRetainsBackup(t *testing.T) {
	restoreErr := errors.New("restore permission denied")
	target := &runRollbackTarget{tableExists: true, restoreErr: restoreErr}
	report, err := runCancelledMigration(t, target)
	if err == nil || !strings.Contains(err.Error(), restoreErr.Error()) {
		t.Fatalf("Run() error = %v, want cancellation and rollback failure details", err)
	}
	if report == nil || report.TablesCancelled != 1 || report.RollbackCount != 0 {
		t.Fatalf("report = %+v, want one cancelled table and no successful rollback", report)
	}
	if !target.backupExists || target.tableExists || target.restored {
		t.Fatalf("target state after failed rollback: backupExists=%v tableExists=%v restored=%v",
			target.backupExists, target.tableExists, target.restored)
	}
	if len(report.TableDetails) != 1 {
		t.Fatalf("table details = %d, want 1", len(report.TableDetails))
	}
	detail := report.TableDetails[0]
	if detail.Status != "cancelled" || !strings.Contains(detail.RollbackError, restoreErr.Error()) || detail.RolledBack {
		t.Fatalf("table outcome = %+v, want cancelled with retained rollback error", detail)
	}
	if !strings.Contains(report.Error, restoreErr.Error()) {
		t.Fatalf("report error = %q, want rollback failure detail", report.Error)
	}
}
