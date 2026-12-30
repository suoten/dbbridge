// Package pagination contains shared validation for adapter pagination ranges.
package pagination

import "fmt"

// OffsetFetchLimit validates an offset/limit pair and returns the number of
// rows a backend without OFFSET must fetch. A zero or negative limit is empty.
func OffsetFetchLimit(offset, limit int) (int, error) {
	if offset < 0 {
		return 0, fmt.Errorf("offset must not be negative: %d", offset)
	}
	if limit <= 0 {
		return 0, nil
	}
	maxInt := int(^uint(0) >> 1)
	if offset > maxInt-limit {
		return 0, fmt.Errorf("offset + limit overflows int: offset=%d limit=%d", offset, limit)
	}
	return offset + limit, nil
}
