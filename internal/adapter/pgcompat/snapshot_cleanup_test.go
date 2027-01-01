package pgcompat

import (
	"database/sql"
	"errors"
	"testing"
)

func TestSnapshotRollbackError(t *testing.T) {
	cleanupErr := errors.New("driver rollback failed")
	tests := []struct {
		name string
		err  error
		want error
	}{
		{name: "nil", err: nil, want: nil},
		{name: "already rolled back", err: sql.ErrTxDone, want: nil},
		{name: "wrapped already rolled back", err: errors.Join(errors.New("context cancelled"), sql.ErrTxDone), want: nil},
		{name: "driver failure", err: cleanupErr, want: cleanupErr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := snapshotRollbackError(tt.err)
			if !errors.Is(got, tt.want) {
				if got != nil || tt.want != nil {
					t.Fatalf("snapshotRollbackError(%v) = %v, want %v", tt.err, got, tt.want)
				}
			}
			if tt.want == nil && got != nil {
				t.Fatalf("snapshotRollbackError(%v) = %v, want nil", tt.err, got)
			}
		})
	}
}
