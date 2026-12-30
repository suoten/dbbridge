package history

import (
	"database/sql"
	"strings"
	"testing"
)

func TestMigrationHistoryPersistsCancelledTableSummary(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := initSchema(db); err != nil {
		t.Fatalf("initSchema: %v", err)
	}
	store := &Store{db: db}
	want := MigrationRecord{
		StartTime: "start", EndTime: "end", Duration: "1s",
		SourceType: "postgres", SourceHost: "source", SourceDB: "source_db",
		TargetType: "sqlite", TargetHost: "(file)", TargetDB: "target.db",
		TablesTotal: 3, TablesSuccess: 1, TablesFailed: 1, TablesCancelled: 1,
		TotalRows: 42, Status: "partial",
	}
	if err := store.SaveRecord(want); err != nil {
		t.Fatalf("SaveRecord: %v", err)
	}
	records, err := store.GetRecords()
	if err != nil {
		t.Fatalf("GetRecords: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("record count = %d, want 1", len(records))
	}
	got := records[0]
	if got.TablesCancelled != want.TablesCancelled {
		t.Fatalf("TablesCancelled = %d, want %d", got.TablesCancelled, want.TablesCancelled)
	}
}

func TestInitSchemaUpgradesLegacyHistoryTable(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`
		CREATE TABLE migration_records (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			start_time TEXT NOT NULL, end_time TEXT NOT NULL, duration TEXT NOT NULL,
			source_type TEXT NOT NULL, source_host TEXT NOT NULL, source_db TEXT NOT NULL,
			target_type TEXT NOT NULL, target_host TEXT NOT NULL, target_db TEXT NOT NULL,
			tables_total INTEGER NOT NULL DEFAULT 0, tables_success INTEGER NOT NULL DEFAULT 0,
			tables_failed INTEGER NOT NULL DEFAULT 0, total_rows INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'unknown', table_details TEXT, backups TEXT,
			created_at TEXT NOT NULL
		)
	`)
	if err != nil {
		t.Fatal(err)
	}
	if err := initSchema(db); err != nil {
		t.Fatalf("initSchema legacy database: %v", err)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('migration_records') WHERE name = 'tables_cancelled'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("tables_cancelled column count = %d, want 1", count)
	}
}


func TestBackupAuditRecordsRoundTripWithoutCredentials(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil { t.Fatal(err) }
	defer db.Close()
	if err := initSchema(db); err != nil { t.Fatal(err) }
	store := &Store{db: db}
	want := BackupAuditRecord{
		Action: "restore", DatabaseType: "postgres", Host: "db.internal:5432",
		Database: "production", BackupName: "_bak_orders_20261229_101112",
		Status: "warning", Details: "restore committed; connection cleanup warning",
		CreatedAt: "2026-12-30T01:02:03Z",
	}
	if err := store.SaveBackupAudit(want); err != nil { t.Fatal(err) }
	got, err := store.GetBackupAudit(10)
	if err != nil { t.Fatal(err) }
	if len(got) != 1 { t.Fatalf("records=%d, want 1", len(got)) }
	if got[0].Action != want.Action || got[0].DatabaseType != want.DatabaseType ||
		got[0].Host != want.Host || got[0].Database != want.Database ||
		got[0].BackupName != want.BackupName || got[0].Status != want.Status ||
		got[0].Details != want.Details || got[0].CreatedAt != want.CreatedAt {
		t.Fatalf("audit round trip mismatch: got %+v want %+v", got[0], want)
	}
}


// TestBackupAuditRedactsCredentialsAndBoundsDetails verifies secrets are not persisted.
func TestBackupAuditRedactsCredentialsAndBoundsDetails(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := initSchema(db); err != nil {
		t.Fatal(err)
	}
	store := &Store{db: db}
	want := BackupAuditRecord{
		Action: "restore", DatabaseType: "postgres",
		Host: "postgres://admin:host-secret@db.internal:5432",
		Details: "password=plain-secret token: bearer-secret endpoint postgres://user:url-secret@db.internal/db",
	}
	if err := store.SaveBackupAudit(want); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetBackupAudit(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("records=%d, want 1", len(got))
	}
	for _, secret := range []string{"host-secret", "plain-secret", "bearer-secret", "url-secret"} {
		if strings.Contains(got[0].Host, secret) || strings.Contains(got[0].Details, secret) {
			t.Errorf("persisted audit contains secret %q: %+v", secret, got[0])
		}
	}
	if !strings.Contains(got[0].Details, "[REDACTED]") {
		t.Errorf("expected redaction marker in details: %q", got[0].Details)
	}
	long := strings.Repeat("x", backupAuditMaxDetails+100)
	if err := store.SaveBackupAudit(BackupAuditRecord{Action: "restore", Details: long}); err != nil {
		t.Fatal(err)
	}
	got, err = store.GetBackupAudit(1)
	if err != nil {
		t.Fatal(err)
	}
	if len([]rune(got[0].Details)) != backupAuditMaxDetails+1 {
		t.Errorf("truncated details rune count = %d, want %d", len([]rune(got[0].Details)), backupAuditMaxDetails+1)
	}
}

// TestBackupAuditRetentionEnforcesAgeAndHardLimit verifies retention keeps a recent floor,
// removes older entries, and never grows beyond the configured maximum.
func TestBackupAuditRetentionEnforcesAgeAndHardLimit(t *testing.T) {
	newStore := func(t *testing.T) (*sql.DB, *Store) {
		t.Helper()
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		if err := initSchema(db); err != nil {
			db.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db, &Store{db: db}
	}

	t.Run("hard record cap", func(t *testing.T) {
		db, store := newStore(t)
		for i := 0; i < backupAuditMaxRecords+25; i++ {
			if _, err := db.Exec(`
				INSERT INTO backup_audit_records
				(action, database_type, host, database_name, backup_name, status, details, created_at)
				VALUES ('restore', 'postgres', '', '', '', 'success', '', datetime('now'))
			`); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.SaveBackupAudit(BackupAuditRecord{Action: "restore", Status: "success"}); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := db.QueryRow("SELECT COUNT(*) FROM backup_audit_records").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != backupAuditMaxRecords {
			t.Fatalf("audit count = %d, want hard cap %d", count, backupAuditMaxRecords)
		}
	})

	t.Run("age retention keeps recent floor", func(t *testing.T) {
		db, store := newStore(t)
		for i := 0; i < backupAuditMinRecent+5; i++ {
			if _, err := db.Exec(`
				INSERT INTO backup_audit_records
				(action, database_type, host, database_name, backup_name, status, details, created_at)
				VALUES ('restore', 'postgres', '', '', '', 'success', '', '2020-01-01T00:00:00Z')
			`); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.SaveBackupAudit(BackupAuditRecord{Action: "restore", Status: "success"}); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := db.QueryRow("SELECT COUNT(*) FROM backup_audit_records").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != backupAuditMinRecent {
			t.Fatalf("audit count = %d, want recent floor %d", count, backupAuditMinRecent)
		}
	})
}


// TestBackupAuditQueryFiltersAndClear verifies exact filters and explicit clearing.
func TestBackupAuditQueryFiltersAndClear(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil { t.Fatal(err) }
	defer db.Close()
	if err := initSchema(db); err != nil { t.Fatal(err) }
	store := &Store{db: db}
	for _, record := range []BackupAuditRecord{
		{Action: "restore", Status: "success", BackupName: "backup-a"},
		{Action: "restore", Status: "failed", BackupName: "backup-b"},
		{Action: "delete_backup", Status: "success", BackupName: "backup-c"},
	} {
		if err := store.SaveBackupAudit(record); err != nil { t.Fatal(err) }
	}
	filtered, err := store.QueryBackupAudit("restore", "failed", 50)
	if err != nil { t.Fatal(err) }
	if len(filtered) != 1 || filtered[0].BackupName != "backup-b" {
		t.Fatalf("filtered records = %+v, want only backup-b", filtered)
	}
	filtered, err = store.QueryBackupAudit("delete_backup", "", 50)
	if err != nil { t.Fatal(err) }
	if len(filtered) != 1 || filtered[0].BackupName != "backup-c" {
		t.Fatalf("action-filtered records = %+v, want only backup-c", filtered)
	}
	if err := store.DeleteAllBackupAudit(); err != nil { t.Fatal(err) }
	remaining, err := store.GetBackupAudit(50)
	if err != nil { t.Fatal(err) }
	if len(remaining) != 0 { t.Fatalf("records after clear = %d, want 0", len(remaining)) }
}
