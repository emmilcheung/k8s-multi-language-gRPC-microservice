package deadletter_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	confluent "github.com/confluentinc/confluent-kafka-go/v2/kafka"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	appkafka "github.com/acme/ticket-service/internal/kafka"
	"github.com/acme/ticket-service/internal/search"
)

// TestMalformedIdentifiersStayOut sends well-formed records whose identifiers
// and key carry a marker. Each goes to its .dlq without retries, and the marker
// reaches no log, span or header.
func TestMalformedIdentifiersStayOut(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a Kafka broker")
	}
	b := startDeadLetterBroker(t)
	orderTopics := []string{appkafka.TopicOrderCreated, appkafka.TopicOrderCancelled, appkafka.TopicOrderCompleted}
	ticketTopics := []string{appkafka.TopicTicketCreated, appkafka.TopicTicketUpdated}
	for _, topic := range append(append([]string{}, orderTopics...), ticketTopics...) {
		b.createTopic(t, topic, 1)
		b.createTopic(t, topic+".dlq", 1)
	}

	spans := tracetest.NewSpanRecorder()
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)))
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	core, logs := observer.New(zap.DebugLevel)
	log := zap.New(core)
	producer, err := appkafka.NewProducer([]string{b.brokers}, log)
	require.NoError(t, err)
	t.Cleanup(producer.Close)

	const orderGroup = "identifiers"
	// No repository or OpenSearch call may be made: both would fail the test.
	consumer, err := appkafka.NewOrderConsumer([]string{b.brokers}, orderGroup,
		finalizeReserver(func(string) error { t.Error("repository called"); return nil }), producer, log)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	startConsumer(t, consumer.Start, ctx, cancel)

	client, err := search.NewClient(fakeOpenSearch(t, func(string) error {
		t.Error("OpenSearch called")
		return nil
	}), "tickets", log)
	require.NoError(t, err)
	indexer, err := search.NewIndexer(client, []string{b.brokers}, log, appkafka.SecurityConfig{}, producer)
	require.NoError(t, err)
	indexerCtx, stopIndexer := context.WithCancel(context.Background())
	startConsumer(t, func(ctx context.Context) { _ = indexer.Run(ctx) }, indexerCtx, stopIndexer)

	type record struct{ topic, group, data string }
	var records []record
	for _, topic := range orderTopics {
		for _, field := range []string{"orderId", "ticketId", "reservationId"} {
			ids := map[string]string{"orderId": uuid.NewString(), "ticketId": uuid.NewString(), "reservationId": uuid.NewString()}
			ids[field] = payloadMarker
			records = append(records, record{topic, orderGroup, fmt.Sprintf(
				`{"orderId":%q,"ticketId":%q,"reservationId":%q}`, ids["orderId"], ids["ticketId"], ids["reservationId"])})
		}
	}
	for _, topic := range ticketTopics {
		records = append(records, record{topic, "ticket-service-search-indexer",
			fmt.Sprintf(`{"id":%q,"title":"t","price":"1","version":1}`, payloadMarker)})
	}

	for _, r := range records {
		before := b.count(t, r.topic+".dlq")
		offset := b.produceKeyed(t, r.topic, 0, []byte(payloadMarker), []byte(`{"data":`+r.data+`}`))
		waitFor(t, "record not committed", func() bool {
			return b.committed(t, r.group, r.topic, 0) == offset+1
		})
		require.Equal(t, before+1, b.count(t, r.topic+".dlq"), ".dlq copies of %s", r.data)
		for _, header := range b.read(t, r.topic+".dlq", before).Headers {
			assert.NotContains(t, string(header.Value), payloadMarker, "header %s", header.Key)
		}
	}

	assert.Zero(t, logs.FilterMessageSnippet("retrying").Len(), "retries")
	assertNoPayload(t, logs)
	require.NotEmpty(t, spans.Ended())
	for _, span := range spans.Ended() {
		assert.NotContains(t, fmt.Sprint(span.Status(), span.Events(), span.Attributes()), payloadMarker, "span %s", span.Name())
	}
}

// read returns the record at the offset of the topic's only partition.
func (b *deadLetterBroker) read(t *testing.T, topic string, offset int64) *confluent.Message {
	t.Helper()
	c := b.groupConsumer(t, "reader")
	defer c.Close() //nolint:errcheck
	require.NoError(t, c.Assign([]confluent.TopicPartition{{Topic: &topic, Offset: confluent.Offset(offset)}}))
	msg, err := c.ReadMessage(30 * time.Second)
	require.NoError(t, err)
	return msg
}
