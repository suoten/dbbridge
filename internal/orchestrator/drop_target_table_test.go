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
	tables       []types.TableMeta
	exists       bool
	generateErr  error
	execErrors   []error
	execCalls    int
	lastDropSQL  string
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
		exists:      true,
		tables:      []types.TableMeta{{Name: "orders"}},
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
		exists:      true,
		tables:      []types.TableMeta{{Name: "Orders"}},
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
