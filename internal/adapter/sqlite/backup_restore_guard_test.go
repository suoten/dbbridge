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
	// Force database/sql to reuse the pinned restore connection on subsequent operations.
	a.db.SetMaxOpenConns(1)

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
	// Force database/sql to reuse the pinned restore connection on subsequent operations.
	a.db.SetMaxOpenConns(1)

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

func TestRestorePreservesIndexesTriggersAndViews(t *testing.T) {
	ctx := context.Background()
	a := newTestAdapter(t)

	for _, stmt := range []string{
		"CREATE TABLE inventory (id INTEGER PRIMARY KEY, sku TEXT NOT NULL)",
		"CREATE UNIQUE INDEX inventory_sku_unique ON inventory(sku)",
		"CREATE TABLE inventory_audit (inventory_id INTEGER NOT NULL, action TEXT NOT NULL)",
		"CREATE TRIGGER inventory_insert_audit AFTER INSERT ON inventory BEGIN INSERT INTO inventory_audit(inventory_id, action) VALUES (NEW.id, 'insert'); END",
		"CREATE VIEW inventory_view AS SELECT id, sku FROM inventory",
		"INSERT INTO inventory(id, sku) VALUES (1, 'original-sku')",
	} {
		if err := a.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}

	backupName, err := a.BackupTable(ctx, "inventory")
	if err != nil {
		t.Fatalf("backup inventory: %v", err)
	}
	if err := a.ExecContext(ctx, "CREATE TABLE inventory (id INTEGER PRIMARY KEY, sku TEXT NOT NULL)"); err != nil {
		t.Fatalf("create replacement inventory: %v", err)
	}
	if err := a.ExecContext(ctx, "CREATE INDEX inventory_replacement_sku ON inventory(sku)"); err != nil {
		t.Fatalf("create replacement index: %v", err)
	}
	if err := a.ExecContext(ctx, "INSERT INTO inventory(id, sku) VALUES (2, 'replacement-sku')"); err != nil {
		t.Fatalf("insert replacement inventory: %v", err)
	}

	if err := a.RestoreFromBackup(ctx, backupName, "inventory"); err != nil {
		t.Fatalf("restore inventory: %v", err)
	}

	var sku string
	if err := a.db.QueryRowContext(ctx, "SELECT sku FROM inventory WHERE id=1").Scan(&sku); err != nil || sku != "original-sku" {
		t.Fatalf("restored inventory data mismatch: sku=%q err=%v", sku, err)
	}
	var indexCount int
	if err := a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='inventory_sku_unique' AND tbl_name='inventory'").Scan(&indexCount); err != nil {
		t.Fatalf("check restored unique index: %v", err)
	}
	if indexCount != 1 {
		t.Fatalf("restored unique index count = %d, want 1", indexCount)
	}
	var triggerCount int
	if err := a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND name='inventory_insert_audit' AND tbl_name='inventory'").Scan(&triggerCount); err != nil {
		t.Fatalf("check restored trigger: %v", err)
	}
	if triggerCount != 1 {
		t.Fatalf("restored trigger count = %d, want 1", triggerCount)
	}
	if err := a.ExecContext(ctx, "INSERT INTO inventory(id, sku) VALUES (3, 'trigger-check')"); err != nil {
		t.Fatalf("insert through restored trigger: %v", err)
	}
	var auditAction string
	if err := a.db.QueryRowContext(ctx, "SELECT action FROM inventory_audit WHERE inventory_id=3").Scan(&auditAction); err != nil || auditAction != "insert" {
		t.Fatalf("restored trigger did not fire: action=%q err=%v", auditAction, err)
	}
	var viewSKU string
	if err := a.db.QueryRowContext(ctx, "SELECT sku FROM inventory_view WHERE id=1").Scan(&viewSKU); err != nil || viewSKU != "original-sku" {
		t.Fatalf("restored view did not resolve original table: sku=%q err=%v", viewSKU, err)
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

func TestRestoreRejectsViolationInWithoutRowIDChild(t *testing.T) {
	ctx := context.Background()
	a := newTestAdapter(t)

	for _, stmt := range []string{
		"CREATE TABLE parent_key (tenant_id INTEGER NOT NULL, resource_id INTEGER NOT NULL, PRIMARY KEY (tenant_id, resource_id))",
		"CREATE TABLE child_key (tenant_id INTEGER NOT NULL, resource_id INTEGER NOT NULL, label TEXT NOT NULL, PRIMARY KEY (tenant_id, resource_id), FOREIGN KEY (tenant_id, resource_id) REFERENCES parent_key(tenant_id, resource_id)) WITHOUT ROWID",
		"INSERT INTO parent_key(tenant_id, resource_id) VALUES (1, 10)",
		"INSERT INTO child_key(tenant_id, resource_id, label) VALUES (1, 10, 'dependent')",
	} {
		if err := a.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}

	backupName, err := a.BackupTable(ctx, "parent_key")
	if err != nil {
		t.Fatalf("backup parent: %v", err)
	}
	if err := a.ExecContext(ctx, "CREATE TABLE parent_key (tenant_id INTEGER NOT NULL, resource_id INTEGER NOT NULL, PRIMARY KEY (tenant_id, resource_id))"); err != nil {
		t.Fatalf("recreate target parent: %v", err)
	}
	if err := a.ExecContext(ctx, "INSERT INTO parent_key(tenant_id, resource_id) VALUES (2, 20)"); err != nil {
		t.Fatalf("insert replacement parent: %v", err)
	}

	if _, err := a.db.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		t.Fatalf("disable foreign keys for corrupt fixture: %v", err)
	}
	if err := a.ExecContext(ctx, "DELETE FROM "+escapeIdent(backupName)+" WHERE tenant_id=1 AND resource_id=10"); err != nil {
		t.Fatalf("corrupt backup fixture: %v", err)
	}
	if _, err := a.db.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
		t.Fatalf("re-enable foreign keys: %v", err)
	}

	if err := a.RestoreFromBackup(ctx, backupName, "parent_key"); err == nil {
		t.Fatal("restore must reject orphaned WITHOUT ROWID child references")
	}
	var tenantID, resourceID int
	if err := a.db.QueryRowContext(ctx, "SELECT tenant_id, resource_id FROM parent_key").Scan(&tenantID, &resourceID); err != nil {
		t.Fatalf("replacement parent was not restored after rejection: %v", err)
	}
	if tenantID != 2 || resourceID != 20 {
		t.Fatalf("replacement parent changed after rejected restore: got (%d, %d), want (2, 20)", tenantID, resourceID)
	}
	exists, err := a.TableExists(ctx, backupName)
	if err != nil || !exists {
		t.Fatalf("backup must remain after rejected restore: exists=%v err=%v", exists, err)
	}
	assertSQLiteForeignKeysEnabled(t, a)
}

func TestRestorePreservesGeneratedColumnsIndexesAndTriggers(t *testing.T) {
	ctx := context.Background()
	a := newTestAdapter(t)

	for _, stmt := range []string{
		"CREATE TABLE inventory (id INTEGER PRIMARY KEY, sku TEXT NOT NULL, quantity INTEGER NOT NULL, total INTEGER GENERATED ALWAYS AS (quantity * 2) STORED)",
		"CREATE UNIQUE INDEX inventory_sku_active_uq ON inventory(sku) WHERE quantity > 0",
		"CREATE TABLE inventory_audit (inventory_id INTEGER NOT NULL, new_quantity INTEGER NOT NULL)",
		"CREATE TRIGGER inventory_quantity_audit AFTER UPDATE OF quantity ON inventory BEGIN INSERT INTO inventory_audit(inventory_id, new_quantity) VALUES (NEW.id, NEW.quantity); END",
		"INSERT INTO inventory(id, sku, quantity) VALUES (1, 'sku-original', 4)",
	} {
		if err := a.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}

	backupName, err := a.BackupTable(ctx, "inventory")
	if err != nil {
		t.Fatalf("backup inventory: %v", err)
	}
	if err := a.ExecContext(ctx, "CREATE TABLE inventory (id INTEGER PRIMARY KEY, replacement TEXT NOT NULL)"); err != nil {
		t.Fatalf("create replacement inventory: %v", err)
	}
	if err := a.ExecContext(ctx, "INSERT INTO inventory(id, replacement) VALUES (2, 'replacement')"); err != nil {
		t.Fatalf("insert replacement inventory: %v", err)
	}

	if err := a.RestoreFromBackup(ctx, backupName, "inventory"); err != nil {
		t.Fatalf("restore inventory: %v", err)
	}

	var total int
	if err := a.db.QueryRowContext(ctx, "SELECT total FROM inventory WHERE id=1").Scan(&total); err != nil || total != 8 {
		t.Fatalf("stored generated column after restore = %d, err=%v; want 8", total, err)
	}
	var indexCount int
	if err := a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_index_list('inventory') WHERE name='inventory_sku_active_uq' AND partial=1 AND \"unique\"=1").Scan(&indexCount); err != nil || indexCount != 1 {
		t.Fatalf("partial unique index was not preserved: count=%d err=%v", indexCount, err)
	}
	var triggerCount int
	if err := a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND name='inventory_quantity_audit' AND tbl_name='inventory'").Scan(&triggerCount); err != nil || triggerCount != 1 {
		t.Fatalf("inventory trigger was not restored: count=%d err=%v", triggerCount, err)
	}
	if err := a.ExecContext(ctx, "UPDATE inventory SET quantity=5 WHERE id=1"); err != nil {
		t.Fatalf("execute restored trigger: %v", err)
	}
	var audited int
	if err := a.db.QueryRowContext(ctx, "SELECT new_quantity FROM inventory_audit WHERE inventory_id=1").Scan(&audited); err != nil || audited != 5 {
		t.Fatalf("restored trigger did not write audit row: quantity=%d err=%v", audited, err)
	}
	if err := a.ExecContext(ctx, "INSERT INTO inventory(id, sku, quantity) VALUES (3, 'sku-original', 1)"); err == nil {
		t.Fatal("restored partial unique index did not reject duplicate active SKU")
	}
}

func TestRestoreIntegrityCheckHandlesQuotedTableNames(t *testing.T) {
	ctx := context.Background()
	a := newTestAdapter(t)
	const tableName = "inventory \"quoted\""

	if err := a.ExecContext(ctx, "CREATE TABLE "+escapeIdent(tableName)+" (id INTEGER PRIMARY KEY, value TEXT NOT NULL)"); err != nil {
		t.Fatalf("create quoted table: %v", err)
	}
	if err := a.ExecContext(ctx, "INSERT INTO "+escapeIdent(tableName)+" (id, value) VALUES (1, 'preserved')"); err != nil {
		t.Fatalf("insert quoted table: %v", err)
	}
	backupName, err := a.BackupTable(ctx, tableName)
	if err != nil {
		t.Fatalf("backup quoted table: %v", err)
	}
	if err := a.ExecContext(ctx, "CREATE TABLE "+escapeIdent(tableName)+" (id INTEGER PRIMARY KEY, value TEXT NOT NULL)"); err != nil {
		t.Fatalf("create replacement quoted table: %v", err)
	}
	if err := a.ExecContext(ctx, "INSERT INTO "+escapeIdent(tableName)+" (id, value) VALUES (2, 'replacement')"); err != nil {
		t.Fatalf("insert replacement quoted table: %v", err)
	}

	if err := a.RestoreFromBackup(ctx, backupName, tableName); err != nil {
		t.Fatalf("restore quoted table with quick_check: %v", err)
	}
	var value string
	if err := a.db.QueryRowContext(ctx, "SELECT value FROM "+escapeIdent(tableName)+" WHERE id=1").Scan(&value); err != nil {
		t.Fatalf("read restored quoted table: %v", err)
	}
	if value != "preserved" {
		t.Fatalf("restored quoted table value = %q, want preserved", value)
	}
}

func TestRestorePreservesCompositeForeignKeyCascade(t *testing.T) {
	ctx := context.Background()
	a := newTestAdapter(t)

	for _, stmt := range []string{
		"CREATE TABLE tenant_resource (tenant_id INTEGER NOT NULL, resource_id INTEGER NOT NULL, label TEXT NOT NULL, PRIMARY KEY (tenant_id, resource_id))",
		"CREATE TABLE resource_binding (id INTEGER PRIMARY KEY, tenant_id INTEGER NOT NULL, resource_id INTEGER NOT NULL, FOREIGN KEY (tenant_id, resource_id) REFERENCES tenant_resource(tenant_id, resource_id) ON UPDATE CASCADE ON DELETE RESTRICT)",
		"INSERT INTO tenant_resource(tenant_id, resource_id, label) VALUES (1, 10, 'original')",
		"INSERT INTO resource_binding(id, tenant_id, resource_id) VALUES (7, 1, 10)",
	} {
		if err := a.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}

	backupName, err := a.BackupTable(ctx, "tenant_resource")
	if err != nil {
		t.Fatalf("backup composite-key parent: %v", err)
	}
	if err := a.ExecContext(ctx, "CREATE TABLE tenant_resource (tenant_id INTEGER NOT NULL, resource_id INTEGER NOT NULL, label TEXT NOT NULL, PRIMARY KEY (tenant_id, resource_id))"); err != nil {
		t.Fatalf("create replacement parent: %v", err)
	}
	if err := a.ExecContext(ctx, "INSERT INTO tenant_resource(tenant_id, resource_id, label) VALUES (2, 20, 'replacement')"); err != nil {
		t.Fatalf("insert replacement parent: %v", err)
	}

	if err := a.RestoreFromBackup(ctx, backupName, "tenant_resource"); err != nil {
		t.Fatalf("restore composite-key parent: %v", err)
	}

	// Verify that renaming the backup back to its original name preserved the
	// composite FK target and its ON UPDATE CASCADE action.
	if err := a.ExecContext(ctx, "UPDATE tenant_resource SET tenant_id=3, resource_id=30 WHERE tenant_id=1 AND resource_id=10"); err != nil {
		t.Fatalf("update restored composite parent key: %v", err)
	}
	var tenantID, resourceID int
	if err := a.db.QueryRowContext(ctx, "SELECT tenant_id, resource_id FROM resource_binding WHERE id=7").Scan(&tenantID, &resourceID); err != nil {
		t.Fatalf("read cascaded composite child key: %v", err)
	}
	if tenantID != 3 || resourceID != 30 {
		t.Fatalf("composite ON UPDATE CASCADE result = (%d, %d), want (3, 30)", tenantID, resourceID)
	}
	assertSQLiteForeignKeysEnabled(t, a)
	if err := a.ExecContext(ctx, "DELETE FROM tenant_resource WHERE tenant_id=3 AND resource_id=30"); err == nil {
		t.Fatal("ON DELETE RESTRICT was not preserved after restore")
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

func TestValidateSQLiteViewsDetectsNewInvalidView(t *testing.T) {
	ctx := context.Background()
	a := newTestAdapter(t)
	if err := a.ExecContext(ctx, "CREATE TABLE inventory (id INTEGER PRIMARY KEY, sku TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	if err := a.ExecContext(ctx, "CREATE VIEW preexisting_invalid_view AS SELECT missing_column FROM inventory"); err != nil {
		t.Fatalf("create preexisting invalid view fixture: %v", err)
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	baseline, err := sqliteInvalidViews(ctx, tx)
	if err != nil {
		t.Fatalf("capture baseline views: %v", err)
	}
	if _, ok := baseline["preexisting_invalid_view"]; !ok {
		t.Fatal("expected preexisting invalid view in baseline")
	}
	if err := validateSQLiteViews(ctx, tx, baseline); err != nil {
		t.Fatalf("preexisting invalid view should not be reported as newly invalid: %v", err)
	}
	if _, err := tx.ExecContext(ctx, "CREATE VIEW newly_invalid_view AS SELECT another_missing_column FROM inventory"); err != nil {
		t.Fatalf("create new invalid view fixture: %v", err)
	}
	if err := validateSQLiteViews(ctx, tx, baseline); err == nil {
		t.Fatal("expected newly invalid view to be detected")
	}
}

func TestSQLiteInvalidViewsReturnsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a := newTestAdapter(t)
	tx, err := a.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := sqliteInvalidViews(ctx, tx); err == nil {
		t.Fatal("sqliteInvalidViews should return context cancellation instead of treating it as an invalid view")
	}
}

func TestRestoreRollsBackWhenReplacementViewBecomesInvalid(t *testing.T) {
	ctx := context.Background()
	a := newTestAdapter(t)

	if err := a.ExecContext(ctx, "CREATE TABLE inventory (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatalf("create source inventory: %v", err)
	}
	if err := a.ExecContext(ctx, "INSERT INTO inventory(id) VALUES (1)"); err != nil {
		t.Fatalf("insert source inventory: %v", err)
	}
	backupName, err := a.BackupTable(ctx, "inventory")
	if err != nil {
		t.Fatalf("backup inventory: %v", err)
	}

	// The replacement has a column that the backup does not. The view is
	// valid before restore, but would become invalid if the backup were
	// promoted over the replacement table.
	if err := a.ExecContext(ctx, "CREATE TABLE inventory (id INTEGER PRIMARY KEY, sku TEXT NOT NULL)"); err != nil {
		t.Fatalf("create replacement inventory: %v", err)
	}
	if err := a.ExecContext(ctx, "INSERT INTO inventory(id, sku) VALUES (2, 'replacement-sku')"); err != nil {
		t.Fatalf("insert replacement inventory: %v", err)
	}
	if err := a.ExecContext(ctx, "CREATE VIEW inventory_view AS SELECT sku FROM inventory"); err != nil {
		t.Fatalf("create dependent view: %v", err)
	}

	if err := a.RestoreFromBackup(ctx, backupName, "inventory"); err == nil {
		t.Fatal("restore must reject a replacement that invalidates an existing view")
	}

	var id int
	var sku string
	if err := a.db.QueryRowContext(ctx, "SELECT id, sku FROM inventory").Scan(&id, &sku); err != nil {
		t.Fatalf("replacement target was not restored after rollback: %v", err)
	}
	if id != 2 || sku != "replacement-sku" {
		t.Fatalf("replacement target changed after rejected restore: id=%d sku=%q", id, sku)
	}
	if err := a.db.QueryRowContext(ctx, "SELECT sku FROM inventory_view").Scan(&sku); err != nil {
		t.Fatalf("dependent view became invalid after rollback: %v", err)
	}
	if sku != "replacement-sku" {
		t.Fatalf("dependent view returned %q after rollback, want replacement-sku", sku)
	}
	exists, err := a.TableExists(ctx, backupName)
	if err != nil || !exists {
		t.Fatalf("backup must remain after rejected restore: exists=%v err=%v", exists, err)
	}
	assertSQLiteForeignKeysEnabled(t, a)
}
