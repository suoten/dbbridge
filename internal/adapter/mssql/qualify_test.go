package mssql

import (
	"strings"
	"testing"
)

// TestBracketQualified 锁定 sp_rename 字符串字面量参数的逐段限定语义。
// 回归背景：曾用 '[%s]' 包整个限定名，'[ods.orders]' 在 T-SQL 中是
// "带点号的单个标识符"而非 schema 限定，sp_rename 会静默找不到对象。
func TestBracketQualified(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"orders", "[dbo].[orders]"},
		{"ods.orders", "[ods].[orders]"},
		{"weird]name.tbl", "[weird]]name].[tbl]"},
	}
	for _, tc := range cases {
		if got := bracketQualified(tc.in); got != tc.want {
			t.Errorf("bracketQualified(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestQualifyTableAndBare 限定名拆分与裸表名提取
func TestQualifyTableAndBare(t *testing.T) {
	if got := qualifyTable("orders"); got != "[orders]" {
		t.Errorf("qualifyTable(orders) = %q, want [orders]", got)
	}
	if got := qualifyTable("ods.orders"); got != "[ods].[orders]" {
		t.Errorf("qualifyTable(ods.orders) = %q, want [ods].[orders]", got)
	}
	if got := qualifyBare("ods.orders"); got != "orders" {
		t.Errorf("qualifyBare(ods.orders) = %q, want orders", got)
	}
	if got := qualifyBare("orders"); got != "orders" {
		t.Errorf("qualifyBare(orders) = %q, want orders", got)
	}
	// 含引号的标识符必须转义（防注入）
	if got := qualifyTable(`a]b.c`); !strings.Contains(got, "a]]b") {
		t.Errorf("qualifyTable 应双写右方括号, got %q", got)
	}
}

func TestSameMSSQLSchema(t *testing.T) {
	cases := []struct {
		left, right string
		want        bool
	}{
		{"", "dbo", true},
		{"dbo", "", true},
		{"DBO", "dbo", true},
		{"sales", "SALES", true},
		{"sales", "archive", false},
		{"", "sales", false},
	}
	for _, tc := range cases {
		if got := sameMSSQLSchema(tc.left, tc.right); got != tc.want {
			t.Errorf("sameMSSQLSchema(%q, %q) = %v, want %v", tc.left, tc.right, got, tc.want)
		}
	}
}

func TestMSSQLRestoreLockResource(t *testing.T) {
	first := mssqlRestoreLockResource("sales.orders")
	if first != mssqlRestoreLockResource("SALES.ORDERS") {
		t.Fatalf("lock resource must be stable across identifier case: %q vs %q", first, mssqlRestoreLockResource("SALES.ORDERS"))
	}
	if first == mssqlRestoreLockResource("sales.customers") {
		t.Fatal("different restore targets must use different lock resources")
	}
	if len(first) > 255 {
		t.Fatalf("application lock resource exceeds SQL Server limit: %d", len(first))
	}
}

func TestClassifyRestoreCommitState(t *testing.T) {
	cases := []struct {
		name                  string
		backupExists          bool
		targetExists          bool
		targetPreviouslyExist bool
		want                  string
	}{
		{"committed with previous target", false, true, true, "committed"},
		{"committed without previous target", false, true, false, "committed"},
		{"rolled back with previous target", true, true, true, "not_committed"},
		{"rolled back without previous target", true, false, false, "not_committed"},
		{"unexpected missing target", false, false, true, "indeterminate"},
		{"unexpected target alongside backup", true, true, false, "indeterminate"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyRestoreCommitState(tc.backupExists, tc.targetExists, tc.targetPreviouslyExist); got != tc.want {
				t.Fatalf("classifyRestoreCommitState(%t, %t, %t) = %q, want %q", tc.backupExists, tc.targetExists, tc.targetPreviouslyExist, got, tc.want)
			}
		})
	}
}
