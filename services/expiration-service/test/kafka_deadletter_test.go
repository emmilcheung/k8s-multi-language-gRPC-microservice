package integration_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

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
			`{"specversion":"1.0","data":{"orderId":"` + idBad + `","expiresAt":"2026-01-01T10:00+08:60"}}`,
			`{"specversion":"1.0","data":{"orderId":"` + idBad + `","expiresAt":"2026-01-01T10:00:00+08:60"}}`,
			`{"specversion":"1.0","data":{"orderId":"` + idBad + `","expiresAt":"2026-01-01T10:00+24:00"}}`,
			`{"specversion":"1.0","data":{"orderId":"` + idBad + `","expiresAt":"2026-01-01T10:00:00+24:00"}}`,
			string(record(payloadMarker)),
			`{"specversion":"1.0","data":{"orderId":"` + idBad + `"}}`,
		},
		valid: []string{idGood},
		// Java leaves the seconds out when they are zero.
		validValues: []string{`{"specversion":"1.0","data":{"orderId":"` + idGood + `","expiresAt":"2026-01-01T10:00Z"}}`,
			`{"specversion":"1.0","data":{"orderId":"` + idGood + `","expiresAt":"2026-01-01T10:00+08:00"}}`,
			`{"specversion":"1.0","data":{"orderId":"` + idGood + `","expiresAt":"2026-01-01T10:00:00.123456789-05:30"}}`},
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
					if _, err := data.Expiry(); err != nil {
						return err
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
