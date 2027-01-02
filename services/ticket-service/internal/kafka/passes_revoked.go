package kafka

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"go.uber.org/zap"
)

// TopicPassesRevoked is written by attendance-service once per refunded order,
// after it has revoked the order's passes.
const TopicPassesRevoked = "attendance.order.passes_revoked"

// passesRevokedEvent is the part of the notice this service reads. usedSeatIds
// is only checked: general admission places have no seat.
type passesRevokedEvent struct {
	Data *struct {
		OrderID      string   `json:"orderId"`
		UsedQuantity *int     `json:"usedQuantity"`
		UsedSeatIDs  []string `json:"usedSeatIds"`
		UsedUnknown  *bool    `json:"usedUnknown"`
	} `json:"data"`
}

// handlePassesRevoked handles attendance.order.passes_revoked events. A missing
// count is never read as zero: that would return places someone already used.
func (oc *OrderConsumer) handlePassesRevoked(ctx context.Context, payload []byte) error {
	var event passesRevokedEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		// The decoder's error can quote the payload, so it is not passed on.
		return errors.New("unmarshal passes_revoked event: invalid JSON or field type")
	}
	d := event.Data
	if d == nil || d.OrderID == "" || d.UsedQuantity == nil || d.UsedUnknown == nil {
		return errors.New("passes_revoked event missing orderId, usedQuantity or usedUnknown")
	}
	if !IsUUID(d.OrderID) {
		return fmt.Errorf("orderId: %w", ErrMalformedID)
	}
	for _, id := range d.UsedSeatIDs {
		if !IsUUID(id) {
			return fmt.Errorf("usedSeatIds: %w", ErrMalformedID)
		}
	}
	if *d.UsedQuantity < 0 {
		return errors.New("passes_revoked event has a negative usedQuantity")
	}

	if err := oc.reserver.RecordPassesRevoked(ctx, d.OrderID, *d.UsedQuantity, *d.UsedUnknown); err != nil {
		return fmt.Errorf("record revoked passes of order %s: %w", d.OrderID, err)
	}
	oc.log.Info("passes_revoked: recorded",
		zap.String("orderId", d.OrderID),
		zap.Int("usedQuantity", *d.UsedQuantity),
		zap.Bool("usedUnknown", *d.UsedUnknown),
	)
	return nil
}
