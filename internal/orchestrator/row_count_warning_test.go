package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"

	types "dbbridge/pkg"
)

type rowCountWarningSource struct {
	types.DatabaseAdapter
	count int64
	err   error
}

func (s *rowCountWarningSource) GetRowCount(context.Context, string) (int64, error) {
	return s.count, s.err
}

func TestSourceRowCountReportsNonFatalStatisticsFailure(t *testing.T) {
	wantErr := errors.New("catalog permission denied")
	source := &rowCountWarningSource{err: wantErr}
	report := &types.MigrationReport{}
	o := &Orchestrator{sourceAdapter: source, activeReport: report}

	if got := o.sourceRowCount(context.Background(), "orders"); got != 0 {
		t.Fatalf("sourceRowCount() = %d, want 0 when statistics are unavailable", got)
	}
	if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], wantErr.Error()) {
		t.Fatalf("Warnings = %#v, want one warning containing %q", report.Warnings, wantErr)
	}
}

func TestSourceRowCountReturnsSuccessfulCountWithoutWarning(t *testing.T) {
	source := &rowCountWarningSource{count: 42}
	report := &types.MigrationReport{}
	o := &Orchestrator{sourceAdapter: source, activeReport: report}

	if got := o.sourceRowCount(context.Background(), "orders"); got != 42 {
		t.Fatalf("sourceRowCount() = %d, want 42", got)
	}
	if len(report.Warnings) != 0 {
		t.Fatalf("Warnings = %#v, want none", report.Warnings)
	}
}

func TestSourceRowCountDoesNotReportCancellationAsStatisticsWarning(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	source := &rowCountWarningSource{err: context.Canceled}
	report := &types.MigrationReport{}
	o := &Orchestrator{sourceAdapter: source, activeReport: report}

	if got := o.sourceRowCount(ctx, "orders"); got != 0 {
		t.Fatalf("sourceRowCount() = %d, want 0 after cancellation", got)
	}
	if len(report.Warnings) != 0 {
		t.Fatalf("Warnings = %#v, want none for cancellation", report.Warnings)
	}
}
