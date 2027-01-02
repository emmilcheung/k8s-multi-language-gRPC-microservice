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

// TestPassesRevokedAgainstRealRepository runs the refund notice through the
// consumer: before its topic exists, when it is valid or not, and while its
// dead-letter topic refuses records.
func TestPassesRevokedAgainstRealRepository(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a Kafka broker and MongoDB")
	}
	ctx := context.Background()
	mongo, err := mongodb.Run(ctx, "mongo:7")
	require.NoError(t, err)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(mongo) })
	uri, err := mongo.ConnectionString(ctx)
	require.NoError(t, err)
	repo, err := repository.NewMongoTicketRepository(ctx, uri, "passesrevoked")
	require.NoError(t, err)

	b := startDeadLetterBroker(t)
	for _, topic := range []string{appkafka.TopicOrderCreated, appkafka.TopicOrderCancelled, appkafka.TopicOrderCompleted} {
		b.createTopic(t, topic, 1)
		b.createTopic(t, topic+".dlq", 1)
	}

	core, logs := observer.New(zap.DebugLevel)
	log := zap.New(core)
	producer, err := appkafka.NewProducer([]string{b.brokers}, log)
	require.NoError(t, err)
	t.Cleanup(producer.Close)
	const group = "passes-revoked"
	start := func() (stop func()) {
		consumer, err := appkafka.NewOrderConsumer([]string{b.brokers}, group, repo, producer, log)
		require.NoError(t, err)
		runCtx, cancel := context.WithCancel(ctx)
		return startConsumer(t, consumer.Start, runCtx, cancel)
	}
	committed := func(topic string, offset int64) {
		t.Helper()
		waitFor(t, "record not committed", func() bool {
			return b.committed(t, group, topic, 0) == offset+1
		})
	}
	seatedOrder := func() []byte {
		return fmt.Appendf(nil, `{"data":{"orderId":%q,"userId":%q,"ticketId":%q,"reservationId":%q,"quantity":1,"seatIds":[%q]}}`,
			uuid.NewString(), payloadMarker, uuid.NewString(), uuid.NewString(), uuid.NewString())
	}

	// The publisher may not be deployed yet: the other topics are read as usual.
	stop := start()
	committed(appkafka.TopicOrderCompleted, b.produce(t, appkafka.TopicOrderCompleted, 0, seatedOrder()))
	committed(appkafka.TopicOrderCreated, b.produce(t, appkafka.TopicOrderCreated, 0,
		[]byte(`{"data":{"userId":"`+payloadMarker+`"}}`)))
	assert.EqualValues(t, 1, b.count(t, appkafka.TopicOrderCreated+".dlq"))
	stop()

	const topic, dlq = appkafka.TopicPassesRevoked, appkafka.TopicPassesRevoked + ".dlq"
	b.createTopic(t, topic, 1)
	b.createTopic(t, dlq, 1)
	start()

	notice := func(orderID, rest string) []byte {
		return fmt.Appendf(nil, `{"data":{"orderId":%q,"note":%q%s}}`, orderID, payloadMarker, rest)
	}
	const complete = `,"usedQuantity":0,"usedSeatIds":[],"usedUnknown":false`

	for _, tc := range []struct {
		name        string
		value       []byte
		deadLetters int64
		retries     int
	}{
		{"order without a reservation here", notice(uuid.NewString(), complete), 0, 0},
		{"invalid JSON", []byte(`{"data":` + payloadMarker), 1, 2},
		{"no usedQuantity", notice(uuid.NewString(), `,"usedUnknown":false`), 1, 2},
		{"no usedUnknown", notice(uuid.NewString(), `,"usedQuantity":0`), 1, 2},
		{"negative usedQuantity", notice(uuid.NewString(), `,"usedQuantity":-1,"usedUnknown":false`), 1, 2},
		{"malformed orderId", notice(payloadMarker, complete), 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := b.count(t, dlq)
			retries := logs.FilterMessage("retrying message processing").Len()
			committed(topic, b.produce(t, topic, 0, tc.value))
			assert.Equal(t, before+tc.deadLetters, b.count(t, dlq), ".dlq copies")
			assert.Equal(t, tc.retries, logs.FilterMessage("retrying message processing").Len()-retries, "retries")
		})
	}

	t.Run("a held notice loses nothing on any topic", func(t *testing.T) {
		b.breakTopic(t, dlq)
		before := b.count(t, dlq)
		held := b.produce(t, topic, 0, []byte(`{"data":{}}`))
		waitFor(t, "record not held", func() bool {
			return logs.FilterMessage("message not dead-lettered, it will be read again").Len() > 0
		})
		committed(appkafka.TopicOrderCompleted, b.produce(t, appkafka.TopicOrderCompleted, 0, seatedOrder()))
		assert.Equal(t, held, b.committed(t, group, topic, 0), "offset of the held record")

		b.healTopic(t, dlq)
		committed(topic, held)
		assert.Equal(t, before+1, b.count(t, dlq), ".dlq copies")
	})

	assertNoPayload(t, logs)
}
