package pgcompat

import (
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	types "dbbridge/pkg"
)

func TestPostgresRestoreSerializesConcurrentTargetAccess(t *testing.T) {
	addr := os.Getenv("DBBRIDGE_TEST_PG_ADDR")
	if addr == "" {
		t.Skip("set DBBRIDGE_TEST_PG_ADDR to run the PostgreSQL restore integration test")
	}
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("parse DBBRIDGE_TEST_PG_ADDR: %v", err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatalf("parse PostgreSQL port: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	adapter := New("PostgreSQL integration")
	if err := adapter.Connect(ctx, types.ConnectionConfig{
		Host: host, Port: port,
		Username: envOr("DBBRIDGE_TEST_PG_USER", "postgres"),
		Password: os.Getenv("DBBRIDGE_TEST_PG_PASSWORD"),
		Database: envOr("DBBRIDGE_TEST_PG_DATABASE", "dbbridge"),
	}); err != nil {
		t.Fatalf("connect to PostgreSQL: %v", err)
	}
	defer adapter.Close()

	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatalf("generate integration table suffix: %v", err)
	}
	table := fmt.Sprintf("dbb_restore_race_%x", suffix[:])
	backup := ""

	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		if backup != "" {
			_, _ = adapter.db.ExecContext(cleanupCtx, "DROP TABLE IF EXISTS "+qualifyTable(backup))
		}
		_, _ = adapter.db.ExecContext(cleanupCtx, "DROP TABLE IF EXISTS "+qualifyTable(table))
	}()

	if _, err := adapter.db.ExecContext(ctx, "CREATE TABLE "+qualifyTable(table)+" (id INTEGER PRIMARY KEY, value TEXT NOT NULL)"); err != nil {
		t.Fatalf("create source table: %v", err)
	}
	if _, err := adapter.db.ExecContext(ctx, "INSERT INTO "+qualifyTable(table)+" VALUES (1, 'backup-value')"); err != nil {
		t.Fatalf("insert source row: %v", err)
	}
	backup, err = adapter.BackupTable(ctx, table)
	if err != nil {
		t.Fatalf("backup source table: %v", err)
	}
	if _, err := adapter.db.ExecContext(ctx, "CREATE TABLE "+qualifyTable(table)+" (id INTEGER PRIMARY KEY, value TEXT NOT NULL)"); err != nil {
		t.Fatalf("create live target table: %v", err)
	}
	if _, err := adapter.db.ExecContext(ctx, "INSERT INTO "+qualifyTable(table)+" VALUES (1, 'live-value')"); err != nil {
		t.Fatalf("insert live target row: %v", err)
	}

	start := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results <- adapter.RestoreFromBackup(ctx, backup, table)
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	successes := 0
	failures := 0
	for err := range results {
		if err == nil {
			successes++
		} else {
			failures++
		}
	}
	if successes != 1 || failures != 1 {
		t.Fatalf("concurrent restore outcomes: successes=%d failures=%d, want exactly one success and one rejection", successes, failures)
	}

	var got string
	if err := adapter.db.QueryRowContext(ctx, "SELECT value FROM "+qualifyTable(table)+" WHERE id = 1").Scan(&got); err != nil {
		t.Fatalf("read restored row: %v", err)
	}
	if got != "backup-value" {
		t.Fatalf("restored value = %q, want backup-value", got)
	}
}
