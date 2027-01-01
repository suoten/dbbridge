package pgcompat

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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
	if err := oldDB.Ping(); err == nil {
		t.Fatal("旧连接池关闭后 Ping() 不应成功")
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

type lifecycleTestDriver struct{}
type lifecycleTestConn struct{}
type lifecycleTestTx struct{}

func (lifecycleTestDriver) Open(string) (driver.Conn, error) {
	return lifecycleTestConn{}, nil
}
func (lifecycleTestConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("Prepare is not supported")
}
func (lifecycleTestConn) Close() error { return nil }
func (lifecycleTestConn) Begin() (driver.Tx, error) {
	return lifecycleTestTx{}, nil
}
func (lifecycleTestConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return lifecycleTestTx{}, nil
}
func (lifecycleTestTx) Commit() error   { return nil }
func (lifecycleTestTx) Rollback() error { return nil }

var registerLifecycleTestDriver sync.Once

func openLifecycleTestDB(t *testing.T) *sql.DB {
	t.Helper()
	registerLifecycleTestDriver.Do(func() {
		sql.Register("pgcompat-lifecycle-test", lifecycleTestDriver{})
	})
	db, err := sql.Open("pgcompat-lifecycle-test", "")
	if err != nil {
		t.Fatalf("open lifecycle test database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestReleaseAllExportedSnapshotsClearsRegistry(t *testing.T) {
	db := openLifecycleTestDB(t)
	adapter := New("postgres")
	adapter.snapshots = make(map[string]*exportedSnapshot)
	cancelled := make(map[string]bool)
	for _, id := range []string{"snapshot-one", "snapshot-two"} {
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatalf("get connection for %s: %v", id, err)
		}
		tx, err := conn.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		if err != nil {
			_ = conn.Close()
			t.Fatalf("begin transaction for %s: %v", id, err)
		}
		snapshotID := id
		adapter.snapshots[id] = &exportedSnapshot{
			conn:   conn,
			tx:     tx,
			cancel: func() { cancelled[snapshotID] = true },
			token:  id,
		}
	}

	adapter.snapshotMu.Lock()
	err := adapter.releaseAllExportedSnapshots()
	adapter.snapshotMu.Unlock()
	if err != nil {
		t.Fatalf("release snapshots: %v", err)
	}
	if len(cancelled) != 2 || !cancelled["snapshot-one"] || !cancelled["snapshot-two"] {
		t.Fatalf("snapshot cancellation results = %#v, want both snapshots cancelled", cancelled)
	}
	if len(adapter.snapshots) != 0 {
		t.Fatalf("snapshot registry still contains %d entries", len(adapter.snapshots))
	}
}

func TestCloseClearsConnectionPoolAndIsIdempotent(t *testing.T) {
	db := openLifecycleTestDB(t)
	adapter := New("postgres")
	adapter.db = db

	if err := adapter.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if adapter.db != nil {
		t.Fatal("Close did not clear the active connection pool")
	}
	if !adapter.closed {
		t.Fatal("Close did not mark the adapter as closed")
	}
	if err := db.Ping(); err == nil {
		t.Fatal("connection pool remained usable after Close")
	}
	if err := adapter.Close(); err != nil {
		t.Fatalf("second Close should be idempotent: %v", err)
	}
}

func TestCloseReleasesAndClearsExportedSnapshots(t *testing.T) {
	db := openLifecycleTestDB(t)
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("get connection: %v", err)
	}
	tx, err := conn.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		t.Fatalf("begin transaction: %v", err)
	}
	cancelled := false
	adapter := New("postgres")
	adapter.db = db
	adapter.snapshots = map[string]*exportedSnapshot{
		"snapshot-token": {
			conn:   conn,
			tx:     tx,
			cancel: func() { cancelled = true },
			token:  "snapshot-token",
		},
	}

	if err := adapter.Close(); err != nil {
		t.Fatalf("Close with active snapshot: %v", err)
	}
	if !cancelled {
		t.Fatal("Close did not cancel the exported snapshot context")
	}
	if len(adapter.snapshots) != 0 {
		t.Fatalf("Close left %d exported snapshots registered", len(adapter.snapshots))
	}
	if adapter.db != nil || !adapter.closed {
		t.Fatal("Close did not clear the pool and closed state")
	}
}

func TestInstallConnectionPoolReleasesSnapshotsBeforeReplacingPool(t *testing.T) {
	oldDB := openLifecycleTestDB(t)
	newDB := openLifecycleTestDB(t)
	adapter := New("postgres")
	adapter.db = oldDB
	adapter.snapshots = make(map[string]*exportedSnapshot)
	cancelled := make(map[string]bool)

	for _, id := range []string{"snapshot-one", "snapshot-two"} {
		conn, err := oldDB.Conn(context.Background())
		if err != nil {
			t.Fatalf("get connection for %s: %v", id, err)
		}
		tx, err := conn.BeginTx(context.Background(), &sql.TxOptions{
			Isolation: sql.LevelRepeatableRead,
			ReadOnly:  true,
		})
		if err != nil {
			_ = conn.Close()
			t.Fatalf("begin transaction for %s: %v", id, err)
		}
		snapshotID := id
		adapter.snapshots[id] = &exportedSnapshot{
			conn:   conn,
			tx:     tx,
			cancel: func() { cancelled[snapshotID] = true },
			token:  id,
		}
	}

	adapter.snapshotMu.Lock()
	err := adapter.installConnectionPool(newDB)
	adapter.snapshotMu.Unlock()
	if err != nil {
		t.Fatalf("install replacement pool: %v", err)
	}
	if adapter.db != newDB || adapter.closed {
		t.Fatal("replacement pool was not installed as the active connection")
	}
	if len(adapter.snapshots) != 0 {
		t.Fatalf("reconnect left %d exported snapshots registered", len(adapter.snapshots))
	}
	if len(cancelled) != 2 || !cancelled["snapshot-one"] || !cancelled["snapshot-two"] {
		t.Fatalf("snapshot cancellation results = %#v, want both snapshots cancelled", cancelled)
	}
	if err := oldDB.Ping(); err == nil {
		t.Fatal("old connection pool remained usable after reconnect")
	}
	if err := newDB.Ping(); err != nil {
		t.Fatalf("new connection pool is not usable: %v", err)
	}
}

type snapshotCleanupErrorDriver struct{}
type snapshotCleanupErrorConn struct {
	rollbackErr error
	closeErr    error
}
type snapshotCleanupErrorTx struct{ rollbackErr error }

var (
	snapshotRollbackFailureOne         = errors.New("snapshot rollback failure one")
	snapshotRollbackFailureTwo         = errors.New("snapshot rollback failure two")
	snapshotConnectionCloseFailure     = errors.New("snapshot connection close failure")
	registerSnapshotCleanupErrorDriver sync.Once
	snapshotConnectionCloseObserved    atomic.Bool
)

func (snapshotCleanupErrorDriver) Open(name string) (driver.Conn, error) {
	var rollbackErr, closeErr error
	switch name {
	case "one":
		rollbackErr = snapshotRollbackFailureOne
	case "two":
		rollbackErr = snapshotRollbackFailureTwo
	case "close":
		closeErr = snapshotConnectionCloseFailure
	default:
		return nil, errors.New("unknown snapshot cleanup test connection")
	}
	return snapshotCleanupErrorConn{rollbackErr: rollbackErr, closeErr: closeErr}, nil
}

func (c snapshotCleanupErrorConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("Prepare is not supported")
}
func (c snapshotCleanupErrorConn) Close() error {
	if c.closeErr != nil {
		snapshotConnectionCloseObserved.Store(true)
	}
	return c.closeErr
}
func (c snapshotCleanupErrorConn) Begin() (driver.Tx, error) {
	return snapshotCleanupErrorTx{rollbackErr: c.rollbackErr}, nil
}
func (c snapshotCleanupErrorConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return snapshotCleanupErrorTx{rollbackErr: c.rollbackErr}, nil
}
func (tx snapshotCleanupErrorTx) Commit() error { return nil }
func (tx snapshotCleanupErrorTx) Rollback() error {
	return tx.rollbackErr
}

func TestReleaseAllExportedSnapshotsAggregatesCleanupErrors(t *testing.T) {
	registerSnapshotCleanupErrorDriver.Do(func() {
		sql.Register("pgcompat-snapshot-cleanup-errors", snapshotCleanupErrorDriver{})
	})

	adapter := New("postgres")
	adapter.snapshots = make(map[string]*exportedSnapshot)
	for _, id := range []string{"one", "two"} {
		snapshotDB, err := sql.Open("pgcompat-snapshot-cleanup-errors", id)
		if err != nil {
			t.Fatalf("open database for snapshot %s: %v", id, err)
		}
		t.Cleanup(func() { _ = snapshotDB.Close() })
		snapshotConn, err := snapshotDB.Conn(context.Background())
		if err != nil {
			t.Fatalf("get snapshot connection %s: %v", id, err)
		}
		tx, err := snapshotConn.BeginTx(context.Background(), &sql.TxOptions{
			Isolation: sql.LevelRepeatableRead,
			ReadOnly:  true,
		})
		if err != nil {
			_ = snapshotConn.Close()
			t.Fatalf("begin snapshot transaction %s: %v", id, err)
		}
		adapter.snapshots[id] = &exportedSnapshot{
			conn:  snapshotConn,
			tx:    tx,
			token: id,
		}
	}

	adapter.snapshotMu.Lock()
	err := adapter.releaseAllExportedSnapshots()
	adapter.snapshotMu.Unlock()
	if !errors.Is(err, snapshotRollbackFailureOne) {
		t.Errorf("aggregated cleanup error does not contain first rollback failure: %v", err)
	}
	if !errors.Is(err, snapshotRollbackFailureTwo) {
		t.Errorf("aggregated cleanup error does not contain second rollback failure: %v", err)
	}
	if len(adapter.snapshots) != 0 {
		t.Errorf("snapshot registry still contains %d entries after cleanup", len(adapter.snapshots))
	}
}

func TestReleaseAllExportedSnapshotsAttemptsConnectionCloseAndClearsRegistry(t *testing.T) {
	registerSnapshotCleanupErrorDriver.Do(func() {
		sql.Register("pgcompat-snapshot-cleanup-errors", snapshotCleanupErrorDriver{})
	})
	snapshotConnectionCloseObserved.Store(false)

	db, err := sql.Open("pgcompat-snapshot-cleanup-errors", "close")
	if err != nil {
		t.Fatalf("open snapshot database: %v", err)
	}
	db.SetMaxIdleConns(0)
	t.Cleanup(func() { _ = db.Close() })

	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("get snapshot connection: %v", err)
	}
	tx, err := conn.BeginTx(context.Background(), &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
	if err != nil {
		_ = conn.Close()
		t.Fatalf("begin snapshot transaction: %v", err)
	}

	adapter := New("postgres")
	adapter.snapshots = map[string]*exportedSnapshot{
		"snapshot-close-failure": {conn: conn, tx: tx, token: "snapshot-close-failure"},
	}
	adapter.snapshotMu.Lock()
	err = adapter.releaseAllExportedSnapshots()
	adapter.snapshotMu.Unlock()

	// database/sql does not surface the underlying driver Conn.Close error
	// through sql.Conn.Close, but it must still attempt to close the connection.
	if err != nil {
		t.Fatalf("cleanup returned unexpected error: %v", err)
	}
	if !snapshotConnectionCloseObserved.Load() {
		t.Fatal("snapshot cleanup did not attempt to close the underlying driver connection")
	}
	if len(adapter.snapshots) != 0 {
		t.Errorf("snapshot registry still contains %d entries after connection cleanup", len(adapter.snapshots))
	}
}

func TestInstallConnectionPoolRejectsReplacementWhenSnapshotCleanupFails(t *testing.T) {
	registerSnapshotCleanupErrorDriver.Do(func() {
		sql.Register("pgcompat-snapshot-cleanup-errors", snapshotCleanupErrorDriver{})
	})

	oldDB, err := sql.Open("pgcompat-snapshot-cleanup-errors", "one")
	if err != nil {
		t.Fatalf("open old connection pool: %v", err)
	}
	t.Cleanup(func() { _ = oldDB.Close() })
	snapshotConn, err := oldDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("get snapshot connection: %v", err)
	}
	tx, err := snapshotConn.BeginTx(context.Background(), &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
	if err != nil {
		_ = snapshotConn.Close()
		t.Fatalf("begin snapshot transaction: %v", err)
	}

	newDB := openLifecycleTestDB(t)
	adapter := New("postgres")
	adapter.db = oldDB
	adapter.snapshots = map[string]*exportedSnapshot{
		"snapshot-one": {conn: snapshotConn, tx: tx, token: "snapshot-one"},
	}

	adapter.snapshotMu.Lock()
	err = adapter.installConnectionPool(newDB)
	adapter.snapshotMu.Unlock()
	if !errors.Is(err, snapshotRollbackFailureOne) {
		t.Fatalf("replacement error = %v, want snapshot rollback failure", err)
	}
	if adapter.db != nil || !adapter.closed {
		t.Fatal("adapter must remain closed without an active pool after snapshot cleanup failure")
	}
	if len(adapter.snapshots) != 0 {
		t.Fatalf("snapshot registry still contains %d entries", len(adapter.snapshots))
	}
	if err := oldDB.Ping(); err == nil {
		t.Fatal("old connection pool remained usable after failed replacement")
	}
	if err := newDB.Ping(); err != nil {
		t.Fatalf("replacement pool should remain caller-owned and usable: %v", err)
	}
}

type connectionPoolCloseErrorDriver struct{}
type connectionPoolCloseErrorConn struct{}

var (
	connectionPoolCloseFailure       = errors.New("connection pool driver close failure")
	registerConnectionPoolCloseError sync.Once
)

func (connectionPoolCloseErrorDriver) Open(string) (driver.Conn, error) {
	return connectionPoolCloseErrorConn{}, nil
}
func (connectionPoolCloseErrorConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("Prepare is not supported")
}
func (connectionPoolCloseErrorConn) Close() error {
	return connectionPoolCloseFailure
}
func (connectionPoolCloseErrorConn) Begin() (driver.Tx, error) {
	return lifecycleTestTx{}, nil
}

func TestInstallConnectionPoolRejectsReplacementWhenOldPoolCloseFails(t *testing.T) {
	registerConnectionPoolCloseError.Do(func() {
		sql.Register("pgcompat-pool-close-error", connectionPoolCloseErrorDriver{})
	})
	oldDB, err := sql.Open("pgcompat-pool-close-error", "")
	if err != nil {
		t.Fatalf("open old connection pool: %v", err)
	}
	oldDB.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = oldDB.Close() })
	conn, err := oldDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("acquire old connection: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("return old connection to pool: %v", err)
	}

	newDB := openLifecycleTestDB(t)
	adapter := New("postgres")
	adapter.db = oldDB

	adapter.snapshotMu.Lock()
	err = adapter.installConnectionPool(newDB)
	adapter.snapshotMu.Unlock()
	if !errors.Is(err, connectionPoolCloseFailure) {
		t.Fatalf("replacement error = %v, want old pool close failure", err)
	}
	if adapter.db != nil || !adapter.closed {
		t.Fatal("adapter must remain closed without an active pool when old pool close fails")
	}
	if err := oldDB.Ping(); err == nil {
		t.Fatal("old connection pool remained usable after failed close")
	}
	if err := newDB.Ping(); err != nil {
		t.Fatalf("replacement pool should remain caller-owned and usable: %v", err)
	}
}

func TestCloseClearsPoolAndReportsDriverCloseFailure(t *testing.T) {
	registerConnectionPoolCloseError.Do(func() {
		sql.Register("pgcompat-pool-close-error", connectionPoolCloseErrorDriver{})
	})
	db, err := sql.Open("pgcompat-pool-close-error", "")
	if err != nil {
		t.Fatalf("open connection pool: %v", err)
	}
	db.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = db.Close() })

	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("acquire connection: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("return connection to pool: %v", err)
	}

	adapter := New("postgres")
	adapter.db = db

	if err := adapter.Close(); !errors.Is(err, connectionPoolCloseFailure) {
		t.Fatalf("Close() error = %v, want driver close failure", err)
	}
	if adapter.db != nil || !adapter.closed {
		t.Fatal("Close must clear the pool and leave the adapter closed after a driver close failure")
	}
	if err := db.Ping(); err == nil {
		t.Fatal("connection pool remained usable after Close returned a driver error")
	}
	if err := adapter.Close(); err != nil {
		t.Fatalf("second Close should remain idempotent after a driver close failure: %v", err)
	}
}

type snapshotReadLifecycleDriver struct{}
type snapshotReadLifecycleConn struct{}
type snapshotReadLifecycleTx struct{}

var registerSnapshotReadLifecycleDriver sync.Once

func (snapshotReadLifecycleDriver) Open(string) (driver.Conn, error) {
	return snapshotReadLifecycleConn{}, nil
}
func (snapshotReadLifecycleConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("Prepare is not supported")
}
func (snapshotReadLifecycleConn) Close() error { return nil }
func (snapshotReadLifecycleConn) Begin() (driver.Tx, error) {
	return snapshotReadLifecycleTx{}, nil
}
func (snapshotReadLifecycleConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return snapshotReadLifecycleTx{}, nil
}
func (snapshotReadLifecycleConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(0), nil
}
func (snapshotReadLifecycleTx) Commit() error   { return nil }
func (snapshotReadLifecycleTx) Rollback() error { return nil }

func TestCloseWaitsForConsistentSnapshotReader(t *testing.T) {
	registerSnapshotReadLifecycleDriver.Do(func() {
		sql.Register("pgcompat-snapshot-read-lifecycle", snapshotReadLifecycleDriver{})
	})
	db, err := sql.Open("pgcompat-snapshot-read-lifecycle", "")
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	exporterConn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("acquire exporter connection: %v", err)
	}
	exporterTx, err := exporterConn.BeginTx(context.Background(), &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
	if err != nil {
		_ = exporterConn.Close()
		t.Fatalf("begin exporter transaction: %v", err)
	}
	adapter := New("postgres")
	adapter.db = db
	adapter.snapshots = map[string]*exportedSnapshot{
		"snapshot-token": {conn: exporterConn, tx: exporterTx, token: "snapshot-token"},
	}

	readerEntered := make(chan struct{})
	releaseReader := make(chan struct{})
	var releaseReaderOnce sync.Once
	defer releaseReaderOnce.Do(func() { close(releaseReader) })
	readerDone := make(chan error, 1)
	go func() {
		readerDone <- adapter.withConsistentSnapshot(context.Background(), "snapshot-token", func(*sql.Tx) error {
			close(readerEntered)
			<-releaseReader
			return nil
		})
	}()

	select {
	case <-readerEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot reader did not enter its callback")
	}

	closeStarted := make(chan struct{})
	closeDone := make(chan error, 1)
	go func() {
		close(closeStarted)
		closeDone <- adapter.Close()
	}()
	<-closeStarted

	select {
	case err := <-closeDone:
		t.Fatalf("Close returned before the active snapshot reader finished: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	releaseReaderOnce.Do(func() { close(releaseReader) })
	select {
	case err := <-readerDone:
		if err != nil {
			t.Fatalf("snapshot reader: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot reader did not finish after being released")
	}

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not proceed after the snapshot reader finished")
	}
	if adapter.db != nil || !adapter.closed {
		t.Fatal("Close did not clear the pool and mark the adapter closed")
	}
}

func TestEndConsistentSnapshotWaitsForActiveReader(t *testing.T) {
	registerSnapshotReadLifecycleDriver.Do(func() {
		sql.Register("pgcompat-snapshot-read-lifecycle", snapshotReadLifecycleDriver{})
	})
	db, err := sql.Open("pgcompat-snapshot-read-lifecycle", "")
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	exporterConn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("acquire exporter connection: %v", err)
	}
	exporterTx, err := exporterConn.BeginTx(context.Background(), &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
	if err != nil {
		_ = exporterConn.Close()
		t.Fatalf("begin exporter transaction: %v", err)
	}
	const snapshotID = "snapshot-end-lifecycle"
	adapter := New("postgres")
	adapter.db = db
	adapter.snapshots = map[string]*exportedSnapshot{
		snapshotID: {conn: exporterConn, tx: exporterTx, token: snapshotID},
	}

	readerEntered := make(chan struct{})
	releaseReader := make(chan struct{})
	var releaseReaderOnce sync.Once
	defer releaseReaderOnce.Do(func() { close(releaseReader) })
	readerDone := make(chan error, 1)
	go func() {
		readerDone <- adapter.withConsistentSnapshot(context.Background(), snapshotID, func(*sql.Tx) error {
			close(readerEntered)
			<-releaseReader
			return nil
		})
	}()

	select {
	case <-readerEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot reader did not enter its callback")
	}

	endStarted := make(chan struct{})
	endDone := make(chan error, 1)
	go func() {
		close(endStarted)
		endDone <- adapter.EndConsistentSnapshot(context.Background(), snapshotID)
	}()
	<-endStarted

	select {
	case err := <-endDone:
		t.Fatalf("EndConsistentSnapshot returned before the active reader finished: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	releaseReaderOnce.Do(func() { close(releaseReader) })
	select {
	case err := <-readerDone:
		if err != nil {
			t.Fatalf("snapshot reader: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot reader did not finish after being released")
	}

	select {
	case err := <-endDone:
		if err != nil {
			t.Fatalf("EndConsistentSnapshot: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("EndConsistentSnapshot did not proceed after the snapshot reader finished")
	}
	if _, ok := adapter.snapshots[snapshotID]; ok {
		t.Fatal("EndConsistentSnapshot did not remove the exporter from the registry")
	}
}

type snapshotBeginLifecycleGate struct {
	queryEntered chan struct{}
	releaseQuery chan struct{}
}

type snapshotBeginLifecycleDriver struct {
	gate *snapshotBeginLifecycleGate
}

type snapshotBeginLifecycleConn struct {
	gate *snapshotBeginLifecycleGate
}

type snapshotBeginLifecycleTx struct {
	conn *snapshotBeginLifecycleConn
}

type snapshotBeginLifecycleRows struct {
	returned bool
}

var (
	registerSnapshotBeginLifecycleDriver sync.Once
	snapshotBeginGate                    = &snapshotBeginLifecycleGate{
		queryEntered: make(chan struct{}),
		releaseQuery: make(chan struct{}),
	}
)

func (d snapshotBeginLifecycleDriver) Open(string) (driver.Conn, error) {
	return &snapshotBeginLifecycleConn{gate: d.gate}, nil
}

func (c *snapshotBeginLifecycleConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("Prepare is not supported")
}

func (c *snapshotBeginLifecycleConn) Close() error { return nil }

func (c *snapshotBeginLifecycleConn) Begin() (driver.Tx, error) {
	return &snapshotBeginLifecycleTx{conn: c}, nil
}

func (c *snapshotBeginLifecycleConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &snapshotBeginLifecycleTx{conn: c}, nil
}

func (c *snapshotBeginLifecycleConn) QueryContext(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	select {
	case <-c.gate.queryEntered:
	default:
		close(c.gate.queryEntered)
	}
	select {
	case <-c.gate.releaseQuery:
		return &snapshotBeginLifecycleRows{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *snapshotBeginLifecycleConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(0), nil
}

func (tx *snapshotBeginLifecycleTx) Commit() error   { return nil }
func (tx *snapshotBeginLifecycleTx) Rollback() error { return nil }

func (r *snapshotBeginLifecycleRows) Columns() []string { return []string{"snapshot"} }
func (r *snapshotBeginLifecycleRows) Close() error      { return nil }
func (r *snapshotBeginLifecycleRows) Next(dest []driver.Value) error {
	if r.returned {
		return io.EOF
	}
	dest[0] = "snapshot-begin-lifecycle"
	r.returned = true
	return nil
}

func TestCloseWaitsForSnapshotExportToFinish(t *testing.T) {
	registerSnapshotBeginLifecycleDriver.Do(func() {
		sql.Register("pgcompat-snapshot-begin-lifecycle", snapshotBeginLifecycleDriver{gate: snapshotBeginGate})
	})
	db, err := sql.Open("pgcompat-snapshot-begin-lifecycle", "")
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() {
		select {
		case <-snapshotBeginGate.releaseQuery:
		default:
			close(snapshotBeginGate.releaseQuery)
		}
		_ = db.Close()
	})

	adapter := New("postgres")
	adapter.db = db
	beginDone := make(chan struct {
		token string
		err   error
	}, 1)
	go func() {
		token, err := adapter.BeginConsistentSnapshot(context.Background())
		beginDone <- struct {
			token string
			err   error
		}{token: token, err: err}
	}()

	select {
	case <-snapshotBeginGate.queryEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot export query did not start")
	}

	closeDone := make(chan error, 1)
	closeStarted := make(chan struct{})
	go func() {
		close(closeStarted)
		closeDone <- adapter.Close()
	}()
	<-closeStarted

	select {
	case err := <-closeDone:
		t.Fatalf("Close returned while snapshot export was still in progress: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(snapshotBeginGate.releaseQuery)
	select {
	case result := <-beginDone:
		if result.err != nil {
			t.Fatalf("BeginConsistentSnapshot: %v", result.err)
		}
		if result.token != "snapshot-begin-lifecycle" {
			t.Fatalf("snapshot token = %q, want snapshot-begin-lifecycle", result.token)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot export did not finish after query was released")
	}

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not proceed after snapshot registration completed")
	}
	if adapter.db != nil || !adapter.closed || len(adapter.snapshots) != 0 {
		t.Fatal("Close did not clear the pool, snapshot registry, and closed state")
	}
}

type snapshotExportFailureState struct {
	beginErr  error
	beginCtx  context.Context
	queryErr  error
	queryCtx  context.Context
	rollbacks int
}

type snapshotExportFailureDriver struct {
	state *snapshotExportFailureState
}

type snapshotExportFailureConn struct {
	state *snapshotExportFailureState
}

type snapshotExportFailureTx struct {
	state *snapshotExportFailureState
}

var (
	snapshotExportFailure               = errors.New("snapshot export query failed")
	registerSnapshotExportFailureDriver sync.Once
	snapshotExportFailureStates         = make(map[string]*snapshotExportFailureState)
)

func (d snapshotExportFailureDriver) Open(name string) (driver.Conn, error) {
	state, ok := snapshotExportFailureStates[name]
	if !ok {
		return nil, errors.New("unknown snapshot export failure test connection")
	}
	return &snapshotExportFailureConn{state: state}, nil
}

func (c *snapshotExportFailureConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("Prepare is not supported")
}

func (*snapshotExportFailureConn) Close() error { return nil }

func (c *snapshotExportFailureConn) Begin() (driver.Tx, error) {
	return &snapshotExportFailureTx{state: c.state}, nil
}

func (c *snapshotExportFailureConn) BeginTx(ctx context.Context, _ driver.TxOptions) (driver.Tx, error) {
	c.state.beginCtx = ctx
	if c.state.beginErr != nil {
		return nil, c.state.beginErr
	}
	return &snapshotExportFailureTx{state: c.state}, nil
}

func (c *snapshotExportFailureConn) QueryContext(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	c.state.queryCtx = ctx
	return nil, c.state.queryErr
}

func (*snapshotExportFailureTx) Commit() error { return nil }

func (tx *snapshotExportFailureTx) Rollback() error {
	tx.state.rollbacks++
	return nil
}

func TestBeginConsistentSnapshotCleansUpAfterExportQueryFailure(t *testing.T) {
	registerSnapshotExportFailureDriver.Do(func() {
		sql.Register("pgcompat-snapshot-export-failure", snapshotExportFailureDriver{})
	})
	const dsn = "export-query-failure"
	state := &snapshotExportFailureState{queryErr: snapshotExportFailure}
	snapshotExportFailureStates[dsn] = state
	t.Cleanup(func() { delete(snapshotExportFailureStates, dsn) })

	db, err := sql.Open("pgcompat-snapshot-export-failure", dsn)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	adapter := New("postgres")
	adapter.db = db
	token, err := adapter.BeginConsistentSnapshot(context.Background())
	if !errors.Is(err, snapshotExportFailure) {
		t.Fatalf("BeginConsistentSnapshot error = %v, want export query failure", err)
	}
	if token != "" {
		t.Fatalf("snapshot token = %q, want empty token", token)
	}
	if state.rollbacks != 1 {
		t.Errorf("exporter rollback count = %d, want 1", state.rollbacks)
	}
	if state.queryCtx == nil || state.queryCtx.Err() == nil {
		t.Error("snapshot export context was not cancelled after query failure")
	}
	if got := db.Stats().InUse; got != 0 {
		t.Errorf("database connections still in use after export failure: %d", got)
	}
	if len(adapter.snapshots) != 0 {
		t.Errorf("failed export left %d snapshots registered", len(adapter.snapshots))
	}
}

func TestBeginConsistentSnapshotCleansUpAfterBeginTransactionFailure(t *testing.T) {
	registerSnapshotExportFailureDriver.Do(func() {
		sql.Register("pgcompat-snapshot-export-failure", snapshotExportFailureDriver{})
	})
	const dsn = "begin-transaction-failure"
	beginErr := errors.New("snapshot transaction begin failed")
	state := &snapshotExportFailureState{beginErr: beginErr}
	snapshotExportFailureStates[dsn] = state
	t.Cleanup(func() { delete(snapshotExportFailureStates, dsn) })

	db, err := sql.Open("pgcompat-snapshot-export-failure", dsn)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	adapter := New("postgres")
	adapter.db = db
	token, err := adapter.BeginConsistentSnapshot(context.Background())
	if !errors.Is(err, beginErr) {
		t.Fatalf("BeginConsistentSnapshot error = %v, want transaction begin failure", err)
	}
	if token != "" {
		t.Fatalf("snapshot token = %q, want empty token", token)
	}
	if state.beginCtx == nil || state.beginCtx.Err() == nil {
		t.Error("snapshot transaction context was not cancelled after BeginTx failure")
	}
	if got := db.Stats().InUse; got != 0 {
		t.Errorf("database connections still in use after BeginTx failure: %d", got)
	}
	if len(adapter.snapshots) != 0 {
		t.Errorf("failed transaction begin left %d snapshots registered", len(adapter.snapshots))
	}
}

func TestCloseAggregatesSnapshotCleanupErrorsAndClosesPool(t *testing.T) {
	registerSnapshotCleanupErrorDriver.Do(func() {
		sql.Register("pgcompat-snapshot-cleanup-errors", snapshotCleanupErrorDriver{})
	})

	db := openLifecycleTestDB(t)
	adapter := New("postgres")
	adapter.db = db
	adapter.snapshots = make(map[string]*exportedSnapshot)
	for _, id := range []string{"one", "two"} {
		snapshotDB, err := sql.Open("pgcompat-snapshot-cleanup-errors", id)
		if err != nil {
			t.Fatalf("open database for snapshot %s: %v", id, err)
		}
		t.Cleanup(func() { _ = snapshotDB.Close() })
		snapshotConn, err := snapshotDB.Conn(context.Background())
		if err != nil {
			t.Fatalf("get snapshot connection %s: %v", id, err)
		}
		tx, err := snapshotConn.BeginTx(context.Background(), &sql.TxOptions{
			Isolation: sql.LevelRepeatableRead,
			ReadOnly:  true,
		})
		if err != nil {
			_ = snapshotConn.Close()
			t.Fatalf("begin snapshot transaction %s: %v", id, err)
		}
		adapter.snapshots[id] = &exportedSnapshot{
			conn:  snapshotConn,
			tx:    tx,
			token: id,
		}
	}

	err := adapter.Close()
	if !errors.Is(err, snapshotRollbackFailureOne) {
		t.Errorf("Close error does not contain first snapshot rollback failure: %v", err)
	}
	if !errors.Is(err, snapshotRollbackFailureTwo) {
		t.Errorf("Close error does not contain second snapshot rollback failure: %v", err)
	}
	if adapter.db != nil || !adapter.closed {
		t.Error("Close did not clear the pool and leave the adapter closed")
	}
	if len(adapter.snapshots) != 0 {
		t.Errorf("snapshot registry still contains %d entries after Close", len(adapter.snapshots))
	}
	if err := db.Ping(); err == nil {
		t.Error("connection pool remained usable after Close")
	}
}
