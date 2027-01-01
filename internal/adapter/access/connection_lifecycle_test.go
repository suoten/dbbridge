package access

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync/atomic"
	"testing"
)

type AccessLifecycleConnector struct {
	closeErr   error
	closeCount atomic.Int32
}

func (c *AccessLifecycleConnector) Connect(context.Context) (driver.Conn, error) {
	return &AccessLifecycleConn{connector: c}, nil
}

func (c *AccessLifecycleConnector) Driver() driver.Driver {
	return AccessLifecycleDriver{}
}

type AccessLifecycleDriver struct{}

func (AccessLifecycleDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("unexpected Open call")
}

type AccessLifecycleConn struct {
	connector *AccessLifecycleConnector
}

func (c *AccessLifecycleConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("Prepare unsupported")
}

func (c *AccessLifecycleConn) Close() error {
	c.connector.closeCount.Add(1)
	return c.connector.closeErr
}

func (c *AccessLifecycleConn) Begin() (driver.Tx, error) {
	return nil, errors.New("Begin unsupported")
}

func (c *AccessLifecycleConn) Ping(context.Context) error {
	return nil
}

func newAccessLifecyclePool(t *testing.T, c *AccessLifecycleConnector) *sql.DB {
	t.Helper()
	db := sql.OpenDB(c)
	db.SetMaxIdleConns(1)
	if err := db.Ping(); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	return db
}

func TestAccessConnectionPoolReplacementAndClose(t *testing.T) {
	a := &Adapter{}
	oldC := &AccessLifecycleConnector{}
	oldDB := newAccessLifecyclePool(t, oldC)
	if err := a.installConnectionPool(oldDB); err != nil {
		t.Fatal(err)
	}
	newC := &AccessLifecycleConnector{}
	newDB := newAccessLifecyclePool(t, newC)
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

func TestAccessPoolReplacementFailureCleansBothPools(t *testing.T) {
	closeErr := errors.New("driver close failed")
	a := &Adapter{}
	oldDB := newAccessLifecyclePool(t, &AccessLifecycleConnector{closeErr: closeErr})
	if err := a.installConnectionPool(oldDB); err != nil {
		t.Fatal(err)
	}
	newC := &AccessLifecycleConnector{}
	newDB := newAccessLifecyclePool(t, newC)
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

func TestAccessCloseClearsReferenceWhenDriverCloseFails(t *testing.T) {
	closeErr := errors.New("driver close failed")
	c := &AccessLifecycleConnector{closeErr: closeErr}
	a := &Adapter{}
	if err := a.installConnectionPool(newAccessLifecyclePool(t, c)); err != nil {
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
