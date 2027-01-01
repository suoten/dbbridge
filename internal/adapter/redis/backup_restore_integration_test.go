package redis

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestRedisBackupRestoreIntegration(t *testing.T) {
	addr := os.Getenv("DBBRIDGE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set DBBRIDGE_TEST_REDIS_ADDR to run the Redis server integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	client := redis.NewClient(&redis.Options{Addr: addr})
	defer client.Close()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("connect to Redis: %v", err)
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("flush isolated test database: %v", err)
	}
	defer client.FlushDB(context.Background())

	adapter := &Adapter{client: client}

	adapter.operations.EndTransition(true)
	if err := client.Set(ctx, "orders:1", "before", 90*time.Second).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.HSet(ctx, "orders:profile", "name", "Ada", "role", "admin").Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, "orders:persistent", "keep-forever", 0).Err(); err != nil {
		t.Fatal(err)
	}

	backupName, err := adapter.BackupTable(ctx, "orders")
	if err != nil {
		t.Fatalf("backup orders: %v", err)
	}
	if err := client.Set(ctx, "orders:1", "after", 5*time.Second).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.HSet(ctx, "orders:profile", "name", "Grace").Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, "orders:created-after-backup", "remove-me", 0).Err(); err != nil {
		t.Fatal(err)
	}

	if err := adapter.RestoreFromBackup(ctx, backupName, "orders"); err != nil {
		t.Fatalf("restore orders: %v", err)
	}
	if got, err := client.Get(ctx, "orders:1").Result(); err != nil || got != "before" {
		t.Fatalf("restored string = %q, err=%v; want before", got, err)
	}
	if got, err := client.HGet(ctx, "orders:profile", "name").Result(); err != nil || got != "Ada" {
		t.Fatalf("restored hash field = %q, err=%v; want Ada", got, err)
	}
	if got, err := client.Get(ctx, "orders:persistent").Result(); err != nil || got != "keep-forever" {
		t.Fatalf("restored persistent key = %q, err=%v", got, err)
	}
	if exists, err := client.Exists(ctx, "orders:created-after-backup").Result(); err != nil || exists != 0 {
		t.Fatalf("stale key should be removed after restore: exists=%d err=%v", exists, err)
	}
	if ttl, err := client.PTTL(ctx, "orders:1").Result(); err != nil || ttl <= 0 || ttl > 90*time.Second {
		t.Fatalf("restored key TTL = %s, err=%v; want a positive TTL <= 90s", ttl, err)
	}
	if ttl, err := client.PTTL(ctx, "orders:persistent").Result(); err != nil || ttl != -1*time.Nanosecond {
		t.Fatalf("persistent key TTL = %s, err=%v; want -1ms", ttl, err)
	}
	if exists, err := client.Exists(ctx, backupName+":1", backupName+":profile", backupName+":persistent").Result(); err != nil || exists != 0 {
		t.Fatalf("backup keys should be removed after successful restore: exists=%d err=%v", exists, err)
	}
}

func TestRedisBackupSnapshotCapturesValueAndTTL(t *testing.T) {
	addr := os.Getenv("DBBRIDGE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set DBBRIDGE_TEST_REDIS_ADDR to run the Redis server integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: addr})
	defer client.Close()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("connect to Redis: %v", err)
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	defer client.FlushDB(context.Background())

	if err := client.Set(ctx, "snapshot:expiring", "snapshot-value", 45*time.Second).Err(); err != nil {
		t.Fatal(err)
	}
	dump, expiresAt, err := snapshotRedisKey(ctx, client, "snapshot:expiring")
	if err != nil {
		t.Fatalf("snapshot expiring key: %v", err)
	}
	if dump == "" || expiresAt.IsZero() {
		t.Fatalf("expiring snapshot must include payload and absolute expiration: dump=%t expiresAt=%v", dump != "", expiresAt)
	}
	if remaining := time.Until(expiresAt); remaining <= 0 || remaining > 45*time.Second {
		t.Fatalf("snapshot expiration remaining = %s; want (0, 45s]", remaining)
	}

	if err := client.Set(ctx, "snapshot:persistent", "persistent-value", 0).Err(); err != nil {
		t.Fatal(err)
	}
	dump, expiresAt, err = snapshotRedisKey(ctx, client, "snapshot:persistent")
	if err != nil {
		t.Fatalf("snapshot persistent key: %v", err)
	}
	if dump == "" || !expiresAt.IsZero() {
		t.Fatalf("persistent snapshot must have payload and no expiration: dump=%t expiresAt=%v", dump != "", expiresAt)
	}
}

func TestRedisDropBackupRejectsBusinessPrefix(t *testing.T) {
	addr := os.Getenv("DBBRIDGE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set DBBRIDGE_TEST_REDIS_ADDR to run the Redis server integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: addr})
	defer client.Close()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("connect to Redis: %v", err)
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	defer client.FlushDB(context.Background())

	if err := client.Set(ctx, "orders:1", "business-data", 0).Err(); err != nil {
		t.Fatal(err)
	}
	adapter := &Adapter{client: client}
	adapter.operations.EndTransition(true)
	if err := adapter.DropBackup(ctx, "orders"); err == nil {
		t.Fatal("DropBackup must reject an ordinary business prefix")
	}
	if got, err := client.Get(ctx, "orders:1").Result(); err != nil || got != "business-data" {
		t.Fatalf("business key changed after rejected backup deletion: value=%q err=%v", got, err)
	}
	if err := adapter.RestoreFromBackup(ctx, "orders", "orders"); err == nil {
		t.Fatal("RestoreFromBackup must reject an ordinary prefix as a backup")
	}
	if got, err := client.Get(ctx, "orders:1").Result(); err != nil || got != "business-data" {
		t.Fatalf("business key changed after rejected restore: value=%q err=%v", got, err)
	}
}

func TestRedisRestorePromotionPreflightDoesNotMutateTargets(t *testing.T) {
	addr := os.Getenv("DBBRIDGE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set DBBRIDGE_TEST_REDIS_ADDR to run the Redis server integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: addr})
	defer client.Close()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("connect to Redis: %v", err)
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	defer client.FlushDB(context.Background())

	if err := client.Set(ctx, "orders:1", "keep-live-value", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, "backup:1", "keep-backup-value", 0).Err(); err != nil {
		t.Fatal(err)
	}
	err := client.Eval(ctx, redisPromoteRestoreScript,
		[]string{"missing:staging", "orders:1", "backup:1"},
		1, 0, 1, 0,
	).Err()
	if err == nil {
		t.Fatal("promotion should reject a missing staging key")
	}
	if got, err := client.Get(ctx, "orders:1").Result(); err != nil || got != "keep-live-value" {
		t.Fatalf("live target changed after failed preflight: value=%q err=%v", got, err)
	}
	if got, err := client.Get(ctx, "backup:1").Result(); err != nil || got != "keep-backup-value" {
		t.Fatalf("backup changed after failed preflight: value=%q err=%v", got, err)
	}
}

func TestRedisBackupCollisionPreservesExistingBackup(t *testing.T) {
	addr := os.Getenv("DBBRIDGE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set DBBRIDGE_TEST_REDIS_ADDR to run the Redis server integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: addr})
	defer client.Close()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("connect to Redis: %v", err)
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	defer client.FlushDB(context.Background())

	if err := client.Set(ctx, "orders:1", "source-value", 0).Err(); err != nil {
		t.Fatal(err)
	}
	fixedTime := time.Date(2026, time.December, 29, 2, 11, 12, 123456789, time.UTC)
	backupName := "_bak_orders_" + formatRedisBackupTimestamp(fixedTime)
	if err := client.Set(ctx, backupName+":1", "existing-backup-value", 0).Err(); err != nil {
		t.Fatal(err)
	}
	adapter := &Adapter{client: client}
	adapter.operations.EndTransition(true)
	if _, err := adapter.backupTableAt(ctx, "orders", fixedTime); err == nil {
		t.Fatal("backup name collision should be rejected")
	}
	if got, err := client.Get(ctx, backupName+":1").Result(); err != nil || got != "existing-backup-value" {
		t.Fatalf("pre-existing backup was modified or removed: value=%q err=%v", got, err)
	}
	if got, err := client.Get(ctx, "orders:1").Result(); err != nil || got != "source-value" {
		t.Fatalf("source key changed after backup collision: value=%q err=%v", got, err)
	}
}

func TestRedisRestoreStagingCollisionPreservesExistingKey(t *testing.T) {
	addr := os.Getenv("DBBRIDGE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set DBBRIDGE_TEST_REDIS_ADDR to run the Redis server integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: addr})
	defer client.Close()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("connect to Redis: %v", err)
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	defer client.FlushDB(context.Background())

	if err := client.Set(ctx, "orders:1", "backup-value", 0).Err(); err != nil {
		t.Fatal(err)
	}
	adapter := &Adapter{client: client}
	adapter.operations.EndTransition(true)
	backupName, err := adapter.BackupTable(ctx, "orders")
	if err != nil {
		t.Fatalf("create backup: %v", err)
	}
	if err := client.Set(ctx, "orders:1", "live-value", 0).Err(); err != nil {
		t.Fatal(err)
	}
	stagingKey := "_dbbridge_restore_collision:1"
	if err := client.Set(ctx, stagingKey, "pre-existing-staging-value", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := adapter.restoreFromBackupWithPrefix(ctx, backupName, "orders", "_dbbridge_restore_collision"); err == nil {
		t.Fatal("staging key collision should reject restore")
	}
	if got, err := client.Get(ctx, stagingKey).Result(); err != nil || got != "pre-existing-staging-value" {
		t.Fatalf("pre-existing staging key was modified or removed: value=%q err=%v", got, err)
	}
	if got, err := client.Get(ctx, "orders:1").Result(); err != nil || got != "live-value" {
		t.Fatalf("live target changed after staging collision: value=%q err=%v", got, err)
	}
	if exists, err := client.Exists(ctx, backupName+":1").Result(); err != nil || exists != 1 {
		t.Fatalf("backup should remain available after staging collision: exists=%d err=%v", exists, err)
	}
}

func TestRedisRestorePromotionRejectsConcurrentTargetMutation(t *testing.T) {
	addr := os.Getenv("DBBRIDGE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set DBBRIDGE_TEST_REDIS_ADDR to run the Redis server integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: addr})
	defer client.Close()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("connect to Redis: %v", err)
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	defer client.FlushDB(context.Background())

	for _, scenario := range []string{"target", "backup"} {
		t.Run(scenario, func(t *testing.T) {
			_ = client.FlushDB(ctx).Err()
			if err := client.Set(ctx, "orders:1", "before", 0).Err(); err != nil {
				t.Fatal(err)
			}
			if err := client.Set(ctx, "backup:1", "backup-before", 0).Err(); err != nil {
				t.Fatal(err)
			}
			if err := client.Set(ctx, "stage:1", "restored", 0).Err(); err != nil {
				t.Fatal(err)
			}
			targetSnapshot, err := snapshotRedisKeyState(ctx, client, "orders:1")
			if err != nil {
				t.Fatal(err)
			}
			backupSnapshot, err := snapshotRedisKeyState(ctx, client, "backup:1")
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "target" {
				if err := client.Set(ctx, "orders:1", "concurrent-write", 0).Err(); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := client.Set(ctx, "backup:1", "concurrent-backup-change", 0).Err(); err != nil {
					t.Fatal(err)
				}
			}

			err = client.Eval(ctx, redisPromoteRestoreScript,
				[]string{"stage:1", "orders:1", "backup:1"},
				1, 0, 1, 0,
				redisDumpSHA1(targetSnapshot.dump), targetSnapshot.expiresAtUnix,
				redisDumpSHA1(backupSnapshot.dump), backupSnapshot.expiresAtUnix,
			).Err()
			if err == nil {
				t.Fatal("promotion must reject a changed target or backup snapshot")
			}
			wantTarget := "before"
			if scenario == "target" {
				wantTarget = "concurrent-write"
			}
			if got, getErr := client.Get(ctx, "orders:1").Result(); getErr != nil || got != wantTarget {
				t.Fatalf("target changed unexpectedly after rejected promotion: value=%q err=%v want=%q", got, getErr, wantTarget)
			}
			wantBackup := "backup-before"
			if scenario == "backup" {
				wantBackup = "concurrent-backup-change"
			}
			if got, getErr := client.Get(ctx, "backup:1").Result(); getErr != nil || got != wantBackup {
				t.Fatalf("backup changed unexpectedly after rejected promotion: value=%q err=%v want=%q", got, getErr, wantBackup)
			}
			if got, getErr := client.Get(ctx, "stage:1").Result(); getErr != nil || got != "restored" {
				t.Fatalf("staging key should remain after rejected promotion: value=%q err=%v", got, getErr)
			}
		})
	}
}

func TestRedisRestorePromotionRejectsConcurrentTTLMutation(t *testing.T) {
	addr := os.Getenv("DBBRIDGE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set DBBRIDGE_TEST_REDIS_ADDR to run the Redis server integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: addr})
	defer client.Close()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("connect to Redis: %v", err)
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	defer client.FlushDB(context.Background())

	scenarios := []struct {
		name       string
		mutatedKey string
		initialTTL time.Duration
		mutation   string
	}{
		{name: "target gains expiration", mutatedKey: "target", mutation: "expire"},
		{name: "target expiration changes", mutatedKey: "target", initialTTL: 90 * time.Second, mutation: "expire"},
		{name: "target expiration removed", mutatedKey: "target", initialTTL: 90 * time.Second, mutation: "persist"},
		{name: "backup gains expiration", mutatedKey: "backup", mutation: "expire"},
		{name: "backup expiration changes", mutatedKey: "backup", initialTTL: 90 * time.Second, mutation: "expire"},
		{name: "backup expiration removed", mutatedKey: "backup", initialTTL: 90 * time.Second, mutation: "persist"},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			if err := client.FlushDB(ctx).Err(); err != nil {
				t.Fatal(err)
			}
			targetTTL, backupTTL := time.Duration(0), time.Duration(0)
			if scenario.mutatedKey == "target" {
				targetTTL = scenario.initialTTL
			} else {
				backupTTL = scenario.initialTTL
			}
			if err := client.Set(ctx, "orders:1", "target-value", targetTTL).Err(); err != nil {
				t.Fatal(err)
			}
			if err := client.Set(ctx, "backup:1", "backup-value", backupTTL).Err(); err != nil {
				t.Fatal(err)
			}
			if err := client.Set(ctx, "stage:1", "restored", 0).Err(); err != nil {
				t.Fatal(err)
			}
			targetSnapshot, err := snapshotRedisKeyState(ctx, client, "orders:1")
			if err != nil {
				t.Fatal(err)
			}
			backupSnapshot, err := snapshotRedisKeyState(ctx, client, "backup:1")
			if err != nil {
				t.Fatal(err)
			}
			key := "orders:1"
			if scenario.mutatedKey == "backup" {
				key = "backup:1"
			}
			if scenario.mutation == "persist" {
				if persisted, persistErr := client.Persist(ctx, key).Result(); persistErr != nil || !persisted {
					t.Fatalf("remove key expiration: persisted=%v err=%v", persisted, persistErr)
				}
			} else {
				if err := client.PExpire(ctx, key, 30*time.Second).Err(); err != nil {
					t.Fatal(err)
				}
			}
			err = client.Eval(ctx, redisPromoteRestoreScript,
				[]string{"stage:1", "orders:1", "backup:1"},
				1, 0, 1, 0,
				redisDumpSHA1(targetSnapshot.dump), targetSnapshot.expiresAtUnix,
				redisDumpSHA1(backupSnapshot.dump), backupSnapshot.expiresAtUnix,
			).Err()
			if err == nil {
				t.Fatal("promotion must reject a changed target or backup TTL")
			}
			for _, key := range []string{"orders:1", "backup:1", "stage:1"} {
				if exists, existsErr := client.Exists(ctx, key).Result(); existsErr != nil || exists != 1 {
					t.Fatalf("key %q should remain after rejected promotion: exists=%d err=%v", key, exists, existsErr)
				}
			}
		})
	}
}

func TestRedisRestorePromotionAllowsUnchangedExpiringKeys(t *testing.T) {
	addr := os.Getenv("DBBRIDGE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set DBBRIDGE_TEST_REDIS_ADDR to run the Redis server integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: addr})
	defer client.Close()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("connect to Redis: %v", err)
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	defer client.FlushDB(context.Background())

	if err := client.Set(ctx, "orders:1", "target-value", 45*time.Second).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, "backup:1", "backup-value", 60*time.Second).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, "stage:1", "restored-value", 0).Err(); err != nil {
		t.Fatal(err)
	}
	targetSnapshot, err := snapshotRedisKeyState(ctx, client, "orders:1")
	if err != nil {
		t.Fatal(err)
	}
	backupSnapshot, err := snapshotRedisKeyState(ctx, client, "backup:1")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if err := client.Eval(ctx, redisPromoteRestoreScript,
		[]string{"stage:1", "orders:1", "backup:1"},
		1, 0, 1, 30000,
		redisDumpSHA1(targetSnapshot.dump), targetSnapshot.expiresAtUnix,
		redisDumpSHA1(backupSnapshot.dump), backupSnapshot.expiresAtUnix,
	).Err(); err != nil {
		t.Fatalf("unchanged finite TTL snapshots should permit promotion: %v", err)
	}
	if got, err := client.Get(ctx, "orders:1").Result(); err != nil || got != "restored-value" {
		t.Fatalf("promoted target = %q, err=%v; want restored-value", got, err)
	}
	if exists, err := client.Exists(ctx, "backup:1").Result(); err != nil || exists != 0 {
		t.Fatalf("backup key should be removed after promotion: exists=%d err=%v", exists, err)
	}
	if ttl, err := client.PTTL(ctx, "orders:1").Result(); err != nil || ttl <= 0 || ttl > 30*time.Second {
		t.Fatalf("promoted target TTL = %s, err=%v; want (0, 30s]", ttl, err)
	}
}

func TestRedisDropBackupDeletesLargeBackupInBatches(t *testing.T) {
	addr := os.Getenv("DBBRIDGE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set DBBRIDGE_TEST_REDIS_ADDR to run the Redis server integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: addr})
	defer client.Close()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("connect to Redis: %v", err)
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	defer client.FlushDB(context.Background())

	const backupName = "_bak_orders_20261230_021112_123456789"
	pipe := client.Pipeline()
	for i := 0; i < redisBackupDeleteBatchSize*2+37; i++ {
		pipe.Set(ctx, fmt.Sprintf("%s:item:%d", backupName, i), "payload", 0)
	}
	pipe.Set(ctx, "orders:item:1", "live", 0)
	pipe.Set(ctx, "other:item:1", "unrelated", 0)
	if _, err := pipe.Exec(ctx); err != nil {
		t.Fatalf("populate backup keys: %v", err)
	}

	adapter := &Adapter{client: client}

	adapter.operations.EndTransition(true)
	if err := adapter.DropBackup(ctx, backupName); err != nil {
		t.Fatalf("drop large backup: %v", err)
	}
	remaining, cursor, err := client.Scan(ctx, 0, backupName+":*", 1000).Result()
	if err != nil {
		t.Fatalf("scan for remaining backup keys: %v", err)
	}
	remainingCount := len(remaining)
	for cursor != 0 {
		page, next, scanErr := client.Scan(ctx, cursor, backupName+":*", 1000).Result()
		if scanErr != nil {
			t.Fatalf("continue scan for remaining backup keys: %v", scanErr)
		}
		remainingCount += len(page)
		cursor = next
	}
	if remainingCount != 0 {
		t.Fatalf("backup keys remain after deletion: count=%d", remainingCount)
	}
	for _, key := range []string{"orders:item:1", "other:item:1"} {
		if exists, err := client.Exists(ctx, key).Result(); err != nil || exists != 1 {
			t.Fatalf("unrelated key %q was removed: exists=%d err=%v", key, exists, err)
		}
	}
}

func TestRedisBackupSnapshotVerificationDetectsSourceMutation(t *testing.T) {
	addr := os.Getenv("DBBRIDGE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set DBBRIDGE_TEST_REDIS_ADDR to run the Redis server integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: addr})
	defer client.Close()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("connect to Redis: %v", err)
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	defer client.FlushDB(context.Background())

	if err := client.Set(ctx, "verify_source:item:1", "original", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.Restore(ctx, "verify_backup:item:1", 0, mustRedisDump(t, ctx, client, "verify_source:item:1")).Err(); err != nil {
		t.Fatal(err)
	}
	adapter := &Adapter{client: client}
	adapter.operations.EndTransition(true)
	keys := []string{"verify_source:item:1"}
	if err := adapter.verifyRedisBackupSnapshot(ctx, "verify_source", "verify_backup", keys); err != nil {
		t.Fatalf("unchanged source should verify: %v", err)
	}
	if err := client.Set(ctx, "verify_source:item:1", "changed", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := adapter.verifyRedisBackupSnapshot(ctx, "verify_source", "verify_backup", keys); err == nil {
		t.Fatal("changed source value must invalidate backup verification")
	}
	if err := client.Set(ctx, "verify_source:item:2", "new", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := adapter.verifyRedisBackupSnapshot(ctx, "verify_source", "verify_backup", keys); err == nil {
		t.Fatal("new source key must invalidate backup verification")
	}
	if err := client.Del(ctx, "verify_source:item:2").Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.Del(ctx, "verify_source:item:1").Err(); err != nil {
		t.Fatal(err)
	}
	if err := adapter.verifyRedisBackupSnapshot(ctx, "verify_source", "verify_backup", keys); err == nil {
		t.Fatal("removed source key must invalidate backup verification")
	}
}

func mustRedisDump(t *testing.T, ctx context.Context, client *redis.Client, key string) string {
	t.Helper()
	dump, err := client.Dump(ctx, key).Result()
	if err != nil {
		t.Fatalf("dump %q: %v", key, err)
	}
	return dump
}

func TestUniqueSortedRedisKeys(t *testing.T) {
	keys := []string{"table:c", "table:a", "table:b", "table:a", "table:c", "table:d"}
	got := uniqueSortedRedisKeys(keys)
	want := []string{"table:a", "table:b", "table:c", "table:d"}
	if len(got) != len(want) {
		t.Fatalf("uniqueSortedRedisKeys() returned %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("uniqueSortedRedisKeys() returned %v, want %v", got, want)
		}
	}
}

func TestRedisDumpSHA1(t *testing.T) {
	if got, want := redisDumpSHA1("abc"), "a9993e364706816aba3e25717850c26c9cd0d89d"; got != want {
		t.Fatalf("redisDumpSHA1(abc) = %q, want %q", got, want)
	}
}

func TestRedisRestoreRejectsOversizedKeyspacesWithoutMutation(t *testing.T) {
	addr := os.Getenv("DBBRIDGE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set DBBRIDGE_TEST_REDIS_ADDR to run the Redis server integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: addr})
	defer client.Close()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("connect to Redis: %v", err)
	}

	for _, scenario := range []string{"oversized-backup", "oversized-target"} {
		t.Run(scenario, func(t *testing.T) {
			if err := client.FlushDB(ctx).Err(); err != nil {
				t.Fatal(err)
			}
			backupName := "_bak_orders_20261230_101112_123456789"
			pipe := client.Pipeline()
			if scenario == "oversized-backup" {
				for n := 0; n <= redisRestoreMaxKeys; n++ {
					pipe.Set(ctx, fmt.Sprintf("%s:key-%05d", backupName, n), "backup", 0)
				}
				pipe.Set(ctx, "orders:live", "keep-live", 0)
			} else {
				pipe.Set(ctx, backupName+":key-00000", "backup", 0)
				for n := 0; n <= redisRestoreMaxKeys; n++ {
					pipe.Set(ctx, fmt.Sprintf("orders:key-%05d", n), "live", 0)
				}
			}
			if _, err := pipe.Exec(ctx); err != nil {
				t.Fatalf("seed oversized %s keyspace: %v", scenario, err)
			}
			adapter := &Adapter{client: client}
			adapter.operations.EndTransition(true)
			err := adapter.restoreFromBackupWithPrefix(ctx, backupName, "orders", "_dbbridge_restore_limit_test")
			if err == nil {
				t.Fatal("restore should reject keyspaces exceeding the atomic promotion limit")
			}
			if scenario == "oversized-backup" {
				if got, getErr := client.Get(ctx, "orders:live").Result(); getErr != nil || got != "keep-live" {
					t.Fatalf("live target changed after oversized backup rejection: value=%q err=%v", got, getErr)
				}
				if count, countErr := client.Exists(ctx, backupName+":key-00000", backupName+":key-05000").Result(); countErr != nil || count != 2 {
					t.Fatalf("backup keys changed after oversized backup rejection: count=%d err=%v", count, countErr)
				}
			} else {
				if got, getErr := client.Get(ctx, "orders:key-00000").Result(); getErr != nil || got != "live" {
					t.Fatalf("live target changed after oversized target rejection: value=%q err=%v", got, getErr)
				}
				if got, getErr := client.Get(ctx, backupName+":key-00000").Result(); getErr != nil || got != "backup" {
					t.Fatalf("backup changed after oversized target rejection: value=%q err=%v", got, getErr)
				}
			}
			stagingKeys, scanErr := client.Keys(ctx, "_dbbridge_restore_limit_test:*").Result()
			if scanErr != nil {
				t.Fatalf("check staging cleanup: %v", scanErr)
			}
			if len(stagingKeys) != 0 {
				t.Fatalf("oversized restore left staging keys behind: %v", stagingKeys)
			}
		})
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("cleanup isolated Redis database: %v", err)
	}
}

func TestRedisPrefixGlobCharactersStayLiteralAcrossBackupRestoreAndDrop(t *testing.T) {
	addr := os.Getenv("DBBRIDGE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set DBBRIDGE_TEST_REDIS_ADDR to run the Redis server integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: addr})
	defer client.Close()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("connect to Redis: %v", err)
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("flush isolated Redis database: %v", err)
	}
	defer client.FlushDB(context.Background())

	adapter := &Adapter{client: client}

	adapter.operations.EndTransition(true)
	const literalPrefix = "orders*"
	if err := client.Set(ctx, literalPrefix+":item", "before", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, "orders-neighbor:item", "neighbor-must-survive", 0).Err(); err != nil {
		t.Fatal(err)
	}
	backupName, err := adapter.BackupTable(ctx, literalPrefix)
	if err != nil {
		t.Fatalf("backup literal glob prefix: %v", err)
	}
	if got, err := client.Get(ctx, backupName+":item").Result(); err != nil || got != "before" {
		t.Fatalf("literal-prefix backup missing or incorrect: value=%q err=%v", got, err)
	}
	if exists, err := client.Exists(ctx, backupName+":neighbor:item").Result(); err != nil || exists != 0 {
		t.Fatalf("backup unexpectedly included neighboring prefix: exists=%d err=%v", exists, err)
	}

	if err := client.Set(ctx, literalPrefix+":item", "after", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := adapter.RestoreFromBackup(ctx, backupName, literalPrefix); err != nil {
		t.Fatalf("restore literal glob prefix: %v", err)
	}
	if got, err := client.Get(ctx, literalPrefix+":item").Result(); err != nil || got != "before" {
		t.Fatalf("literal-prefix restore incorrect: value=%q err=%v", got, err)
	}
	if got, err := client.Get(ctx, "orders-neighbor:item").Result(); err != nil || got != "neighbor-must-survive" {
		t.Fatalf("neighboring key changed during restore: value=%q err=%v", got, err)
	}
	if err := adapter.DropBackup(ctx, backupName); err != nil {
		t.Fatalf("drop literal glob backup: %v", err)
	}
	if exists, err := client.Exists(ctx, backupName+":item").Result(); err != nil || exists != 0 {
		t.Fatalf("backup key remains after drop: exists=%d err=%v", exists, err)
	}
	if got, err := client.Get(ctx, "orders-neighbor:item").Result(); err != nil || got != "neighbor-must-survive" {
		t.Fatalf("neighboring key changed during backup deletion: value=%q err=%v", got, err)
	}
}
