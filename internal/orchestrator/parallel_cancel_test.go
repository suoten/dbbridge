package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	types "dbbridge/pkg"
)

type segmentCancellationSource struct {
	types.DatabaseAdapter
	waiting atomic.Bool
	started chan struct{}
	limit   chan int
}

func (s *segmentCancellationSource) GetTableSchema(context.Context, string) (types.TableSchema, error) {
	return types.TableSchema{Columns: []types.ColumnMeta{{Name: "id", BaseType: "INTEGER"}}}, nil
}

func (s *segmentCancellationSource) SegmentBoundaries(context.Context, string, []string, int) ([][]any, error) {
	return [][]any{{int64(10)}, {int64(20)}}, nil
}

func (s *segmentCancellationSource) ReadDataSegment(ctx context.Context, _ string, _ []string, lastKeys []any, endKeys []any, limit int) ([]types.Row, error) {
	select {
	case s.limit <- limit:
	default:
	}
	if endKeys[0].(int64) == 10 {
		if len(lastKeys) == 0 {
			<-s.started // 确保另一个分段已进入可取消读取，再触发目标写入失败
			return []types.Row{{"id": int64(1)}}, nil
		}
		return nil, nil
	}
	s.waiting.Store(true)
	close(s.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

type segmentFailingTarget struct {
	types.DatabaseAdapter
	writes atomic.Int32
	err    error
}

func (t *segmentFailingTarget) WriteData(context.Context, string, []string, []types.Row) error {
	t.writes.Add(1)
	return t.err
}

func TestMigrateTableParallelCancelsSiblingSegmentsOnWriteFailure(t *testing.T) {
	wantErr := errors.New("simulated target write failure")
	source := &segmentCancellationSource{started: make(chan struct{}), limit: make(chan int, 4)}
	target := &segmentFailingTarget{err: wantErr}
	o := NewOrchestrator(types.MigrationConfig{Concurrency: 2}, nil, nil)
	o.sourceAdapter = source
	o.targetAdapter = target

	_, err := o.migrateTableParallel(context.Background(), source, "source_table", "target_table",
		[]string{"id"}, 100000, 321)
	if err == nil || !strings.Contains(err.Error(), wantErr.Error()) {
		t.Fatalf("migrateTableParallel() error = %v, want %q", err, wantErr)
	}
	if got := target.writes.Load(); got != 1 {
		t.Fatalf("target writes = %d, want exactly one failed batch before sibling cancellation", got)
	}
	if !source.waiting.Load() {
		t.Fatal("sibling segment never entered its cancellable read")
	}

	select {
	case got := <-source.limit:
		if got != 321 {
			t.Fatalf("segment read batch size = %d, want 321", got)
		}
	case <-time.After(time.Second):
		t.Fatal("segment reader did not receive a batch-size value")
	}
}

type partialSegmentSource struct {
	types.DatabaseAdapter
	written chan struct{}
}

func (s *partialSegmentSource) GetTableSchema(context.Context, string) (types.TableSchema, error) {
	return types.TableSchema{Columns: []types.ColumnMeta{{Name: "id", BaseType: "INTEGER"}}}, nil
}

func (s *partialSegmentSource) SegmentBoundaries(context.Context, string, []string, int) ([][]any, error) {
	return [][]any{{int64(10)}, {int64(20)}}, nil
}

func (s *partialSegmentSource) ReadDataSegment(ctx context.Context, _ string, _ []string, lastKeys, endKeys []any, _ int) ([]types.Row, error) {
	if endKeys[0].(int64) == 10 {
		if len(lastKeys) == 0 {
			return []types.Row{{"id": int64(1)}}, nil
		}
		return nil, nil
	}
	select {
	case <-s.written:
		if len(lastKeys) == 1 && lastKeys[0].(int64) == 10 {
			return []types.Row{{"id": int64(2)}}, nil
		}
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type partialSegmentTarget struct {
	types.DatabaseAdapter
	writes  atomic.Int32
	written chan struct{}
	err     error
}

func (t *partialSegmentTarget) WriteData(context.Context, string, []string, []types.Row) error {
	if t.writes.Add(1) == 1 {
		close(t.written)
		return nil
	}
	return t.err
}

func TestMigrateTableParallelReturnsSuccessfullyWrittenRowsOnFailure(t *testing.T) {
	wantErr := errors.New("second segment write failed")
	source := &partialSegmentSource{written: make(chan struct{})}
	target := &partialSegmentTarget{written: source.written, err: wantErr}
	o := NewOrchestrator(types.MigrationConfig{Concurrency: 2}, nil, nil)
	o.sourceAdapter = source
	o.targetAdapter = target

	rows, err := o.migrateTableParallel(context.Background(), source, "source_table", "target_table",
		[]string{"id"}, 100000, 100)
	if err == nil || !strings.Contains(err.Error(), wantErr.Error()) {
		t.Fatalf("migrateTableParallel() error = %v, want %q", err, wantErr)
	}
	if rows != 1 {
		t.Fatalf("migrateTableParallel() rows = %d, want 1 successfully written row", rows)
	}
	if got := target.writes.Load(); got != 2 {
		t.Fatalf("target writes = %d, want one successful and one failed write", got)
	}
}

// inFlightSegmentSource makes both disjoint segments produce one batch so the
// target can deterministically exercise a sibling write already in flight.
type inFlightSegmentSource struct {
	types.DatabaseAdapter
}

func (s *inFlightSegmentSource) GetTableSchema(context.Context, string) (types.TableSchema, error) {
	return types.TableSchema{Columns: []types.ColumnMeta{{Name: "id", BaseType: "INTEGER"}}}, nil
}

func (s *inFlightSegmentSource) SegmentBoundaries(context.Context, string, []string, int) ([][]any, error) {
	return [][]any{{int64(10)}, {int64(20)}}, nil
}

func (s *inFlightSegmentSource) ReadDataSegment(_ context.Context, _ string, _ []string, lastKeys, endKeys []any, _ int) ([]types.Row, error) {
	if len(lastKeys) != 0 && lastKeys[0] == endKeys[0] {
		return nil, nil
	}
	return []types.Row{{"id": endKeys[0]}}, nil
}

type inFlightSegmentTarget struct {
	types.DatabaseAdapter
	writes  atomic.Int32
	started chan struct{}
}

func (t *inFlightSegmentTarget) WriteData(ctx context.Context, _ string, _ []string, rows []types.Row) error {
	t.writes.Add(1)
	if len(rows) != 1 {
		return fmt.Errorf("unexpected write batch size: %d", len(rows))
	}
	switch rows[0]["id"] {
	case int64(10):
		<-t.started // wait until the sibling write is already in flight
		return errors.New("first segment failed")
	case int64(20):
		close(t.started)
		<-ctx.Done()
		// Simulate a driver confirming a commit after cancellation was requested.
		return nil
	default:
		return fmt.Errorf("unexpected segment row: %#v", rows[0]["id"])
	}
}

func TestMigrateTableParallelCountsSiblingWriteConfirmedAfterCancellation(t *testing.T) {
	source := &inFlightSegmentSource{}
	target := &inFlightSegmentTarget{started: make(chan struct{}, 2)}
	o := NewOrchestrator(types.MigrationConfig{Concurrency: 2}, nil, nil)
	o.sourceAdapter = source
	o.targetAdapter = target

	rows, err := o.migrateTableParallel(context.Background(), source, "source_table", "target_table",
		[]string{"id"}, 100000, 100)
	if err == nil || !strings.Contains(err.Error(), "first segment failed") {
		t.Fatalf("migrateTableParallel() error = %v, want first segment failure", err)
	}
	if rows != 1 {
		t.Fatalf("migrateTableParallel() rows = %d, want the sibling's confirmed commit (1)", rows)
	}
	if got := target.writes.Load(); got != 2 {
		t.Fatalf("target writes = %d, want both in-flight segment writes", got)
	}
}
