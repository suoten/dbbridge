package pgcompat

import (
	"strings"
	"testing"

	types "dbbridge/pkg"
)

func TestPGBackupIdentifierByteLimit(t *testing.T) {
	const token = "20261230_101112_123456789"
	tests := []struct {
		name    string
		original string
		wantLen int
		wantErr bool
	}{
		{name: "exact 63 byte identifier", original: strings.Repeat("t", 32), wantLen: 63},
		{name: "one byte over limit", original: strings.Repeat("t", 33), wantErr: true},
		{name: "multibyte name within limit", original: strings.Repeat("表", 10), wantLen: 61},
		{name: "multibyte name over limit", original: strings.Repeat("表", 11), wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := pgBackupIdentifier(tt.original, token)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("pgBackupIdentifier unexpectedly accepted %d-byte source name", len([]byte(tt.original)))
				}
				return
			}
			if err != nil {
				t.Fatalf("pgBackupIdentifier returned error: %v", err)
			}
			if gotLen := len([]byte(got)); gotLen != tt.wantLen {
				t.Fatalf("backup identifier length = %d bytes, want %d (%q)", gotLen, tt.wantLen, got)
			}
		})
	}
}

func TestParsePGBackupNameTimestampCompatibility(t *testing.T) {
	tests := []struct {
		name      string
		backup    string
		wantTable string
		wantToken string
		wantErr   bool
	}{
		{
			name: "legacy second precision",
			backup: "_bak_orders_20261230_101112",
			wantTable: "orders",
			wantToken: "20261230_101112",
		},
		{
			name: "current nanosecond precision",
			backup: "_bak_orders_20261230_101112_123456789",
			wantTable: "orders",
			wantToken: "20261230_101112_123456789",
		},
		{
			name: "invalid calendar date",
			backup: "_bak_orders_20261330_101112_123456789",
			wantErr: true,
		},
		{
			name: "missing source name",
			backup: "_bak__20261230_101112_123456789",
			wantErr: true,
		},
		{
			name: "noncanonical overlong identifier",
			backup: "_bak_" + strings.Repeat("x", 33) + "_20261230_101112_123456789",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotTable, gotToken, err := parsePGBackupName(tt.backup)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parsePGBackupName(%q) unexpectedly succeeded", tt.backup)
				}
				return
			}
			if err != nil {
				t.Fatalf("parsePGBackupName(%q): %v", tt.backup, err)
			}
			if gotTable != tt.wantTable || gotToken != tt.wantToken {
				t.Fatalf("parsePGBackupName() = (%q, %q), want (%q, %q)", gotTable, gotToken, tt.wantTable, tt.wantToken)
			}
		})
	}
}

func TestRestorePartitionNameMapRejectsBrokenHierarchy(t *testing.T) {
	const (
		root = "_bak_orders_20261230_101112_123456789"
		token = "20261230_101112_123456789"
		p0 = "_bak_orders_p0_20261230_101112_123456789"
		p1 = "_bak_orders_p1_20261230_101112_123456789"
	)

	tests := []struct {
		name     string
		children []types.PartitionMeta
	}{
		{
			name: "orphan parent",
			children: []types.PartitionMeta{{Name: p0, Parent: "_bak_missing_20261230_101112_123456789"}},
		},
		{
			name: "cycle",
			children: []types.PartitionMeta{
				{Name: p0, Parent: p1},
				{Name: p1, Parent: p0},
			},
		},
		{
			name: "duplicate original name",
			children: []types.PartitionMeta{
				{Name: p0, Parent: root},
				{Name: p0, Parent: root},
			},
		},
		{
			name: "mixed timestamp batch",
			children: []types.PartitionMeta{{Name: "_bak_orders_p0_20261230_101112_123456788", Parent: root}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := restorePartitionNameMap(tt.children, root, "orders", token); err == nil {
				t.Fatal("restorePartitionNameMap unexpectedly accepted invalid partition hierarchy")
			}
		})
	}
}

func TestRestorePartitionNameMapPreservesNestedHierarchy(t *testing.T) {
	const (
		root = "_bak_orders_20261230_101112_123456789"
		token = "20261230_101112_123456789"
		p0 = "_bak_orders_p0_20261230_101112_123456789"
		leaf = "_bak_orders_p0_p0_20261230_101112_123456789"
	)
	children := []types.PartitionMeta{
		{Name: p0, Parent: root},
		{Name: leaf, Parent: p0},
	}
	got, err := restorePartitionNameMap(children, root, "orders", token)
	if err != nil {
		t.Fatalf("restorePartitionNameMap returned error: %v", err)
	}
	if got[p0] != "orders_p0" || got[leaf] != "orders_p0_p0" {
		t.Fatalf("restored names = %#v", got)
	}
}
