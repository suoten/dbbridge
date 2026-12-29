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

func TestRestoreFromBackupRollsBackOnForeignKeyViolation(t *testing.T) {
	ctx := context.Background()
	a := newTestAdapter(t)

	for _, stmt := range []string{
		"CREATE TABLE parent (id INTEGER PRIMARY KEY)",
		"CREATE TABLE child (id INTEGER PRIMARY KEY, parent_id INTEGER NOT NULL REFERENCES parent(id))",
		"INSERT INTO parent(id) VALUES (1)",
		"INSERT INTO child(id, parent_id) VALUES (1, 1)",
	} {
		if err := a.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}

	backupName, err := a.BackupTable(ctx, "parent")
	if err != nil {
		t.Fatalf("backup parent: %v", err)
	}
	if err := a.ExecContext(ctx, "CREATE TABLE parent (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatalf("recreate target parent: %v", err)
	}
	if err := a.ExecContext(ctx, "INSERT INTO parent(id) VALUES (2)"); err != nil {
		t.Fatalf("insert replacement parent: %v", err)
	}

	if _, err := a.db.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		t.Fatalf("disable foreign keys for corruption fixture: %v", err)
	}
	if err := a.ExecContext(ctx, "DELETE FROM "+escapeIdent(backupName)+" WHERE id=1"); err != nil {
		t.Fatalf("corrupt backup fixture: %v", err)
	}
	if _, err := a.db.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
		t.Fatalf("re-enable foreign keys: %v", err)
	}

	if err := a.RestoreFromBackup(ctx, backupName, "parent"); err == nil {
		t.Fatal("restore must reject a backup that would leave a foreign-key violation")
	}

	var targetID int
	if err := a.db.QueryRowContext(ctx, "SELECT id FROM parent").Scan(&targetID); err != nil {
		t.Fatalf("original target was not restored after rollback: %v", err)
	}
	if targetID != 2 {
		t.Fatalf("target data changed after rejected restore: got id %d, want 2", targetID)
	}
	exists, err := a.TableExists(ctx, backupName)
	if err != nil || !exists {
		t.Fatalf("backup table must remain available after rollback: exists=%v err=%v", exists, err)
	}

	// The adapter must restore connection-level foreign-key enforcement even
	// when the restore transaction is rejected and rolled back.
	assertSQLiteForeignKeysEnabled(t, a)
	if err := a.ExecContext(ctx, "INSERT INTO child(id, parent_id) VALUES (2, 999)"); err == nil {
		t.Fatal("foreign-key enforcement remained disabled after failed restore")
	}
}

func TestRestoreFromBackupPreservesForeignKeyRelationships(t *testing.T) {
	ctx := context.Background()
	a := newTestAdapter(t)

	for _, stmt := range []string{
		"CREATE TABLE parent (id INTEGER PRIMARY KEY)",
		"CREATE TABLE child (id INTEGER PRIMARY KEY, parent_id INTEGER NOT NULL REFERENCES parent(id))",
		"INSERT INTO parent(id) VALUES (1)",
		"INSERT INTO child(id, parent_id) VALUES (1, 1)",
	} {
		if err := a.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}

	backupName, err := a.BackupTable(ctx, "parent")
	if err != nil {
		t.Fatalf("backup parent: %v", err)
	}
	if err := a.ExecContext(ctx, "CREATE TABLE parent (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatalf("recreate target parent: %v", err)
	}
	if err := a.ExecContext(ctx, "INSERT INTO parent(id) VALUES (2)"); err != nil {
		t.Fatalf("insert replacement parent: %v", err)
	}

	if err := a.RestoreFromBackup(ctx, backupName, "parent"); err != nil {
		t.Fatalf("restore parent: %v", err)
	}

	var parentID, childParentID int
	if err := a.db.QueryRowContext(ctx, "SELECT id FROM parent").Scan(&parentID); err != nil {
		t.Fatalf("read restored parent: %v", err)
	}
	if err := a.db.QueryRowContext(ctx, "SELECT parent_id FROM child WHERE id=1").Scan(&childParentID); err != nil {
		t.Fatalf("read child relationship: %v", err)
	}
	if parentID != 1 || childParentID != parentID {
		t.Fatalf("restored relationship mismatch: parent=%d child.parent_id=%d", parentID, childParentID)
	}
	assertSQLiteForeignKeysEnabled(t, a)
	if err := a.ExecContext(ctx, "INSERT INTO child(id, parent_id) VALUES (2, 999)"); err == nil {
		t.Fatal("foreign-key enforcement remained disabled after successful restore")
	}
	if _, err := a.db.ExecContext(ctx, "PRAGMA foreign_key_check"); err != nil {
		t.Fatalf("foreign_key_check after successful restore: %v", err)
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

func assertSQLiteForeignKeysEnabled(t *testing.T, a *Adapter) {
	t.Helper()
	var enabled int
	if err := a.db.QueryRowContext(context.Background(), "PRAGMA foreign_keys").Scan(&enabled); err != nil {
		t.Fatalf("read SQLite foreign_keys setting: %v", err)
	}
	if enabled != 1 {
		t.Fatalf("SQLite foreign_keys = %d after restore; want 1", enabled)
	}
}
