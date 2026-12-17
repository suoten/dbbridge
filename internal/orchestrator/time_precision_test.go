package orchestrator

import (
	"strings"
	"testing"

	types "dbbridge/pkg"
)

func precisionPtr(v int) *int { return &v }

func TestHasTimePrecisionColumns(t *testing.T) {
	if hasTimePrecisionColumns(types.TableSchema{Columns: []types.ColumnMeta{{Name: "ts", BaseType: "TIMESTAMP"}}}) {
		t.Fatal("无精度信息时不应触发精度核对")
	}
	if !hasTimePrecisionColumns(types.TableSchema{Columns: []types.ColumnMeta{
		{Name: "ts", BaseType: "TIMESTAMP", TimePrecision: precisionPtr(3)},
	}}) {
		t.Fatal("带时间精度的源列应触发目标精度核对")
	}
}

func TestEnsureTargetTimePrecision(t *testing.T) {
	source := types.TableSchema{
		Name: "events",
		Columns: []types.ColumnMeta{
			{Name: "ts", BaseType: "TIMESTAMP", TimePrecision: precisionPtr(3)},
			{Name: "note", BaseType: "TEXT"},
		},
	}

	enough := types.TableSchema{Columns: []types.ColumnMeta{
		{Name: "TS", BaseType: "TIMESTAMP", TimePrecision: precisionPtr(3)},
	}}
	if err := ensureTargetTimePrecision(source, enough); err != nil {
		t.Fatalf("精度相同的目标列不应报错: %v", err)
	}

	insufficient := types.TableSchema{Columns: []types.ColumnMeta{
		{Name: "ts", BaseType: "TIMESTAMP", TimePrecision: precisionPtr(0)},
	}}
	err := ensureTargetTimePrecision(source, insufficient)
	if err == nil {
		t.Fatal("目标时间精度不足时应拒绝写入")
	}
	if !strings.Contains(err.Error(), "events") || !strings.Contains(err.Error(), "ts") ||
		!strings.Contains(err.Error(), "0 位") || !strings.Contains(err.Error(), "3 位") {
		t.Fatalf("精度错误信息不完整: %v", err)
	}

	unknown := types.TableSchema{Columns: []types.ColumnMeta{{Name: "ts", BaseType: "TIMESTAMP"}}}
	if err := ensureTargetTimePrecision(source, unknown); err != nil {
		t.Fatalf("目标未提供精度信息时应跳过核对: %v", err)
	}

	missing := types.TableSchema{Columns: []types.ColumnMeta{{Name: "other", BaseType: "TIMESTAMP", TimePrecision: precisionPtr(0)}}}
	if err := ensureTargetTimePrecision(source, missing); err != nil {
		t.Fatalf("目标缺少同名列时应交给后续写入错误处理: %v", err)
	}
}
