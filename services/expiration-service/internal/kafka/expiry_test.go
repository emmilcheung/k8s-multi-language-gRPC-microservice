package kafka

import (
	"context"
	"testing"
	"time"

	confluent "github.com/confluentinc/confluent-kafka-go/v2/kafka"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOrderCreatedData_Expiry(t *testing.T) {
	// The forms Java's OffsetDateTime.toString() writes, up to its offset limit.
	for _, value := range []string{
		"2026-01-01T10:00Z",
		"2026-01-01T10:00:05Z",
		"2026-01-01T10:00:05.123456789Z",
		"2026-01-01T10:00+08:00",
		"2026-01-01T10:00:05.5-05:30",
		"2026-01-01T10:00+14:00",
		"2026-01-01T10:00-18:00",
	} {
		_, err := OrderCreatedData{ExpiresAt: value}.Expiry()
		assert.NoError(t, err, value)
	}

	for _, value := range []string{
		"2026-01-01T10:00+08:60",
		"2026-01-01T10:00:00+08:60",
		"2026-01-01T10:00+24:00",
		"2026-01-01T10:00:00+24:00",
		"2026-01-01T10:00+18:01",
		"2026-01-01T10:00-19:00",
		"2026-01-01T1:00Z",
		"2026-01-01T10:00:00,5Z",
		"2026-02-30T10:00Z",
		"2026-01-01T10:00",
	} {
		_, err := OrderCreatedData{ExpiresAt: value}.Expiry()
		require.Error(t, err, value)
		assert.NotContains(t, err.Error(), value)
	}
}

func TestConsumer_Handle_GivesEveryOrderOneSpelling(t *testing.T) {
	msg := &confluent.Message{Value: []byte(`{"data":{"orderId":"ABCDEFAB-1234-4000-8000-000000000001","expiresAt":"2026-01-01T10:00Z"}}`)}
	var got string

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := (&Consumer{}).handle(ctx, ctx, msg, func(_ context.Context, data OrderCreatedData) error {
		got = data.OrderID
		return nil
	})

	require.NoError(t, err)
	assert.Equal(t, "abcdefab-1234-4000-8000-000000000001", got)
}
