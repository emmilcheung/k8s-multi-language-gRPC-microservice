package repository

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestInPriceRange_ShouldCompareTheAmountShown_WhenPricesHaveFourDecimals(t *testing.T) {
	limit := func(v float64) *float64 { return &v }
	for _, tc := range []struct {
		price     string
		low, high *float64
		want      bool
	}{
		{"50.004", nil, limit(50), true}, // shown as 50.00
		{"50.0049", nil, limit(50), true},
		{"50.005", nil, limit(50), false}, // shown as 50.01
		{"24.995", limit(25), nil, true},  // shown as 25.00
		{"24.9949", limit(25), nil, false},
		{"24.995", nil, limit(25), true},
		{"1.005", limit(1.01), limit(1.01), true},
		{"1.005", nil, limit(1), false},
		{"10.075", limit(10.08), limit(10.08), true},
		{"19.99", limit(19.99), limit(19.99), true},
		{"20", nil, limit(19.99), false},
		{"19.996", nil, limit(19.999), false}, // shown as 20.00
		{"19.994", limit(19.991), nil, false}, // shown as 19.99
		{"0", limit(0), limit(0), true},
		{"007.5", limit(7.5), limit(7.5), true},
		{"999999999999999.9999", limit(100), nil, true},
		{"-5.00", nil, limit(50), false},
		{"", nil, limit(50), false},
		{"abc", limit(0), nil, false},
		{"NaN", limit(0), nil, false},
		{"1e1", limit(0), limit(50), false},
		{"10\n", limit(0), limit(50), false},
		{"abc", nil, nil, true}, // no limit asked for
	} {
		assert.Equal(t, tc.want, InPriceRange(tc.price, tc.low, tc.high), "%q", tc.price)
	}
}
