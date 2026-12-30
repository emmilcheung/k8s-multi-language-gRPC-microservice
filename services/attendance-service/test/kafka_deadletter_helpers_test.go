package test

// Shared by the dead-letter tests: a real broker, and reads of what the
// consumer under test committed and dead-lettered.

import (
	"context"
	"fmt"
	"net"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	confluent "github.com/confluentinc/confluent-kafka-go/v2/kafka"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const (
	sourcePartitions = 2
	waitLimit        = 90 * time.Second
	payloadMarker    = "marker-PAYLOAD"

	// Order ids of the test records.
	idBad   = "00000000-0000-4000-8000-000000000001"
	idAfter = "00000000-0000-4000-8000-000000000002"
	idOther = "00000000-0000-4000-8000-000000000003"
	idSlow  = "00000000-0000-4000-8000-000000000004"
	idGood  = "00000000-0000-4000-8000-000000000005"
	// A record key shaped like a valid id, which still must not be logged.
	idKey = "00000000-0000-4000-8000-000000424242"
)

var uuidPattern = regexp.MustCompile(`(?i)[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`)

// consumerUnderTest adapts one service's production consumer.
type consumerUnderTest struct {
	otherRecord func(string) []byte
	alsoSources []string // other topics the consumer subscribes to
	source      string
	deadLetters []string // every .dlq the consumer could write to
	attempts    int      // handler calls per record before it is dead-lettered
	record      func(id string) []byte
	malformed   []string // values that must reach the .dlq, none of their ids in logs or errors
	refused     []string // valid records that can never be applied: .dlq at once, ids may be logged
	valid       []string // ids that must be committed without a .dlq copy
	validValues []string // other values that must be committed without a .dlq copy
	start       func(t *testing.T, brokers, group string, log *zap.Logger, handle func(id string) error) (run func(context.Context))
}

func (c consumerUnderTest) dlq() string { return c.source + ".dlq" }

type deadLetterBroker struct {
	brokers string
	admin   *confluent.AdminClient
	client  *confluent.Consumer // watermarks only
}

func startDeadLetterBroker(t *testing.T) *deadLetterBroker {
	t.Helper()
	ctx := context.Background()

	// The advertised listener needs the host port up front, so pick a free one.
	listener, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	port := fmt.Sprint(listener.Addr().(*net.TCPAddr).Port)
	require.NoError(t, listener.Close())

	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		Started: true,
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "apache/kafka:3.7.0",
			ExposedPorts: []string{port + ":9092/tcp"},
			Env: map[string]string{
				"KAFKA_NODE_ID":                                  "1",
				"KAFKA_PROCESS_ROLES":                            "broker,controller",
				"KAFKA_LISTENERS":                                "PLAINTEXT://:9092,CONTROLLER://:9093",
				"KAFKA_ADVERTISED_LISTENERS":                     "PLAINTEXT://localhost:" + port,
				"KAFKA_LISTENER_SECURITY_PROTOCOL_MAP":           "CONTROLLER:PLAINTEXT,PLAINTEXT:PLAINTEXT",
				"KAFKA_CONTROLLER_QUORUM_VOTERS":                 "1@localhost:9093",
				"KAFKA_CONTROLLER_LISTENER_NAMES":                "CONTROLLER",
				"KAFKA_INTER_BROKER_LISTENER_NAME":               "PLAINTEXT",
				"KAFKA_AUTO_CREATE_TOPICS_ENABLE":                "false",
				"KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR":         "1",
				"KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR": "1",
				"KAFKA_TRANSACTION_STATE_LOG_MIN_ISR":            "1",
				"KAFKA_GROUP_INITIAL_REBALANCE_DELAY_MS":         "0",
			},
			WaitingFor: wait.ForLog("Kafka Server started").WithStartupTimeout(waitLimit),
		},
	})
	require.NoError(t, err, "start Kafka")
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })

	b := &deadLetterBroker{brokers: "localhost:" + port}
	b.admin, err = confluent.NewAdminClient(&confluent.ConfigMap{"bootstrap.servers": b.brokers})
	require.NoError(t, err)
	t.Cleanup(b.admin.Close)
	b.client, err = confluent.NewConsumer(&confluent.ConfigMap{"bootstrap.servers": b.brokers, "group.id": "watermarks"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.client.Close() })
	return b
}

func (b *deadLetterBroker) createTopic(t *testing.T, topic string, partitions int) {
	t.Helper()
	results, err := b.admin.CreateTopics(context.Background(), []confluent.TopicSpecification{
		{Topic: topic, NumPartitions: partitions, ReplicationFactor: 1},
	})
	require.NoError(t, err)
	code := results[0].Error.Code()
	require.True(t, code == confluent.ErrNoError || code == confluent.ErrTopicAlreadyExists, results[0].Error.String())
	require.Eventually(t, func() bool {
		meta, err := b.admin.GetMetadata(&topic, false, 5000)
		if err != nil || len(meta.Topics[topic].Partitions) != partitions {
			return false
		}
		for _, p := range meta.Topics[topic].Partitions {
			if p.Leader < 0 {
				return false
			}
		}
		return true
	}, waitLimit, 200*time.Millisecond, "topic %s not ready", topic)
}

// records returns every record in the single-partition topic.
func (b *deadLetterBroker) records(t *testing.T, topic string) []*confluent.Message {
	t.Helper()
	want := b.count(t, topic)
	c := b.groupConsumer(t, "headers")
	defer c.Close() //nolint:errcheck
	require.NoError(t, c.Assign([]confluent.TopicPartition{{Topic: &topic, Partition: 0, Offset: confluent.OffsetBeginning}}))
	var records []*confluent.Message
	for range want {
		msg, err := c.ReadMessage(waitLimit)
		require.NoError(t, err)
		records = append(records, msg)
	}
	return records
}

func headerValue(msg *confluent.Message, key string) string {
	for _, header := range msg.Headers {
		if header.Key == key {
			return string(header.Value)
		}
	}
	return ""
}

// errorHeaders returns the x-dlq-* headers of every record in the topic.
func (b *deadLetterBroker) errorHeaders(t *testing.T, topic string) []string {
	t.Helper()
	var headers []string
	for _, msg := range b.records(t, topic) {
		for _, header := range msg.Headers {
			if strings.HasPrefix(header.Key, "x-dlq-") {
				headers = append(headers, string(header.Value))
			}
		}
	}
	return headers
}

// count returns the number of records in the topic.
func (b *deadLetterBroker) count(t *testing.T, topic string) int64 {
	t.Helper()
	meta, err := b.admin.GetMetadata(&topic, false, 10000)
	require.NoError(t, err)
	var total int64
	for _, p := range meta.Topics[topic].Partitions {
		low, high, err := b.client.QueryWatermarkOffsets(topic, p.ID, 10000)
		require.NoError(t, err)
		total += high - low
	}
	return total
}

func (b *deadLetterBroker) produce(t *testing.T, topic string, partition int32, value []byte, key ...byte) int64 {
	t.Helper()
	return b.send(t, &confluent.Message{
		TopicPartition: confluent.TopicPartition{Topic: &topic, Partition: partition},
		Key:            key,
		Value:          value,
	})
}

func (b *deadLetterBroker) send(t *testing.T, record *confluent.Message) int64 {
	t.Helper()
	p, err := confluent.NewProducer(&confluent.ConfigMap{"bootstrap.servers": b.brokers})
	require.NoError(t, err)
	defer p.Close()
	delivered := make(chan confluent.Event, 1)
	require.NoError(t, p.Produce(record, delivered))
	msg := (<-delivered).(*confluent.Message)
	require.NoError(t, msg.TopicPartition.Error)
	return int64(msg.TopicPartition.Offset)
}

func (b *deadLetterBroker) setMaxMessageBytes(t *testing.T, topic, value string) {
	t.Helper()
	results, err := b.admin.IncrementalAlterConfigs(context.Background(), []confluent.ConfigResource{{
		Type: confluent.ResourceTopic,
		Name: topic,
		Config: []confluent.ConfigEntry{{
			Name: "max.message.bytes", Value: value, IncrementalOperation: confluent.AlterConfigOpTypeSet,
		}},
	}})
	require.NoError(t, err)
	require.Equal(t, confluent.ErrNoError, results[0].Error.Code(), results[0].Error.String())
}

// breakTopic makes the broker reject every produce to the topic, and returns
// once it does.
func (b *deadLetterBroker) breakTopic(t *testing.T, topic string) {
	t.Helper()
	b.setMaxMessageBytes(t, topic, "1")
	p, err := confluent.NewProducer(&confluent.ConfigMap{"bootstrap.servers": b.brokers})
	require.NoError(t, err)
	defer p.Close()
	require.Eventually(t, func() bool {
		delivered := make(chan confluent.Event, 1)
		if err := p.Produce(&confluent.Message{
			TopicPartition: confluent.TopicPartition{Topic: &topic, Partition: confluent.PartitionAny},
			Value:          []byte("probe"),
		}, delivered); err != nil {
			return false
		}
		return (<-delivered).(*confluent.Message).TopicPartition.Error != nil
	}, waitLimit, 200*time.Millisecond, "%s still accepts records", topic)
}

func (b *deadLetterBroker) healTopic(t *testing.T, topic string) {
	t.Helper()
	b.setMaxMessageBytes(t, topic, "1048588")
}

func (b *deadLetterBroker) groupConsumer(t *testing.T, group string) *confluent.Consumer {
	t.Helper()
	c, err := confluent.NewConsumer(&confluent.ConfigMap{"bootstrap.servers": b.brokers, "group.id": group})
	require.NoError(t, err)
	return c
}

// skipExisting commits the group at the end of the topic, so that a test does
// not read the records of the tests before it.
func (b *deadLetterBroker) skipExisting(t *testing.T, group, topic string) {
	t.Helper()
	c := b.groupConsumer(t, group)
	defer c.Close() //nolint:errcheck
	var ends []confluent.TopicPartition
	for p := int32(0); p < sourcePartitions; p++ {
		_, high, err := c.QueryWatermarkOffsets(topic, p, 10000)
		require.NoError(t, err)
		ends = append(ends, confluent.TopicPartition{Topic: &topic, Partition: p, Offset: confluent.Offset(high)})
	}
	_, err := c.CommitOffsets(ends)
	require.NoError(t, err)
}

func (b *deadLetterBroker) committed(t *testing.T, group, topic string, partition int32) int64 {
	t.Helper()
	c := b.groupConsumer(t, group)
	defer c.Close() //nolint:errcheck
	offsets, err := c.Committed([]confluent.TopicPartition{{Topic: &topic, Partition: partition}}, 10000)
	require.NoError(t, err)
	return int64(offsets[0].Offset)
}

// calls counts handler calls per id.
type calls struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *calls) add(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[string]int{}
	}
	c.n[id]++
	return c.n[id]
}

func (c *calls) of(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[id]
}

// startConsumer runs a consumer and returns how to stop it. Stopping fails the
// test if the consumer does not return in time.
func startConsumer(t *testing.T, run func(context.Context), cancelled context.Context, cancel context.CancelFunc) (stop func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(cancelled)
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Error("consumer did not stop")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	require.Eventually(t, condition, waitLimit, 200*time.Millisecond, what)
}

func assertNoPayload(t *testing.T, logs *observer.ObservedLogs) {
	t.Helper()
	for _, entry := range logs.All() {
		line := entry.Message + " " + fmt.Sprint(entry.ContextMap())
		assert.False(t, strings.Contains(line, payloadMarker), "payload in log: %s", line)
	}
}

func runDeadLetterTests(t *testing.T, c consumerUnderTest) {
	if testing.Short() {
		t.Skip("needs a Kafka broker")
	}
	b := startDeadLetterBroker(t)
	for _, topic := range append([]string{c.source}, c.alsoSources...) {
		b.createTopic(t, topic, sourcePartitions)
	}
	for _, topic := range c.deadLetters {
		b.createTopic(t, topic, 1)
	}

	t.Run("a record the dlq rejects is neither committed nor passed", func(t *testing.T) {
		group := "held"
		b.skipExisting(t, group, c.source)
		b.skipExisting(t, group, c.alsoSources[0])
		for _, topic := range c.deadLetters {
			// Also restored on failure, so that one failure does not hide the others.
			t.Cleanup(func() { b.healTopic(t, topic) })
			b.breakTopic(t, topic)
		}
		before := b.count(t, c.dlq())

		failed := b.produce(t, c.source, 0, c.record(idBad))
		b.produce(t, c.source, 0, c.record(idAfter))
		other := b.produce(t, c.source, 1, c.record(idOther))

		var seen calls
		handle := func(id string) error {
			seen.add(id)
			if id == idBad {
				return fmt.Errorf("handler failure")
			}
			return nil
		}
		start := func() func() {
			ctx, cancel := context.WithCancel(context.Background())
			return startConsumer(t, c.start(t, b.brokers, group, zap.NewNop(), handle), ctx, cancel)
		}
		assertHeld := func() {
			t.Helper()
			require.Zero(t, seen.of(idAfter), "the record behind the failed one was handled")
			require.Equal(t, failed, b.committed(t, group, c.source, 0), "offset moved past the failed record")
			require.Equal(t, before, b.count(t, c.dlq()))
		}

		stop := start()
		waitFor(t, "record not tried again", func() bool {
			return seen.of(idAfter) > 0 || seen.of(idBad) >= 2*c.attempts
		})
		waitFor(t, "other partition held up", func() bool {
			return b.committed(t, group, c.source, 1) == other+1
		})
		// Same partition number, different topic. A failed completed DLQ
		// must not hold or commit past a refund.
		topic := c.alsoSources[0]
		cross := b.produce(t, topic, 0, c.otherRecord(idGood))
		waitFor(t, "refund held up", func() bool { return b.committed(t, group, topic, 0) == cross+1 })
		require.Equal(t, 1, seen.of(idGood))
		assertHeld()
		stop()

		// Still held by a new consumer of the same group.
		tried := seen.of(idBad)
		stop = start()
		waitFor(t, "record not tried after restart", func() bool {
			return seen.of(idAfter) > 0 || seen.of(idBad) >= tried+c.attempts
		})
		assertHeld()

		for _, topic := range c.deadLetters {
			b.healTopic(t, topic)
		}
		waitFor(t, "record not dead-lettered once the dlq recovered", func() bool {
			return b.committed(t, group, c.source, 0) == failed+2
		})
		stop()
		assert.Equal(t, before+1, b.count(t, c.dlq()), ".dlq copies")
		assert.Equal(t, 1, seen.of(idAfter))
	})

	// The first case stops during the back-off, the second in the last attempt.
	for name, stopAt := range map[string]int{"back-off": 1, "last attempt": c.attempts} {
		t.Run("shutdown during the "+name+" leaves the record", func(t *testing.T) {
			group := "shutdown-" + strings.ReplaceAll(name, " ", "-")
			b.skipExisting(t, group, c.source)
			b.skipExisting(t, group, c.alsoSources[0])
			before := b.count(t, c.dlq())
			offset := b.produce(t, c.source, 0, c.record(idSlow))

			ctx, cancel := context.WithCancel(context.Background())
			var seen calls
			stopping := make(chan struct{})
			handle := func(id string) error {
				if seen.add(id) == stopAt {
					if stopAt == c.attempts {
						cancel()
					}
					close(stopping)
				}
				return fmt.Errorf("handler failure")
			}
			stop := startConsumer(t, c.start(t, b.brokers, group, zap.NewNop(), handle), ctx, cancel)
			select {
			case <-stopping:
			case <-time.After(waitLimit):
				t.Fatal("record not handled")
			}
			stop()

			// A wrong publish may still be on its way to the broker.
			assert.Never(t, func() bool { return b.count(t, c.dlq()) != before },
				3*time.Second, 200*time.Millisecond, "record was dead-lettered")
			assert.NotEqual(t, offset+1, b.committed(t, group, c.source, 0), "record was committed")

			ctx, cancel = context.WithCancel(context.Background())
			startConsumer(t, c.start(t, b.brokers, group, zap.NewNop(), func(string) error { return nil }), ctx, cancel)
			waitFor(t, "record not redelivered", func() bool {
				return b.committed(t, group, c.source, 0) == offset+1
			})
		})
	}

	t.Run("unprocessable records reach the dlq", func(t *testing.T) {
		group := "malformed"
		b.skipExisting(t, group, c.source)
		b.skipExisting(t, group, c.alsoSources[0])
		before := b.count(t, c.dlq())

		var last int64
		unprocessable := append(append([]string{}, c.malformed...), c.refused...)
		for _, value := range unprocessable {
			last = b.send(t, &confluent.Message{
				TopicPartition: confluent.TopicPartition{Topic: &c.source, Partition: 0},
				Key:            []byte(idKey),
				Value:          []byte(value),
				Headers:        []confluent.Header{{Key: "x-source-header", Value: []byte("kept")}},
			})
		}
		for _, id := range c.valid {
			last = b.produce(t, c.source, 0, c.record(id))
		}
		for _, value := range c.validValues {
			last = b.produce(t, c.source, 0, []byte(value))
		}

		spans := tracetest.NewSpanRecorder()
		previous := otel.GetTracerProvider()
		otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)))
		t.Cleanup(func() { otel.SetTracerProvider(previous) })

		core, logs := observer.New(zap.DebugLevel)
		ctx, cancel := context.WithCancel(context.Background())
		stop := startConsumer(t, c.start(t, b.brokers, group, zap.New(core), func(id string) error {
			if id == "" {
				return fmt.Errorf("orderId is required")
			}
			return nil
		}), ctx, cancel)
		waitFor(t, "records not committed", func() bool {
			return b.committed(t, group, c.source, 0) == last+1
		})
		stop()
		assert.Equal(t, before+int64(len(unprocessable)), b.count(t, c.dlq()), ".dlq copies")
		assertNoPayload(t, logs)
		for _, entry := range logs.All() {
			assert.NotContains(t, entry.Message, "retrying", "an unprocessable record was retried")
			assert.NotContains(t, fmt.Sprint(entry.ContextMap()), idKey, "record key in log")
		}
		copies := b.records(t, c.dlq())[before:]
		for i, dead := range copies {
			assert.Equal(t, idKey, string(dead.Key), ".dlq copy %d key", i)
			assert.Equal(t, "kept", headerValue(dead, "x-source-header"), ".dlq copy %d source header", i)
			assert.Equal(t, c.source, headerValue(dead, "x-dlq-source-topic"), ".dlq copy %d", i)
			assert.NotEmpty(t, headerValue(dead, "x-dlq-error"), ".dlq copy %d", i)
		}
		// No id of a record that failed validation, even a well-formed one.
		var seen []string
		for _, entry := range logs.All() {
			seen = append(seen, entry.Message+" "+fmt.Sprint(entry.ContextMap()))
		}
		for _, dead := range copies {
			for _, header := range dead.Headers {
				if strings.HasPrefix(header.Key, "x-dlq-") {
					seen = append(seen, header.Key+": "+string(header.Value))
				}
			}
		}
		for _, span := range spans.Ended() {
			seen = append(seen, fmt.Sprint(span.Status(), span.Events(), span.Attributes()))
		}
		ids := uuidPattern.FindAllString(strings.Join(c.malformed, " "), -1)
		require.NotEmpty(t, ids)
		for _, text := range seen {
			for _, id := range ids {
				if !assert.NotContains(t, text, id, "id of a malformed record") {
					break
				}
			}
		}
		for _, header := range b.errorHeaders(t, c.dlq()) {
			assert.NotContains(t, header, payloadMarker, ".dlq header")
		}
		for _, span := range spans.Ended() {
			assert.NotContains(t, fmt.Sprint(span.Status(), span.Events(), span.Attributes()), payloadMarker, "span")
		}
	})
	t.Run("refund retry and dead letter", func(t *testing.T) {
		group, topic := "refund", c.alsoSources[0]
		b.skipExisting(t, group, c.source)
		b.skipExisting(t, group, topic)
		dlq := topic + ".dlq"
		before := b.count(t, dlq)
		b.produce(t, topic, 0, c.otherRecord(payloadMarker))
		last := b.produce(t, topic, 0, c.otherRecord(idGood))
		var seen calls
		core, logs := observer.New(zap.DebugLevel)
		ctx, cancel := context.WithCancel(context.Background())
		stop := startConsumer(t, c.start(t, b.brokers, group, zap.New(core), func(id string) error {
			if seen.add(id) == 1 {
				return fmt.Errorf("transient failure %s", payloadMarker)
			}
			return nil
		}), ctx, cancel)
		waitFor(t, "refund not committed", func() bool { return b.committed(t, group, topic, 0) == last+1 })
		stop()
		require.Equal(t, 2, seen.of(idGood))
		require.Zero(t, seen.of(payloadMarker))
		require.Equal(t, before+1, b.count(t, dlq))
		dead := b.records(t, dlq)[before]
		require.Equal(t, topic, headerValue(dead, "x-dlq-source-topic"))
		require.NotContains(t, headerValue(dead, "x-dlq-error"), payloadMarker)
		assertNoPayload(t, logs)
	})

}
