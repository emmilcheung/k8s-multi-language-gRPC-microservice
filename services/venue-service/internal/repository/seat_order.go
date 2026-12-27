package repository

import (
	"cmp"
	"strconv"
	"strings"
)

// CompareRows ranks generated rows (R1, R2, …) numerically. Letter labels
// retain their lexical order, including AA. Keep the groups separate so
// comparisons stay transitive even in a mix of the two formats.
func CompareRows(a, b string) int {
	x, errA := strconv.Atoi(strings.TrimPrefix(a, "R"))
	y, errB := strconv.Atoi(strings.TrimPrefix(b, "R"))
	switch {
	case errA == nil && errB != nil:
		return -1
	case errA != nil && errB == nil:
		return 1
	case errA == nil && x != y:
		return cmp.Compare(x, y)
	default:
		return cmp.Compare(a, b)
	}
}
