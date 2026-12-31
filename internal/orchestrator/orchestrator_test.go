package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	types "dbbridge/pkg"
)

func TestRunRejectsSQLFileMode(t *testing.T) {
	o := NewOrchestrator(types.MigrationConfig{
		SQLFilePath: "dump.sql",
	}, nil, nil)
	report, err := o.Run(context.Background())
	if err == nil {
		t.Fatal("SQL 文件模式应在启动阶段快速失败，实际未报错")
	}
	if report == nil {
		t.Fatal("失败时应返回已初始化的报告而非 nil")
	}
	if got := err.Error(); got != "SQL 文件迁移模式暂未支持，请使用直连模式" {
		t.Errorf("报错信息 = %q, 期望包含明确的暂不支持提示", got)
	}
}

func TestSplitSQL(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  []string
	}{
		{
			name:  "单条语句无分号结尾",
			input: "CREATE TABLE t (id INT)",
			want:  []string{"CREATE TABLE t (id INT)"},
		},
		{
			name:  "多条语句",
			input: "CREATE TABLE a (id INT); CREATE TABLE b (id INT);",
			want:  []string{"CREATE TABLE a (id INT)", " CREATE TABLE b (id INT)"},
		},
		{
			name:  "引号内的分号不分割",
			input: "CREATE TABLE t (c VARCHAR(10) DEFAULT 'a;b'); COMMENT ON TABLE t IS 'x;y'",
			want:  []string{"CREATE TABLE t (c VARCHAR(10) DEFAULT 'a;b')", " COMMENT ON TABLE t IS 'x;y'"},
		},
		{
			name:  "双引号内的分号不分割",
			input: `SELECT "col;name" FROM t;`,
			want:  []string{`SELECT "col;name" FROM t`},
		},
		{
			name:  "空语句被忽略",
			input: ";;;CREATE TABLE t (id INT);;;",
			want:  []string{"CREATE TABLE t (id INT)"},
		},
	}
	for _, c := range cases {
		got := splitSQL(c.input)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: splitSQL = %#v, want %#v", c.name, got, c.want)
		}
	}
}

func TestEffectiveBatchSize(t *testing.T) {
	tests := []struct {
		name    string
		config  types.MigrationConfig
		schema  types.TableSchema
		want    int
		wantLOB bool
	}{
		{
			name:   "default batch size",
			config: types.MigrationConfig{},
			want:   5000,
		},
		{
			name:   "configured batch size",
			config: types.MigrationConfig{BatchSize: 1200},
			want:   1200,
		},
		{
			name:    "LOB uses safe default limit",
			config:  types.MigrationConfig{BatchSize: 5000},
			schema:  types.TableSchema{Columns: []types.ColumnMeta{{Name: "payload", BaseType: "TEXT"}}},
			want:    200,
			wantLOB: true,
		},
		{
			name:    "LOB custom limit",
			config:  types.MigrationConfig{BatchSize: 5000, LobBatchSize: 64},
			schema:  types.TableSchema{Columns: []types.ColumnMeta{{Name: "payload", BaseType: "BLOB"}}},
			want:    64,
			wantLOB: true,
		},
		{
			name:    "exact extension type is treated as LOB",
			config:  types.MigrationConfig{BatchSize: 800},
			schema:  types.TableSchema{Columns: []types.ColumnMeta{{Name: "geom", BaseType: "geometry", ExactType: true}}},
			want:    200,
			wantLOB: true,
		},
		{
			name:    "small LOB batch remains unchanged",
			config:  types.MigrationConfig{BatchSize: 50},
			schema:  types.TableSchema{Columns: []types.ColumnMeta{{Name: "payload", BaseType: "TEXT"}}},
			want:    50,
			wantLOB: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, gotLOB := effectiveBatchSize(tt.config, tt.schema)
			if got != tt.want {
				t.Fatalf("effectiveBatchSize() = %d, want %d", got, tt.want)
			}
			if gotLOB != tt.wantLOB {
				t.Fatalf("hasLOB = %v, want %v", gotLOB, tt.wantLOB)
			}
		})
	}
}

type blockingRestoreAdapter struct {
	types.DatabaseAdapter
	started chan struct{}
	release chan struct{}
}

func (a *blockingRestoreAdapter) RestoreFromBackup(context.Context, string, string) error {
	close(a.started)
	<-a.release
	return nil
}

func TestTryRollbackMarksOriginalBackupAfterConcurrentAppend(t *testing.T) {
	adapter := &blockingRestoreAdapter{started: make(chan struct{}), release: make(chan struct{})}
	o := NewOrchestrator(types.MigrationConfig{}, nil, nil)
	o.targetAdapter = adapter
	o.backups = []types.BackupInfo{{OriginalTable: "orders", BackupTable: "orders_bak"}}

	done := make(chan error, 1)
	go func() {
		done <- o.tryRollback(context.Background(), "orders", "orders")
	}()

	<-adapter.started
	o.mu.Lock()
	for i := 0; i < 32; i++ {
		o.backups = append(o.backups, types.BackupInfo{
			OriginalTable: fmt.Sprintf("other_%d", i),
			BackupTable:   fmt.Sprintf("other_%d_bak", i),
		})
	}
	o.mu.Unlock()
	close(adapter.release)

	if err := <-done; err != nil {
		t.Fatalf("tryRollback() error = %v, want nil", err)
	}
	o.mu.Lock()
	restored := o.backups[0].Restored
	o.mu.Unlock()
	if !restored {
		t.Fatal("original backup record was not marked restored after concurrent append")
	}
}

func TestIsCreateTableStatement(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want bool
	}{
		{name: "plain create", sql: "CREATE TABLE orders (id INT)", want: true},
		{name: "temporary create", sql: "CREATE TEMPORARY TABLE tmp_orders (id INT)", want: true},
		{name: "temp create", sql: "CREATE TEMP TABLE tmp_orders (id INT)", want: true},
		{name: "global temporary create", sql: "CREATE GLOBAL TEMPORARY TABLE tmp_orders (id INT)", want: true},
		{name: "unlogged create", sql: "CREATE UNLOGGED TABLE staging (id INT)", want: true},
		{name: "leading line comment", sql: "-- generated DDL\nCREATE TABLE orders (id INT)", want: true},
		{name: "leading block comment", sql: "/* generated DDL */ CREATE TABLE orders (id INT)", want: true},
		{name: "create index", sql: "CREATE INDEX idx_orders ON orders(id)", want: false},
		{name: "alter table", sql: "ALTER TABLE orders ADD COLUMN note TEXT", want: false},
		{name: "comment only", sql: "-- nothing to execute", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isCreateTableStatement(tt.sql); got != tt.want {
				t.Fatalf("isCreateTableStatement(%q) = %v, want %v", tt.sql, got, tt.want)
			}
		})
	}
}

func TestParallelMigrationErrorIncludesConfirmedRows(t *testing.T) {
	cause := fmt.Errorf("segment write failed")
	got := parallelMigrationError(cause, 37)
	if got == nil {
		t.Fatal("expected an error")
	}
	if !errors.Is(got, cause) {
		t.Fatal("parallel migration error should preserve its cause")
	}
	if want := "已确认处理 37 行"; !strings.Contains(got.Error(), want) {
		t.Fatalf("error = %q, want it to include %q", got, want)
	}
}

func TestParallelMigrationErrorLeavesNilUnchanged(t *testing.T) {
	if got := parallelMigrationError(nil, 37); got != nil {
		t.Fatalf("parallelMigrationError(nil) = %v, want nil", got)
	}
}


type cancelledFKAdapter struct {
	types.DatabaseAdapter
	generated int
}

func (a *cancelledFKAdapter) GenerateAddForeignKeyDDL(string, types.ForeignKeyMeta) (string, error) {
	a.generated++
	return "ALTER TABLE test ADD CONSTRAINT test_fk FOREIGN KEY (id) REFERENCES parent(id)", nil
}

func TestApplyFKsReportsConstraintsSkippedAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	adapter := &cancelledFKAdapter{}
	o := NewOrchestrator(types.MigrationConfig{}, nil, nil)
	o.targetAdapter = adapter
	o.pendingFKs = []pendingFK{
		{table: "orders", fk: types.ForeignKeyMeta{Name: "orders_customer_fk"}},
		{table: "items", fk: types.ForeignKeyMeta{Name: "items_order_fk"}},
	}
	report := &types.MigrationReport{}

	o.applyFKs(ctx, report)

	if adapter.generated != 0 {
		t.Fatalf("generated DDL %d times, want 0 after cancellation", adapter.generated)
	}
	if len(report.FKErrors) != 2 {
		t.Fatalf("FKErrors = %v, want both skipped constraints reported", report.FKErrors)
	}
	for i, want := range []string{"orders.orders_customer_fk", "items.items_order_fk"} {
		if !strings.Contains(report.FKErrors[i], want) || !strings.Contains(report.FKErrors[i], "因迁移取消未执行") {
			t.Errorf("FKErrors[%d] = %q, want skipped constraint %q", i, report.FKErrors[i], want)
		}
	}
	if len(o.pendingFKs) != 0 {
		t.Fatalf("pendingFKs = %d, want drained after report", len(o.pendingFKs))
	}
}


type cancelledPostProcessingSource struct {
	types.DatabaseAdapter
}

func (*cancelledPostProcessingSource) GetTriggers(context.Context) ([]types.TriggerMeta, error) {
	return []types.TriggerMeta{
		{Name: "orders_audit", Table: "orders"},
		{Name: "users_audit", Table: "users"},
	}, nil
}

func (*cancelledPostProcessingSource) GetRoutines(context.Context) ([]types.RoutineMeta, error) {
	return []types.RoutineMeta{
		{Name: "refresh_orders", Type: "procedure"},
		{Name: "active_users", Type: "function"},
	}, nil
}

func TestPostProcessingReportsAllObjectsSkippedAfterCancellation(t *testing.T) {
	o := NewOrchestrator(types.MigrationConfig{Target: types.ConnectionConfig{Type: types.PostgreSQL}}, nil, nil)
	o.sourceAdapter = &cancelledPostProcessingSource{}
	report := &types.MigrationReport{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	o.migrateTriggers(ctx, report)
	o.migrateRoutines(ctx, report)

	if len(report.TriggerErrors) != 2 {
		t.Fatalf("TriggerErrors = %v, want both cancelled triggers", report.TriggerErrors)
	}
	for i, want := range []string{"orders_audit", "users_audit"} {
		if !strings.Contains(report.TriggerErrors[i], want) || !strings.Contains(report.TriggerErrors[i], "因迁移取消未执行") {
			t.Errorf("TriggerErrors[%d] = %q, want skipped trigger %q", i, report.TriggerErrors[i], want)
		}
	}
	if len(report.RoutineErrors) != 2 {
		t.Fatalf("RoutineErrors = %v, want both cancelled routines", report.RoutineErrors)
	}
	for i, want := range []string{"refresh_orders", "active_users"} {
		if !strings.Contains(report.RoutineErrors[i], want) || !strings.Contains(report.RoutineErrors[i], "因迁移取消未执行") {
			t.Errorf("RoutineErrors[%d] = %q, want skipped routine %q", i, report.RoutineErrors[i], want)
		}
	}
}


func TestPostProcessingErrorReportsPartialMigrationFailures(t *testing.T) {
	report := &types.MigrationReport{
		FKErrors:     []string{"orders.orders_customer_fk: 因迁移取消未执行"},
		TriggerErrors: []string{"orders_audit: 执行失败"},
		RoutineErrors: []string{"refresh_orders: 转换失败"},
	}
	err := postProcessingError(report)
	if err == nil {
		t.Fatal("postProcessingError() = nil, want partial migration error")
	}
	for _, want := range []string{"外键约束失败 1 项", "触发器失败 1 项", "存储过程/函数失败 1 项"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

func TestPostProcessingErrorReturnsNilWhenAllObjectsSucceeded(t *testing.T) {
	if err := postProcessingError(&types.MigrationReport{}); err != nil {
		t.Fatalf("postProcessingError() = %v, want nil", err)
	}
	if err := postProcessingError(nil); err != nil {
		t.Fatalf("postProcessingError(nil) = %v, want nil", err)
	}
}
