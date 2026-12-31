package orchestrator

import (
	"context"
	"strings"
	"testing"

	types "dbbridge/pkg"
)

const (
	postProcessCancelSourceType types.DatabaseType = "post-process-cancel-source"
	postProcessCancelTargetType types.DatabaseType = "post-process-cancel-target"
)

type postProcessCancelSource struct{ types.DatabaseAdapter }

func (*postProcessCancelSource) Connect(context.Context, types.ConnectionConfig) error { return nil }
func (*postProcessCancelSource) Close() error { return nil }
func (*postProcessCancelSource) GetVersion(context.Context) (string, error) { return "test-source", nil }
func (*postProcessCancelSource) GetTableSchema(context.Context, string) (types.TableSchema, error) {
	return types.TableSchema{
		Name: "users",
		Columns: []types.ColumnMeta{{Name: "id", BaseType: "INTEGER"}},
		ForeignKeys: []types.ForeignKeyMeta{{
			Name: "fk_users_roles", Columns: []string{"role_id"},
			RefTable: "roles", RefColumns: []string{"id"},
		}},
	}, nil
}

type postProcessCancelTarget struct {
	types.DatabaseAdapter
	cancel context.CancelFunc
}

func (*postProcessCancelTarget) Connect(context.Context, types.ConnectionConfig) error { return nil }
func (*postProcessCancelTarget) Close() error { return nil }
func (*postProcessCancelTarget) GetVersion(context.Context) (string, error) { return "test-target", nil }
func (*postProcessCancelTarget) TableExists(context.Context, string) (bool, error) {
	return false, nil
}
func (*postProcessCancelTarget) GenerateCreateTableDDL(types.TableSchema) (string, error) {
	return "CREATE TABLE users (id INTEGER)", nil
}
func (*postProcessCancelTarget) GenerateDropTableDDL(string) (string, error) {
	return "DROP TABLE users", nil
}
func (*postProcessCancelTarget) GenerateAddForeignKeyDDL(string, types.ForeignKeyMeta) (string, error) {
	return "ALTER TABLE users ADD CONSTRAINT fk_users_roles FOREIGN KEY (role_id) REFERENCES roles (id)", nil
}
func (t *postProcessCancelTarget) ExecContext(_ context.Context, statement string) error {
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(statement)), "ALTER TABLE") {
		t.cancel()
	}
	return nil
}

func TestRunReportsCancellationDuringDeferredForeignKeyPostProcessing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	source := &postProcessCancelSource{}
	target := &postProcessCancelTarget{cancel: cancel}
	types.RegisterAdapter(postProcessCancelSourceType, func() types.DatabaseAdapter { return source })
	types.RegisterAdapter(postProcessCancelTargetType, func() types.DatabaseAdapter { return target })

	var phases []string
	o := NewOrchestrator(types.MigrationConfig{
		Source:        types.ConnectionConfig{Type: postProcessCancelSourceType},
		Target:        types.ConnectionConfig{Type: postProcessCancelTargetType},
		Tables:        []string{"users"},
		Concurrency:   1,
		StructureOnly: true,
	}, func(info types.ProgressInfo) { phases = append(phases, info.Phase) }, nil)

	report, err := o.Run(ctx)
	if err == nil || !strings.Contains(err.Error(), "迁移已取消") {
		t.Fatalf("Run() error = %v, want cancellation", err)
	}
	if report == nil || report.TablesSuccess != 1 {
		t.Fatalf("table migration should complete before post-processing cancellation: %+v", report)
	}
	if report.Error != "迁移已取消" {
		t.Fatalf("report error = %q, want migration cancelled", report.Error)
	}
	for _, phase := range phases {
		if phase == "done" {
			t.Fatal("cancelled post-processing must not emit the successful done phase")
		}
	}
}
