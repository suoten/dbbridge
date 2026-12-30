package influxdb

import (
	"strings"
	"testing"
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
