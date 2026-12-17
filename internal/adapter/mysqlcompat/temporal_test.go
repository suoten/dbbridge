package mysqlcompat

import "testing"

func TestMySQLTemporalPrecisionFromColumnType(t *testing.T) {
	cases := []struct {
		columnType string
		dataType   string
		want       int
		wantNil    bool
	}{
		{"timestamp(3)", "timestamp", 3, false},
		{"timestamp", "timestamp", 0, false},
		{"datetime(6)", "datetime", 6, false},
		{"time(2)", "time", 2, false},
		{"date", "date", 0, true},
		{"varchar(255)", "varchar", 0, true},
	}
	for _, c := range cases {
		got := mysqlTemporalPrecision(c.columnType, c.dataType)
		if c.wantNil {
			if got != nil {
				t.Errorf("mysqlTemporalPrecision(%q, %q) = %d, want nil", c.columnType, c.dataType, *got)
			}
			continue
		}
		if got == nil || *got != c.want {
			t.Errorf("mysqlTemporalPrecision(%q, %q) = %v, want %d", c.columnType, c.dataType, got, c.want)
		}
	}
}
