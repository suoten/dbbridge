package tdengine

import (
	"testing"
	"time"
)

func TestFormatTDengineBackupTimestampPreservesNanoseconds(t *testing.T) {
	instant := time.Date(2026, time.December, 29, 10, 11, 12, 123456789, time.FixedZone("UTC+8", 8*60*60))
	if got, want := formatTDengineBackupTimestamp(instant), "20261229_021112_123456789"; got != want {
		t.Fatalf("formatTDengineBackupTimestamp() = %q, want %q", got, want)
	}
	first := formatTDengineBackupTimestamp(time.Date(2026, 12, 29, 2, 11, 12, 1, time.UTC))
	second := formatTDengineBackupTimestamp(time.Date(2026, 12, 29, 2, 11, 12, 2, time.UTC))
	if first == second {
		t.Fatalf("distinct nanoseconds generated the same backup token %q", first)
	}
}
