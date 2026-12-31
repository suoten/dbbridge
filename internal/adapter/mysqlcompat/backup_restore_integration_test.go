package mysqlcompat

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	types "dbbridge/pkg"
)

func TestMySQLRestoreSerializesConcurrentTargetAccess(t *testing.T) {
	addr := os.Getenv("DBBRIDGE_TEST_MYSQL_ADDR")
	if addr == "" {
		t.Skip("set DBBRIDGE_TEST_MYSQL_ADDR to run the MySQL restore integration test")
	}
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("parse DBBRIDGE_TEST_MYSQL_ADDR: %v", err)
	}
	var port int
	if _, err := fmt.Sscanf(portText, "%d", &port); err != nil {
		t.Fatalf("parse MySQL port: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	adapter := New("MySQL integration")
	if err := adapter.Connect(ctx, types.ConnectionConfig{
		Host: host, Port: port,
		Username: envOrDefault("DBBRIDGE_TEST_MYSQL_USER", "root"),
		Password: os.Getenv("DBBRIDGE_TEST_MYSQL_PASSWORD"),
		Database: envOrDefault("DBBRIDGE_TEST_MYSQL_DATABASE", "dbbridge"),
	}); err != nil {
		t.Fatalf("connect to MySQL: %v", err)
	}
	defer adapter.Close()

	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatalf("generate integration table suffix: %v", err)
	}
	table := fmt.Sprintf("dbb_restore_lock_%x", suffix[:])
	backup := ""

	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		if backup != "" {
			_, _ = adapter.db.ExecContext(cleanupCtx, "DROP TABLE IF EXISTS "+qualifyTable(backup))
		}
		_, _ = adapter.db.ExecContext(cleanupCtx, "DROP TABLE IF EXISTS "+qualifyTable(table))
	}()

	if _, err := adapter.db.ExecContext(ctx, "CREATE TABLE "+qualifyTable(table)+" (id INT PRIMARY KEY, value VARCHAR(64) NOT NULL)"); err != nil {
		t.Fatalf("create source table: %v", err)
	}
	if _, err := adapter.db.ExecContext(ctx, "INSERT INTO "+qualifyTable(table)+" VALUES (1, 'backup-value')"); err != nil {
		t.Fatalf("insert source row: %v", err)
	}
	backup, err = adapter.BackupTable(ctx, table)
	if err != nil {
		t.Fatalf("backup source table: %v", err)
	}
	if _, err := adapter.db.ExecContext(ctx, "CREATE TABLE "+qualifyTable(table)+" (id INT PRIMARY KEY, value VARCHAR(64) NOT NULL)"); err != nil {
		t.Fatalf("create live target table: %v", err)
	}
	if _, err := adapter.db.ExecContext(ctx, "INSERT INTO "+qualifyTable(table)+" VALUES (1, 'live-value')"); err != nil {
		t.Fatalf("insert live target row: %v", err)
	}

	lockConn, err := adapter.db.Conn(ctx)
	if err != nil {
		t.Fatalf("reserve lock connection: %v", err)
	}
	defer lockConn.Close()
	lockName := restoreLockName(table)
	var acquired sql.NullInt64
	if err := lockConn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", lockName).Scan(&acquired); err != nil {
		t.Fatalf("acquire test advisory lock: %v", err)
	}
	if !acquired.Valid || acquired.Int64 != 1 {
		t.Fatalf("test advisory lock not acquired: %v", acquired)
	}

	result := make(chan error, 1)
	go func() {
		result <- adapter.RestoreFromBackup(ctx, backup, table)
	}()
	select {
	case err := <-result:
		t.Fatalf("restore completed while another session held its target lock: %v", err)
	case <-time.After(250 * time.Millisecond):
	}

	var released sql.NullInt64
	if err := lockConn.QueryRowContext(ctx, "SELECT RELEASE_LOCK(?)", lockName).Scan(&released); err != nil {
		t.Fatalf("release test advisory lock: %v", err)
	}
	if !released.Valid || released.Int64 != 1 {
		t.Fatalf("test advisory lock was not released: %v", released)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("restore after lock release: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("restore did not proceed after lock release: %v", ctx.Err())
	}

	var got string
	if err := adapter.db.QueryRowContext(ctx, "SELECT value FROM "+qualifyTable(table)+" WHERE id = 1").Scan(&got); err != nil {
		t.Fatalf("read restored row: %v", err)
	}
	if got != "backup-value" {
		t.Fatalf("restored value = %q, want backup-value", got)
	}
}

func envOrDefault(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}
