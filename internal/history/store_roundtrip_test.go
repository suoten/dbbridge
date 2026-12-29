package history

import (
	"database/sql"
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
