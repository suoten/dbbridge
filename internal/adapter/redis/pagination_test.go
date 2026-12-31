package redis

import (
	"math"
	"testing"
)

func TestRedisPageBounds(t *testing.T) {
	for _, tt := range []struct {
		name       string
		total      int
		offset     int
		limit      int
		wantStart  int
		wantEnd    int
		wantErr    bool
	}{
		{name: "first page", total: 10, offset: 0, limit: 3, wantStart: 0, wantEnd: 3},
		{name: "middle page", total: 10, offset: 4, limit: 3, wantStart: 4, wantEnd: 7},
		{name: "last partial page", total: 10, offset: 8, limit: 5, wantStart: 8, wantEnd: 10},
		{name: "offset at end", total: 10, offset: 10, limit: 3, wantStart: 10, wantEnd: 10},
		{name: "offset beyond end", total: 10, offset: 20, limit: 3, wantStart: 10, wantEnd: 10},
		{name: "zero limit", total: 10, offset: 4, limit: 0, wantStart: 4, wantEnd: 4},
		{name: "negative limit", total: 10, offset: 4, limit: -1, wantStart: 4, wantEnd: 4},
		{name: "maximum limit does not overflow", total: 10, offset: 4, limit: math.MaxInt, wantStart: 4, wantEnd: 10},
		{name: "negative offset rejected", total: 10, offset: -1, limit: 3, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			start, end, err := redisPageBounds(tt.total, tt.offset, tt.limit)
			if (err != nil) != tt.wantErr {
				t.Fatalf("redisPageBounds() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if start != tt.wantStart || end != tt.wantEnd {
				t.Fatalf("redisPageBounds() = [%d:%d], want [%d:%d]", start, end, tt.wantStart, tt.wantEnd)
			}
		})
	}
}
