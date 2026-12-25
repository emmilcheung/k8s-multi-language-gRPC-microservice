package deadletter_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/mongodb"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	appkafka "github.com/acme/ticket-service/internal/kafka"
	"github.com/acme/ticket-service/internal/repository"
)

// TestOrderEventsAgainstRealRepository runs the events order-service publishes
// through the consumer and a real repository that has no reservation for any of
// them.
func TestOrderEventsAgainstRealRepository(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a Kafka broker and MongoDB")
	}
	ctx := context.Background()
	mongo, err := mongodb.Run(ctx, "mongo:7")
	require.NoError(t, err)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(mongo) })
	uri, err := mongo.ConnectionString(ctx)
	require.NoError(t, err)
	repo, err := repository.NewMongoTicketRepository(ctx, uri, "deadletter")
	require.NoError(t, err)

	b := startDeadLetterBroker(t)
	topics := []string{appkafka.TopicOrderCreated, appkafka.TopicOrderCancelled, appkafka.TopicOrderCompleted}
	for _, topic := range topics {
		b.createTopic(t, topic, 1)
		b.createTopic(t, topic+".dlq", 1)
	}

	// The data of an order-service event. A seated order has seatIds and a
	// venue reservation id, a general admission order has only a reservation
	// id, and an order from before reservations has neither.
	event := func(reservationID, seatIDs string) []byte {
		return fmt.Appendf(nil, `{"data":{"orderId":%q,"userId":%q,"ticketId":%q,"reservationId":%s,"quantity":1,"version":1,"seatIds":%s}}`,
			uuid.NewString(), payloadMarker, uuid.NewString(), reservationID, seatIDs)
	}
	unknown, seats := `"3f0f8a52-0000-4000-8000-000000000000"`, `["3f0f8a52-0000-4000-8000-000000000001","3f0f8a52-0000-4000-8000-000000000002"]`

	tests := []struct {
		name        string
		topic       string
		value       []byte
		deadLetters int64
	}{
		{"seated completed", appkafka.TopicOrderCompleted, event(unknown, seats), 0},
		{"seated cancelled", appkafka.TopicOrderCancelled, event(unknown, seats), 0},
		{"general admission completed", appkafka.TopicOrderCompleted, event(unknown, "null"), 1},
		{"general admission cancelled", appkafka.TopicOrderCancelled, event(unknown, "null"), 1},
		{"legacy completed", appkafka.TopicOrderCompleted, event("null", "null"), 1},
		{"created without ticketId", appkafka.TopicOrderCreated,
			[]byte(`{"data":{"userId":"` + payloadMarker + `"}}`), 1},
		{"cancelled without ticketId", appkafka.TopicOrderCancelled,
			[]byte(`{"data":{"userId":"` + payloadMarker + `"}}`), 1},
	}

	core, logs := observer.New(zap.DebugLevel)
	log := zap.New(core)
	producer, err := appkafka.NewProducer([]string{b.brokers}, log)
	require.NoError(t, err)
	t.Cleanup(producer.Close)
	const group = "order-events"
	consumer, err := appkafka.NewOrderConsumer([]string{b.brokers}, group, repo, producer, log)
	require.NoError(t, err)
	runCtx, cancel := context.WithCancel(ctx)
	startConsumer(t, consumer.Start, runCtx, cancel)

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			before := b.count(t, tc.topic+".dlq")
			retries := logs.FilterMessage("retrying message processing").Len()
			offset := b.produce(t, tc.topic, 0, tc.value)
			waitFor(t, "record not committed", func() bool {
				return b.committed(t, group, tc.topic, 0) == offset+1
			})
			assert.Equal(t, before+tc.deadLetters, b.count(t, tc.topic+".dlq"), ".dlq copies")
			assert.Equal(t, int(tc.deadLetters)*2,
				logs.FilterMessage("retrying message processing").Len()-retries, "retries")
		})
	}
	assertNoPayload(t, logs)
}
