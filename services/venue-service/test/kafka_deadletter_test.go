package test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	appkafka "github.com/acme/venue-service/internal/kafka"
)

type reservationHandler func(reservationID string) error

func (h reservationHandler) OnOrderCancelled(_ context.Context, reservationID string) error {
	return h(reservationID)
}

func (h reservationHandler) OnOrderCompleted(_ context.Context, reservationID, _ string) error {
	return h(reservationID)
}

func TestOrderConsumerDeadLetters(t *testing.T) {
	record := func(id string) []byte {
		return fmt.Appendf(nil, `{"specversion":"1.0","time":"2026-01-01T00:00:00Z","data":{"orderId":%q,"reservationId":%q}}`, id, id)
	}
	for _, source := range []string{"orders.order.cancelled", "orders.order.completed"} {
		t.Run(source, func(t *testing.T) {
			runDeadLetterTests(t, consumerUnderTest{
				source:      source,
				alsoSources: []string{"orders.order.cancelled", "orders.order.completed"},
				deadLetters: []string{source + ".dlq"},
				attempts:    3,
				// Both topics share one code path; the second only has to show
				// that its own records reach its own .dlq.
				recordsOnly: source != "orders.order.cancelled",
				record:      record,
				malformed: []string{
					`{"` + payloadMarker,
					`{"specversion":"1.0","time":"` + payloadMarker + `","data":{}}`,
					`{"specversion":"1.0","data":"` + payloadMarker + `"}`,
					`{"specversion":"1.0","data":null}`,
				},
				// A general-admission order has no reservation and is not a failure.
				valid: []string{"good"},
				start: func(t *testing.T, brokers, group string, log *zap.Logger, handle func(string) error) func(context.Context) {
					t.Helper()
					producer, err := appkafka.NewProducer([]string{brokers}, log)
					require.NoError(t, err)
					t.Cleanup(producer.Close)
					consumer, err := appkafka.NewOrderConsumer([]string{brokers}, group,
						reservationHandler(handle), producer, log)
					require.NoError(t, err)
					return consumer.Start
				},
			})
		})
	}
}
