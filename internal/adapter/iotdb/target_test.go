package iotdb

import (
	"context"
	"encoding/binary"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/apache/iotdb-client-go/v2/client"

	types "dbbridge/pkg"
)

func intPointer(value int) *int { return &value }

func TestGenerateCreateTableDDLFromRelationalSchema(t *testing.T) {
	schema := types.TableSchema{
		Name: "events",
		Columns: []types.ColumnMeta{
			{Name: "event_ts", DataType: "DATETIME", BaseType: "DATETIME", IsPrimaryKey: true},
			{Name: "site_id", DataType: "INT", BaseType: "INT", IsPrimaryKey: true},
			{Name: "site", DataType: "VARCHAR", BaseType: "VARCHAR", IsPrimaryKey: true},
			{Name: "temp", DataType: "FLOAT", BaseType: "FLOAT", Nullable: true},
			{Name: "note", DataType: "TEXT", BaseType: "TEXT", Nullable: true},
			{Name: "raw", DataType: "BLOB", BaseType: "BLOB", Nullable: true},
			{Name: "day", DataType: "DATE", BaseType: "DATE", Nullable: true},
			{Name: "duration", DataType: "TIME", BaseType: "TIME", Nullable: true},
		},
		Indexes: []types.IndexMeta{{
			Name:      "PRIMARY",
			Columns:   []string{"event_ts", "site_id", "site"},
			IsPrimary: true,
			IsUnique:  true,
		}},
	}
	adapter := &Adapter{timePrecision: 3}
	ddl, err := adapter.GenerateCreateTableDDL(schema)
	if err != nil {
		t.Fatalf("GenerateCreateTableDDL 失败: %v", err)
	}
	want := `CREATE TABLE "events" (
  "event_ts" TIMESTAMP TIME,
  "site_id" STRING TAG,
  "site" STRING TAG,
  "temp" FLOAT FIELD,
  "note" TEXT FIELD,
  "raw" BLOB FIELD,
  "day" DATE FIELD,
  "duration" STRING FIELD
)`
	if ddl != want {
		t.Fatalf("DDL = %s\nwant:\n%s", ddl, want)
	}
}

func TestGenerateCreateTableDDLSelectsTimestampFromNonPrimaryKey(t *testing.T) {
	schema := types.TableSchema{
		Name: "samples",
		Columns: []types.ColumnMeta{
			{Name: "id", DataType: "INT", BaseType: "INT", IsPrimaryKey: true},
			{Name: "site", DataType: "VARCHAR", BaseType: "VARCHAR", IsPrimaryKey: true},
			{Name: "created_at", DataType: "DATETIME", BaseType: "DATETIME"},
			{Name: "v", DataType: "INT", BaseType: "INT"},
		},
		Indexes: []types.IndexMeta{{Name: "PRIMARY", Columns: []string{"id", "site"}, IsPrimary: true, IsUnique: true}},
	}
	adapter := &Adapter{timePrecision: 3}
	ddl, err := adapter.GenerateCreateTableDDL(schema)
	if err != nil {
		t.Fatalf("GenerateCreateTableDDL 失败: %v", err)
	}
	want := `CREATE TABLE "samples" (
  "created_at" TIMESTAMP TIME,
  "id" STRING TAG,
  "site" STRING TAG,
  "v" INT32 FIELD
)`
	if ddl != want {
		t.Fatalf("DDL = %s\nwant:\n%s", ddl, want)
	}
}

func TestGenerateCreateTableDDLRequiresTimestamp(t *testing.T) {
	adapter := &Adapter{}
	_, err := adapter.GenerateCreateTableDDL(types.TableSchema{
		Name: "no_time",
		Columns: []types.ColumnMeta{
			{Name: "id", DataType: "INT", BaseType: "INT", IsPrimaryKey: true},
			{Name: "name", DataType: "VARCHAR", BaseType: "VARCHAR"},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "TIME") {
		t.Fatalf("缺少时间列应报错，got: %v", err)
	}
}

func TestGenerateCreateTableDDLRejectsGeneratedColumn(t *testing.T) {
	adapter := &Adapter{}
	_, err := adapter.GenerateCreateTableDDL(types.TableSchema{
		Name: "generated",
		Columns: []types.ColumnMeta{
			{Name: "ts", DataType: "TIMESTAMP", BaseType: "TIMESTAMP", IsPrimaryKey: true},
			{Name: "computed", DataType: "INT", BaseType: "INT", Generated: true},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "生成列") || !strings.Contains(err.Error(), "computed") {
		t.Fatalf("生成列应拒绝，got: %v", err)
	}
}

func TestGenerateCreateTableDDLRejectsUnsupportedFieldType(t *testing.T) {
	adapter := &Adapter{}
	_, err := adapter.GenerateCreateTableDDL(types.TableSchema{
		Name: "unknown",
		Columns: []types.ColumnMeta{
			{Name: "ts", DataType: "TIMESTAMP", BaseType: "TIMESTAMP", IsPrimaryKey: true},
			{Name: "weird", DataType: "WEIRDTYPE", BaseType: "WEIRDTYPE"},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "weird") {
		t.Fatalf("未知字段类型应拒绝，got: %v", err)
	}
}

func TestGenerateCreateTableDDLTimePrecision(t *testing.T) {
	p6 := intPointer(6)
	schema := types.TableSchema{
		Name: "precision",
		Columns: []types.ColumnMeta{
			{Name: "ts", DataType: "TIMESTAMP", BaseType: "TIMESTAMP", IsPrimaryKey: true, TimePrecision: p6},
		},
	}
	if _, err := (&Adapter{timePrecision: 3}).GenerateCreateTableDDL(schema); err == nil ||
		!strings.Contains(err.Error(), "6") || !strings.Contains(err.Error(), "3") {
		t.Fatalf("源时间精度高于目标时应拒绝，got: %v", err)
	}
	if _, err := (&Adapter{timePrecision: 6}).GenerateCreateTableDDL(schema); err != nil {
		t.Fatalf("目标精度足够时不应拒绝: %v", err)
	}

	fieldSchema := types.TableSchema{
		Name: "precision_field",
		Columns: []types.ColumnMeta{
			{Name: "ts", DataType: "TIMESTAMP", BaseType: "TIMESTAMP", IsPrimaryKey: true},
			{Name: "seen_at", DataType: "TIMESTAMP", BaseType: "TIMESTAMP", TimePrecision: p6},
		},
	}
	if _, err := (&Adapter{timePrecision: 3}).GenerateCreateTableDDL(fieldSchema); err == nil {
		t.Fatal("TIMESTAMP 字段精度高于目标时应拒绝")
	}
}

func TestGenerateCreateTableDDLQuotesIdentifiers(t *testing.T) {
	adapter := &Adapter{}
	ddl, err := adapter.GenerateCreateTableDDL(types.TableSchema{
		Name: `odd"table`,
		Columns: []types.ColumnMeta{
			{Name: `ts"x`, DataType: "TIMESTAMP", BaseType: "TIMESTAMP", IsPrimaryKey: true},
			{Name: `v"y`, DataType: "INT", BaseType: "INT"},
		},
	})
	if err != nil {
		t.Fatalf("GenerateCreateTableDDL 失败: %v", err)
	}
	if !strings.Contains(ddl, `"odd""table"`) || !strings.Contains(ddl, `"ts""x"`) || !strings.Contains(ddl, `"v""y"`) {
		t.Fatalf("标识符转义异常: %s", ddl)
	}
}

func TestGenerateDropTableDDL(t *testing.T) {
	ddl, err := (&Adapter{}).GenerateDropTableDDL(`odd"table`)
	if err != nil {
		t.Fatalf("GenerateDropTableDDL 失败: %v", err)
	}
	if ddl != `DROP TABLE IF EXISTS "odd""table"` {
		t.Fatalf("DROP DDL = %q", ddl)
	}
}

func TestBackupRestoreAndDropBackupSQL(t *testing.T) {
	provider := (&fakeProvider{}).script(eventsDescResult())
	adapter := newTestAdapter(provider)
	backupName, err := adapter.BackupTable(context.Background(), "events")
	if err != nil {
		t.Fatalf("BackupTable 失败: %v", err)
	}
	if !regexp.MustCompile(`^_bak_events_\d{8}_\d{6}$`).MatchString(backupName) {
		t.Fatalf("备份表名格式异常: %s", backupName)
	}
	if len(provider.execs) != 3 {
		t.Fatalf("备份执行 SQL 数量 = %d, want 3", len(provider.execs))
	}
	if !strings.HasPrefix(provider.execs[0], "CREATE TABLE "+quoteIdent(backupName)+" (") ||
		!strings.Contains(provider.execs[0], `"model" STRING ATTRIBUTE`) {
		t.Fatalf("备份建表 SQL 异常: %s", provider.execs[0])
	}
	columns := quoteIdentList(eventsColumns())
	wantCopy := "INSERT INTO " + quoteIdent(backupName) + " (" + columns + ") SELECT " + columns + ` FROM "events"`
	if provider.execs[1] != wantCopy {
		t.Fatalf("备份复制 SQL = %q, want %q", provider.execs[1], wantCopy)
	}
	if provider.execs[2] != `DROP TABLE IF EXISTS "events"` {
		t.Fatalf("备份后删除原表 SQL = %q", provider.execs[2])
	}

	restoreProvider := (&fakeProvider{}).script(eventsDescResult())
	restoreAdapter := newTestAdapter(restoreProvider)
	if err := restoreAdapter.RestoreFromBackup(context.Background(), backupName, "events"); err != nil {
		t.Fatalf("RestoreFromBackup 失败: %v", err)
	}
	if len(restoreProvider.execs) != 3 {
		t.Fatalf("恢复执行 SQL 数量 = %d, want 3", len(restoreProvider.execs))
	}
	if restoreProvider.execs[0] != `DROP TABLE IF EXISTS "events"` {
		t.Fatalf("恢复前删除 SQL = %q", restoreProvider.execs[0])
	}
	if !strings.HasPrefix(restoreProvider.execs[1], `CREATE TABLE "events" (`) {
		t.Fatalf("恢复建表 SQL 异常: %s", restoreProvider.execs[1])
	}
	wantRestoreCopy := "INSERT INTO " + quoteIdent("events") + " (" + columns + ") SELECT " + columns + " FROM " + quoteIdent(backupName)
	if restoreProvider.execs[2] != wantRestoreCopy {
		t.Fatalf("恢复复制 SQL = %q, want %q", restoreProvider.execs[2], wantRestoreCopy)
	}

	dropProvider := &fakeProvider{}
	dropAdapter := newTestAdapter(dropProvider)
	if err := dropAdapter.DropBackup(context.Background(), backupName); err != nil {
		t.Fatalf("DropBackup 失败: %v", err)
	}
	if len(dropProvider.execs) != 1 || dropProvider.execs[0] != "DROP TABLE IF EXISTS "+quoteIdent(backupName) {
		t.Fatalf("删除备份 SQL 异常: %v", dropProvider.execs)
	}
}

func TestWriteDataUsesTabletAndSortsRows(t *testing.T) {
	provider := (&fakeProvider{}).script(eventsDescResult())
	adapter := newTestAdapter(provider)
	columns := eventsColumns()
	rows := []types.Row{
		{
			"event_ts": time.Date(2024, 11, 26, 13, 37, 0, 124_000_000, time.UTC),
			"site":     "b", "device": "d2", "model": "B",
			"temp": float32(1.5), "note": "n2", "raw": []byte{3},
			"day": time.Date(2024, 11, 27, 0, 0, 0, 0, time.UTC),
		},
		{
			"event_ts": time.Date(2024, 11, 26, 13, 37, 0, 123_000_000, time.UTC),
			"site":     "a", "device": "d1", "model": "A",
			"temp": float32(90.5), "note": "hello", "raw": []byte{1, 2},
			"day": time.Date(2024, 11, 26, 0, 0, 0, 0, time.UTC),
		},
		{
			"event_ts": time.Date(2024, 11, 26, 13, 37, 0, 123_000_000, time.UTC),
			"site":     "O'Reilly", "device": "d3", "model": nil,
			"temp": nil, "note": nil, "raw": nil, "day": nil,
		},
	}
	if err := adapter.WriteData(context.Background(), "events", columns, rows); err != nil {
		t.Fatalf("WriteData 失败: %v", err)
	}
	if len(provider.executed) != 1 || provider.executed[0] != `DESC "events"` {
		t.Fatalf("写入前应只读取一次目标结构，实际查询: %v", provider.executed)
	}
	if len(provider.execs) != 0 {
		t.Fatalf("Tablet 写入不应执行额外 SQL: %v", provider.execs)
	}
	if len(provider.inserts) != 1 {
		t.Fatalf("Tablet 写入次数 = %d, want 1", len(provider.inserts))
	}
	tablet := provider.inserts[0]
	if tablet.Len() != 3 {
		t.Fatalf("Tablet 行数 = %d, want 3", tablet.Len())
	}
	wantMeasurements := []string{"site", "device", "model", "temp", "note", "raw", "day"}
	gotMeasurements := tablet.GetMeasurements()
	if strings.Join(gotMeasurements, ",") != strings.Join(wantMeasurements, ",") {
		t.Fatalf("Tablet 列 = %v, want %v", gotMeasurements, wantMeasurements)
	}
	wantTimestamps := []int64{
		time.Date(2024, 11, 26, 13, 37, 0, 123_000_000, time.UTC).UnixMilli(),
		time.Date(2024, 11, 26, 13, 37, 0, 123_000_000, time.UTC).UnixMilli(),
		time.Date(2024, 11, 26, 13, 37, 0, 124_000_000, time.UTC).UnixMilli(),
	}
	if got := tabletTimestampValues(t, tablet); len(got) != len(wantTimestamps) ||
		got[0] != wantTimestamps[0] || got[1] != wantTimestamps[1] || got[2] != wantTimestamps[2] {
		t.Fatalf("Tablet 时间戳 = %v, want %v", got, wantTimestamps)
	}
	assertTabletValue(t, tablet, 0, 0, "a")
	assertTabletValue(t, tablet, 1, 0, "d1")
	assertTabletValue(t, tablet, 2, 0, "A")
	assertTabletValue(t, tablet, 3, 0, float32(90.5))
	assertTabletValue(t, tablet, 4, 0, "hello")
	if got, _ := tablet.GetValueAt(5, 0); string(got.([]byte)) != string([]byte{1, 2}) {
		t.Fatalf("raw 值 = %#v", got)
	}
	if got, _ := tablet.GetValueAt(6, 0); got.(time.Time).Format("2006-01-02") != "2024-11-26" {
		t.Fatalf("day 值 = %#v", got)
	}
	assertTabletValue(t, tablet, 0, 1, "O'Reilly")
	for _, columnIndex := range []int{2, 3, 4, 5, 6} {
		if got, err := tablet.GetValueAt(columnIndex, 1); err != nil || got != nil {
			t.Fatalf("第 1 行第 %d 列 = %#v, %v；缺少字段应写 NULL", columnIndex, got, err)
		}
	}
	assertTabletValue(t, tablet, 0, 2, "b")
	assertTabletValue(t, tablet, 3, 2, float32(1.5))
}

func TestWriteDataRejectsNullTag(t *testing.T) {
	provider := (&fakeProvider{}).script(eventsDescResult())
	adapter := newTestAdapter(provider)
	row := types.Row{
		"event_ts": time.Date(2024, 11, 26, 13, 37, 0, 0, time.UTC),
		"site":     nil,
		"device":   "d1",
	}
	err := adapter.WriteData(context.Background(), "events", eventsColumns(), []types.Row{row})
	if err == nil || !strings.Contains(err.Error(), "TAG") || !strings.Contains(err.Error(), "site") {
		t.Fatalf("空 TAG 应被拒绝，got: %v", err)
	}
	if len(provider.inserts) != 0 {
		t.Fatal("空 TAG 不应触发写入")
	}
}

func TestWriteDataRejectsTimestampPrecisionLoss(t *testing.T) {
	provider := (&fakeProvider{}).script(eventsDescResult())
	adapter := newTestAdapter(provider)
	row := types.Row{
		"event_ts": time.Date(2024, 11, 26, 13, 37, 0, 123_456_789, time.UTC),
		"site":     "a",
		"device":   "d1",
	}
	err := adapter.WriteData(context.Background(), "events", eventsColumns(), []types.Row{row})
	if err == nil || !strings.Contains(err.Error(), "精度") || !strings.Contains(err.Error(), "event_ts") {
		t.Fatalf("超出目标精度的时间应被拒绝，got: %v", err)
	}
	if len(provider.inserts) != 0 {
		t.Fatal("精度不足时不应写入")
	}
}

func TestWriteDataRejectsTimeOnlyTarget(t *testing.T) {
	provider := (&fakeProvider{}).script(fakeResult{
		columns: []string{"ColumnName", "DataType", "Category"},
		rows:    [][]any{{"event_ts", "TIMESTAMP", "TIME"}},
	})
	adapter := newTestAdapter(provider)
	err := adapter.WriteData(context.Background(), "only_time", []string{"event_ts"}, []types.Row{{
		"event_ts": time.Date(2024, 11, 26, 13, 37, 0, 0, time.UTC),
	}})
	if err == nil || !strings.Contains(err.Error(), "没有可写入列") {
		t.Fatalf("仅含 TIME 列的表应拒绝写入，got: %v", err)
	}
}

func TestWriteDataRejectsTargetWithoutFieldColumn(t *testing.T) {
	provider := (&fakeProvider{}).script(fakeResult{
		columns: []string{"ColumnName", "DataType", "Category"},
		rows: [][]any{
			{"ts", "TIMESTAMP", "TIME"},
			{"site", "STRING", "TAG"},
			{"model", "STRING", "ATTRIBUTE"},
		},
	})
	adapter := newTestAdapter(provider)
	err := adapter.WriteData(context.Background(), "tag_attr", []string{"ts", "site", "model"}, []types.Row{{
		"ts":    time.Date(2024, 11, 26, 13, 37, 0, 0, time.UTC),
		"site":  "a",
		"model": "m",
	}})
	if err == nil || !strings.Contains(err.Error(), "FIELD") {
		t.Fatalf("没有 FIELD 列的表应拒绝写入，got: %v", err)
	}
	if len(provider.inserts) != 0 {
		t.Fatal("没有 FIELD 列时不应触发写入")
	}
}

func TestWriteDataTimestampFieldAndNumericTag(t *testing.T) {
	provider := (&fakeProvider{}).script(fakeResult{
		columns: []string{"ColumnName", "DataType", "Category"},
		rows: [][]any{
			{"event_ts", "TIMESTAMP", "TIME"},
			{"site_id", "STRING", "TAG"},
			{"seen_at", "TIMESTAMP", "FIELD"},
			{"v", "INT32", "FIELD"},
		},
	})
	adapter := newTestAdapter(provider)
	row := types.Row{
		"event_ts": "2024-11-26 13:37:00.123",
		"site_id":  int64(123),
		"seen_at":  time.Date(2024, 11, 26, 14, 0, 0, 456_000_000, time.UTC),
		"v":        int64(7),
	}
	if err := adapter.WriteData(context.Background(), "tag_events", []string{"event_ts", "site_id", "seen_at", "v"}, []types.Row{row}); err != nil {
		t.Fatalf("WriteData 失败: %v", err)
	}
	tablet := provider.inserts[0]
	assertTabletValue(t, tablet, 0, 0, "123")
	if got, err := tablet.GetValueAt(1, 0); err != nil || got != time.Date(2024, 11, 26, 14, 0, 0, 456_000_000, time.UTC).UnixMilli() {
		t.Fatalf("TIMESTAMP 字段值 = %#v, want %d", got, time.Date(2024, 11, 26, 14, 0, 0, 456_000_000, time.UTC).UnixMilli())
	}
	if got, err := tablet.GetValueAt(2, 0); err != nil || got != int32(7) {
		t.Fatalf("INT32 字段值 = %#v, want 7", got)
	}
}

func TestTimeToTargetUnitsPrecision(t *testing.T) {
	base := time.Date(2024, 1, 2, 3, 4, 5, 123_456_789, time.UTC)
	cases := []struct {
		name      string
		precision int
		value     time.Time
		want      int64
	}{
		{"毫秒", 3, base.Truncate(time.Millisecond), base.Truncate(time.Millisecond).UnixMilli()},
		{"微秒", 6, base.Truncate(time.Microsecond), base.Truncate(time.Microsecond).UnixMicro()},
		{"纳秒", 9, base, base.UnixNano()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter := &Adapter{timePrecision: tc.precision}
			got, err := adapter.timeToTargetUnits("ts", tc.value)
			if err != nil {
				t.Fatalf("timeToTargetUnits 失败: %v", err)
			}
			if got != tc.want {
				t.Fatalf("timeToTargetUnits = %d, want %d", got, tc.want)
			}
		})
	}

	adapter := &Adapter{timePrecision: 3}
	if got, err := adapter.timeToTargetUnits("ts", "2024-01-02T03:04:05.123Z"); err != nil ||
		got != time.Date(2024, 1, 2, 3, 4, 5, 123_000_000, time.UTC).UnixMilli() {
		t.Fatalf("解析毫秒时间字符串 = %d, %v", got, err)
	}
	if _, err := adapter.timeToTargetUnits("ts", base); err == nil {
		t.Fatal("目标精度不足时应拒绝包含额外纳秒的时间值")
	}
}

func tabletTimestampValues(t *testing.T, tablet *client.Tablet) []int64 {
	t.Helper()
	data := tablet.GetTimestampBytes()
	result := make([]int64, 0, len(data)/8)
	for len(data) >= 8 {
		result = append(result, int64(binary.BigEndian.Uint64(data[:8])))
		data = data[8:]
	}
	return result
}

func assertTabletValue(t *testing.T, tablet *client.Tablet, columnIndex, rowIndex int, want any) {
	t.Helper()
	got, err := tablet.GetValueAt(columnIndex, rowIndex)
	if err != nil {
		t.Fatalf("读取 Tablet 值失败: %v", err)
	}
	if got != want {
		t.Fatalf("Tablet[%d][%d] = %#v, want %#v", columnIndex, rowIndex, got, want)
	}
}
