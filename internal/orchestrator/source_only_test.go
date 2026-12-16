package orchestrator

import (
	"context"
	"strings"
	"testing"

	_ "dbbridge/internal/adapter/iotdb" // 注册只读源库适配器，供能力检查识别
	types "dbbridge/pkg"
)

// TestRunRejectsSourceOnlyTarget 验证只读源库在连接任何数据库前就被拒绝作为目标库。
func TestRunRejectsSourceOnlyTarget(t *testing.T) {
	o := NewOrchestrator(types.MigrationConfig{
		Source: types.ConnectionConfig{Type: types.SQLite, Database: ":memory:"},
		Target: types.ConnectionConfig{Type: types.IoTDB, Database: "factory"},
	}, nil, nil)
	report, err := o.Run(context.Background())
	if err == nil {
		t.Fatal("IoTDB 作为目标库应在启动阶段被拒绝")
	}
	if report == nil {
		t.Fatal("失败时应返回已初始化的报告")
	}
	if !strings.Contains(err.Error(), "仅支持作为源库") {
		t.Fatalf("错误信息应说明只读源库能力边界，got: %v", err)
	}
}
