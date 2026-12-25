package kafka

import (
	"errors"
	"fmt"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// ErrMalformedID marks a record that no retry can fix. Neither it nor an error
// wrapping it carries the value: unvalidated data stays out of logs, spans and
// .dlq headers.
var ErrMalformedID = errors.New("malformed event: identifier is not a UUID")

// IsUUID reports whether s is a UUID in the 36-character form that
// order-service and ticket-service write. uuid.Parse alone also accepts
// wrappers it does not check.
func IsUUID(s string) bool {
	_, err := uuid.Parse(s)
	return len(s) == 36 && err == nil
}

// checkOrderIDs checks the identifiers of an order event that are logged or
// queried here. One that is absent is left to the handler.
func checkOrderIDs(orderID, ticketID, reservationID string) error {
	for _, id := range []struct{ field, value string }{
		{"orderId", orderID}, {"ticketId", ticketID}, {"reservationId", reservationID},
	} {
		if id.value != "" && !IsUUID(id.value) {
			return fmt.Errorf("%s: %w", id.field, ErrMalformedID)
		}
	}
	return nil
}

// keyField logs a record key only when it is an identifier: any other key is
// unvalidated data.
func keyField(key []byte) zap.Field {
	if !IsUUID(string(key)) {
		return zap.Skip()
	}
	return zap.String("key", string(key))
}
