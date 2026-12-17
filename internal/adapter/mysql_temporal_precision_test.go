package adapter_test

import (
	"strings"
	"testing"

	_ "dbbridge/internal/adapter/mysql"
	types "dbbridge/pkg"
)

func mysqlTimePrecision(v int) *int { return &v }

func TestMySQLTargetGeneratesFractionalTimeDDL(t *testing.T) {
	adapter := types.NewAdapter(types.MySQL)
	if adapter == nil {
		t.Fatal("MySQL 适配器未注册")
	}
	p3 := mysqlTimePrecision(3)
	schema := types.TableSchema{
		Name: "events",
		Columns: []types.ColumnMeta{
			{Name: "ts", DataType: "TIMESTAMP", BaseType: "TIMESTAMP", TimePrecision: p3, IsPrimaryKey: true, Nullable: false},
			{Name: "v", DataType: "INT", BaseType: "INT", Nullable: true},
		},
	}
	ddl, err := adapter.GenerateCreateTableDDL(schema)
	if err != nil {
		t.Fatalf("生成 MySQL DDL 失败: %v", err)
	}
	if !strings.Contains(ddl, "`ts` TIMESTAMP(3)") {
		t.Fatalf("MySQL DDL 未保留毫秒精度: %s", ddl)
	}
}

func TestMySQLTargetRejectsUnsupportedTimePrecision(t *testing.T) {
	adapter := types.NewAdapter(types.MySQL)
	if adapter == nil {
		t.Fatal("MySQL 适配器未注册")
	}
	p9 := mysqlTimePrecision(9)
	_, err := adapter.GenerateCreateTableDDL(types.TableSchema{
		Name: "events",
		Columns: []types.ColumnMeta{
			{Name: "ts", DataType: "TIMESTAMP", BaseType: "TIMESTAMP", TimePrecision: p9},
		},
	})
	if err == nil {
		t.Fatal("MySQL 目标不支持纳秒精度，应在建表前明确拒绝")
	}
	if !strings.Contains(err.Error(), "精度") || !strings.Contains(err.Error(), "ts") {
		t.Fatalf("错误信息应指出列名与精度问题: %v", err)
	}
}

func TestMySQLTargetKeepsLegacyDDLWithoutPrecision(t *testing.T) {
	adapter := types.NewAdapter(types.MySQL)
	if adapter == nil {
		t.Fatal("MySQL 适配器未注册")
	}
	ddl, err := adapter.GenerateCreateTableDDL(types.TableSchema{
		Name: "events",
		Columns: []types.ColumnMeta{
			{Name: "ts", DataType: "TIMESTAMP", BaseType: "TIMESTAMP", Nullable: false},
		},
	})
	if err != nil {
		t.Fatalf("生成 MySQL DDL 失败: %v", err)
	}
	if strings.Contains(ddl, "`ts` TIMESTAMP(") {
		t.Fatalf("无时间精度的源列不应改变既有 DDL: %s", ddl)
	}
	if !strings.Contains(ddl, "`ts` TIMESTAMP NOT NULL") {
		t.Fatalf("MySQL 旧时间类型映射回归: %s", ddl)
	}
}
