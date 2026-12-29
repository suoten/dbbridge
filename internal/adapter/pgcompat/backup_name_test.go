package pgcompat

import (
	"strings"
	"testing"
)

func TestPGBackupIdentifier(t *testing.T) {
	token := "20261229_101112_123456789"
	name, err := pgBackupIdentifier("orders", token)
	if err != nil {
		t.Fatalf("pgBackupIdentifier() error = %v", err)
	}
	if want := "_bak_orders_" + token; name != want {
		t.Fatalf("pgBackupIdentifier() = %q, want %q", name, want)
	}
	if got := len([]byte(name)); got > pgMaxIdentifierBytes {
		t.Fatalf("generated identifier length = %d, limit = %d", got, pgMaxIdentifierBytes)
	}

	first, err := pgBackupIdentifier("orders", "20261229_101112_000000001")
	if err != nil {
		t.Fatal(err)
	}
	second, err := pgBackupIdentifier("orders", "20261229_101112_000000002")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("distinct backup batches produced the same name: %q", first)
	}

	// PostgreSQL limits identifier bytes, not Unicode code points.
	budget := pgMaxIdentifierBytes - len([]byte("_bak__"+token))
	atLimit := strings.Repeat("t", budget)
	if got, err := pgBackupIdentifier(atLimit, token); err != nil {
		t.Fatalf("identifier at byte limit rejected: %v", err)
	} else if len([]byte(got)) != pgMaxIdentifierBytes {
		t.Fatalf("identifier at boundary has %d bytes, want %d", len([]byte(got)), pgMaxIdentifierBytes)
	}
	tooLong := strings.Repeat("t", budget+1)
	if _, err := pgBackupIdentifier(tooLong, token); err == nil {
		t.Fatal("expected overlong backup identifier to be rejected")
	}
	multibyte := strings.Repeat("表", 20)
	if _, err := pgBackupIdentifier(multibyte, token); err == nil {
		t.Fatal("expected multibyte identifier exceeding PostgreSQL byte limit to be rejected")
	}
}
