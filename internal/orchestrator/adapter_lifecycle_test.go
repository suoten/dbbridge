package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"

	types "dbbridge/pkg"
)

const (
	lifecycleSourceType types.DatabaseType = "orchestrator-lifecycle-source"
	lifecycleTargetType types.DatabaseType = "orchestrator-lifecycle-target"
)

type lifecycleAdapter struct {
	types.DatabaseAdapter
	connectErr error
	closeErr   error
	closeCalls int
}

func (a *lifecycleAdapter) Connect(context.Context, types.ConnectionConfig) error {
	return a.connectErr
}
func (a *lifecycleAdapter) Close() error {
	a.closeCalls++
	return a.closeErr
}
func (*lifecycleAdapter) GetVersion(context.Context) (string, error) { return "lifecycle-test", nil }
func (*lifecycleAdapter) GetTables(context.Context) ([]types.TableMeta, error) {
	return nil, nil
}

func registerLifecycleAdapters(source, target *lifecycleAdapter) {
	types.RegisterAdapter(lifecycleSourceType, func() types.DatabaseAdapter { return source })
	types.RegisterAdapter(lifecycleTargetType, func() types.DatabaseAdapter { return target })
}

func TestRunReportsAdapterCloseFailuresAndClosesEachAdapterOnce(t *testing.T) {
	source := &lifecycleAdapter{}
	targetCloseErr := errors.New("target pool close failed")
	target := &lifecycleAdapter{closeErr: targetCloseErr}
	registerLifecycleAdapters(source, target)

	o := NewOrchestrator(types.MigrationConfig{
		Source: types.ConnectionConfig{Type: lifecycleSourceType},
		Target: types.ConnectionConfig{Type: lifecycleTargetType},
	}, nil, nil)
	report, err := o.Run(context.Background())
	if err != nil {
		t.Fatalf("Run() error = %v, want successful migration with cleanup warning", err)
	}
	if source.closeCalls != 1 || target.closeCalls != 1 {
		t.Fatalf("Close() calls source=%d target=%d, want exactly once each", source.closeCalls, target.closeCalls)
	}
	if report == nil || len(report.CleanupWarnings) != 1 ||
		!strings.Contains(report.CleanupWarnings[0], targetCloseErr.Error()) {
		t.Fatalf("cleanup warnings = %+v, want target close failure", report)
	}
}

func TestRunClosesPartiallyConnectedTargetAndReportsCleanupFailure(t *testing.T) {
	source := &lifecycleAdapter{}
	connectErr := errors.New("target handshake failed")
	closeErr := errors.New("partial target connection cleanup failed")
	target := &lifecycleAdapter{connectErr: connectErr, closeErr: closeErr}
	registerLifecycleAdapters(source, target)

	o := NewOrchestrator(types.MigrationConfig{
		Source: types.ConnectionConfig{Type: lifecycleSourceType},
		Target: types.ConnectionConfig{Type: lifecycleTargetType},
	}, nil, nil)
	report, err := o.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), connectErr.Error()) {
		t.Fatalf("Run() error = %v, want target connect failure", err)
	}
	if source.closeCalls != 1 || target.closeCalls != 1 {
		t.Fatalf("Close() calls source=%d target=%d, want exactly once each", source.closeCalls, target.closeCalls)
	}
	if report == nil || len(report.CleanupWarnings) != 1 ||
		!strings.Contains(report.CleanupWarnings[0], closeErr.Error()) {
		t.Fatalf("cleanup warnings = %+v, want partial target cleanup failure", report)
	}
}

func TestRunReportsSourceAdapterCloseFailure(t *testing.T) {
	sourceCloseErr := errors.New("source pool close failed")
	source := &lifecycleAdapter{closeErr: sourceCloseErr}
	target := &lifecycleAdapter{}
	registerLifecycleAdapters(source, target)

	o := NewOrchestrator(types.MigrationConfig{
		Source: types.ConnectionConfig{Type: lifecycleSourceType},
		Target: types.ConnectionConfig{Type: lifecycleTargetType},
	}, nil, nil)
	report, err := o.Run(context.Background())
	if err != nil {
		t.Fatalf("Run() error = %v, want successful migration with cleanup warning", err)
	}
	if source.closeCalls != 1 || target.closeCalls != 1 {
		t.Fatalf("Close() calls source=%d target=%d, want exactly once each", source.closeCalls, target.closeCalls)
	}
	if report == nil || len(report.CleanupWarnings) != 1 ||
		!strings.Contains(report.CleanupWarnings[0], sourceCloseErr.Error()) {
		t.Fatalf("cleanup warnings = %+v, want source close failure", report)
	}
}


func TestRecordCleanupWarningAddsToActiveReport(t *testing.T) {
	report := &types.MigrationReport{}
	o := &Orchestrator{activeReport: report}
	o.recordCleanupWarning("orders", "释放源端一致性快照失败: rollback failed")
	if len(report.CleanupWarnings) != 1 {
		t.Fatalf("cleanup warnings = %+v, want one warning", report.CleanupWarnings)
	}
	if got := report.CleanupWarnings[0]; got != "orders: 释放源端一致性快照失败: rollback failed" {
		t.Fatalf("cleanup warning = %q", got)
	}
}

func TestRecordCleanupWarningIsSafeWithoutActiveReport(t *testing.T) {
	o := &Orchestrator{}
	o.recordCleanupWarning("orders", "cleanup failed")
}
