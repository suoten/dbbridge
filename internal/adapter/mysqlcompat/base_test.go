package mysqlcompat

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
)

func TestNewBackupTableNameIsUniqueAndIdentifierSafe(t *testing.T) {
	first, err := newBackupTableName()
	if err != nil {
		t.Fatalf("newBackupTableName() error = %v", err)
	}
	second, err := newBackupTableName()
	if err != nil {
		t.Fatalf("newBackupTableName() second call error = %v", err)
	}
	if first == second {
		t.Fatalf("two generated backup names unexpectedly match: %q", first)
	}
	if len(first) > 64 {
		t.Fatalf("backup name exceeds MySQL-compatible identifier limit: %q (%d)", first, len(first))
	}
	if !strings.HasPrefix(first, "_dbb_bak_") {
		t.Fatalf("unexpected backup name prefix: %q", first)
	}
	if len(strings.TrimPrefix(first, "_dbb_bak_")) != 16 {
		t.Fatalf("unexpected random suffix length: %q", first)
	}
}

func TestRestoreLockNameIsStableAndWithinMySQLLimit(t *testing.T) {
	first := restoreLockName("sales.orders")
	if first != restoreLockName("sales.orders") {
		t.Fatalf("same restore target produced different lock names: %q", first)
	}
	if first == restoreLockName("sales.customers") {
		t.Fatal("different restore targets should use different lock names")
	}
	if len(first) > 64 {
		t.Fatalf("advisory lock name exceeds MySQL limit: %d", len(first))
	}
	if !strings.HasPrefix(first, "dbbridge:restore:") {
		t.Fatalf("unexpected lock name prefix: %q", first)
	}
}


// mysqlLifecycleConnector provides a controllable database/sql pool for lifecycle tests.
type mysqlLifecycleConnector struct {
	closeErr error
	closeCnt int
}

func (c *mysqlLifecycleConnector) Connect(context.Context) (driver.Conn, error) {
	return &mysqlLifecycleConn{owner: c}, nil
}

func (c *mysqlLifecycleConnector) Driver() driver.Driver {
	return mysqlLifecycleDriver{}
}

type mysqlLifecycleDriver struct{}

func (mysqlLifecycleDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("Open should not be called by sql.OpenDB")
}

type mysqlLifecycleConn struct {
	owner *mysqlLifecycleConnector
}

func (c *mysqlLifecycleConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("Prepare is not supported")
}

func (c *mysqlLifecycleConn) Close() error {
	c.owner.closeCnt++
	return c.owner.closeErr
}

func (c *mysqlLifecycleConn) Begin() (driver.Tx, error) {
	return nil, errors.New("Begin is not supported")
}

func (c *mysqlLifecycleConn) Ping(context.Context) error {
	return nil
}

func newMySQLLifecycleDB(t *testing.T, connector *mysqlLifecycleConnector) *sql.DB {
	t.Helper()
	db := sql.OpenDB(connector)
	db.SetMaxIdleConns(1)
	if err := db.PingContext(context.Background()); err != nil {
		t.Fatalf("PingContext() error = %v", err)
	}
	return db
}

func installMySQLLifecyclePool(t *testing.T, base *Base, db *sql.DB) error {
	t.Helper()
	base.lifecycleMu.Lock()
	defer base.lifecycleMu.Unlock()
	return base.installConnectionPool(db)
}

func TestInstallConnectionPoolClosesPreviousPool(t *testing.T) {
	base := New("MySQL")
	oldConnector := &mysqlLifecycleConnector{}
	newConnector := &mysqlLifecycleConnector{}
	oldDB := newMySQLLifecycleDB(t, oldConnector)
	newDB := newMySQLLifecycleDB(t, newConnector)

	if err := installMySQLLifecyclePool(t, base, oldDB); err != nil {
		t.Fatalf("install first pool: %v", err)
	}
	if err := installMySQLLifecyclePool(t, base, newDB); err != nil {
		t.Fatalf("replace pool: %v", err)
	}
	if oldConnector.closeCnt != 1 {
		t.Fatalf("old pool driver close count = %d, want 1", oldConnector.closeCnt)
	}
	if base.DB() != newDB {
		t.Fatal("replacement pool was not installed")
	}
	if err := base.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if newConnector.closeCnt != 1 {
		t.Fatalf("new pool driver close count = %d, want 1", newConnector.closeCnt)
	}
	if base.DB() != nil {
		t.Fatal("Close() did not clear the pool reference")
	}
	if err := base.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
}

func TestInstallConnectionPoolRejectsNewPoolWhenOldCloseFails(t *testing.T) {
	closeFailure := errors.New("driver close failed")
	base := New("MySQL")
	oldConnector := &mysqlLifecycleConnector{closeErr: closeFailure}
	newConnector := &mysqlLifecycleConnector{}
	oldDB := newMySQLLifecycleDB(t, oldConnector)
	newDB := newMySQLLifecycleDB(t, newConnector)

	if err := installMySQLLifecyclePool(t, base, oldDB); err != nil {
		t.Fatalf("install first pool: %v", err)
	}
	err := installMySQLLifecyclePool(t, base, newDB)
	if !errors.Is(err, closeFailure) {
		t.Fatalf("replace pool error = %v, want wrapped close failure", err)
	}
	if base.DB() != nil {
		t.Fatal("pool reference should be cleared after old pool close failure")
	}
	if newConnector.closeCnt != 1 {
		t.Fatalf("rejected new pool driver close count = %d, want 1", newConnector.closeCnt)
	}
}

func TestCloseClearsPoolWhenDriverCloseFails(t *testing.T) {
	closeFailure := errors.New("driver close failed")
	connector := &mysqlLifecycleConnector{closeErr: closeFailure}
	base := New("MySQL")
	db := newMySQLLifecycleDB(t, connector)
	if err := installMySQLLifecyclePool(t, base, db); err != nil {
		t.Fatalf("install pool: %v", err)
	}

	if err := base.Close(); !errors.Is(err, closeFailure) {
		t.Fatalf("Close() error = %v, want wrapped driver close failure", err)
	}
	if base.DB() != nil {
		t.Fatal("Close() should clear the pool reference even when driver close fails")
	}
	if connector.closeCnt != 1 {
		t.Fatalf("driver close count = %d, want 1", connector.closeCnt)
	}

	if err := base.Close(); err != nil {
		t.Fatalf("second Close() error = %v, want nil", err)
	}
	if connector.closeCnt != 1 {
		t.Fatalf("second Close() retried driver close; count = %d, want 1", connector.closeCnt)
	}
}
