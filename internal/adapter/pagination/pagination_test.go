package pagination

import (
	"math"
	"testing"
)

func TestOffsetFetchLimit(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	cases := []struct {
		name string
		offset, limit, want int
		wantErr bool
	}{
		{name: "normal", offset: 10, limit: 5, want: 15},
		{name: "zero limit", offset: 10, limit: 0},
		{name: "negative limit", offset: 10, limit: -1},
		{name: "negative offset", offset: -1, limit: 5, wantErr: true},
		{name: "overflow", offset: maxInt, limit: 1, wantErr: true},
		{name: "maximum safe sum", offset: maxInt - 1, limit: 1, want: maxInt},
	}
	_ = math.MaxInt
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := OffsetFetchLimit(tc.offset, tc.limit)
			if (err != nil) != tc.wantErr { t.Fatalf("error=%v wantErr=%v", err, tc.wantErr) }
			if err == nil && got != tc.want { t.Fatalf("got %d want %d", got, tc.want) }
		})
	}
}
