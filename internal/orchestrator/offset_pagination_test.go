package orchestrator

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	types "dbbridge/pkg"
)

type offsetPaginationSource struct {
	types.DatabaseAdapter
	rows    []types.Row
	offsets []int
}

func (s *offsetPaginationSource) GetTableSchema(context.Context, string) (types.TableSchema, error) {
	return types.TableSchema{Columns: []types.ColumnMeta{{Name: "id", BaseType: "INTEGER"}}}, nil
}

func (s *offsetPaginationSource) GetRowCount(context.Context, string) (int64, error) {
	return 0, errors.New("row count permission denied")
}

func (s *offsetPaginationSource) ReadData(_ context.Context, _ string, offset, limit int) ([]types.Row, error) {
	s.offsets = append(s.offsets, offset)
	if offset >= len(s.rows) {
		return nil, nil
	}
	end := offset + limit
	if end > len(s.rows) {
		end = len(s.rows)
	}
	batch := make([]types.Row, end-offset)
	copy(batch, s.rows[offset:end])
	return batch, nil
}

type offsetPaginationTarget struct {
	types.DatabaseAdapter
	written []types.Row
}

func (t *offsetPaginationTarget) WriteData(_ context.Context, _ string, _ []string, rows []types.Row) error {
	for _, row := range rows {
		copyRow := make(types.Row, len(row))
		for key, value := range row {
			copyRow[key] = value
		}
		t.written = append(t.written, copyRow)
	}
	return nil
}

func (t *offsetPaginationTarget) ExecContext(context.Context, string) error {
	return nil
}

func TestMigrateTableAdvancesOffsetWhenRowCountIsUnknown(t *testing.T) {
	rows := []types.Row{
		{"id": int64(1)},
		{"id": int64(2)},
		{"id": int64(3)},
		{"id": int64(4)},
		{"id": int64(5)},
	}
	source := &offsetPaginationSource{rows: rows}
	target := &offsetPaginationTarget{}
	o := NewOrchestrator(types.MigrationConfig{DataOnly: true, BatchSize: 2}, nil, nil)
	o.sourceAdapter = source
	o.targetAdapter = target

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	processed, err := o.migrateTable(ctx, "items", "items")
	if err != nil {
		t.Fatalf("migrateTable() error = %v", err)
	}
	if processed != int64(len(rows)) {
		t.Fatalf("migrateTable() processed = %d, want %d", processed, len(rows))
	}
	if len(target.written) != len(rows) {
		t.Fatalf("written rows = %d, want %d", len(target.written), len(rows))
	}
	for i, row := range target.written {
		if got := row["id"]; got != rows[i]["id"] {
			t.Fatalf("written row %d id = %v, want %v", i, got, rows[i]["id"])
		}
	}
	if want := []int{0, 2, 4, 5}; !reflect.DeepEqual(source.offsets, want) {
		t.Fatalf("ReadData offsets = %v, want %v", source.offsets, want)
	}
}
