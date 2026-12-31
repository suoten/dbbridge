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

type databaseVersionWarningAdapter struct {
	types.DatabaseAdapter
	version string
	err     error
}

func (a *databaseVersionWarningAdapter) GetVersion(context.Context) (string, error) {
	return a.version, a.err
}

func TestDatabaseVersionReportsNonFatalFailure(t *testing.T) {
	wantErr := errors.New("version query permission denied")
	adapter := &databaseVersionWarningAdapter{err: wantErr}
	report := &types.MigrationReport{}
	o := &Orchestrator{activeReport: report}

	got := o.databaseVersion(context.Background(), adapter, "源数据库")
	if got != "未知（获取失败）" {
		t.Fatalf("databaseVersion() = %q, want unknown marker", got)
	}
	if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], wantErr.Error()) {
		t.Fatalf("Warnings = %#v, want version error", report.Warnings)
	}
}

func TestDatabaseVersionReturnsVersionWithoutWarning(t *testing.T) {
	adapter := &databaseVersionWarningAdapter{version: "PostgreSQL 17.2"}
	report := &types.MigrationReport{}
	o := &Orchestrator{activeReport: report}

	if got := o.databaseVersion(context.Background(), adapter, "目标数据库"); got != adapter.version {
		t.Fatalf("databaseVersion() = %q, want %q", got, adapter.version)
	}
	if len(report.Warnings) != 0 {
		t.Fatalf("Warnings = %#v, want none", report.Warnings)
	}
}

func TestDatabaseVersionDoesNotReportCancellationAsWarning(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	adapter := &databaseVersionWarningAdapter{err: context.Canceled}
	report := &types.MigrationReport{}
	o := &Orchestrator{activeReport: report}

	if got := o.databaseVersion(ctx, adapter, "源数据库"); got != "未知（迁移已取消）" {
		t.Fatalf("databaseVersion() = %q, want cancellation marker", got)
	}
	if len(report.Warnings) != 0 {
		t.Fatalf("Warnings = %#v, want none for cancellation", report.Warnings)
	}
}

func TestShouldStopOffsetPagination(t *testing.T) {
	tests := []struct {
		name      string
		processed int64
		total     int64
		want      bool
	}{
		{name: "unknown total keeps reading", processed: 500, total: 0, want: false},
		{name: "known total below threshold", processed: 500, total: 1200, want: false},
		{name: "known total reached", processed: 1200, total: 1200, want: true},
		{name: "known total exceeded", processed: 1300, total: 1200, want: true},
		{name: "empty table is not stopped by count threshold", processed: 0, total: 0, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldStopOffsetPagination(tt.processed, tt.total); got != tt.want {
				t.Fatalf("shouldStopOffsetPagination(%d, %d) = %v, want %v", tt.processed, tt.total, got, tt.want)
			}
		})
	}
}


func TestWarnSourceSnapshotNotPinnedRecordsStructuredWarning(t *testing.T) {
	report := &types.MigrationReport{}
	o := &Orchestrator{activeReport: report}
	o.warnSourceSnapshotNotPinned("orders")
	if len(report.Warnings) != 1 {
		t.Fatalf("Warnings = %#v, want exactly one warning", report.Warnings)
	}
	warning := report.Warnings[0]
	for _, want := range []string{"orders:", "跨批次一致性快照", "INSERT/UPDATE/DELETE/DDL", "CDC"} {
		if !strings.Contains(warning, want) {
			t.Fatalf("warning %q does not contain %q", warning, want)
		}
	}
}
