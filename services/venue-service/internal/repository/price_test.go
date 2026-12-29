package repository

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidPrice(t *testing.T) {
	for price, want := range map[string]bool{
		"0": true, "12.5": true, "12.50": true, "0009.99": true, "9999999999.98": true, "9999999999.99": true,
		"9999999999.995": false, "10000000000": false, "10000000000.00": false, "1.005": false,
		"-1": false, "": false, "1e3": false, "NaN": false, " 5": false, "5\n": false,
	} {
		assert.Equal(t, want, ValidPrice(price), "%q", price)
	}
}
