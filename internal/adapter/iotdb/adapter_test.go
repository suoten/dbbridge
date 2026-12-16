package iotdb

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	types "dbbridge/pkg"
)

type fakeResult struct {
	columns []string
	rows    [][]any
	err     error
}

type fakeProvider struct {
	mu         sync.Mutex
	results    []fakeResult
	executed   []string
	timeouts   []int64
	closeCount int
}

func (p *fakeProvider) script(results ...fakeResult) *fakeProvider {
	p.results = append(p.results, results...)
	return p
}

func (p *fakeProvider) GetSession() (querySession, error) {
	return &fakeSession{provider: p}, nil
}

func (p *fakeProvider) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closeCount++
}

func (p *fakeProvider) popQuery(sql string, timeoutMs int64) (fakeResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.executed = append(p.executed, sql)
	p.timeouts = append(p.timeouts, timeoutMs)
	if len(p.results) == 0 {
		return fakeResult{}, fmt.Errorf("unexpected query: %s", sql)
	}
	result := p.results[0]
	p.results = p.results[1:]
	if result.err != nil {
		return fakeResult{}, result.err
	}
	return result, nil
}

type fakeSession struct {
	provider *fakeProvider
}

func (s *fakeSession) Query(sql string, timeoutMs int64) (rowSet, error) {
	result, err := s.provider.popQuery(sql, timeoutMs)
	if err != nil {
		return nil, err
	}
	columns := append([]string(nil), result.columns...)
	rows := make([][]any, len(result.rows))
	for i, row := range result.rows {
		rows[i] = append([]any(nil), row...)
	}
	return &fakeRowSet{columns: columns, rows: rows, cursor: -1}, nil
}

func (s *fakeSession) Close() error { return nil }

type fakeRowSet struct {
	columns []string
	rows    [][]any
	cursor  int
	closed  bool
}

func (r *fakeRowSet) Next() (bool, error) {
	if r.cursor+1 >= len(r.rows) {
		r.cursor = len(r.rows)
		return false, nil
	}
	r.cursor++
	return true, nil
}

func (r *fakeRowSet) Columns() []string {
	return append([]string(nil), r.columns...)
}

func (r *fakeRowSet) Value(column string) (any, error) {
	if r.cursor < 0 || r.cursor >= len(r.rows) {
		return nil, errors.New("no current row")
	}
	for i, name := range r.columns {
		if strings.EqualFold(name, column) {
			return r.rows[r.cursor][i], nil
		}
	}
	return nil, fmt.Errorf("column %q not found", column)
}

func (r *fakeRowSet) StringValue(column string) (string, error) {
	value, err := r.Value(column)
	if err != nil {
		return "", err
	}
	if t, ok := value.(time.Time); ok {
		return t.Format("2006-01-02T15:04:05.000Z07:00"), nil
	}
	return fmt.Sprint(value), nil
}

func (r *fakeRowSet) Close() error {
	r.closed = true
	return nil
}

func eventsDescResult() fakeResult {
	return fakeResult{
		columns: []string{"ColumnName", "DataType", "Category"},
		rows: [][]any{
			{"event_ts", "TIMESTAMP", "TIME"},
			{"site", "STRING", "TAG"},
			{"device", "STRING", "TAG"},
			{"model", "STRING", "ATTRIBUTE"},
			{"temp", "FLOAT", "FIELD"},
			{"note", "TEXT", "FIELD"},
			{"raw", "BLOB", "FIELD"},
			{"day", "DATE", "FIELD"},
		},
	}
}

func eventsColumns() []string {
	return []string{"event_ts", "site", "device", "model", "temp", "note", "raw", "day"}
}

func eventsDataResult(rows ...[]any) fakeResult {
	return fakeResult{columns: eventsColumns(), rows: rows}
}

func newTestAdapter(provider *fakeProvider) *Adapter {
	return &Adapter{provider: provider, timePrecision: 3}
}

func TestRegistrationAndSourceOnly(t *testing.T) {
	if got := types.NewAdapter(types.IoTDB); got == nil {
		t.Fatal("IoTDB 适配器未注册")
	}
	if !types.IsSourceOnly(types.IoTDB) {
		t.Fatal("IoTDB 应声明为只读源库")
	}
	a := &Adapter{}
	if !a.SourceOnly() {
		t.Fatal("Adapter.SourceOnly() 应为 true")
	}
}

func TestConnectRejectsIncompleteConfig(t *testing.T) {
	ctx := context.Background()
	a := &Adapter{}

	if err := a.Connect(ctx, types.ConnectionConfig{Database: "db"}); err == nil || !strings.Contains(err.Error(), "主机地址不能为空") {
		t.Fatalf("缺少主机地址应报错，got: %v", err)
	}
	if err := a.Connect(ctx, types.ConnectionConfig{Host: "127.0.0.1"}); err == nil || !strings.Contains(err.Error(), "数据库名不能为空") {
		t.Fatalf("缺少数据库名应报错，got: %v", err)
	}
	if err := a.Connect(ctx, types.ConnectionConfig{Host: "127.0.0.1", Port: 70000, Database: "db"}); err == nil || !strings.Contains(err.Error(), "端口无效") {
		t.Fatalf("非法端口应报错，got: %v", err)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.Connect(canceled, types.ConnectionConfig{Host: "127.0.0.1", Database: "db"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("已取消 context 应返回 context.Canceled，got: %v", err)
	}
}

func TestGetVersion(t *testing.T) {
	provider := (&fakeProvider{}).script(fakeResult{
		columns: []string{"Version", "BuildInfo"},
		rows:    [][]any{{"2.0.10", "3c26382"}},
	})
	a := newTestAdapter(provider)
	version, err := a.GetVersion(context.Background())
	if err != nil {
		t.Fatalf("GetVersion 失败: %v", err)
	}
	if version != "IoTDB 2.0.10" {
		t.Fatalf("version = %q, want %q", version, "IoTDB 2.0.10")
	}
	if len(provider.executed) != 1 || provider.executed[0] != "SHOW VERSION" {
		t.Fatalf("未按预期执行 SHOW VERSION: %v", provider.executed)
	}
	if len(provider.timeouts) != 1 || provider.timeouts[0] <= 0 {
		t.Fatalf("查询超时应为正数: %v", provider.timeouts)
	}
}

func TestGetTablesSorted(t *testing.T) {
	provider := (&fakeProvider{}).script(fakeResult{
		columns: []string{"TableName", "TTL(ms)", "Comment"},
		rows: [][]any{
			{"zeta", "INF", "z comment"},
			{"alpha", "INF", nil},
		},
	})
	a := newTestAdapter(provider)
	tables, err := a.GetTables(context.Background())
	if err != nil {
		t.Fatalf("GetTables 失败: %v", err)
	}
	if len(tables) != 2 || tables[0].Name != "alpha" || tables[1].Name != "zeta" {
		t.Fatalf("表列表未按名称排序: %+v", tables)
	}
	if tables[1].Comment != "z comment" {
		t.Fatalf("表注释未映射: %+v", tables[1])
	}
}

func TestGetTableSchemaMapsTimeTagsAndFields(t *testing.T) {
	provider := (&fakeProvider{}).script(eventsDescResult())
	a := newTestAdapter(provider)
	schema, err := a.GetTableSchema(context.Background(), "events")
	if err != nil {
		t.Fatalf("GetTableSchema 失败: %v", err)
	}
	if schema.Name != "events" {
		t.Fatalf("schema.Name = %q", schema.Name)
	}
	if len(schema.Columns) != 8 {
		t.Fatalf("列数 = %d, want 8", len(schema.Columns))
	}
	if len(schema.Indexes) != 1 {
		t.Fatalf("主键索引数量 = %d, want 1", len(schema.Indexes))
	}
	wantPK := []string{"event_ts", "site", "device"}
	if got := schema.Indexes[0].Columns; strings.Join(got, ",") != strings.Join(wantPK, ",") {
		t.Fatalf("主键 = %v, want %v", got, wantPK)
	}
	byName := map[string]types.ColumnMeta{}
	for _, col := range schema.Columns {
		byName[col.Name] = col
	}
	cases := []struct {
		name      string
		baseType  string
		primary   bool
		nullable  bool
		precision int
	}{
		{"event_ts", "TIMESTAMP", true, false, 3},
		{"site", "VARCHAR", true, false, 0},
		{"model", "TEXT", false, true, 0},
		{"temp", "FLOAT", false, true, 0},
		{"note", "TEXT", false, true, 0},
		{"raw", "BLOB", false, true, 0},
		{"day", "DATE", false, true, 0},
	}
	for _, c := range cases {
		col, ok := byName[c.name]
		if !ok {
			t.Fatalf("缺少列 %s", c.name)
		}
		if col.BaseType != c.baseType || col.IsPrimaryKey != c.primary || col.Nullable != c.nullable {
			t.Errorf("列 %s = base=%s primary=%v nullable=%v, want base=%s primary=%v nullable=%v",
				c.name, col.BaseType, col.IsPrimaryKey, col.Nullable, c.baseType, c.primary, c.nullable)
		}
		if c.precision == 0 {
			if col.TimePrecision != nil {
				t.Errorf("列 %s 不应携带时间精度: %d", c.name, *col.TimePrecision)
			}
		} else if col.TimePrecision == nil || *col.TimePrecision != c.precision {
			t.Errorf("列 %s 时间精度 = %v, want %d", c.name, col.TimePrecision, c.precision)
		}
	}
	if got := provider.executed[0]; got != `DESC "events"` {
		t.Fatalf("DESC SQL = %q", got)
	}
}

func TestGetTableSchemaRejectsInvalidMetadata(t *testing.T) {
	descColumns := []string{"ColumnName", "DataType", "Category"}
	cases := []struct {
		name string
		rows [][]any
		want string
	}{
		{
			name: "no time column",
			rows: [][]any{{"site", "STRING", "TAG"}, {"temp", "FLOAT", "FIELD"}},
			want: "缺少 TIME 列",
		},
		{
			name: "two time columns",
			rows: [][]any{{"ts1", "TIMESTAMP", "TIME"}, {"ts2", "TIMESTAMP", "TIME"}, {"temp", "FLOAT", "FIELD"}},
			want: "多个 TIME 列",
		},
		{
			name: "tag not string",
			rows: [][]any{{"ts", "TIMESTAMP", "TIME"}, {"site", "INT32", "TAG"}, {"temp", "FLOAT", "FIELD"}},
			want: "TAG 列",
		},
		{
			name: "time not timestamp",
			rows: [][]any{{"ts", "INT64", "TIME"}, {"temp", "FLOAT", "FIELD"}},
			want: "TIME 列",
		},
		{
			name: "unknown category",
			rows: [][]any{{"ts", "TIMESTAMP", "TIME"}, {"x", "FLOAT", "UNKNOWN"}},
			want: "不支持的列类别",
		},
		{
			name: "unsupported type",
			rows: [][]any{{"ts", "TIMESTAMP", "TIME"}, {"x", "VECTOR", "FIELD"}},
			want: "不支持的 IoTDB 数据类型",
		},
		{
			name: "empty schema",
			rows: nil,
			want: "没有列",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			provider := (&fakeProvider{}).script(fakeResult{columns: descColumns, rows: c.rows})
			a := newTestAdapter(provider)
			_, err := a.GetTableSchema(context.Background(), "events")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want contains %q", err, c.want)
			}
		})
	}
}

func TestGetTableSchemaSupportsLegacyCategoryAliases(t *testing.T) {
	provider := (&fakeProvider{}).script(fakeResult{
		columns: []string{"ColumnName", "DataType", "Category"},
		rows: [][]any{
			{"ts", "TIMESTAMP", "TIME"},
			{"site", "STRING", "ID"},
			{"temp", "FLOAT", "MEASUREMENT"},
		},
	})
	a := newTestAdapter(provider)
	schema, err := a.GetTableSchema(context.Background(), "legacy")
	if err != nil {
		t.Fatalf("GetTableSchema 失败: %v", err)
	}
	if len(schema.Indexes) != 1 || strings.Join(schema.Indexes[0].Columns, ",") != "ts,site" {
		t.Fatalf("legacy TAG 类别未映射为主键: %+v", schema.Indexes)
	}
}

func TestReadDataBuildsOrderedOffsetQueryAndRows(t *testing.T) {
	ts := time.Date(2024, 11, 26, 13, 37, 0, 123_000_000, time.UTC)
	provider := (&fakeProvider{}).script(
		eventsDescResult(),
		eventsDataResult([]any{ts, "Beijing", "d1", "A", float32(90.5), "hello", []byte{1, 2}, time.Date(2024, 11, 26, 0, 0, 0, 0, time.UTC)}),
	)
	a := newTestAdapter(provider)
	rows, err := a.ReadData(context.Background(), "events", 5, 10)
	if err != nil {
		t.Fatalf("ReadData 失败: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("行数 = %d, want 1", len(rows))
	}
	row := rows[0]
	if row["site"] != "Beijing" || row["device"] != "d1" || row["note"] != "hello" {
		t.Fatalf("行数据不正确: %+v", row)
	}
	if got, ok := row["temp"].(float32); !ok || got != 90.5 {
		t.Fatalf("temp = %#v", row["temp"])
	}
	wantSQL := `SELECT "event_ts", "site", "device", "model", "temp", "note", "raw", "day" FROM "events" ORDER BY "event_ts" ASC NULLS LAST, "site" ASC NULLS LAST, "device" ASC NULLS LAST LIMIT 10 OFFSET 5`
	if len(provider.executed) != 2 || provider.executed[1] != wantSQL {
		t.Fatalf("数据查询 SQL = %q, want %q", provider.executed, wantSQL)
	}
}

func TestReadDataRejectsNullTag(t *testing.T) {
	ts := time.Date(2024, 11, 26, 13, 37, 0, 0, time.UTC)
	provider := (&fakeProvider{}).script(
		eventsDescResult(),
		eventsDataResult([]any{ts, nil, "d1", nil, float32(1), nil, nil, nil}),
	)
	a := newTestAdapter(provider)
	_, err := a.ReadData(context.Background(), "events", 0, 10)
	if err == nil {
		t.Fatal("含 NULL TAG 的行应报错")
	}
	if !strings.Contains(err.Error(), "主键列 site") || !strings.Contains(err.Error(), "NULL") {
		t.Fatalf("错误信息未指出 NULL 主键列: %v", err)
	}
}

func TestReadDataRespectsCanceledContext(t *testing.T) {
	provider := &fakeProvider{}
	a := newTestAdapter(provider)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := a.ReadData(ctx, "events", 0, 10)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(provider.executed) != 0 {
		t.Fatalf("取消后不应执行查询: %v", provider.executed)
	}
}

func TestReadDataKeysetCompositeBuildsLexicographicCursor(t *testing.T) {
	ts := time.Date(2024, 11, 26, 13, 37, 0, 123_000_000, time.UTC)
	provider := (&fakeProvider{}).script(
		eventsDescResult(),
		eventsDataResult([]any{ts, "Shanghai", "d2", nil, nil, nil, nil, nil}),
	)
	a := newTestAdapter(provider)
	rows, err := a.ReadDataKeysetComposite(context.Background(), "events",
		[]string{"event_ts", "site", "device"}, []any{ts, "O'Reilly", "d1"}, 2)
	if err != nil {
		t.Fatalf("ReadDataKeysetComposite 失败: %v", err)
	}
	if len(rows) != 1 || rows[0]["site"] != "Shanghai" {
		t.Fatalf("行数据不正确: %+v", rows)
	}
	wantSQL := `SELECT "event_ts", "site", "device", "model", "temp", "note", "raw", "day" FROM "events" WHERE (("event_ts" > 2024-11-26T13:37:00.123 OR "event_ts" IS NULL) OR ("event_ts" = 2024-11-26T13:37:00.123 AND ("site" > 'O''Reilly' OR "site" IS NULL)) OR ("event_ts" = 2024-11-26T13:37:00.123 AND "site" = 'O''Reilly' AND ("device" > 'd1' OR "device" IS NULL))) ORDER BY "event_ts" ASC NULLS LAST, "site" ASC NULLS LAST, "device" ASC NULLS LAST LIMIT 2`
	if len(provider.executed) != 2 || provider.executed[1] != wantSQL {
		t.Fatalf("复合游标 SQL = %q\nwant %q", provider.executed, wantSQL)
	}
}

func TestReadDataKeysetCompositeValidation(t *testing.T) {
	ts := time.Date(2024, 11, 26, 13, 37, 0, 123_000_000, time.UTC)
	provider := (&fakeProvider{}).script(eventsDescResult(), eventsDescResult(), eventsDescResult())
	a := newTestAdapter(provider)

	if _, err := a.ReadDataKeysetComposite(context.Background(), "events", []string{"event_ts", "site"}, nil, 2); err == nil || !strings.Contains(err.Error(), "不一致") {
		t.Fatalf("主键列不匹配应报错，got: %v", err)
	}
	if _, err := a.ReadDataKeysetComposite(context.Background(), "events", []string{"event_ts", "site", "device"}, []any{ts}, 2); err == nil || !strings.Contains(err.Error(), "数量") {
		t.Fatalf("游标数量不匹配应报错，got: %v", err)
	}
	if _, err := a.ReadDataKeysetComposite(context.Background(), "events", []string{"event_ts", "site", "device"}, []any{ts, nil, "d1"}, 2); err == nil || !strings.Contains(err.Error(), "NULL") {
		t.Fatalf("NULL TAG 游标应报错，got: %v", err)
	}
}

func TestReadDataKeysetSingleColumn(t *testing.T) {
	ts := time.Date(2024, 11, 26, 13, 37, 0, 123_000_000, time.UTC)
	desc := fakeResult{
		columns: []string{"ColumnName", "DataType", "Category"},
		rows: [][]any{
			{"ts", "TIMESTAMP", "TIME"},
			{"temp", "FLOAT", "FIELD"},
		},
	}
	provider := (&fakeProvider{}).script(
		desc,
		fakeResult{columns: []string{"ts", "temp"}, rows: [][]any{{ts, float32(2.5)}}},
	)
	a := newTestAdapter(provider)
	rows, err := a.ReadDataKeyset(context.Background(), "simple", "ts", ts, 10)
	if err != nil {
		t.Fatalf("ReadDataKeyset 失败: %v", err)
	}
	if len(rows) != 1 || rows[0]["ts"] != ts {
		t.Fatalf("行数据不正确: %+v", rows)
	}
	wantSQL := `SELECT "ts", "temp" FROM "simple" WHERE "ts" > 2024-11-26T13:37:00.123 ORDER BY "ts" ASC NULLS LAST LIMIT 10`
	if provider.executed[1] != wantSQL {
		t.Fatalf("单列游标 SQL = %q, want %q", provider.executed[1], wantSQL)
	}

	// 复合主键表不能走单列 keyset，必须由调用方使用复合游标。
	provider2 := (&fakeProvider{}).script(eventsDescResult())
	a2 := newTestAdapter(provider2)
	if _, err := a2.ReadDataKeyset(context.Background(), "events", "event_ts", ts, 10); err == nil || !strings.Contains(err.Error(), "复合主键") {
		t.Fatalf("复合主键表调用 ReadDataKeyset 应报错，got: %v", err)
	}
}

func TestGetRowCountAndTableExists(t *testing.T) {
	provider := (&fakeProvider{}).script(
		fakeResult{columns: []string{"_col0"}, rows: [][]any{{int64(42)}}},
		fakeResult{columns: []string{"TableName"}, rows: [][]any{{"Events"}}},
		fakeResult{columns: []string{"TableName"}, rows: [][]any{{"Events"}}},
	)
	a := newTestAdapter(provider)
	count, err := a.GetRowCount(context.Background(), "events")
	if err != nil || count != 42 {
		t.Fatalf("GetRowCount = %d, err = %v", count, err)
	}
	exists, err := a.TableExists(context.Background(), "events")
	if err != nil || !exists {
		t.Fatalf("TableExists(events) = %v, err = %v", exists, err)
	}
	exists, err = a.TableExists(context.Background(), "other")
	if err != nil || exists {
		t.Fatalf("TableExists(other) = %v, err = %v", exists, err)
	}
}

func TestUnsupportedTargetOperations(t *testing.T) {
	a := &Adapter{}
	ctx := context.Background()
	checks := []struct {
		name string
		err  error
	}{
		{"GenerateCreateTableDDL", func() error { _, err := a.GenerateCreateTableDDL(types.TableSchema{}); return err }()},
		{"GenerateDropTableDDL", func() error { _, err := a.GenerateDropTableDDL("t"); return err }()},
		{"BackupTable", func() error { _, err := a.BackupTable(ctx, "t"); return err }()},
		{"RestoreFromBackup", a.RestoreFromBackup(ctx, "bak", "t")},
		{"DropBackup", a.DropBackup(ctx, "bak")},
		{"WriteData", a.WriteData(ctx, "t", []string{"a"}, []types.Row{{"a": 1}})},
		{"ExecContext", a.ExecContext(ctx, "DROP TABLE t")},
		{"GenerateTriggerDDL", func() error { _, err := a.GenerateTriggerDDL(types.TriggerMeta{}, types.MySQL); return err }()},
		{"GenerateRoutineDDL", func() error { _, err := a.GenerateRoutineDDL(types.RoutineMeta{}, types.MySQL); return err }()},
	}
	for _, c := range checks {
		if !errors.Is(c.err, errTargetUnsupported) {
			t.Errorf("%s err = %v, want errTargetUnsupported", c.name, c.err)
		}
	}
	if triggers, err := a.GetTriggers(ctx); err != nil || len(triggers) != 0 {
		t.Errorf("GetTriggers = %v, %v", triggers, err)
	}
	if routines, err := a.GetRoutines(ctx); err != nil || len(routines) != 0 {
		t.Errorf("GetRoutines = %v, %v", routines, err)
	}
}

func TestMapType(t *testing.T) {
	a := &Adapter{}
	cases := map[string]string{
		"INT":       "INT32",
		"BIGINT":    "INT64",
		"FLOAT":     "FLOAT",
		"DOUBLE":    "DOUBLE",
		"BOOLEAN":   "BOOLEAN",
		"VARCHAR":   "STRING",
		"TEXT":      "TEXT",
		"BLOB":      "BLOB",
		"DATE":      "DATE",
		"TIMESTAMP": "TIMESTAMP",
	}
	for base, want := range cases {
		if got := a.MapType(types.ColumnMeta{BaseType: base, DataType: base}); got != want {
			t.Errorf("MapType(%s) = %q, want %q", base, got, want)
		}
	}
}

func TestSQLHelpersQuoteLiterals(t *testing.T) {
	if got := quoteIdent(`weird"table`); got != `"weird""table"` {
		t.Fatalf("quoteIdent = %q", got)
	}
	if got := sqlStringLiteral(`O'Reilly\path`); got != `'O''Reilly\path'` {
		t.Fatalf("sqlStringLiteral = %q", got)
	}
}

func TestCloseClearsProvider(t *testing.T) {
	provider := &fakeProvider{}
	a := newTestAdapter(provider)
	if err := a.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}
	if provider.closeCount != 1 {
		t.Fatalf("provider.Close 调用次数 = %d, want 1", provider.closeCount)
	}
	if _, err := a.GetTables(context.Background()); !errors.Is(err, errNotConnected) && !strings.Contains(err.Error(), "尚未连接") {
		t.Fatalf("关闭后查询应报未连接，got: %v", err)
	}
}

func TestParseTimePrecision(t *testing.T) {
	cases := []struct {
		text    string
		want    int
		wantErr bool
	}{
		{"2024-11-26T13:37:00.123Z", 3, false},
		{"2024-11-26T13:37:00.123456+08:00", 6, false},
		{"2024-11-26T13:37:00.123456789Z", 9, false},
		{"2024-11-26T13:37:00Z", 0, true},
		{"2024-11-26T13:37:00.12Z", 0, true},
	}
	for _, c := range cases {
		got, err := parseTimePrecision(c.text)
		if (err != nil) != c.wantErr {
			t.Errorf("parseTimePrecision(%q) err = %v, wantErr=%v", c.text, err, c.wantErr)
			continue
		}
		if !c.wantErr && got != c.want {
			t.Errorf("parseTimePrecision(%q) = %d, want %d", c.text, got, c.want)
		}
	}
}

func TestGetTableSchemaSetsTimePrecisionForTimestampColumns(t *testing.T) {
	provider := (&fakeProvider{}).script(fakeResult{
		columns: []string{"ColumnName", "DataType", "Category"},
		rows: [][]any{
			{"ts", "TIMESTAMP", "TIME"},
			{"site", "STRING", "TAG"},
			{"seen_at", "TIMESTAMP", "FIELD"},
			{"day", "DATE", "FIELD"},
		},
	})
	a := &Adapter{provider: provider, timePrecision: 6}
	schema, err := a.GetTableSchema(context.Background(), "events")
	if err != nil {
		t.Fatalf("GetTableSchema 失败: %v", err)
	}
	byName := map[string]types.ColumnMeta{}
	for _, col := range schema.Columns {
		byName[col.Name] = col
	}
	for _, name := range []string{"ts", "seen_at"} {
		col := byName[name]
		if col.TimePrecision == nil || *col.TimePrecision != 6 {
			t.Errorf("列 %s 时间精度 = %v, want 6", name, col.TimePrecision)
		}
	}
	for _, name := range []string{"site", "day"} {
		if col := byName[name]; col.TimePrecision != nil {
			t.Errorf("列 %s 不应携带时间精度: %d", name, *col.TimePrecision)
		}
	}
}

func TestValidateSourceTableRejectsNullTag(t *testing.T) {
	provider := (&fakeProvider{}).script(
		eventsDescResult(),
		fakeResult{columns: []string{"site", "device"}, rows: [][]any{{nil, "d1"}}},
	)
	a := newTestAdapter(provider)
	err := a.ValidateSourceTable(context.Background(), "events")
	if err == nil {
		t.Fatal("含 NULL TAG 的表预检应报错")
	}
	if !strings.Contains(err.Error(), "events") || !strings.Contains(err.Error(), "site") || !strings.Contains(err.Error(), "NULL") {
		t.Fatalf("预检错误未指出表名和空 TAG 列: %v", err)
	}
	wantSQL := `SELECT "site", "device" FROM "events" WHERE "site" IS NULL OR "device" IS NULL LIMIT 1`
	if len(provider.executed) != 2 || provider.executed[1] != wantSQL {
		t.Fatalf("空 TAG 预检 SQL = %q, want %q", provider.executed, wantSQL)
	}
}

func TestValidateSourceTablePassesWithoutNullTag(t *testing.T) {
	provider := (&fakeProvider{}).script(
		eventsDescResult(),
		fakeResult{columns: []string{"site", "device"}},
	)
	a := newTestAdapter(provider)
	if err := a.ValidateSourceTable(context.Background(), "events"); err != nil {
		t.Fatalf("无空 TAG 时预检不应失败: %v", err)
	}
}

func TestValidateSourceTableSkipsTablesWithoutTags(t *testing.T) {
	provider := (&fakeProvider{}).script(fakeResult{
		columns: []string{"ColumnName", "DataType", "Category"},
		rows: [][]any{
			{"ts", "TIMESTAMP", "TIME"},
			{"temp", "FLOAT", "FIELD"},
		},
	})
	a := newTestAdapter(provider)
	if err := a.ValidateSourceTable(context.Background(), "simple"); err != nil {
		t.Fatalf("无 TAG 表预检不应失败: %v", err)
	}
	if len(provider.executed) != 1 {
		t.Fatalf("无 TAG 表不应执行空 TAG 查询: %v", provider.executed)
	}
}
