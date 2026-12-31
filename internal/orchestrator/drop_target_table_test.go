package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"

	types "dbbridge/pkg"
)

type dropTableTestAdapter struct {
	types.DatabaseAdapter
	tables      []types.TableMeta
	exists      bool
	generateErr error
	execErrors  []error
	execCalls   int
	lastDropSQL string
}

func (a *dropTableTestAdapter) GenerateDropTableDDL(name string) (string, error) {
	if a.generateErr != nil {
		return "", a.generateErr
	}
	return "DROP TABLE " + name, nil
}

func (a *dropTableTestAdapter) ExecContext(context.Context, string) error {
	a.execCalls++
	if len(a.execErrors) >= a.execCalls && a.execErrors[a.execCalls-1] != nil {
		return a.execErrors[a.execCalls-1]
	}
	a.exists = false
	return nil
}

func (a *dropTableTestAdapter) TableExists(context.Context, string) (bool, error) {
	return a.exists, nil
}

func (a *dropTableTestAdapter) GetTables(context.Context) ([]types.TableMeta, error) {
	return a.tables, nil
}

func TestDropTargetTableDoesNotHideFailedExactNameDrop(t *testing.T) {
	adapter := &dropTableTestAdapter{
		exists:     true,
		tables:     []types.TableMeta{{Name: "orders"}},
		execErrors: []error{errors.New("permission denied")},
	}
	o := NewOrchestrator(types.MigrationConfig{}, nil, nil)
	o.targetAdapter = adapter

	err := o.dropTargetTable(context.Background(), "orders")
	if err == nil || !strings.Contains(err.Error(), "仍存在") {
		t.Fatalf("dropTargetTable() error = %v, want explicit still-exists failure", err)
	}
}

func TestDropTargetTableRetriesActualCaseAndVerifies(t *testing.T) {
	adapter := &dropTableTestAdapter{
		exists:     true,
		tables:     []types.TableMeta{{Name: "Orders"}},
		execErrors: []error{errors.New("table not found"), nil},
	}
	o := NewOrchestrator(types.MigrationConfig{}, nil, nil)
	o.targetAdapter = adapter

	if err := o.dropTargetTable(context.Background(), "orders"); err != nil {
		t.Fatalf("dropTargetTable() error = %v, want nil after actual-name retry", err)
	}
	if adapter.execCalls != 2 {
		t.Fatalf("DROP executions = %d, want 2", adapter.execCalls)
	}
	if adapter.exists {
		t.Fatal("actual-case retry did not clear the target table")
	}
}

func TestDropTargetTablePropagatesDDLGenerationError(t *testing.T) {
	wantErr := errors.New("unsupported identifier")
	adapter := &dropTableTestAdapter{generateErr: wantErr}
	o := NewOrchestrator(types.MigrationConfig{}, nil, nil)
	o.targetAdapter = adapter

	if err := o.dropTargetTable(context.Background(), "orders"); !errors.Is(err, wantErr) {
		t.Fatalf("dropTargetTable() error = %v, want wrapped %v", err, wantErr)
	}
	if adapter.execCalls != 0 {
		t.Fatalf("DROP executions = %d, want 0", adapter.execCalls)
	}
}


type stalePartitionSource struct {
	types.DatabaseAdapter
	children []types.PartitionMeta
	err      error
}

func (s *stalePartitionSource) PartitionChildren(context.Context, string) ([]types.PartitionMeta, error) {
	return s.children, s.err
}

type stalePartitionTarget struct {
	types.DatabaseAdapter
	exists      bool
	existsErr   error
	backupErr   error
	generateErr error
	execErr     error
	backupCalls int
	execCalls   int
}

func (a *stalePartitionTarget) TableExists(context.Context, string) (bool, error) {
	return a.exists, a.existsErr
}

func (a *stalePartitionTarget) BackupTable(context.Context, string) (string, error) {
	a.backupCalls++
	return "backup_child", a.backupErr
}

func (a *stalePartitionTarget) GenerateDropTableDDL(string) (string, error) {
	if a.generateErr != nil {
		return "", a.generateErr
	}
	return "DROP TABLE child", nil
}

func (a *stalePartitionTarget) ExecContext(context.Context, string) error {
	a.execCalls++
	return a.execErr
}

func newStalePartitionTestOrchestrator(source *stalePartitionSource, target *stalePartitionTarget) (*Orchestrator, *types.MigrationReport) {
	o := NewOrchestrator(types.MigrationConfig{}, nil, nil)
	o.sourceAdapter = source
	o.targetAdapter = target
	report := &types.MigrationReport{}
	o.activeReport = report
	return o, report
}

func TestBackupStalePartitionChildrenReportsFailures(t *testing.T) {
	cases := []struct {
		name      string
		sourceErr error
		existsErr error
		backupErr error
		want      string
	}{
		{name: "partition discovery", sourceErr: errors.New("catalog unavailable"), want: "catalog unavailable"},
		{name: "target existence", existsErr: errors.New("connection lost"), want: "connection lost"},
		{name: "backup", backupErr: errors.New("permission denied"), want: "permission denied"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source := &stalePartitionSource{children: []types.PartitionMeta{{Name: "orders_2026"}}, err: tc.sourceErr}
			target := &stalePartitionTarget{exists: true, existsErr: tc.existsErr, backupErr: tc.backupErr}
			o, report := newStalePartitionTestOrchestrator(source, target)
			o.backupStalePartitionChildren(context.Background(), "orders")
			if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], tc.want) {
				t.Fatalf("Warnings = %#v, want one warning containing %q", report.Warnings, tc.want)
			}
		})
	}
}

func TestDropStalePartitionChildrenReportsFailuresAndSkipsExecOnDDLGenerationError(t *testing.T) {
	generateErr := errors.New("unsupported identifier")
	source := &stalePartitionSource{children: []types.PartitionMeta{{Name: "orders_2026"}}}
	target := &stalePartitionTarget{exists: true, generateErr: generateErr}
	o, report := newStalePartitionTestOrchestrator(source, target)

	o.dropStalePartitionChildren(context.Background(), "orders")

	if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], generateErr.Error()) {
		t.Fatalf("Warnings = %#v, want DDL generation warning", report.Warnings)
	}
	if target.execCalls != 0 {
		t.Fatalf("ExecContext calls = %d, want 0 when DDL generation fails", target.execCalls)
	}
}
