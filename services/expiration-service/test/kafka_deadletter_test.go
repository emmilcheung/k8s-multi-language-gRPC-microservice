package integration_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	appkafka "github.com/acme/expiration-service/internal/kafka"
)

func TestOrderConsumerDeadLetters(t *testing.T) {
	record := func(id string) []byte {
		return fmt.Appendf(nil, `{"specversion":"1.0","data":{"orderId":%q,"expiresAt":"2026-01-01T00:00:00Z"}}`, id)
	}
	runDeadLetterTests(t, consumerUnderTest{
		source: appkafka.TopicOrderCreated,
		// The second is where these records used to go; it is broken too, so
		// that no .dlq accepts anything while the test holds the record.
		deadLetters: []string{appkafka.TopicOrderCreated + ".dlq", "expiration.order.expiration_complete.dlq"},
		attempts:    3,
		record:      record,
		malformed: []string{
			`{"` + payloadMarker,
			`{"specversion":"1.0","data":"` + payloadMarker + `"}`,
			`{"specversion":"1.0","data":null}`,
			`{"specversion":"1.0","data":{"orderId":"` + idBad + `","expiresAt":"` + payloadMarker + `"}}`,
			string(record(payloadMarker)),
		},
		valid: []string{idGood},
		start: func(t *testing.T, brokers, group string, log *zap.Logger, handle func(string) error) func(context.Context) {
			t.Helper()
			producer, err := appkafka.NewProducer([]string{brokers}, log)
			require.NoError(t, err)
			t.Cleanup(producer.Close)
			consumer, err := appkafka.NewConsumer([]string{brokers}, group, producer, log)
			require.NoError(t, err)
			t.Cleanup(consumer.Close)
			return func(ctx context.Context) {
				consumer.Start(ctx, func(_ context.Context, data appkafka.OrderCreatedData) error {
					// As in cmd/server: an unparsable expiry fails the record.
					if _, err := time.Parse(time.RFC3339, data.ExpiresAt); err != nil {
						return fmt.Errorf("parse expiresAt: not an RFC 3339 time")
					}
					// As a scheduler or database error would, quote the id.
					if strings.Contains(data.OrderID, payloadMarker) {
						return fmt.Errorf("enqueue expiration task %q", data.OrderID)
					}
					return handle(data.OrderID)
				})
			}
		},
	})
}
