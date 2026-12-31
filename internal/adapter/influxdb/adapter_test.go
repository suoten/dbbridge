package influxdb

import (
	"strings"
	"testing"
	"time"
)

func TestFluxString(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "plain", in: "metrics", want: "\"metrics\""},
		{name: "quote", in: `metric"name`, want: "\"metric\\\"name\""},
		{name: "backslash", in: `metric\name`, want: "\"metric\\\\name\""},
		{name: "newline", in: "metric\nname", want: "\"metric\\nname\""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := fluxString(tt.in); got != tt.want {
				t.Fatalf("fluxString(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestBuildReadQueryUsesGlobalDeterministicPagination(t *testing.T) {
	query := buildReadQuery("metrics", "cpu", 25, 50)
	for _, fragment := range []string{
		`from(bucket: "metrics")`,
		`r._measurement == "cpu"`,
		`|> group()`,
		`|> sort(columns: ["_time"])`,
		`|> limit(n: 50, offset: 25)`,
	} {
		if !strings.Contains(query, fragment) {
			t.Errorf("query %q does not contain %q", query, fragment)
		}
	}
}

func TestBuildReadQueryEscapesIdentifiers(t *testing.T) {
	query := buildReadQuery("bucket\"name", "measurement\\name", 0, 10)
	if strings.Contains(query, "bucket\"name") || strings.Contains(query, "measurement\\name") {
		t.Fatalf("query contains unescaped identifier: %q", query)
	}
	if !strings.Contains(query, "bucket\\\"name") || !strings.Contains(query, "measurement\\\\name") {
		t.Fatalf("query does not contain escaped identifiers: %q", query)
	}
}

func TestInfluxRecordString(t *testing.T) {
	tests := []struct {
		name    string
		value   any
		want    string
		wantErr bool
	}{
		{name: "valid", value: "cpu", want: "cpu"},
		{name: "empty", value: "", wantErr: true},
		{name: "unexpected type", value: int64(1), wantErr: true},
		{name: "nil", value: nil, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := influxRecordString(tt.value, "measurement name")
			if (err != nil) != tt.wantErr {
				t.Fatalf("influxRecordString() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && got != tt.want {
				t.Fatalf("influxRecordString() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestInfluxTimestamp(t *testing.T) {
	want := time.Date(2026, 12, 30, 10, 20, 30, 123456789, time.UTC)
	tests := []struct {
		name    string
		value   any
		want    time.Time
		wantErr bool
	}{
		{name: "native time", value: want, want: want},
		{name: "RFC3339 nano", value: want.Format(time.RFC3339Nano), want: want},
		{name: "invalid string", value: "not-a-time", wantErr: true},
		{name: "unsupported type", value: int64(123), wantErr: true},
		{name: "nil", value: nil, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := influxTimestamp(tt.value)
			if (err != nil) != tt.wantErr {
				t.Fatalf("influxTimestamp() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && !got.Equal(tt.want) {
				t.Fatalf("influxTimestamp() = %s, want %s", got, tt.want)
			}
		})
	}
}
