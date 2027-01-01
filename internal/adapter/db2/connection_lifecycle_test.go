package db2

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync/atomic"
	"testing"
)

type db2LifecycleConnector struct {
	closeErr   error
	closeCount atomic.Int32
}

func (c *db2LifecycleConnector) Connect(context.Context) (driver.Conn, error) {
	return &db2LifecycleConn{connector: c}, nil
}

func (c *db2LifecycleConnector) Driver() driver.Driver {
	return db2LifecycleDriver{}
}

type db2LifecycleDriver struct{}

func (db2LifecycleDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("unexpected Open call")
}

type db2LifecycleConn struct {
	connector *db2LifecycleConnector
}

func (c *db2LifecycleConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("Prepare is not supported")
}

func (c *db2LifecycleConn) Close() error {
	c.connector.closeCount.Add(1)
	return c.connector.closeErr
}

func (c *db2LifecycleConn) Begin() (driver.Tx, error) {
	return nil, errors.New("Begin is not supported")
}

func (c *db2LifecycleConn) Ping(context.Context) error {
	return nil
}

func newDb2LifecyclePool(t *testing.T, connector *db2LifecycleConnector) *sql.DB {
	t.Helper()
	db := sql.OpenDB(connector)
	db.SetMaxIdleConns(1)
	if err := db.Ping(); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	return db
}

func TestDb2ConnectionPoolReplacementClosesOldPool(t *testing.T) {
	adapter := &Adapter{}
	oldConnector := &db2LifecycleConnector{}
	oldDB := newDb2LifecyclePool(t, oldConnector)
	if err := adapter.installConnectionPool(oldDB); err != nil {
		t.Fatalf("install first pool: %v", err)
	}

	newConnector := &db2LifecycleConnector{}
	newDB := newDb2LifecyclePool(t, newConnector)
	if err := adapter.installConnectionPool(newDB); err != nil {
		t.Fatalf("replace pool: %v", err)
	}
	if oldConnector.closeCount.Load() != 1 {
		t.Fatalf("old driver close count = %d, want 1", oldConnector.closeCount.Load())
	}
	if err := oldDB.Ping(); err == nil {
		t.Fatal("old pool should be closed after replacement")
	}
	if adapter.DB() != newDB {
		t.Fatal("replacement pool was not installed")
	}
	if err := adapter.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if adapter.DB() != nil {
		t.Fatal("Close() should clear the pool reference")
	}
	if err := adapter.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
	if newConnector.closeCount.Load() != 1 {
		t.Fatalf("new driver close count = %d, want 1", newConnector.closeCount.Load())
	}
}

func TestDb2PoolReplacementClearsReferenceWhenOldCloseFails(t *testing.T) {
	closeErr := errors.New("driver close failed")
	adapter := &Adapter{}
	oldDB := newDb2LifecyclePool(t, &db2LifecycleConnector{closeErr: closeErr})
	if err := adapter.installConnectionPool(oldDB); err != nil {
		t.Fatalf("install first pool: %v", err)
	}

	newConnector := &db2LifecycleConnector{}
	newDB := newDb2LifecyclePool(t, newConnector)
	err := adapter.installConnectionPool(newDB)
	if !errors.Is(err, closeErr) {
		t.Fatalf("replace pool error = %v, want wrapped close error", err)
	}
	if adapter.DB() != nil {
		t.Fatal("failed replacement should clear the old pool reference")
	}
	if err := newDB.Ping(); err == nil {
		t.Fatal("new pool should be closed when old pool close fails")
	}
	if newConnector.closeCount.Load() != 1 {
		t.Fatalf("new driver close count = %d, want 1", newConnector.closeCount.Load())
	}
}

func TestDb2CloseClearsPoolWhenDriverCloseFails(t *testing.T) {
	closeErr := errors.New("driver close failed")
	connector := &db2LifecycleConnector{closeErr: closeErr}
	adapter := &Adapter{}
	db := newDb2LifecyclePool(t, connector)
	if err := adapter.installConnectionPool(db); err != nil {
		t.Fatalf("install pool: %v", err)
	}

	if err := adapter.Close(); !errors.Is(err, closeErr) {
		t.Fatalf("Close() error = %v, want wrapped driver close error", err)
	}
	if adapter.DB() != nil {
		t.Fatal("Close() should clear the pool reference even when driver close fails")
	}
	if err := adapter.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
	if connector.closeCount.Load() != 1 {
		t.Fatalf("driver close count = %d, want 1", connector.closeCount.Load())
	}
}
