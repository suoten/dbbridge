package sqlite

import "testing"

func TestIsValidSQLiteBackupName(t *testing.T) {
	tests := []struct { name string; want bool }{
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
			if got := isValidSQLiteBackupName(tt.name); got != tt.want { t.Fatalf("got %v, want %v", got, tt.want) }
		})
	}
}

func TestValidateSQLiteRestoreNames(t *testing.T) {
	valid := "_bak_orders_20261229_021112_123456789"
	if err := validateSQLiteRestoreNames(valid, "orders"); err != nil { t.Fatalf("valid backup rejected: %v", err) }
	for _, tt := range []struct { backup, target string }{{"orders", "orders"}, {valid, "customers"}, {valid, ""}} {
		if err := validateSQLiteRestoreNames(tt.backup, tt.target); err == nil { t.Errorf("validateSQLiteRestoreNames(%q, %q) unexpectedly succeeded", tt.backup, tt.target) }
	}
}
