package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/acme/attendance-service/internal/kafka"
	"github.com/acme/attendance-service/internal/repository"
	"github.com/google/uuid"
)

// PassesRevokedEventData is the data of attendance.order.passes_revoked. The
// services that sell places read it, so its shape is a shared contract.
type PassesRevokedEventData struct {
	OrderID string `json:"orderId"`
	// UsedQuantity counts every pass of the order that had been used to enter.
	UsedQuantity int `json:"usedQuantity"`
	// UsedSeatIDs names the seats of those passes, places in priced zones
	// included. A pass without a seat adds nothing here.
	UsedSeatIDs []string `json:"usedSeatIds"`
	// UsedUnknown is true when a used pass cannot be tied to its seat or unit.
	// Consumers then return none of the order's places.
	UsedUnknown bool `json:"usedUnknown"`
}

// PassesRevokedNotice builds the outbox record for a refunded order.
// usedIssuanceKeys holds the issuance key of each pass that was already used.
func PassesRevokedNotice(orderID string, usedIssuanceKeys []string) (*repository.OutboxRow, error) {
	data := PassesRevokedEventData{
		OrderID:      canonicalID(orderID),
		UsedQuantity: len(usedIssuanceKeys),
		UsedSeatIDs:  []string{},
	}
	for _, key := range usedIssuanceKeys {
		if _, seatID, ok := strings.Cut(key, ":seat:"); ok && uuid.Validate(seatID) == nil {
			data.UsedSeatIDs = append(data.UsedSeatIDs, canonicalID(seatID))
		} else if !strings.Contains(key, ":unit:") {
			// Passes from before issuance keys carry only their own id.
			data.UsedUnknown = true
		}
	}

	dataBytes, err := json.Marshal(data)
	if err != nil {
		return nil, fmt.Errorf("marshal passes revoked data: %w", err)
	}
	id := uuid.NewString()
	payload, err := json.Marshal(kafka.CloudEvent{
		SpecVersion:     "1.0",
		Type:            kafka.TopicAttendanceOrderPassesRevoked,
		Source:          "attendance-service",
		ID:              id,
		Time:            time.Now().UTC(),
		DataContentType: "application/json",
		Data:            dataBytes,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal passes revoked envelope: %w", err)
	}
	return &repository.OutboxRow{
		ID:           id,
		Topic:        kafka.TopicAttendanceOrderPassesRevoked,
		Payload:      payload,
		TraceHeaders: json.RawMessage(`{}`),
		PartitionKey: data.OrderID,
	}, nil
}
