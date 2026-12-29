package redis

import (
	"testing"
	"time"
)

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
