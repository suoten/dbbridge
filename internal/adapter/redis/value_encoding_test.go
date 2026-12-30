package redis

import (
	"encoding/json"
	"testing"
)

func TestEncodeRedisValue(t *testing.T) {
	tests := []struct {
		name    string
		kind    string
		value   any
		want    string
		wantErr bool
	}{
		{name: "string", kind: "string", value: "hello", want: "hello"},
		{name: "hash", kind: "hash", value: map[string]string{"field": "value"}, want: `{"field":"value"}`},
		{name: "list", kind: "list", value: []string{"a", "b"}, want: `["a","b"]`},
		{name: "set", kind: "set", value: []string{"b", "a"}, want: `["b","a"]`},
		{name: "sorted set", kind: "zset", value: []map[string]any{{"Member": "a", "Score": 1}}, want: `[{"Member":"a","Score":1}]`},
		{name: "invalid string runtime type", kind: "string", value: 42, wantErr: true},
		{name: "unsupported JSON value", kind: "hash", value: make(chan int), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := encodeRedisValue(tt.kind, tt.value)
				if (err != nil) != tt.wantErr {
					t.Fatalf("encodeRedisValue() error = %v, wantErr %v", err, tt.wantErr)
				}
				if err != nil {
					return
				}
				if got != tt.want {
					t.Fatalf("encodeRedisValue() = %q, want %q", got, tt.want)
				}
				if tt.kind != "string" {
					var decoded any
					if err := json.Unmarshal([]byte(got), &decoded); err != nil {
						t.Fatalf("encoded value is not valid JSON: %v", err)
					}
				}
			})
	}
}
