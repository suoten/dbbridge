package pgcompat

import (
	"database/sql"
	"errors"
	"testing"
)

func TestInstallConnectionPoolClosesPreviousPool(t *testing.T) {
	oldDB, err := sql.Open("pgx", "postgres://user:pass@localhost:5432/old")
	if err != nil {
		t.Fatalf("open old pool: %v", err)
	}
	newDB, err := sql.Open("pgx", "postgres://user:pass@localhost:5432/new")
	if err != nil {
		_ = oldDB.Close()
		t.Fatalf("open new pool: %v", err)
	}
	t.Cleanup(func() { _ = newDB.Close() })

	adapter := New("postgres")
	adapter.db = oldDB
	adapter.closed = true

	if err := adapter.installConnectionPool(newDB); err != nil {
		t.Fatalf("install replacement pool: %v", err)
	}
	if adapter.db != newDB {
		t.Fatal("replacement pool was not installed")
	}
	if adapter.closed {
		t.Fatal("adapter remained closed after installing a live pool")
	}
	if err := oldDB.Ping(); !errors.Is(err, sql.ErrDBClosed) {
		t.Fatalf("old pool Ping() error = %v, want %v", err, sql.ErrDBClosed)
	}
}

func TestInstallConnectionPoolInitializesEmptyAdapter(t *testing.T) {
	db, err := sql.Open("pgx", "postgres://user:pass@localhost:5432/test")
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	adapter := New("postgres")
	if err := adapter.installConnectionPool(db); err != nil {
		t.Fatalf("install initial pool: %v", err)
	}
	if adapter.db != db || adapter.closed {
		t.Fatal("initial pool installation did not activate the adapter")
	}
}
