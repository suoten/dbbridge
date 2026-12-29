package sqlite

import (
	"context"
	"testing"
)

func TestBackupGuardsRejectBusinessTableNames(t *testing.T) {
	ctx := context.Background()
	a := newTestAdapter(t)

	if err := a.ExecContext(ctx, "CREATE TABLE protected_table (id INTEGER PRIMARY KEY, value TEXT NOT NULL)"); err != nil {
		t.Fatalf("create protected table: %v", err)
	}
	if err := a.ExecContext(ctx, "INSERT INTO protected_table VALUES (1, 'keep-me')"); err != nil {
		t.Fatalf("insert protected row: %v", err)
	}

	if err := a.DropBackup(ctx, "protected_table"); err == nil {
		t.Fatal("DropBackup must reject an ordinary business table name")
	}
	exists, err := a.TableExists(ctx, "protected_table")
	if err != nil || !exists {
		t.Fatalf("ordinary table disappeared after rejected backup deletion: exists=%v err=%v", exists, err)
	}
	var value string
	if err := a.db.QueryRowContext(ctx, "SELECT value FROM protected_table WHERE id=1").Scan(&value); err != nil {
		t.Fatalf("read protected row after rejected deletion: %v", err)
	}
	if value != "keep-me" {
		t.Fatalf("protected data changed: %q", value)
	}

	if err := a.RestoreFromBackup(ctx, "_bak_protected_table_20261229_021112", "another_table"); err == nil {
		t.Fatal("RestoreFromBackup must reject a backup/target name mismatch")
	}
	if err := a.db.QueryRowContext(ctx, "SELECT value FROM protected_table WHERE id=1").Scan(&value); err != nil || value != "keep-me" {
		t.Fatalf("target data changed after rejected restore: value=%q err=%v", value, err)
	}
}

func TestBackupTableUsesNanosecondTimestamp(t *testing.T) {
	ctx := context.Background()
	a := newTestAdapter(t)
	if err := a.ExecContext(ctx, "CREATE TABLE timestamped (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatalf("create source table: %v", err)
	}
	backupName, err := a.BackupTable(ctx, "timestamped")
	if err != nil {
		t.Fatalf("backup table: %v", err)
	}
	if !isValidSQLiteBackupName(backupName) {
		t.Fatalf("generated backup name is invalid: %q", backupName)
	}
	if len(backupName) < len("_bak_timestamped_20060102_150405_000000000") {
		t.Fatalf("generated backup name does not contain nanoseconds: %q", backupName)
	}
	if err := a.DropBackup(ctx, backupName); err != nil {
		t.Fatalf("drop generated backup: %v", err)
	}
}
