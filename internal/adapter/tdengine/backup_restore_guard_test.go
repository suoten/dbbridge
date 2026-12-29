package tdengine

import "testing"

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
		name                         string
		before, after, staged int64
		wantErr                      bool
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
