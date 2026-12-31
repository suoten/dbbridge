package pgcompat

import "testing"

func TestClassifyPGRestoreCommitState(t *testing.T) {
	const backupOID = int64(100)
	const previousTargetOID = int64(200)
	cases := []struct {
		name                  string
		backupExists          bool
		currentBackupOID      int64
		targetExists          bool
		currentTargetOID      int64
		targetPreviouslyExist bool
		previousTargetOID     int64
		want                  string
	}{
		{"committed over existing target", false, 0, true, backupOID, true, previousTargetOID, "committed"},
		{"committed with absent target", false, 0, true, backupOID, false, 0, "committed"},
		{"rolled back with existing target", true, backupOID, true, previousTargetOID, true, previousTargetOID, "not_committed"},
		{"rolled back with absent target", true, backupOID, false, 0, false, 0, "not_committed"},
		{"backup replaced", true, 999, true, previousTargetOID, true, previousTargetOID, "indeterminate"},
		{"unexpected target replacement", true, backupOID, true, 999, true, previousTargetOID, "indeterminate"},
		{"unexpected missing target", true, backupOID, false, 0, true, previousTargetOID, "indeterminate"},
		{"target does not match promoted backup", false, 0, true, 999, false, 0, "indeterminate"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyPGRestoreCommitState(tc.backupExists, tc.currentBackupOID, tc.targetExists, tc.currentTargetOID, tc.targetPreviouslyExist, tc.previousTargetOID, backupOID)
			if got != tc.want {
				t.Fatalf("classifyPGRestoreCommitState(...) = %q, want %q", got, tc.want)
			}
		})
	}
}
