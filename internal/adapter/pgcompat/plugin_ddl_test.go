package pgcompat

import (
	"strings"
	"testing"

	types "dbbridge/pkg"
)

// TestCreatePluginDDLEscapesIdentifier 插件名必须加引号：
// uuid-ossp 等含连字符的名字不加引号会被 PG 解析为表达式运算符，
// 报 "syntax error at or near \"-\""（用户实测踩坑，2026-12-01）。
func TestCreatePluginDDLEscapesIdentifier(t *testing.T) {
	a := New("postgres")

	cases := []struct{ name, want string }{
		{"uuid-ossp", `CREATE EXTENSION IF NOT EXISTS "uuid-ossp";`},
		{"pg_trgm", `CREATE EXTENSION IF NOT EXISTS "pg_trgm";`},
		{"postgis", `CREATE EXTENSION IF NOT EXISTS "postgis";`},
	}
	for _, c := range cases {
		ddl, err := a.CreatePluginDDL(types.PluginMeta{Name: c.name})
		if err != nil {
			t.Fatalf("CreatePluginDDL(%q) 报错: %v", c.name, err)
		}
		if ddl != c.want {
			t.Errorf("CreatePluginDDL(%q) = %q, want %q", c.name, ddl, c.want)
		}
		// 兜底断言：含连字符的插件名必须被双引号包裹
		if strings.Contains(c.name, "-") && !strings.Contains(ddl, `"`+c.name+`"`) {
			t.Errorf("插件名 %q 未被引号包裹: %s", c.name, ddl)
		}
	}

	// 空插件名应报错而非生成无效 DDL
	if _, err := a.CreatePluginDDL(types.PluginMeta{Name: ""}); err == nil {
		t.Error("空插件名应返回错误")
	}
}
