package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"

	types "dbbridge/pkg"
)

type finalizeWarningAdapter struct {
	types.DatabaseAdapter
	execErr     error
	sequenceErr error
}

func (a *finalizeWarningAdapter) ExecContext(context.Context, string) error {
	return a.execErr
}

func (a *finalizeWarningAdapter) FixAutoIncrementSequences(context.Context, string, []types.ColumnMeta) error {
	return a.sequenceErr
}

func TestFinalizeTableDataReportsNonFatalWarnings(t *testing.T) {
	indexErr := errors.New("index permission denied")
	sequenceErr := errors.New("sequence is read-only")
	analyzeErr := errors.New("ANALYZE not supported")
	adapter := &finalizeWarningAdapter{execErr: analyzeErr, sequenceErr: sequenceErr}
	report := &types.MigrationReport{}
	o := &Orchestrator{targetAdapter: adapter, activeReport: report}

	o.finalizeTableData(context.Background(), "orders", "public.orders",
		types.TableSchema{Columns: []types.ColumnMeta{{Name: "id", AutoIncrement: true}}},
		[]string{"CREATE INDEX idx_orders_created ON public.orders(created_at)"})

	if len(report.Warnings) != 3 {
		t.Fatalf("warnings = %#v, want index, sequence, and ANALYZE warnings", report.Warnings)
	}
	for _, expected := range []string{"orders:", indexErr.Error(), sequenceErr.Error(), analyzeErr.Error()} {
		found := false
		for _, warning := range report.Warnings {
			if strings.Contains(warning, expected) { found = true; break }
		}
		if !found { t.Errorf("warnings %#v do not contain %q", report.Warnings, expected) }
	}
}

func TestRecordMigrationWarningIsSafeWithoutActiveReport(t *testing.T) {
	o := &Orchestrator{}
	o.recordMigrationWarning("orders", "test warning")
	if o.activeReport != nil { t.Fatal("active report unexpectedly set") }
}
