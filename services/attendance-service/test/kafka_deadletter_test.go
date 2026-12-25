package test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	appkafka "github.com/acme/attendance-service/internal/kafka"
)

type completedHandler func(ctx context.Context, data appkafka.OrderCompletedData) error

func (h completedHandler) OnOrderCompleted(ctx context.Context, data appkafka.OrderCompletedData) error {
	return h(ctx, data)
}

func TestOrderConsumerDeadLetters(t *testing.T) {
	runDeadLetterTests(t, consumerUnderTest{
		source:      appkafka.TopicOrderCompleted,
		deadLetters: []string{appkafka.TopicOrderCompletedDLQ},
		attempts:    4,
		record: func(id string) []byte {
			return fmt.Appendf(nil, `{"specversion":"1.0","time":"2026-01-01T00:00:00Z","data":{"orderId":%q}}`, id)
		},
		malformed: []string{
			`{"` + payloadMarker,
			`{"specversion":"1.0","time":"` + payloadMarker + `","data":{}}`,
			`{"specversion":"1.0","data":"` + payloadMarker + `"}`,
			`{"specversion":"1.0","data":null}`,
		},
		valid: []string{"good"},
		start: func(t *testing.T, brokers, group string, log *zap.Logger, handle func(string) error) func(context.Context) {
			t.Helper()
			producer, err := appkafka.NewProducer([]string{brokers}, log)
			require.NoError(t, err)
			t.Cleanup(producer.Close)
			consumer, err := appkafka.NewOrderConsumer([]string{brokers}, group,
				completedHandler(func(_ context.Context, data appkafka.OrderCompletedData) error {
					return handle(data.OrderID)
				}), producer, log)
			require.NoError(t, err)
			return consumer.Start
		},
	})
}
