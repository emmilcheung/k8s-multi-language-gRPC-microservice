package repository

import "regexp"

// priceFormat is what price_tiers.price and orders hold without rounding, NUMERIC(12,2):
// at most 9999999999.99. ticket-service and the client have the same limit.
var priceFormat = regexp.MustCompile(`^[0-9]{1,10}(\.[0-9]{1,2})?$`)

// PriceRule tells an organizer what ValidPrice accepts.
const PriceRule = `price must be a decimal string such as "0" or "12.50", at most 9999999999.99`

// ValidPrice reports whether a zone or a price tier can have this price.
func ValidPrice(raw string) bool {
	return priceFormat.MatchString(raw)
}
