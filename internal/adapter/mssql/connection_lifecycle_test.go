package mssql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync/atomic"
	"testing"
)

type mssqlLifecycleConnector struct {
	closeErr   error
	closeCount atomic.Int32
}

func (c *mssqlLifecycleConnector) Connect(context.Context) (driver.Conn, error) {
	return &mssqlLifecycleConn{connector: c}, nil
}

func (c *mssqlLifecycleConnector) Driver() driver.Driver {
	return mssqlLifecycleDriver{}
}

type mssqlLifecycleDriver struct{}

func (mssqlLifecycleDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("unexpected Open call")
}

type mssqlLifecycleConn struct {
	connector *mssqlLifecycleConnector
}

func (c *mssqlLifecycleConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("Prepare is not supported")
}

func (c *mssqlLifecycleConn) Close() error {
	c.connector.closeCount.Add(1)
	return c.connector.closeErr
}

func (c *mssqlLifecycleConn) Begin() (driver.Tx, error) {
	return nil, errors.New("Begin is not supported")
}

func (c *mssqlLifecycleConn) Ping(context.Context) error {
	return nil
}

func newMSSQLLifecyclePool(t *testing.T, connector *mssqlLifecycleConnector) *sql.DB {
	t.Helper()
	db := sql.OpenDB(connector)
	db.SetMaxIdleConns(1)
	if err := db.Ping(); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	return db
}

func TestConnectionPoolReplacementClosesOldPool(t *testing.T) {
	adapter := &Adapter{}
	oldConnector := &mssqlLifecycleConnector{}
	oldDB := newMSSQLLifecyclePool(t, oldConnector)
	if err := adapter.installConnectionPool(oldDB); err != nil {
		t.Fatalf("install first pool: %v", err)
	}

	newConnector := &mssqlLifecycleConnector{}
	newDB := newMSSQLLifecyclePool(t, newConnector)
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

func TestPoolReplacementClearsReferenceWhenOldCloseFails(t *testing.T) {
	closeErr := errors.New("driver close failed")
	adapter := &Adapter{}
	oldDB := newMSSQLLifecyclePool(t, &mssqlLifecycleConnector{closeErr: closeErr})
	if err := adapter.installConnectionPool(oldDB); err != nil {
		t.Fatalf("install first pool: %v", err)
	}

	newDB := newMSSQLLifecyclePool(t, &mssqlLifecycleConnector{})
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
}

func TestCloseClearsPoolWhenDriverCloseFails(t *testing.T) {
	closeErr := errors.New("driver close failed")
	connector := &mssqlLifecycleConnector{closeErr: closeErr}
	adapter := &Adapter{}
	db := newMSSQLLifecyclePool(t, connector)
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
