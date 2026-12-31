package db2

import (
	"strings"
	"testing"
)

func TestDB2RollbackTableNameIsStableAndSafe(t *testing.T) {
	first := db2RollbackTableName("sales.orders")
	if first != db2RollbackTableName("SALES.ORDERS") {
		t.Fatalf("rollback name must be stable across identifier case: %q vs %q", first, db2RollbackTableName("SALES.ORDERS"))
	}
	if len(first) > 128 {
		t.Fatalf("rollback name exceeds Db2's 128-byte identifier limit: %q (%d)", first, len(first))
	}
	if !strings.HasPrefix(first, "DBB_RC_") {
		t.Fatalf("unexpected rollback name prefix: %q", first)
	}
	if first == db2RollbackTableName("sales.customers") {
		t.Fatal("different targets must have different rollback names")
	}
}
