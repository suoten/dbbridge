package types

import (
	"strings"
	"testing"
)

func TestValidateWriteData(t *testing.T) {
	tests := []struct {
		name    string
		columns []string
		rows    []Row
		wantErr string
	}{
		{name: "empty rows are a no-op", columns: nil, rows: nil},
		{name: "valid columns", columns: []string{"id", "value"}, rows: []Row{{"id": 1, "value": "x"}}},
		{name: "missing columns", rows: []Row{{"id": 1}}, wantErr: "不能为空"},
		{name: "blank column", columns: []string{"id", " "}, rows: []Row{{"id": 1}}, wantErr: "列名为空"},
		{name: "duplicate column", columns: []string{"id", "id"}, rows: []Row{{"id": 1}}, wantErr: "重复"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateWriteData(tt.columns, tt.rows)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateWriteData() error = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("ValidateWriteData() error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}
