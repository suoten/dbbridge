package mysqlcompat

import (
	"strings"
	"testing"
)

func TestNewBackupTableNameIsUniqueAndIdentifierSafe(t *testing.T) {
	first, err := newBackupTableName()
	if err != nil {
		t.Fatalf("newBackupTableName() error = %v", err)
	}
	second, err := newBackupTableName()
	if err != nil {
		t.Fatalf("newBackupTableName() second call error = %v", err)
	}
	if first == second {
		t.Fatalf("two generated backup names unexpectedly match: %q", first)
	}
	if len(first) > 64 {
		t.Fatalf("backup name exceeds MySQL-compatible identifier limit: %q (%d)", first, len(first))
	}
	if !strings.HasPrefix(first, "_dbb_bak_") {
		t.Fatalf("unexpected backup name prefix: %q", first)
	}
	if len(strings.TrimPrefix(first, "_dbb_bak_")) != 16 {
		t.Fatalf("unexpected random suffix length: %q", first)
	}
}

func TestRestoreLockNameIsStableAndWithinMySQLLimit(t *testing.T) {
	first := restoreLockName("sales.orders")
	if first != restoreLockName("sales.orders") {
		t.Fatalf("same restore target produced different lock names: %q", first)
	}
	if first == restoreLockName("sales.customers") {
		t.Fatal("different restore targets should use different lock names")
	}
	if len(first) > 64 {
		t.Fatalf("advisory lock name exceeds MySQL limit: %d", len(first))
	}
	if !strings.HasPrefix(first, "dbbridge:restore:") {
		t.Fatalf("unexpected lock name prefix: %q", first)
	}
}
