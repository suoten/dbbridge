package influxdb

import "testing"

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
