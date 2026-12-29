
package pgcompat

import (
	"strings"
	"time"
	"testing"

	types "dbbridge/pkg"
)

func TestFormatPGBackupTimestampPreservesNanoseconds(t *testing.T) {
	instant := time.Date(2026, time.December, 29, 10, 11, 12, 123456789, time.FixedZone("UTC+8", 8*60*60))
	got := formatPGBackupTimestamp(instant)
	if want := "20261229_021112_123456789"; got != want {
		t.Fatalf("formatPGBackupTimestamp() = %q, want %q", got, want)
	}
	first := formatPGBackupTimestamp(time.Date(2026, time.December, 29, 10, 11, 12, 1, time.UTC))
	second := formatPGBackupTimestamp(time.Date(2026, time.December, 29, 10, 11, 12, 2, time.UTC))
	if first == second {
		t.Fatalf("distinct nanoseconds generated the same token: %q", first)
	}
}


func TestWithNoTableLocks(t *testing.T) {
	withLocks := New("PostgreSQL")
	if !withLocks.supportsTableLocks {
		t.Fatal("PostgreSQL should use explicit table locks")
	}
	withoutLocks := New("CockroachDB", WithNoTableLocks())
	if withoutLocks.supportsTableLocks {
		t.Fatal("CockroachDB compatibility option should disable LOCK TABLE")
	}
}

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

func TestParsePGBackupName(t *testing.T) {
	for _, tc := range []struct {
		name, original, timestamp string
	}{
		{name: "_bak_orders_20261229_101112", original: "orders", timestamp: "20261229_101112"},
		{name: "_bak_orders_archive_20261229_101112_123456789", original: "orders_archive", timestamp: "20261229_101112_123456789"},
	} {
		original, timestamp, err := parsePGBackupName(tc.name)
		if err != nil || original != tc.original || timestamp != tc.timestamp {
			t.Errorf("parsePGBackupName(%q) = %q, %q, %v", tc.name, original, timestamp, err)
		}
	}
	for _, name := range []string{
		"_bak_orders_20261340_251199",
		"_bak__20261229_101112",
		"users_20261229_101112",
	} {
		if _, _, err := parsePGBackupName(name); err == nil {
			t.Errorf("parsePGBackupName(%q) should reject invalid name", name)
		}
	}
}

func TestBackupTimestampFromNameSupportsLegacyAndCurrentFormats(t *testing.T) {
	for _, tc := range []struct {
		name string
		want string
	}{
		{name: "_bak_orders_20261229_101112", want: "20261229_101112"},
		{name: "_bak_orders_20261229_101112_123456789", want: "20261229_101112_123456789"},
	} {
		got, err := backupTimestampFromName(tc.name)
		if err != nil || got != tc.want {
			t.Errorf("backupTimestampFromName(%q) = %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
	for _, name := range []string{
		"_bak_orders_20261340_251199",
		"_bak_orders_20261229_101112_123",
		"_bak_orders_20261229_101112_1234567890",
		"_bak_orders_not-a-timestamp",
	} {
		if _, err := backupTimestampFromName(name); err == nil {
			t.Errorf("backupTimestampFromName(%q) should reject invalid timestamp", name)
		}
	}
}

func TestRestorePartitionNameMap(t *testing.T) {
	const timestamp = "20261229_101112_123456789"
	root := "_bak_orders_" + timestamp
	children := []types.PartitionMeta{
		{Name: "_bak_orders_r0_" + timestamp, Parent: root},
		{Name: "_bak_orders_r0_p0_" + timestamp, Parent: "_bak_orders_r0_" + timestamp},
	}
	got, err := restorePartitionNameMap(children, root, "orders", timestamp)
	if err != nil {
		t.Fatalf("valid nested partition tree rejected: %v", err)
	}
	if got[children[0].Name] != "orders_r0" || got[children[1].Name] != "orders_r0_p0" {
		t.Fatalf("unexpected restored names: %#v", got)
	}

	tests := []struct {
		name     string
		children []types.PartitionMeta
	}{
		{
			name:     "foreign batch",
			children: []types.PartitionMeta{{Name: "_bak_orders_p0_20261229_101112_123456788", Parent: root}},
		},
		{
			name:     "orphan parent",
			children: []types.PartitionMeta{{Name: "_bak_orders_p0_" + timestamp, Parent: "_bak_missing_" + timestamp}},
		},
		{
			name:     "missing parent",
			children: []types.PartitionMeta{{Name: "_bak_orders_p0_" + timestamp}},
		},
		{
			name: "cycle",
			children: []types.PartitionMeta{
				{Name: "_bak_orders_p0_" + timestamp, Parent: "_bak_orders_p1_" + timestamp},
				{Name: "_bak_orders_p1_" + timestamp, Parent: "_bak_orders_p0_" + timestamp},
			},
		},
		{
			name: "duplicate original name",
			children: []types.PartitionMeta{
				{Name: "_bak_orders_p0_" + timestamp, Parent: root},
				{Name: "_bak_orders_p0_" + timestamp, Parent: root},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := restorePartitionNameMap(tc.children, root, "orders", timestamp); err == nil {
				t.Fatal("expected malformed partition tree to be rejected")
			}
		})
	}
}
