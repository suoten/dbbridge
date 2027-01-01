// Package redis 注册 Redis 适配器（NoSQL 键值数据库）。
//
// Redis 是内存键值数据库，支持持久化。本适配器将 Redis 的 key 映射为"表名"，
// value 映射为数据。支持 string/hash/list/set/zset 类型的迁移。
// 使用 github.com/redis/go-redis/v9 驱动。
package redis

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"dbbridge/internal/adapter/lifecycle"
	"dbbridge/internal/typeconv"
	types "dbbridge/pkg"

	"github.com/redis/go-redis/v9"
)

// Adapter Redis 适配器
type Adapter struct {
	lifecycleMu sync.Mutex
	clientMu    sync.RWMutex
	client      *redis.Client
	operations  lifecycle.Gate
	brand       string
}

func init() {
	types.RegisterAdapter(types.Redis, func() types.DatabaseAdapter {
		return &Adapter{brand: "Redis"}
	})
}

func (a *Adapter) Connect(ctx context.Context, config types.ConnectionConfig) error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()

	port := config.Port
	if port == 0 {
		port = 6379
	}
	client := redis.NewClient(&redis.Options{
		Addr:     fmt.Sprintf("%s:%d", config.Host, port),
		Password: config.Password,
		DB:       0, // Redis 逻辑库编号，默认 0
	})
	if err := client.Ping(ctx).Err(); err != nil {
		// Close the client even when the initial handshake fails so its
		// connection pool and background goroutines are not left behind.
		return errors.Join(fmt.Errorf("Redis: 连接失败: %w", err), wrapRedisCloseError(client.Close(), "关闭未安装的新客户端失败"))
	}
	a.operations.BeginTransition()
	err := a.installClient(client)
	a.operations.EndTransition(err == nil)
	return err
}

func (a *Adapter) clientHandle() *redis.Client {
	a.clientMu.RLock()
	defer a.clientMu.RUnlock()
	return a.client
}

func (a *Adapter) installClient(client *redis.Client) error {
	a.clientMu.Lock()
	defer a.clientMu.Unlock()
	if a.client != nil {
		if err := a.client.Close(); err != nil {
			a.client = nil
			return errors.Join(fmt.Errorf("Redis: 关闭旧客户端失败: %w", err), wrapRedisCloseError(client.Close(), "关闭未安装的新客户端失败"))
		}
	}
	a.client = client
	return nil
}

func wrapRedisCloseError(err error, message string) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("Redis: %s: %w", message, err)
}

func (a *Adapter) Close() error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	a.operations.BeginTransition()
	defer a.operations.EndTransition(false)
	a.clientMu.Lock()
	defer a.clientMu.Unlock()
	client := a.client
	a.client = nil
	if client != nil {
		if err := client.Close(); err != nil {
			return fmt.Errorf("Redis: 关闭客户端失败: %w", err)
		}
	}
	return nil
}

func (a *Adapter) GetVersion(ctx context.Context) (string, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return "", err
	}
	defer finishOperation()
	info, err := a.clientHandle().Info(ctx, "server").Result()
	if err != nil {
		return "", fmt.Errorf("Redis: 获取版本失败: %w", err)
	}
	for _, line := range strings.Split(info, "\n") {
		if strings.HasPrefix(line, "redis_version:") {
			return "Redis " + strings.TrimSpace(strings.TrimPrefix(line, "redis_version:")), nil
		}
	}
	return "Redis (unknown version)", nil
}

func (a *Adapter) GetTables(ctx context.Context) ([]types.TableMeta, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return nil, err
	}
	defer finishOperation()
	// Redis 的"表"概念：将 key 前缀模式作为表名
	// 使用 SCAN 遍历 key，按前缀分组
	var tables []types.TableMeta
	seen := map[string]bool{}
	iter := a.clientHandle().Scan(ctx, 0, "*", 1000).Iterator()
	for iter.Next(ctx) {
		key := iter.Val()
		// 按 ":" 分割取第一段作为"表名"
		parts := strings.SplitN(key, ":", 2)
		tableName := parts[0]
		if len(parts) > 1 {
			tableName = parts[0]
		} else {
			tableName = "_default"
		}
		if !seen[tableName] {
			seen[tableName] = true
			tables = append(tables, types.TableMeta{Name: tableName})
		}
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("Redis: 扫描 key 失败: %w", err)
	}
	return tables, nil
}

func (a *Adapter) GetTableSchema(ctx context.Context, tableName string) (types.TableSchema, error) {
	// Redis 无固定 schema，返回通用 schema：key + value
	schema := types.TableSchema{
		Name: tableName,
		Columns: []types.ColumnMeta{
			{Name: "key", DataType: "VARCHAR", BaseType: "VARCHAR", Nullable: false, IsPrimaryKey: true},
			{Name: "type", DataType: "VARCHAR", BaseType: "VARCHAR", Nullable: false},
			{Name: "value", DataType: "TEXT", BaseType: "TEXT", Nullable: true},
		},
		Indexes: []types.IndexMeta{
			{Name: "PRIMARY", Columns: []string{"key"}, IsUnique: true, IsPrimary: true},
		},
	}
	return schema, nil
}

// redisPrefixScanPattern builds a SCAN MATCH pattern for one literal key
// prefix. Redis MATCH uses glob syntax, so user-supplied metacharacters must
// be escaped before appending the namespace separator and suffix wildcard.
func redisPrefixScanPattern(prefix string) string {
	var pattern strings.Builder
	pattern.Grow(len(prefix) + 3)
	for _, char := range prefix {
		if strings.ContainsRune("*?[]\\", char) {
			pattern.WriteByte('\\')
		}
		pattern.WriteRune(char)
	}
	pattern.WriteString(":*")
	return pattern.String()
}

func (a *Adapter) GetRowCount(ctx context.Context, tableName string) (int64, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return 0, err
	}
	defer finishOperation()
	var count int64
	pattern := redisPrefixScanPattern(tableName)
	iter := a.clientHandle().Scan(ctx, 0, pattern, 1000).Iterator()
	seen := map[string]bool{}
	for iter.Next(ctx) {
		key := iter.Val()
		if seen[key] {
			continue
		}
		seen[key] = true
		count++
	}
	return count, iter.Err()
}

func (a *Adapter) TableExists(ctx context.Context, tableName string) (bool, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return false, err
	}
	defer finishOperation()
	count, err := a.GetRowCount(ctx, tableName)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// snapshotRedisKey reads the serialized value and its expiration in one
// server-side operation. Separate PTTL and DUMP calls can observe different
// versions when a key is updated or expires during backup.
func snapshotRedisKey(ctx context.Context, client *redis.Client, key string) (string, time.Time, error) {
	started := time.Now()
	result, err := client.Eval(ctx, redisBackupSnapshotScript, []string{key}).Slice()
	elapsed := time.Since(started)
	if err != nil {
		return "", time.Time{}, err
	}
	if len(result) != 2 {
		return "", time.Time{}, fmt.Errorf("unexpected Redis snapshot response length %d", len(result))
	}
	dump, ok := result[0].(string)
	if !ok {
		if raw, rawOK := result[0].([]byte); rawOK {
			dump = string(raw)
			ok = true
		}
	}
	if !ok || dump == "" {
		return "", time.Time{}, fmt.Errorf("Redis returned an empty or invalid DUMP payload")
	}
	ttlMillis, ok := result[1].(int64)
	if !ok {
		return "", time.Time{}, fmt.Errorf("unexpected Redis snapshot TTL type %T", result[1])
	}
	if ttlMillis == -1 {
		return dump, time.Time{}, nil
	}
	if ttlMillis <= 0 {
		return "", time.Time{}, fmt.Errorf("key expired or is within one millisecond of expiration during snapshot")
	}
	const maxDurationMillis = int64(1<<63-1) / int64(time.Millisecond)
	if ttlMillis > maxDurationMillis {
		return "", time.Time{}, fmt.Errorf("Redis TTL %dms exceeds Go duration range", ttlMillis)
	}
	// Subtract the full request round-trip conservatively. This can shorten a
	// backup TTL slightly, but never extends it because of network latency or
	// clock skew between the application host and Redis server.
	remaining := time.Duration(ttlMillis)*time.Millisecond - elapsed
	if remaining < time.Millisecond {
		return "", time.Time{}, fmt.Errorf("key expired while receiving its backup snapshot")
	}
	return dump, time.Now().Add(remaining), nil
}

const redisBackupSnapshotScript = `
local dump = redis.call("DUMP", KEYS[1])
if not dump then
  return redis.error_reply("key disappeared during backup snapshot")
end
local ttl = redis.call("PTTL", KEYS[1])
if ttl == -2 then
  return redis.error_reply("key expired during backup snapshot")
end
return {dump, ttl}
`

// redisKeyStateSnapshot atomically captures a key's serialized value and absolute
// expiration time using Redis server time. Expiration is -1 for persistent keys
// and -2 for missing keys.
type redisKeyStateSnapshot struct {
	dump          string
	expiresAtUnix int64
	ttlMillis     int64
	capturedAt    time.Time
}

const redisKeyStateSnapshotScript = `
local now = redis.call("TIME")
local nowMillis = tonumber(now[1]) * 1000 + math.floor(tonumber(now[2]) / 1000)
local dump = redis.call("DUMP", KEYS[1])
if not dump then
  return {false, -2, -2, nowMillis}
end
local ttl = redis.call("PTTL", KEYS[1])
if ttl == -2 then
  return {false, -2, -2, nowMillis}
end
if ttl == -1 then
  return {dump, -1, -1, nowMillis}
end
if ttl <= 0 then
  return {false, -2, -2, nowMillis}
end
return {dump, nowMillis + ttl, ttl, nowMillis}
`

func snapshotRedisKeyState(ctx context.Context, client *redis.Client, key string) (redisKeyStateSnapshot, error) {
	started := time.Now()
	result, err := client.Eval(ctx, redisKeyStateSnapshotScript, []string{key}).Slice()
	if err != nil {
		return redisKeyStateSnapshot{}, err
	}
	if len(result) != 4 {
		return redisKeyStateSnapshot{}, fmt.Errorf("unexpected Redis key snapshot response length %d", len(result))
	}
	var snapshot redisKeyStateSnapshot
	snapshot.capturedAt = started
	if result[0] == nil {
		snapshot.expiresAtUnix = -2
		snapshot.ttlMillis = -2
		return snapshot, nil
	}
	switch value := result[0].(type) {
	case string:
		snapshot.dump = value
	case []byte:
		snapshot.dump = string(value)
	default:
		return redisKeyStateSnapshot{}, fmt.Errorf("unexpected Redis DUMP payload type %T", result[0])
	}
	var ok bool
	if snapshot.expiresAtUnix, ok = result[1].(int64); !ok {
		return redisKeyStateSnapshot{}, fmt.Errorf("unexpected Redis expiration type %T", result[1])
	}
	if snapshot.ttlMillis, ok = result[2].(int64); !ok {
		return redisKeyStateSnapshot{}, fmt.Errorf("unexpected Redis TTL type %T", result[2])
	}
	if snapshot.dump == "" || snapshot.expiresAtUnix <= 0 && snapshot.expiresAtUnix != -1 {
		return redisKeyStateSnapshot{}, fmt.Errorf("Redis returned an invalid key snapshot")
	}
	return snapshot, nil
}

const redisPromoteRestoreScript = `
local pairCount = tonumber(ARGV[1])
local staleCount = tonumber(ARGV[2])
local backupCount = tonumber(ARGV[3])
local function snapshotMatches(key, expectedDump, expectedExpiration)
  local actual = redis.call("DUMP", key)
  if expectedExpiration == -2 then
    return actual == false
  end
  if actual == false or redis.sha1hex(actual) ~= expectedDump then
    return false
  end
  local ttl = redis.call("PTTL", key)
  if expectedExpiration == -1 then
    return ttl == -1
  end
  if ttl <= 0 then
    return false
  end
  local now = redis.call("TIME")
  local nowMillis = tonumber(now[1]) * 1000 + math.floor(tonumber(now[2]) / 1000)
  local actualExpiration = nowMillis + ttl
  return math.abs(actualExpiration - expectedExpiration) <= 3
end

-- Validate all sources and optimistic snapshots before touching live keys.
for i = 1, pairCount do
  local stagingKey = KEYS[(i - 1) * 2 + 1]
  if redis.call("EXISTS", stagingKey) == 0 then
    return redis.error_reply("missing staging key " .. stagingKey)
  end
end

local targetSnapshotStart = 4 + pairCount
for i = 1, pairCount do
  local targetKey = KEYS[(i - 1) * 2 + 2]
  local dump = ARGV[targetSnapshotStart + (i - 1) * 2]
  local expiration = tonumber(ARGV[targetSnapshotStart + (i - 1) * 2 + 1])
  if not snapshotMatches(targetKey, dump, expiration) then
    return redis.error_reply("target key or TTL changed during restore: " .. targetKey)
  end
end

local staleStart = pairCount * 2 + 1
local staleSnapshotStart = targetSnapshotStart + pairCount * 2
for i = 1, staleCount do
  local staleKey = KEYS[staleStart + i - 1]
  local dump = ARGV[staleSnapshotStart + (i - 1) * 2]
  local expiration = tonumber(ARGV[staleSnapshotStart + (i - 1) * 2 + 1])
  if not snapshotMatches(staleKey, dump, expiration) then
    return redis.error_reply("stale target key or TTL changed during restore: " .. staleKey)
  end
end

local backupStart = staleStart + staleCount
local backupSnapshotStart = staleSnapshotStart + staleCount * 2
for i = 1, backupCount do
  local backupKey = KEYS[backupStart + i - 1]
  local dump = ARGV[backupSnapshotStart + (i - 1) * 2]
  local expiration = tonumber(ARGV[backupSnapshotStart + (i - 1) * 2 + 1])
  if not snapshotMatches(backupKey, dump, expiration) then
    return redis.error_reply("backup key or TTL changed during restore: " .. backupKey)
  end
end

local keyIndex = 1
for i = 1, pairCount do
  local stagingKey = KEYS[keyIndex]
  local targetKey = KEYS[keyIndex + 1]
  local ttlMillis = tonumber(ARGV[3 + i])
  redis.call("RENAME", stagingKey, targetKey)
  if ttlMillis > 0 then
    redis.call("PEXPIRE", targetKey, ttlMillis)
  end
  keyIndex = keyIndex + 2
end

for i = 0, staleCount - 1 do
  redis.call("DEL", KEYS[staleStart + i])
end
for i = 0, backupCount - 1 do
  redis.call("DEL", KEYS[backupStart + i])
end

return pairCount
`

type redisBackupEntry struct {
	backupKey     string
	dumpHash      string
	targetKey     string
	stagingKey    string
	ttl           time.Duration
	expiresAtUnix int64
}

// A single Lua promotion is required to preserve all-or-nothing restore
// semantics. Bound both sides of the promotion rather than splitting it into
// multiple scripts that could leave a partially restored keyspace.
const redisRestoreMaxKeys = 5000
const redisRestoreMaxPromotionItems = 5000

func validateRedisRestorePromotionSize(backupCount, staleCount int) error {
	if backupCount <= 0 {
		return fmt.Errorf("Redis: backup contains no keys; refusing to replace target")
	}
	if backupCount > redisRestoreMaxKeys {
		return fmt.Errorf("Redis: backup contains %d keys, exceeding the atomic restore limit of %d", backupCount, redisRestoreMaxKeys)
	}
	if staleCount < 0 || staleCount > redisRestoreMaxKeys {
		return fmt.Errorf("Redis: target contains an invalid or excessive stale-key count %d (limit %d)", staleCount, redisRestoreMaxKeys)
	}
	if backupCount+staleCount > redisRestoreMaxPromotionItems {
		return fmt.Errorf("Redis: atomic restore would process %d keys (backup %d + stale %d), exceeding the safe limit of %d", backupCount+staleCount, backupCount, staleCount, redisRestoreMaxPromotionItems)
	}
	return nil
}

func (a *Adapter) scanKeys(ctx context.Context, pattern string) ([]string, error) {
	iter := a.clientHandle().Scan(ctx, 0, pattern, 1000).Iterator()
	var keys []string
	for iter.Next(ctx) {
		keys = append(keys, iter.Val())
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("Redis: scan %q failed: %w", pattern, err)
	}
	return uniqueSortedRedisKeys(keys), nil
}

// scanKeysLimited bounds restore metadata before staging or promotion. SCAN
// may return duplicate keys, so enforce the limit on unique names only.
func (a *Adapter) scanKeysLimited(ctx context.Context, pattern string, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("Redis: invalid key scan limit %d", limit)
	}
	iter := a.clientHandle().Scan(ctx, 0, pattern, 1000).Iterator()
	seen := make(map[string]struct{}, limit)
	for iter.Next(ctx) {
		key := iter.Val()
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		if len(seen) > limit {
			return nil, fmt.Errorf("Redis: %q contains more than %d unique keys; refusing restore to preserve atomic promotion safety", pattern, limit)
		}
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("Redis: scan %q failed: %w", pattern, err)
	}
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys, nil
}

// uniqueSortedRedisKeys removes duplicates that Redis SCAN may return while
// rehashing. Sorting and compacting the slice avoids a second O(n) hash map,
// which matters when a prefix contains millions of keys.
func uniqueSortedRedisKeys(keys []string) []string {
	if len(keys) < 2 {
		return keys
	}
	sort.Strings(keys)
	unique := keys[:1]
	for _, key := range keys[1:] {
		if key == unique[len(unique)-1] {
			continue
		}
		unique = append(unique, key)
	}
	return unique
}

func redisDumpSHA1(dump string) string {
	sum := sha1.Sum([]byte(dump))
	return hex.EncodeToString(sum[:])
}

func (a *Adapter) stageBackupEntries(ctx context.Context, backupName, targetName, stagingPrefix string) (entries []redisBackupEntry, stagingKeys []string, stageErr error) {
	keys, err := a.scanKeysLimited(ctx, redisPrefixScanPattern(backupName), redisRestoreMaxKeys)
	if err != nil {
		return nil, nil, err
	}
	if len(keys) == 0 {
		return nil, nil, fmt.Errorf("Redis: backup %q contains no keys; refusing to replace target", backupName)
	}
	stagingKeys = make([]string, 0, len(keys))
	entries = make([]redisBackupEntry, 0, len(keys))
	defer func() {
		if stageErr == nil || len(stagingKeys) == 0 {
			return
		}
		if cleanupErr := a.cleanupRedisStagingKeys(stagingKeys); cleanupErr != nil {
			stageErr = fmt.Errorf("%w (staging cleanup failed: %v)", stageErr, cleanupErr)
		}
	}()
	for _, backupKey := range keys {
		snapshot, snapshotErr := snapshotRedisKeyState(ctx, a.clientHandle(), backupKey)
		if snapshotErr != nil {
			return nil, stagingKeys, fmt.Errorf("Redis: snapshot backup key %q failed: %w", backupKey, snapshotErr)
		}
		if snapshot.expiresAtUnix == -2 {
			return nil, stagingKeys, fmt.Errorf("Redis: backup key %q expired during restore preparation", backupKey)
		}
		ttl := time.Duration(0)
		if snapshot.ttlMillis > 0 {
			ttl = time.Duration(snapshot.ttlMillis)*time.Millisecond - time.Since(snapshot.capturedAt)
			if ttl < time.Millisecond {
				return nil, stagingKeys, fmt.Errorf("Redis: backup key %q expired while preparing restore", backupKey)
			}
		}
		suffix := strings.TrimPrefix(backupKey, backupName+":")
		targetKey := targetName + ":" + suffix
		stagingKey := stagingPrefix + ":" + suffix
		if err := a.clientHandle().Restore(ctx, stagingKey, 0, snapshot.dump).Err(); err != nil {
			return nil, stagingKeys, fmt.Errorf("Redis: stage restore key %q failed; live keys were not changed: %w", targetKey, err)
		}
		stagingKeys = append(stagingKeys, stagingKey)
		entries = append(entries, redisBackupEntry{
			backupKey: backupKey, targetKey: targetKey, stagingKey: stagingKey,
			dumpHash: redisDumpSHA1(snapshot.dump), ttl: ttl,
			expiresAtUnix: snapshot.expiresAtUnix,
		})
		// Do not retain snapshot.dump: Redis staging now owns this payload.
		snapshot.dump = ""
	}
	return entries, stagingKeys, nil
}

// formatRedisBackupTimestamp uses an explicit nanosecond field. Go's time
// layout syntax does not recognize fractional seconds after an underscore.
func formatRedisBackupTimestamp(now time.Time) string {
	utc := now.UTC()
	return fmt.Sprintf("%s_%09d", utc.Format("20060102_150405"), utc.Nanosecond())
}

// redisBackupSourceTable validates DBBridge backup identifiers and returns
// the original Redis prefix. Accept second-resolution identifiers from older
// versions as well as current nanosecond identifiers.
func redisBackupSourceTable(backupName string) (string, bool) {
	if !strings.HasPrefix(backupName, "_bak_") {
		return "", false
	}
	remainder := strings.TrimPrefix(backupName, "_bak_")
	for _, timestampLength := range []int{len("20060102_150405_000000000"), len("20060102_150405")} {
		if len(remainder) <= timestampLength+1 {
			continue
		}
		separator := len(remainder) - timestampLength - 1
		if remainder[separator] != '_' {
			continue
		}
		source := remainder[:separator]
		timestamp := remainder[separator+1:]
		if source == "" {
			continue
		}
		baseTimestamp := timestamp
		if timestampLength == len("20060102_150405_000000000") {
			if len(timestamp) != len("20060102_150405_000000000") || timestamp[15] != '_' {
				continue
			}
			validNanoseconds := true
			for _, digit := range timestamp[16:] {
				if digit < '0' || digit > '9' {
					validNanoseconds = false
					break
				}
			}
			if !validNanoseconds {
				continue
			}
			baseTimestamp = timestamp[:15]
		}
		if baseTimestamp != "" {
			if _, err := time.Parse("20060102_150405", baseTimestamp); err == nil {
				return source, true
			}
		}
	}
	return "", false
}

func isValidRedisBackupName(backupName string) bool {
	_, ok := redisBackupSourceTable(backupName)
	return ok
}

func validateRedisRestoreNames(backupName, originalName string) error {
	source, ok := redisBackupSourceTable(backupName)
	if !ok {
		return fmt.Errorf("Redis: invalid backup prefix %q", backupName)
	}
	if originalName == "" {
		return fmt.Errorf("Redis: target prefix must not be empty")
	}
	if source != originalName {
		return fmt.Errorf("Redis: backup %q belongs to prefix %q, not target %q", backupName, source, originalName)
	}
	return nil
}

func (a *Adapter) BackupTable(ctx context.Context, tableName string) (string, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return "", err
	}
	defer finishOperation()
	return a.backupTableAt(ctx, tableName, time.Now())
}

// backupTableAt keeps the timestamp injectable so backup-name collision
// handling can be tested without relying on clock timing.
func (a *Adapter) backupTableAt(ctx context.Context, tableName string, now time.Time) (backupName string, backupErr error) {
	backupName = fmt.Sprintf("_bak_%s_%s", tableName, formatRedisBackupTimestamp(now))
	keys, err := a.scanKeys(ctx, redisPrefixScanPattern(tableName))
	if err != nil {
		return "", err
	}
	if len(keys) == 0 {
		return "", fmt.Errorf("Redis: no keys found for prefix %q; refusing to create an empty backup", tableName+":")
	}
	completed := false
	createdBackupKeys := make([]string, 0, len(keys))
	defer func() {
		if completed || len(createdBackupKeys) == 0 {
			return
		}
		// Only delete keys this attempt confirmed it created. A colliding
		// pre-existing backup must never be removed by partial-backup cleanup.
		if cleanupErr := a.cleanupRedisBackupKeys(createdBackupKeys); cleanupErr != nil {
			backupErr = fmt.Errorf("%w; cleanup %d partial backup keys failed: %v", backupErr, len(createdBackupKeys), cleanupErr)
		}
	}()
	for _, oldKey := range keys {
		newKey := backupName + ":" + strings.TrimPrefix(oldKey, tableName+":")
		dump, expiresAt, err := snapshotRedisKey(ctx, a.clientHandle(), oldKey)
		if err != nil {
			return "", fmt.Errorf("Redis: snapshot key %q failed: %w", oldKey, err)
		}
		var ttl time.Duration
		if !expiresAt.IsZero() {
			ttl = time.Until(expiresAt)
			if ttl < time.Millisecond {
				return "", fmt.Errorf("Redis: key %q expired while preparing backup", oldKey)
			}
		}
		if err := a.clientHandle().Restore(ctx, newKey, ttl, dump).Err(); err != nil {
			return "", fmt.Errorf("Redis: backup key %q failed: %w", newKey, err)
		}
		createdBackupKeys = append(createdBackupKeys, newKey)
	}
	if err := a.verifyRedisBackupSnapshot(ctx, tableName, backupName, keys); err != nil {
		return "", fmt.Errorf("Redis: source prefix %q changed while backup %q was being created: %w", tableName, backupName, err)
	}
	completed = true
	return backupName, nil
}

const redisBackupSnapshotVerifyScript = `
local sourceDump = redis.call("DUMP", KEYS[1])
local backupDump = redis.call("DUMP", KEYS[2])
if not sourceDump or not backupDump or sourceDump ~= backupDump then
  return 0
end
local sourceTTL = redis.call("PTTL", KEYS[1])
local backupTTL = redis.call("PTTL", KEYS[2])
if sourceTTL == -1 then
  return backupTTL == -1 and 1 or 0
end
if sourceTTL <= 0 or backupTTL <= 0 then
  return 0
end
-- RESTORE intentionally shortens TTL by request latency; tolerate up to
-- one second of conservative drift while rejecting meaningful TTL changes.
if math.abs(sourceTTL - backupTTL) > 1000 then
  return 0
end
return 1
`

// verifyRedisBackupSnapshot detects key additions, removals, value changes and
// material TTL changes that occur while a backup is being copied. Redis does
// not provide an atomic multi-key snapshot through this workflow, so this is
// an optimistic consistency check rather than a point-in-time snapshot.
func (a *Adapter) verifyRedisBackupSnapshot(ctx context.Context, sourcePrefix, backupPrefix string, sourceKeys []string) error {
	currentKeys, err := a.scanKeys(ctx, redisPrefixScanPattern(sourcePrefix))
	if err != nil {
		return fmt.Errorf("re-scan source keys: %w", err)
	}
	if len(currentKeys) != len(sourceKeys) {
		return fmt.Errorf("source key count changed from %d to %d", len(sourceKeys), len(currentKeys))
	}
	initial := make(map[string]struct{}, len(sourceKeys))
	for _, key := range sourceKeys {
		initial[key] = struct{}{}
	}
	for _, key := range currentKeys {
		if _, exists := initial[key]; !exists {
			return fmt.Errorf("source key %q appeared during backup", key)
		}
	}
	for _, sourceKey := range sourceKeys {
		backupKey := backupPrefix + ":" + strings.TrimPrefix(sourceKey, sourcePrefix+":")
		matches, err := a.clientHandle().Eval(ctx, redisBackupSnapshotVerifyScript, []string{sourceKey, backupKey}).Int()
		if err != nil {
			return fmt.Errorf("verify source key %q against backup key %q: %w", sourceKey, backupKey, err)
		}
		if matches != 1 {
			return fmt.Errorf("source key %q changed or expired during backup", sourceKey)
		}
	}
	return nil
}

// cleanupRedisBackupKeys removes only keys created by the current backup attempt,
// using bounded requests and a deadline independent of the caller's cancellation.
func (a *Adapter) cleanupRedisBackupKeys(keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for start := 0; start < len(keys); start += redisBackupDeleteBatchSize {
		end := start + redisBackupDeleteBatchSize
		if end > len(keys) {
			end = len(keys)
		}
		if err := a.clientHandle().Del(ctx, keys[start:end]...).Err(); err != nil {
			return fmt.Errorf("delete partial backup keys %d-%d: %w", start, end, err)
		}
	}
	return nil
}

// newRedisRestoreStagingPrefix returns an unpredictable namespace for one restore attempt.
func newRedisRestoreStagingPrefix() (string, error) {
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", fmt.Errorf("Redis: generate restore staging identifier failed: %w", err)
	}
	return "_dbbridge_restore_" + hex.EncodeToString(token[:]), nil
}

// cleanupRedisStagingKeys bounds best-effort cleanup independently of request cancellation.
func (a *Adapter) cleanupRedisStagingKeys(keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return a.clientHandle().Del(cleanupCtx, keys...).Err()
}
func (a *Adapter) RestoreFromBackup(ctx context.Context, backupName, originalName string) error {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return err
	}
	defer finishOperation()
	stagingPrefix, err := newRedisRestoreStagingPrefix()
	if err != nil {
		return err
	}
	return a.restoreFromBackupWithPrefix(ctx, backupName, originalName, stagingPrefix)
}

// restoreFromBackupWithPrefix exposes deterministic staging names to integration
// tests while keeping the public restore path collision-resistant.
func (a *Adapter) restoreFromBackupWithPrefix(ctx context.Context, backupName, originalName, stagingPrefix string) error {
	if err := validateRedisRestoreNames(backupName, originalName); err != nil {
		return err
	}
	if backupName == originalName || strings.HasPrefix(backupName, originalName+":") || strings.HasPrefix(originalName, backupName+":") {
		return fmt.Errorf("Redis: backup prefix %q overlaps target prefix %q", backupName, originalName)
	}
	// Stream each backup payload directly into a private staging key. Only
	// metadata and digests remain in Go memory until atomic promotion.
	entries, stagingKeys, err := a.stageBackupEntries(ctx, backupName, originalName, stagingPrefix)
	if err != nil {
		return err
	}

	// Snapshot the current target keys. Lua rechecks these exact payloads before
	// promotion, preventing concurrent writers from being silently overwritten.
	targetKeys, err := a.scanKeysLimited(ctx, redisPrefixScanPattern(originalName), redisRestoreMaxKeys)
	if err != nil {
		if cleanupErr := a.cleanupRedisStagingKeys(stagingKeys); cleanupErr != nil {
			return fmt.Errorf("Redis: scan target keys before restore failed; live keys were not changed: %w (staging cleanup failed: %v)", err, cleanupErr)
		}
		return fmt.Errorf("Redis: scan target keys before restore failed; live keys were not changed: %w", err)
	}
	targetSnapshots := make(map[string]redisKeyStateSnapshot, len(targetKeys))
	for _, key := range targetKeys {
		snapshot, snapshotErr := snapshotRedisKeyState(ctx, a.clientHandle(), key)
		if snapshotErr != nil {
			if cleanupErr := a.cleanupRedisStagingKeys(stagingKeys); cleanupErr != nil {
				return fmt.Errorf("Redis: snapshot target key %q before restore failed: %w (staging cleanup failed: %v)", key, snapshotErr, cleanupErr)
			}
			return fmt.Errorf("Redis: snapshot target key %q before restore failed: %w", key, snapshotErr)
		}
		if snapshot.expiresAtUnix == -2 {
			continue // The key expired between SCAN and its atomic snapshot.
		}
		snapshot.dump = redisDumpSHA1(snapshot.dump)
		targetSnapshots[key] = snapshot
	}
	wanted := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		wanted[entry.targetKey] = struct{}{}
	}
	var stale []string
	for key := range targetSnapshots {
		if _, ok := wanted[key]; !ok {
			stale = append(stale, key)
		}
	}
	sort.Strings(stale)
	if err := validateRedisRestorePromotionSize(len(entries), len(stale)); err != nil {
		if cleanupErr := a.cleanupRedisStagingKeys(stagingKeys); cleanupErr != nil {
			return fmt.Errorf("%w (staging cleanup failed: %v)", err, cleanupErr)
		}
		return err
	}

	// Every desired target is checked too, including keys absent during SCAN:
	// if another client creates one before promotion, the restore is rejected.
	backupKeys := make([]string, 0, len(entries))
	keys := make([]string, 0, len(entries)*2+len(stale)+len(entries))
	args := []any{len(entries), len(stale), len(entries)}
	for _, entry := range entries {
		keys = append(keys, entry.stagingKey, entry.targetKey)
		args = append(args, entry.ttl.Milliseconds())
	}
	for _, entry := range entries {
		snapshot, exists := targetSnapshots[entry.targetKey]
		if !exists {
			args = append(args, "", int64(-2))
		} else {
			args = append(args, snapshot.dump, snapshot.expiresAtUnix)
		}
		backupKeys = append(backupKeys, entry.backupKey)
	}
	for _, key := range stale {
		snapshot := targetSnapshots[key]
		args = append(args, snapshot.dump, snapshot.expiresAtUnix)
	}
	for _, entry := range entries {
		// readBackupEntries captured DUMP and absolute expiration atomically.
		// Lua rejects a backup changed or had its TTL altered after snapshot.
		args = append(args, entry.dumpHash, entry.expiresAtUnix)
	}
	keys = append(keys, stale...)
	keys = append(keys, backupKeys...)
	if err := a.clientHandle().Eval(ctx, redisPromoteRestoreScript, keys, args...).Err(); err != nil {
		if cleanupErr := a.cleanupRedisStagingKeys(stagingKeys); cleanupErr != nil {
			return fmt.Errorf("Redis: promote staged restore %q to %q failed; backup keys were retained when promotion did not complete: %w (staging cleanup failed: %v)", backupName, originalName, err, cleanupErr)
		}
		return fmt.Errorf("Redis: promote staged restore %q to %q failed; backup keys were retained when promotion did not complete: %w", backupName, originalName, err)
	}
	return nil
}

const redisBackupDeleteBatchSize = 500

func (a *Adapter) DropBackup(ctx context.Context, backupName string) error {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return err
	}
	defer finishOperation()
	if !isValidRedisBackupName(backupName) {
		return fmt.Errorf("Redis: refusing to drop non-backup prefix %q", backupName)
	}

	// Keep memory and individual Redis requests bounded even when a backup
	// contains millions of keys. Repeat complete SCAN passes until one finds
	// no keys: deleting during SCAN can otherwise cause keys to be skipped
	// when Redis rehashes or shrinks its keyspace.
	pattern := redisPrefixScanPattern(backupName)
	deleted := 0
	for {
		cursor := uint64(0)
		foundInPass := 0
		batch := make([]string, 0, redisBackupDeleteBatchSize)
		flush := func() error {
			if len(batch) == 0 {
				return nil
			}
			if err := a.clientHandle().Del(ctx, batch...).Err(); err != nil {
				return fmt.Errorf("Redis: delete backup %q failed after %d keys were submitted: %w", backupName, deleted, err)
			}
			deleted += len(batch)
			batch = batch[:0]
			return nil
		}
		for {
			keys, nextCursor, err := a.clientHandle().Scan(ctx, cursor, pattern, 1000).Result()
			if err != nil {
				return fmt.Errorf("Redis: scan backup %q for deletion failed after %d keys were deleted: %w", backupName, deleted, err)
			}
			foundInPass += len(keys)
			for _, key := range keys {
				batch = append(batch, key)
				if len(batch) == redisBackupDeleteBatchSize {
					if err := flush(); err != nil {
						return err
					}
				}
			}
			cursor = nextCursor
			if cursor == 0 {
				break
			}
		}
		if err := flush(); err != nil {
			return err
		}
		if foundInPass == 0 {
			return nil
		}
	}
}
func (a *Adapter) GenerateCreateTableDDL(table types.TableSchema) (string, error) {
	return fmt.Sprintf("-- Redis: 键值存储无需建表 DDL（前缀 %s）", table.Name), nil
}

func (a *Adapter) GenerateDropTableDDL(tableName string) (string, error) {
	return fmt.Sprintf("-- Redis: 删除前缀 %s:* 的所有键", tableName), nil
}

// redisPageBounds computes a safe slice range for offset pagination.
func redisPageBounds(total, offset, limit int) (int, int, error) {
	if offset < 0 {
		return 0, 0, fmt.Errorf("Redis: offset must not be negative: %d", offset)
	}
	if limit <= 0 || offset >= total {
		return min(offset, total), min(offset, total), nil
	}
	end := total
	if limit < total-offset {
		end = offset + limit
	}
	return offset, end, nil
}

// readKeyValue fetches a Redis key's type and complete value. Read failures must
// be surfaced to callers so migrations never silently copy incomplete values.
func (a *Adapter) readKeyValue(ctx context.Context, key string) (string, string, error) {
	keyType, err := a.clientHandle().Type(ctx, key).Result()
	if err != nil {
		return "", "", err
	}

	var raw any
	switch keyType {
	case "string":
		raw, err = a.clientHandle().Get(ctx, key).Result()
	case "hash":
		raw, err = a.clientHandle().HGetAll(ctx, key).Result()
	case "list":
		raw, err = a.clientHandle().LRange(ctx, key, 0, -1).Result()
	case "set":
		raw, err = a.clientHandle().SMembers(ctx, key).Result()
	case "zset":
		raw, err = a.clientHandle().ZRangeWithScores(ctx, key, 0, -1).Result()
	default:
		return keyType, fmt.Sprintf("(type: %s)", keyType), nil
	}
	if err != nil {
		return keyType, "", err
	}
	value, err := encodeRedisValue(keyType, raw)
	if err != nil {
		return keyType, "", err
	}
	return keyType, value, nil
}

// encodeRedisValue preserves Redis collection structure as JSON and rejects
// unsupported runtime values rather than silently producing partial output.
func encodeRedisValue(keyType string, raw any) (string, error) {
	if keyType == "string" {
		value, ok := raw.(string)
		if !ok {
			return "", fmt.Errorf("unexpected string value type %T", raw)
		}
		return value, nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return "", fmt.Errorf("encode %s value: %w", keyType, err)
	}
	return string(encoded), nil
}

func (a *Adapter) ReadData(ctx context.Context, tableName string, offset, limit int) ([]types.Row, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return nil, err
	}
	defer finishOperation()
	// Match SQL pagination semantics for invalid/empty ranges before scanning Redis.
	if offset < 0 {
		return nil, fmt.Errorf("Redis: offset must not be negative: %d", offset)
	}
	if limit <= 0 {
		return nil, nil
	}

	// Redis SCAN 不保证顺序且可能返回重复 key，offset 分页会漏行/重复。
	// 一次性读取全部 key（Redis 是内存库，性能可接受），由调用方按 limit 截取。
	pattern := redisPrefixScanPattern(tableName)
	iter := a.clientHandle().Scan(ctx, 0, pattern, 1000).Iterator()
	var allKeys []string
	seen := map[string]bool{}
	for iter.Next(ctx) {
		key := iter.Val()
		if seen[key] {
			continue
		}
		seen[key] = true
		allKeys = append(allKeys, key)
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("Redis: 扫描数据失败: %w", err)
	}

	start, end, err := redisPageBounds(len(allKeys), offset, limit)
	if err != nil {
		return nil, err
	}
	if start == end {
		return nil, nil
	}
	keys := allKeys[start:end]

	var result []types.Row
	for _, key := range keys {
		keyType, value, err := a.readKeyValue(ctx, key)
		if err != nil {
			return result, fmt.Errorf("Redis: read key %q: %w", key, err)
		}
		result = append(result, types.Row{
			"key":   key,
			"type":  string(keyType),
			"value": value,
		})
	}
	if err := iter.Err(); err != nil {
		return result, fmt.Errorf("Redis: 扫描数据失败: %w", err)
	}
	return result, nil
}

func (a *Adapter) ReadDataKeyset(ctx context.Context, tableName, keyColumn string, lastKey any, limit int) ([]types.Row, error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return nil, err
	}
	defer finishOperation()
	if limit <= 0 {
		return nil, nil
	}
	// Redis key 无确定性顺序，先排序再做 keyset 分页
	pattern := redisPrefixScanPattern(tableName)
	iter := a.clientHandle().Scan(ctx, 0, pattern, 1000).Iterator()
	var allKeys []string
	seen := map[string]bool{}
	for iter.Next(ctx) {
		key := iter.Val()
		if seen[key] {
			continue
		}
		seen[key] = true
		allKeys = append(allKeys, key)
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("Redis: 扫描数据失败: %w", err)
	}

	// 按字典序排序，确保 keyset 分页的确定性
	sort.Strings(allKeys)

	// 游标分页：只返回 key > lastKey 的数据
	var keys []string
	for _, key := range allKeys {
		if lastKey != nil {
			if lk, ok := lastKey.(string); ok && key <= lk {
				continue
			}
		}
		keys = append(keys, key)
	}

	// 按 limit 截取
	if limit > 0 && len(keys) > limit {
		keys = keys[:limit]
	}

	var result []types.Row
	for _, key := range keys {
		keyType, value, err := a.readKeyValue(ctx, key)
		if err != nil {
			return result, fmt.Errorf("Redis: read key %q: %w", key, err)
		}
		result = append(result, types.Row{
			"key":   key,
			"type":  string(keyType),
			"value": value,
		})
	}
	return result, nil
}

const redisWritePipelineBatchSize = 500

func redisStoppedWriteError(err error, processed, total int) error {
	if err == nil || processed <= 0 {
		return err
	}
	var partial *types.PartialWriteError
	if errors.As(err, &partial) {
		return err
	}
	return &types.PartialWriteError{
		CommittedRows:    int64(processed),
		NotAttemptedRows: int64(total - processed),
		TotalRows:        int64(total),
		Err:              err,
	}
}

func redisPipelinePartialWriteError(commands []redis.Cmder, commandRows []int, execErr error, processed, total int) *types.PartialWriteError {
	committed := int64(0)
	uncertain := int64(0)
	var commandErrors []error
	for i, command := range commands {
		if command.Err() == nil {
			committed++
			continue
		}
		// A pipeline transport/EXEC error does not prove whether an individual
		// command reached Redis. Treat errored commands conservatively as uncertain.
		uncertain++
		rowNumber := i + 1
		if i < len(commandRows) {
			rowNumber = commandRows[i]
		}
		commandErrors = append(commandErrors, fmt.Errorf("输入第 %d 行: %w", rowNumber, command.Err()))
	}
	if execErr == nil && uncertain == 0 {
		return nil
	}
	cause := errors.Join(append([]error{execErr}, commandErrors...)...)
	firstRow, lastRow := 0, 0
	if len(commandRows) > 0 {
		firstRow, lastRow = commandRows[0], commandRows[len(commandRows)-1]
	}
	return &types.PartialWriteError{
		CommittedRows:    int64(processed) + committed,
		UncertainRows:    uncertain,
		NotAttemptedRows: int64(total) - int64(processed) - int64(len(commands)),
		TotalRows:        int64(total),
		Err:              fmt.Errorf("Redis: pipeline 批次输入行范围 %d-%d 执行失败: %w", firstRow, lastRow, cause),
	}
}

func (a *Adapter) WriteData(ctx context.Context, tableName string, columns []string, rows []types.Row) (writeErr error) {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return err
	}
	defer finishOperation()
	if len(rows) == 0 {
		return nil
	}
	pipe := a.clientHandle().Pipeline()
	commands := make([]redis.Cmder, 0, redisWritePipelineBatchSize)
	commandRows := make([]int, 0, redisWritePipelineBatchSize)
	processed := 0
	defer func() {
		writeErr = redisStoppedWriteError(writeErr, processed, len(rows))
	}()

	flush := func() error {
		if len(commands) == 0 {
			return nil
		}
		_, execErr := pipe.Exec(ctx)
		if partialErr := redisPipelinePartialWriteError(commands, commandRows, execErr, processed, len(rows)); partialErr != nil {
			return partialErr
		}
		processed += len(commands)
		commands = commands[:0]
		commandRows = commandRows[:0]
		pipe = a.clientHandle().Pipeline()
		return nil
	}

	for rowIndex, row := range rows {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("Redis: 写入已取消（已提交 %d 条命令，输入共 %d 行）: %w", processed, len(rows), err)
		}
		key, ok := row["key"].(string)
		if !ok || key == "" {
			return fmt.Errorf("Redis: 输入第 %d 行缺少有效 key，拒绝跳过数据行", rowIndex+1)
		}
		parts := strings.SplitN(key, ":", 2)
		if len(parts) > 1 {
			key = tableName + ":" + parts[1]
		} else {
			key = tableName + ":" + key
		}
		value, ok := row["value"].(string)
		if !ok {
			return fmt.Errorf("Redis: 输入第 %d 行 value 不是字符串，拒绝写入空值", rowIndex+1)
		}
		keyType, ok := row["type"].(string)
		if !ok {
			return fmt.Errorf("Redis: 输入第 %d 行缺少有效 key type", rowIndex+1)
		}
		var command redis.Cmder
		switch keyType {
		case "string":
			command = pipe.Set(ctx, key, value, 0)
		case "hash":
			var fields map[string]string
			if err := json.Unmarshal([]byte(value), &fields); err != nil {
				return fmt.Errorf("Redis: 输入第 %d 行 hash 值不是有效 JSON 对象: %w", rowIndex+1, err)
			}
			if len(fields) == 0 {
				return fmt.Errorf("Redis: 输入第 %d 行 hash 值为空，拒绝写入空 hash", rowIndex+1)
			}
			fieldNames := make([]string, 0, len(fields))
			for field := range fields {
				fieldNames = append(fieldNames, field)
			}
			sort.Strings(fieldNames)
			args := make([]any, 0, len(fields)*2)
			for _, field := range fieldNames {
				args = append(args, field, fields[field])
			}
			command = pipe.HSet(ctx, key, args...)
		case "list":
			var values []string
			if err := json.Unmarshal([]byte(value), &values); err != nil {
				return fmt.Errorf("Redis: 输入第 %d 行 list 值不是有效 JSON 数组: %w", rowIndex+1, err)
			}
			if len(values) == 0 {
				return fmt.Errorf("Redis: 输入第 %d 行 list 值为空，拒绝写入空 list", rowIndex+1)
			}
			args := make([]any, len(values))
			for j, item := range values {
				args[j] = item
			}
			command = pipe.RPush(ctx, key, args...)
		case "set":
			var values []string
			if err := json.Unmarshal([]byte(value), &values); err != nil {
				return fmt.Errorf("Redis: 输入第 %d 行 set 值不是有效 JSON 数组: %w", rowIndex+1, err)
			}
			if len(values) == 0 {
				return fmt.Errorf("Redis: 输入第 %d 行 set 值为空，拒绝写入空 set", rowIndex+1)
			}
			args := make([]any, len(values))
			for j, item := range values {
				args[j] = item
			}
			command = pipe.SAdd(ctx, key, args...)
		case "zset":
			var values []redis.Z
			if err := json.Unmarshal([]byte(value), &values); err != nil {
				return fmt.Errorf("Redis: 输入第 %d 行 zset 值不是有效 JSON 数组: %w", rowIndex+1, err)
			}
			if len(values) == 0 {
				return fmt.Errorf("Redis: 输入第 %d 行 zset 值为空，拒绝写入空 zset", rowIndex+1)
			}
			command = pipe.ZAdd(ctx, key, values...)
		default:
			return fmt.Errorf("Redis: 输入第 %d 行包含不支持的 key type %q", rowIndex+1, keyType)
		}
		commands = append(commands, command)
		commandRows = append(commandRows, rowIndex+1)
		if len(commands) >= redisWritePipelineBatchSize {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("Redis: 写入已取消（已提交 %d 条命令，输入共 %d 行）: %w", processed, len(rows), err)
	}
	if err := flush(); err != nil {
		return err
	}
	return nil
}
func (a *Adapter) ExecContext(ctx context.Context, sqlText string) error {
	finishOperation, err := a.operations.Acquire()
	if err != nil {
		return err
	}
	defer finishOperation()
	// Redis 不执行 SQL，支持 Redis 命令
	cmd := a.clientHandle().Do(ctx, sqlText)
	return cmd.Err()
}

func (a *Adapter) MapType(col types.ColumnMeta) string {
	return typeconv.ToRedis(typeconv.Normalize(col.BaseType), col)
}

func (a *Adapter) GetTriggers(ctx context.Context) ([]types.TriggerMeta, error) {
	return nil, nil
}

func (a *Adapter) GetRoutines(ctx context.Context) ([]types.RoutineMeta, error) {
	return nil, nil
}

func (a *Adapter) GenerateTriggerDDL(trigger types.TriggerMeta, targetDialect types.DatabaseType) (string, error) {
	return "", fmt.Errorf("Redis: 不支持触发器")
}

func (a *Adapter) GenerateRoutineDDL(routine types.RoutineMeta, targetDialect types.DatabaseType) (string, error) {
	return "", fmt.Errorf("Redis: 不支持存储过程")
}
