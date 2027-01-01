package tdengine

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync/atomic"
	"testing"
)

type TDengineLifecycleConnector struct {
	closeErr   error
	closeCount atomic.Int32
}

func (c *TDengineLifecycleConnector) Connect(context.Context) (driver.Conn, error) {
	return &TDengineLifecycleConn{connector: c}, nil
}

func (c *TDengineLifecycleConnector) Driver() driver.Driver {
	return TDengineLifecycleDriver{}
}

type TDengineLifecycleDriver struct{}

func (TDengineLifecycleDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("unexpected Open call")
}

type TDengineLifecycleConn struct {
	connector *TDengineLifecycleConnector
}

func (c *TDengineLifecycleConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("Prepare unsupported")
}

func (c *TDengineLifecycleConn) Close() error {
	c.connector.closeCount.Add(1)
	return c.connector.closeErr
}

func (c *TDengineLifecycleConn) Begin() (driver.Tx, error) {
	return nil, errors.New("Begin unsupported")
}

func (c *TDengineLifecycleConn) Ping(context.Context) error {
	return nil
}

func newTDengineLifecyclePool(t *testing.T, c *TDengineLifecycleConnector) *sql.DB {
	t.Helper()
	db := sql.OpenDB(c)
	db.SetMaxIdleConns(1)
	if err := db.Ping(); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	return db
}

func TestTDengineConnectionPoolReplacementAndClose(t *testing.T) {
	a := &Adapter{}
	oldC := &TDengineLifecycleConnector{}
	oldDB := newTDengineLifecyclePool(t, oldC)
	if err := a.installConnectionPool(oldDB); err != nil {
		t.Fatal(err)
	}
	newC := &TDengineLifecycleConnector{}
	newDB := newTDengineLifecyclePool(t, newC)
	if err := a.installConnectionPool(newDB); err != nil {
		t.Fatal(err)
	}
	if oldC.closeCount.Load() != 1 {
		t.Fatalf("old close count = %d", oldC.closeCount.Load())
	}
	if a.DB() != newDB {
		t.Fatal("new pool was not installed")
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if a.DB() != nil {
		t.Fatal("Close did not clear pool reference")
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if newC.closeCount.Load() != 1 {
		t.Fatalf("new close count = %d", newC.closeCount.Load())
	}
}

func TestTDenginePoolReplacementFailureCleansBothPools(t *testing.T) {
	closeErr := errors.New("driver close failed")
	a := &Adapter{}
	oldDB := newTDengineLifecyclePool(t, &TDengineLifecycleConnector{closeErr: closeErr})
	if err := a.installConnectionPool(oldDB); err != nil {
		t.Fatal(err)
	}
	newC := &TDengineLifecycleConnector{}
	newDB := newTDengineLifecyclePool(t, newC)
	err := a.installConnectionPool(newDB)
	if !errors.Is(err, closeErr) {
		t.Fatalf("replacement error = %v", err)
	}
	if a.DB() != nil {
		t.Fatal("failed replacement left a stale pool reference")
	}
	if err := newDB.Ping(); err == nil {
		t.Fatal("new pool should be closed")
	}
	if newC.closeCount.Load() != 1 {
		t.Fatalf("new close count = %d", newC.closeCount.Load())
	}
}

func TestTDengineCloseClearsReferenceWhenDriverCloseFails(t *testing.T) {
	closeErr := errors.New("driver close failed")
	c := &TDengineLifecycleConnector{closeErr: closeErr}
	a := &Adapter{}
	if err := a.installConnectionPool(newTDengineLifecyclePool(t, c)); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); !errors.Is(err, closeErr) {
		t.Fatalf("Close() error = %v", err)
	}
	if a.DB() != nil {
		t.Fatal("Close did not clear failed pool reference")
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if c.closeCount.Load() != 1 {
		t.Fatalf("driver close count = %d", c.closeCount.Load())
	}
}
