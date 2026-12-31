package redis

import (
	"regexp"
	"testing"
	"time"
)

func TestIsValidRedisBackupName(t *testing.T) {
	for _, tt := range []struct {
		name string
		want bool
	}{
		{name: "_bak_orders_20261229_021112_123456789", want: true},
		{name: "_bak_orders_20261229_021112", want: true},
		{name: "_bak_sales_archive_20261229_021112_123456789", want: true},
		{name: "orders", want: false},
		{name: "_bak__20261229_021112_123456789", want: false},
		{name: "_bak_orders_20260230_021112_123456789", want: false},
		{name: "_bak_orders_20261229_251112_123456789", want: false},
		{name: "_bak_orders_20261229_021112_12345678", want: false},
		{name: "_bak_orders_20261229_021112_12345678x", want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := isValidRedisBackupName(tt.name); got != tt.want {
				t.Fatalf("isValidRedisBackupName(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func TestValidateRedisRestoreNames(t *testing.T) {
	valid := "_bak_orders_20261229_021112_123456789"
	if err := validateRedisRestoreNames(valid, "orders"); err != nil {
		t.Fatalf("valid backup/target pair rejected: %v", err)
	}
	for _, tt := range []struct {
		backup string
		target string
	}{
		{backup: "orders", target: "orders"},
		{backup: valid, target: "customers"},
		{backup: valid, target: ""},
	} {
		if err := validateRedisRestoreNames(tt.backup, tt.target); err == nil {
			t.Errorf("validateRedisRestoreNames(%q, %q) unexpectedly succeeded", tt.backup, tt.target)
		}
	}
	if err := validateRedisRestoreNames("_bak_orders_20261229_021112", "orders"); err != nil {
		t.Fatalf("legacy second-resolution backup rejected: %v", err)
	}
}

func TestFormatRedisBackupTimestampPreservesNanoseconds(t *testing.T) {
	instant := time.Date(2026, time.December, 29, 10, 11, 12, 123456789, time.FixedZone("UTC+8", 8*60*60))
	if got, want := formatRedisBackupTimestamp(instant), "20261229_021112_123456789"; got != want {
		t.Fatalf("formatRedisBackupTimestamp() = %q, want %q", got, want)
	}
	first := formatRedisBackupTimestamp(time.Date(2026, 12, 29, 2, 11, 12, 1, time.UTC))
	second := formatRedisBackupTimestamp(time.Date(2026, 12, 29, 2, 11, 12, 2, time.UTC))
	if first == second {
		t.Fatalf("distinct nanoseconds generated the same backup token %q", first)
	}
}

func TestNewRedisRestoreStagingPrefix(t *testing.T) {
	pattern := regexp.MustCompile(`^_dbbridge_restore_[0-9a-f]{32}$`)
	first, err := newRedisRestoreStagingPrefix()
	if err != nil {
		t.Fatalf("generate first staging prefix: %v", err)
	}
	second, err := newRedisRestoreStagingPrefix()
	if err != nil {
		t.Fatalf("generate second staging prefix: %v", err)
	}
	if !pattern.MatchString(first) || !pattern.MatchString(second) {
		t.Fatalf("unexpected staging prefixes: %q, %q", first, second)
	}
	if first == second {
		t.Fatalf("staging prefix collision: %q", first)
	}
}

func TestValidateRedisRestorePromotionSize(t *testing.T) {
	for _, tt := range []struct {
		name    string
		backup  int
		stale   int
		wantErr bool
	}{
		{name: "single key", backup: 1},
		{name: "exact combined limit", backup: 2500, stale: 2500},
		{name: "backup count over limit", backup: redisRestoreMaxKeys + 1, wantErr: true},
		{name: "stale count over limit", backup: 1, stale: redisRestoreMaxKeys + 1, wantErr: true},
		{name: "combined count over limit", backup: 3000, stale: 2001, wantErr: true},
		{name: "empty backup", backup: 0, wantErr: true},
		{name: "negative stale count", backup: 1, stale: -1, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := validateRedisRestorePromotionSize(tt.backup, tt.stale)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateRedisRestorePromotionSize(%d, %d) error = %v, wantErr %v", tt.backup, tt.stale, err, tt.wantErr)
			}
		})
	}
}

func TestRedisPrefixScanPatternEscapesGlobCharacters(t *testing.T) {
	for _, tt := range []struct {
		prefix string
		want   string
	}{
		{prefix: "orders", want: "orders:*"},
		{prefix: "orders*", want: "orders\\*:*"},
		{prefix: "orders?", want: "orders\\?:*"},
		{prefix: "orders[1]", want: "orders\\[1\\]:*"},
		{prefix: "orders\\", want: "orders\\\\:*"},
		{prefix: "orders*?[]\\", want: "orders\\*\\?\\[\\]\\\\:*"},
	} {
		t.Run(tt.prefix, func(t *testing.T) {
			if got := redisPrefixScanPattern(tt.prefix); got != tt.want {
				t.Fatalf("redisPrefixScanPattern(%q) = %q, want %q", tt.prefix, got, tt.want)
			}
		})
	}
}
