package iotdb

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/apache/iotdb-client-go/v2/client"
)

const (
	defaultPort            = 6667
	sessionFetchSize       = 1024
	sessionPoolSize        = 8
	connectTimeout         = 10 * time.Second
	sessionPoolWaitTimeout = 30 * time.Second
	defaultQueryTimeout    = 60 * time.Second
	sessionTimeZone        = "UTC"
	timestampLiteralLayout = "2006-01-02T15:04:05.999999999"
)

var (
	errNotConnected   = errors.New("尚未连接")
	errProviderClosed = errors.New("连接已关闭")
)

// clientSession 隔离官方客户端的 ITableSession，便于在不依赖真实 IoTDB 的情况下测试适配器。
// 官方 ITableSession 不是并发安全的，每次查询都从连接池取得独立会话。
type clientSession interface {
	Query(sql string, timeoutMs int64) (rowSet, error)
	Exec(sql string) error
	Insert(tablet *client.Tablet) error
	Close() error
}

// rowSet 是官方 SessionDataSet 的最小抽象；值按结果列名读取。
type rowSet interface {
	Next() (bool, error)
	Columns() []string
	Value(column string) (any, error)
	// StringValue 按列读取客户端原始字符串形式；TIMESTAMP 列会带服务端配置的小数秒位数，
	// 用于识别 IoTDB 的 timestamp_precision（ms/us/ns）。
	StringValue(column string) (string, error)
	Close() error
}

// sessionProvider 管理 TableSession 连接池。GetSession 返回的会话用完必须 Close。
type sessionProvider interface {
	GetSession() (clientSession, error)
	Close()
}

// poolProvider 包装官方 TableSessionPool，并保证 Close 不会在仍有查询借用会话时关闭连接池。
// 官方 TableSessionPool.Close 会直接关闭内部 channel，与并发 PutBack 存在竞态。
type poolProvider struct {
	mu         sync.Mutex
	pool       *client.TableSessionPool
	active     int
	closed     bool
	poolClosed bool
}

func newPoolSessionProvider(host string, port int, username, password, database string, connectionTimeoutMs int) sessionProvider {
	if connectionTimeoutMs < 1 {
		connectionTimeoutMs = 1
	}
	pool := client.NewTableSessionPool(&client.PoolConfig{
		Host:      host,
		Port:      strconv.Itoa(port),
		UserName:  username,
		Password:  password,
		Database:  database,
		TimeZone:  sessionTimeZone,
		FetchSize: sessionFetchSize,
	}, sessionPoolSize, connectionTimeoutMs, int(sessionPoolWaitTimeout/time.Millisecond), false)
	return &poolProvider{pool: &pool}
}

func (p *poolProvider) GetSession() (clientSession, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, errProviderClosed
	}
	p.active++
	p.mu.Unlock()

	raw, err := p.pool.GetSession()
	if err != nil {
		p.release()
		return nil, err
	}
	return &pooledSession{raw: raw, provider: p}, nil
}

func (p *poolProvider) release() {
	var closeNow bool
	p.mu.Lock()
	p.active--
	if p.closed && p.active == 0 && !p.poolClosed {
		p.poolClosed = true
		closeNow = true
	}
	p.mu.Unlock()
	if closeNow {
		p.pool.Close()
	}
}

func (p *poolProvider) Close() {
	var closeNow bool
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	if p.active == 0 && !p.poolClosed {
		p.poolClosed = true
		closeNow = true
	}
	p.mu.Unlock()
	if closeNow {
		p.pool.Close()
	}
}

type pooledSession struct {
	raw      client.ITableSession
	provider *poolProvider
	once     sync.Once
	closeErr error
}

func (s *pooledSession) Query(sql string, timeoutMs int64) (rowSet, error) {
	timeout := timeoutMs
	ds, err := s.raw.ExecuteQueryStatement(sql, &timeout)
	if err != nil {
		return nil, err
	}
	return &clientRowSet{ds: ds}, nil
}

func (s *pooledSession) Exec(sql string) error {
	return s.raw.ExecuteNonQueryStatement(sql)
}

func (s *pooledSession) Insert(tablet *client.Tablet) error {
	return s.raw.Insert(tablet)
}

func (s *pooledSession) Close() error {
	s.once.Do(func() {
		s.closeErr = s.raw.Close()
		s.provider.release()
	})
	return s.closeErr
}

type clientRowSet struct {
	ds *client.SessionDataSet
}

func (r *clientRowSet) Next() (bool, error) {
	return r.ds.Next()
}

func (r *clientRowSet) Columns() []string {
	return r.ds.GetColumnNames()
}

func (r *clientRowSet) Value(column string) (any, error) {
	return r.ds.GetObject(column)
}

func (r *clientRowSet) StringValue(column string) (string, error) {
	return r.ds.GetString(column)
}

func (r *clientRowSet) Close() error {
	return r.ds.Close()
}

// queryTimeoutMs 把 context 的截止时间映射为官方客户端的查询超时。
// 官方 ITableSession 不接受 context，无法在调用中途取消；在 batch/行之间仍会检查 ctx.Err()。
func queryTimeoutMs(ctx context.Context) int64 {
	timeout := defaultQueryTimeout
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < timeout {
			timeout = remaining
		}
	}
	ms := timeout.Milliseconds()
	if ms < 1 {
		return 1
	}
	return ms
}
