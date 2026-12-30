package tdengine

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	types "dbbridge/pkg"
)

func TestIsValidTDengineBackupName(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{name: "_bak_orders_20261229_021112", want: true},
		{name: "_bak_orders_20261229_021112_123456789", want: true},
		{name: "_bak_orders_20260230_021112", want: false},
		{name: "_bak_orders_20261229_251112", want: false},
		{name: "_bak_orders_20261229_021112_12345678", want: false},
		{name: "orders", want: false},
		{name: "_bak__20261229_021112", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isValidTDengineBackupName(tt.name); got != tt.want {
				t.Fatalf("isValidTDengineBackupName(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func TestValidateTDengineStagedRestoreCounts(t *testing.T) {
	for _, tt := range []struct {
		name                  string
		before, after, staged int64
		wantErr               bool
	}{
		{name: "matching counts", before: 10, after: 10, staged: 10},
		{name: "empty backup", before: 0, after: 0, staged: 0},
		{name: "backup changed during staging", before: 10, after: 11, staged: 10, wantErr: true},
		{name: "staging incomplete", before: 10, after: 10, staged: 9, wantErr: true},
		{name: "negative count", before: -1, after: -1, staged: -1, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := validateTDengineStagedRestoreCounts(tt.before, tt.after, tt.staged)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateTDengineStagedRestoreCounts(%d, %d, %d) error = %v, wantErr %v", tt.before, tt.after, tt.staged, err, tt.wantErr)
			}
		})
	}
}

func TestValidateTDengineRestoredRowCount(t *testing.T) {
	for _, tt := range []struct {
		name     string
		expected int64
		actual   int64
		wantErr  bool
	}{
		{name: "matching rows", expected: 10, actual: 10},
		{name: "empty target", expected: 0, actual: 0},
		{name: "target missing rows", expected: 10, actual: 9, wantErr: true},
		{name: "target has extra rows", expected: 10, actual: 11, wantErr: true},
		{name: "negative expected", expected: -1, actual: -1, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := validateTDengineRestoredRowCount(tt.expected, tt.actual)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateTDengineRestoredRowCount(%d, %d) error = %v, wantErr %v", tt.expected, tt.actual, err, tt.wantErr)
			}
		})
	}
}

func TestValidateTDengineRestoreNames(t *testing.T) {
	valid := "_bak_orders_20261229_021112_123456789"
	if err := validateTDengineRestoreNames(valid, "orders"); err != nil {
		t.Fatalf("valid backup/target pair rejected: %v", err)
	}
	for _, tt := range []struct {
		backup string
		target string
	}{
		{backup: "orders", target: "orders"},
		{backup: valid, target: "customers"},
		{backup: valid, target: ""},
	} {
		if err := validateTDengineRestoreNames(tt.backup, tt.target); err == nil {
			t.Errorf("validateTDengineRestoreNames(%q, %q) unexpectedly succeeded", tt.backup, tt.target)
		}
	}
}

func TestNewTDengineRestoreStagingName(t *testing.T) {
	pattern := regexp.MustCompile(`^_dbbridge_restore_[0-9a-f]{32}$`)
	first, err := newTDengineRestoreStagingName()
	if err != nil {
		t.Fatalf("generate first staging name: %v", err)
	}
	second, err := newTDengineRestoreStagingName()
	if err != nil {
		t.Fatalf("generate second staging name: %v", err)
	}
	if !pattern.MatchString(first) || !pattern.MatchString(second) {
		t.Fatalf("unexpected staging identifiers: %q, %q", first, second)
	}
	if first == second {
		t.Fatalf("staging identifier collision: %q", first)
	}
}

func TestTDenginePostCommitCleanupWarningIsClassifiedAsCommitted(t *testing.T) {
	cleanupErr := errors.New("temporary table could not be dropped")
	got := tdengineCommittedRestoreWarning(cleanupErr)
	var committed *types.RestoreCommittedError
	if !errors.As(got, &committed) {
		t.Fatal("post-commit cleanup warning must be classified as RestoreCommittedError")
	}
	if !errors.Is(got, cleanupErr) {
		t.Fatal("wrapped cleanup cause must remain discoverable")
	}
}

func TestValidateTDengineRestoreSchema(t *testing.T) {
	base := types.TableSchema{Columns: []types.ColumnMeta{
		{Name: "ts", DataType: "TIMESTAMP"},
		{Name: "temperature", DataType: "FLOAT"},
		{Name: "location", DataType: "BINARY", Comment: "TAG"},
	}}
	tests := []struct {
		name    string
		actual  types.TableSchema
		wantErr bool
	}{
		{name: "same schema", actual: base},
		{name: "case insensitive types", actual: types.TableSchema{Columns: []types.ColumnMeta{{Name: "ts", DataType: "timestamp"}, {Name: "temperature", DataType: "float"}, {Name: "location", DataType: "binary", Comment: "TAG"}}}},
		{name: "column missing", actual: types.TableSchema{Columns: base.Columns[:2]}, wantErr: true},
		{name: "column order changed", actual: types.TableSchema{Columns: []types.ColumnMeta{{Name: "temperature", DataType: "FLOAT"}, {Name: "ts", DataType: "TIMESTAMP"}, {Name: "location", DataType: "BINARY", Comment: "TAG"}}}, wantErr: true},
		{name: "type changed", actual: types.TableSchema{Columns: []types.ColumnMeta{{Name: "ts", DataType: "TIMESTAMP"}, {Name: "temperature", DataType: "DOUBLE"}, {Name: "location", DataType: "BINARY", Comment: "TAG"}}}, wantErr: true},
		{name: "tag marker changed", actual: types.TableSchema{Columns: []types.ColumnMeta{{Name: "ts", DataType: "TIMESTAMP"}, {Name: "temperature", DataType: "FLOAT"}, {Name: "location", DataType: "BINARY"}}}, wantErr: true},
		{name: "empty schema", actual: types.TableSchema{}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateTDengineRestoreSchema(base, tt.actual)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateTDengineRestoreSchema() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestTDengineDescribeText(t *testing.T) {
	for _, tt := range []struct {
		name  string
		value any
		want  string
	}{
		{name: "string", value: " FLOAT ", want: "FLOAT"},
		{name: "bytes", value: []byte(" BINARY "), want: "BINARY"},
		{name: "nil", value: nil, want: ""},
		{name: "unsupported", value: 42, want: ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := tdengineDescribeText(tt.value); got != tt.want {
				t.Fatalf("tdengineDescribeText(%#v) = %q, want %q", tt.value, got, tt.want)
			}
		})
	}
}

func TestTDengineDescribeTagMarkerAcceptsDriverByteValues(t *testing.T) {
	if got := tdengineDescribeText([]byte(" tag ")); !strings.EqualFold(got, "TAG") {
		t.Fatalf("byte-backed TAG marker normalized to %q", got)
	}
}

func TestTDengineDescribeLength(t *testing.T) {
	for _, tt := range []struct {
		name  string
		value any
		want  int
		ok    bool
	}{
		{name: "int", value: 64, want: 64, ok: true},
		{name: "int64", value: int64(128), want: 128, ok: true},
		{name: "numeric string", value: " 256 ", want: 256, ok: true},
		{name: "bytes", value: []byte("512"), want: 512, ok: true},
		{name: "zero", value: 0, want: 0, ok: true},
		{name: "negative int", value: -1, ok: false},
		{name: "negative int8", value: int8(-2), ok: false},
		{name: "negative int16", value: int16(-3), ok: false},
		{name: "negative int32", value: int32(-4), ok: false},
		{name: "negative int64", value: int64(-5), ok: false},
		{name: "negative string", value: "-6", ok: false},
		{name: "negative bytes", value: []byte("-7"), ok: false},
		{name: "invalid", value: "unknown", ok: false},
		{name: "nil", value: nil, ok: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := tdengineDescribeLength(tt.value)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("tdengineDescribeLength(%#v) = (%d, %v), want (%d, %v)", tt.value, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestValidateTDengineRestoreSchemaChecksColumnLength(t *testing.T) {
	length := 64
	otherLength := 128
	base := types.TableSchema{Columns: []types.ColumnMeta{{Name: "location", DataType: "BINARY", Length: &length}}}
	if err := validateTDengineRestoreSchema(base, base); err != nil {
		t.Fatalf("matching column length rejected: %v", err)
	}
	changed := types.TableSchema{Columns: []types.ColumnMeta{{Name: "location", DataType: "BINARY", Length: &otherLength}}}
	if err := validateTDengineRestoreSchema(base, changed); err == nil {
		t.Fatal("different BINARY lengths must be rejected")
	}
	missing := types.TableSchema{Columns: []types.ColumnMeta{{Name: "location", DataType: "BINARY"}}}
	if err := validateTDengineRestoreSchema(base, missing); err == nil {
		t.Fatal("missing BINARY length metadata must be rejected")
	}
}

func TestTDengineBackupIdentifierEnforcesByteLimit(t *testing.T) {
	const timestamp = "20261230_021112_123456789"
	fixedOverhead := len([]byte("_bak__" + timestamp))
	maxSourceBytes := tdengineMaxTableNameBytes - fixedOverhead

	atLimit := strings.Repeat("t", maxSourceBytes)
	name, err := tdengineBackupIdentifier(atLimit, timestamp)
	if err != nil {
		t.Fatalf("backup identifier at byte limit rejected: %v", err)
	}
	if got := len([]byte(name)); got != tdengineMaxTableNameBytes {
		t.Fatalf("backup identifier length = %d, want %d", got, tdengineMaxTableNameBytes)
	}

	tooLong := strings.Repeat("t", maxSourceBytes+1)
	if _, err := tdengineBackupIdentifier(tooLong, timestamp); err == nil {
		t.Fatal("backup identifier exceeding TDengine byte limit must be rejected")
	}
	if _, err := tdengineBackupIdentifier(strings.Repeat("表", maxSourceBytes/3+1), timestamp); err == nil {
		t.Fatal("multibyte table name exceeding TDengine byte limit must be rejected")
	}
	if _, err := tdengineBackupIdentifier("", timestamp); err == nil {
		t.Fatal("empty source table name must be rejected")
	}
}

func TestValidateTDengineBackupCounts(t *testing.T) {
	for _, tt := range []struct {
		name                  string
		before, after, backup int64
		wantErr               bool
	}{
		{name: "matching counts", before: 12, after: 12, backup: 12},
		{name: "empty table", before: 0, after: 0, backup: 0},
		{name: "source gained rows", before: 12, after: 13, backup: 12, wantErr: true},
		{name: "source lost rows", before: 12, after: 11, backup: 12, wantErr: true},
		{name: "backup incomplete", before: 12, after: 12, backup: 10, wantErr: true},
		{name: "negative source count", before: -1, after: -1, backup: -1, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := validateTDengineBackupCounts(tt.before, tt.after, tt.backup)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateTDengineBackupCounts() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
