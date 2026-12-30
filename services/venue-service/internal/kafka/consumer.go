// Package kafka provides Kafka producer and consumer bootstrap for venue-service.
package kafka

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"time"

	"github.com/confluentinc/confluent-kafka-go/v2/kafka"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/acme/venue-service/internal/repository"
)

const (
	maxRetries     = 3
	baseRetryDelay = 500 * time.Millisecond
	maxRetryDelay  = 30 * time.Second
)

// topicPassesRevoked announces that a refunded order's unused passes are void.
const topicPassesRevoked = "attendance.order.passes_revoked"

// DLQ topic names for failed order lifecycle events.
const (
	TopicOrderCancelledDLQ = "orders.order.cancelled.dlq"
	TopicOrderCompletedDLQ = "orders.order.completed.dlq"
	TopicPassesRevokedDLQ  = topicPassesRevoked + ".dlq"
)

// CloudEvent is the CloudEvents v1.0 envelope used across the platform.
type CloudEvent struct {
	SpecVersion     string          `json:"specversion"`
	Type            string          `json:"type"`
	Source          string          `json:"source"`
	ID              string          `json:"id"`
	Time            time.Time       `json:"time"`
	DataContentType string          `json:"datacontenttype"`
	Data            json.RawMessage `json:"data"`
}

// OrderEventData carries the relevant fields from order lifecycle events.
type OrderEventData struct {
	OrderID       string `json:"orderId"`
	ReservationID string `json:"reservationId"`
}

// OrderEventHandler is implemented by the service layer to process order events.
type OrderEventHandler interface {
	OnOrderCancelled(ctx context.Context, reservationID string) error
	OnOrderCompleted(ctx context.Context, reservationID, orderID string) error
	OnPassesRevoked(ctx context.Context, n repository.PassRevocation) error
}

// Producer wraps the confluent Kafka producer with a close helper.
type Producer struct {
	p   *kafka.Producer
	log *zap.Logger
}

// NewProducer creates a new Kafka producer configured for exactly-once delivery.
func NewProducer(brokers []string, log *zap.Logger, security ...SecurityConfig) (*Producer, error) {
	configMap := &kafka.ConfigMap{
		"bootstrap.servers":  strings.Join(brokers, ","),
		"acks":               "all",
		"enable.idempotence": true,
		// Bounds a publish, so that a failing .dlq cannot hold the consumer
		// past its poll interval (librdkafka waits 5 minutes by default).
		"message.timeout.ms": 10000,
	}
	if err := firstSecurityConfig(security).Apply(configMap); err != nil {
		return nil, fmt.Errorf("configure kafka producer security: %w", err)
	}

	p, err := kafka.NewProducer(configMap)
	if err != nil {
		return nil, fmt.Errorf("kafka new producer: %w", err)
	}
	return &Producer{p: p, log: log}, nil
}

// Close flushes pending messages and closes the underlying producer.
func (p *Producer) Close() {
	remaining := p.p.Flush(5000)
	if remaining > 0 {
		p.log.Warn("kafka producer: messages still in queue after flush", zap.Int("remaining", remaining))
	}
	p.p.Close()
}

// PublishToDLQ routes a failed raw Kafka message to the appropriate dead-letter topic.
// The DLQ topic name is derived by appending ".dlq" to the source topic.
// The raw message bytes are forwarded unchanged so the DLQ consumer can inspect the original payload.
func (p *Producer) PublishToDLQ(ctx context.Context, source *kafka.Message, processingErr error) error {
	sourceTopic := *source.TopicPartition.Topic
	dlqTopic := sourceTopic + ".dlq"
	spanCtx, span, _ := startKafkaProducerSpan(ctx, dlqTopic)
	defer span.End()

	p.log.Error("routing message to DLQ",
		zap.String("sourceTopic", sourceTopic),
		zap.String("dlqTopic", dlqTopic),
		zap.Int32("partition", source.TopicPartition.Partition),
		zap.Int64("offset", int64(source.TopicPartition.Offset)),
		zap.Error(processingErr),
	)

	headers := append([]kafka.Header{}, source.Headers...)
	headers = append(headers,
		kafka.Header{Key: "x-dlq-source-topic", Value: []byte(sourceTopic)},
		kafka.Header{Key: "x-dlq-error", Value: []byte(processingErr.Error())},
	)
	headers = injectKafkaContextHeaders(spanCtx, headers)

	deliveryChan := make(chan kafka.Event, 1)
	err := p.p.Produce(&kafka.Message{
		TopicPartition: kafka.TopicPartition{Topic: &dlqTopic, Partition: kafka.PartitionAny},
		Key:            source.Key,
		Value:          source.Value,
		Headers:        headers,
	}, deliveryChan)
	if err != nil {
		recordSpanError(span, err)
		return fmt.Errorf("produce to DLQ topic %s: %w", dlqTopic, err)
	}

	select {
	case e := <-deliveryChan:
		msg := e.(*kafka.Message)
		if msg.TopicPartition.Error != nil {
			recordSpanError(span, msg.TopicPartition.Error)
			return fmt.Errorf("DLQ delivery error: %w", msg.TopicPartition.Error)
		}
		return nil
	case <-ctx.Done():
		err := fmt.Errorf("DLQ produce cancelled: %w", ctx.Err())
		recordSpanError(span, err)
		return err
	}
}

// OrderConsumer consumes order lifecycle events that affect seated reservations.
type OrderConsumer struct {
	consumer *kafka.Consumer
	producer *Producer // used to route failed messages to DLQ after retries are exhausted
	handler  OrderEventHandler
	log      *zap.Logger
}

// NewOrderConsumer creates a Kafka consumer subscribed to order lifecycle topics.
// producer is used for DLQ routing; pass nil to disable DLQ (not recommended in production).
func NewOrderConsumer(brokers []string, groupID string, handler OrderEventHandler, producer *Producer, log *zap.Logger, security ...SecurityConfig) (*OrderConsumer, error) {
	configMap := &kafka.ConfigMap{
		"bootstrap.servers":  strings.Join(brokers, ","),
		"group.id":           groupID,
		"auto.offset.reset":  "earliest",
		"enable.auto.commit": false,
	}
	if err := firstSecurityConfig(security).Apply(configMap); err != nil {
		return nil, fmt.Errorf("configure kafka consumer security: %w", err)
	}

	c, err := kafka.NewConsumer(configMap)
	if err != nil {
		return nil, fmt.Errorf("kafka new consumer: %w", err)
	}

	topics := []string{
		"orders.order.cancelled",
		"orders.order.completed",
		// Until the topic exists librdkafka reports it as unavailable and keeps
		// serving the others.
		topicPassesRevoked,
	}
	if err := c.SubscribeTopics(topics, nil); err != nil {
		c.Close() //nolint:errcheck
		return nil, fmt.Errorf("kafka subscribe: %w", err)
	}

	return &OrderConsumer{consumer: c, producer: producer, handler: handler, log: log}, nil
}

// Start begins consuming events. Blocks until ctx is cancelled.
func (oc *OrderConsumer) Start(ctx context.Context) {
	oc.log.Info("venue-service Kafka order consumer started")
	defer func() {
		oc.log.Info("venue-service Kafka order consumer stopped")
		oc.consumer.Close() //nolint:errcheck
	}()

	held := heldPartitions{}
	for {
		select {
		case <-ctx.Done():
			return
		default:
			held.release(oc.consumer, oc.log)
			msg, err := oc.consumer.ReadMessage(200 * time.Millisecond)
			if err != nil {
				if kerr, ok := err.(kafka.Error); ok && kerr.Code() == kafka.ErrTimedOut {
					continue
				}
				oc.log.Error("kafka read error", zap.Error(err))
				continue
			}

			topic := *msg.TopicPartition.Topic
			if processErr := oc.processWithRetry(ctx, topic, msg); processErr != nil {
				// A shutdown cut the processing short: leave the record for the next run.
				if ctx.Err() != nil {
					continue
				}
				oc.log.Error("message not dead-lettered, it will be read again",
					zap.String("topic", topic),
					zap.Int32("partition", msg.TopicPartition.Partition),
					zap.Int64("offset", int64(msg.TopicPartition.Offset)),
					zap.Error(processErr),
				)
				held.hold(oc.consumer, msg, oc.log)
				continue
			}

			held.forget(msg.TopicPartition)

			// Commit only after successful processing or DLQ routing — never silently discard.
			if _, commitErr := oc.consumer.CommitMessage(msg); commitErr != nil {
				oc.log.Error("kafka commit failed", zap.Error(commitErr))
			}
		}
	}
}

// processWithRetry attempts to handle the message up to maxRetries times with
// exponential back-off + jitter between attempts. If all retries are exhausted,
// or at once for a record that can never be processed (it cannot be decoded, or
// its reservation is in a final state), the raw message is published to the
// dead-letter topic.
func (oc *OrderConsumer) processWithRetry(ctx context.Context, topic string, msg *kafka.Message) error {
	processCtx, span := startKafkaConsumerSpan(ctx, topic, msg.Headers)
	defer span.End()

	// A record that does not decode is never retried.
	handle, lastErr := oc.decode(topic, msg.Value)
	if lastErr == nil {
		for attempt := 0; attempt < maxRetries; attempt++ {
			if attempt > 0 {
				delay := exponentialBackoffWithJitter(attempt, baseRetryDelay, maxRetryDelay)
				oc.log.Warn("retrying message processing",
					zap.String("topic", topic),
					zap.Int("attempt", attempt),
					zap.Duration("delay", delay),
					zap.Error(lastErr),
				)
				select {
				case <-time.After(delay):
				case <-ctx.Done():
					return fmt.Errorf("context cancelled during retry: %w", ctx.Err())
				}
			}

			lastErr = handle(processCtx)
			if lastErr == nil {
				return nil // success
			}
			// SOLD, RELEASED and EXPIRED are final, so a retry meets the same conflict.
			if errors.Is(lastErr, repository.ErrReservationConflict) {
				break
			}
		}
	}

	// A failure caused by shutting down says nothing about the record.
	if ctx.Err() != nil {
		return fmt.Errorf("context cancelled while processing: %w", ctx.Err())
	}

	// All retries exhausted — route to DLQ so the message is never silently lost.
	if oc.producer != nil {
		recordSpanError(span, lastErr)
		if dlqErr := oc.producer.PublishToDLQ(processCtx, msg, lastErr); dlqErr != nil {
			recordSpanError(span, dlqErr)
			return fmt.Errorf("publish to DLQ failed (original error: %w): %v", lastErr, dlqErr)
		}
		oc.log.Error("message routed to DLQ",
			zap.String("topic", topic),
			zap.Int32("partition", msg.TopicPartition.Partition),
			zap.Int64("offset", int64(msg.TopicPartition.Offset)),
			zap.Error(lastErr),
		)
		return nil // DLQ write succeeded; offset can be committed
	}

	recordSpanError(span, lastErr)
	return fmt.Errorf("message processing failed after %d attempts (no DLQ producer configured): %w", maxRetries, lastErr)
}

// isUUID reports whether s is a UUID in the 36-character form order-service
// writes. uuid.Parse alone also accepts wrappers it does not check.
func isUUID(s string) bool {
	_, err := uuid.Parse(s)
	return len(s) == 36 && err == nil
}

// exponentialBackoffWithJitter returns a duration using full-jitter exponential back-off.
// attempt is 1-indexed. Formula: rand in [base*2^(attempt-1)/2, base*2^(attempt-1)], capped at max.
func exponentialBackoffWithJitter(attempt int, base, max time.Duration) time.Duration {
	exp := base * (1 << attempt) // base * 2^attempt
	if exp > max {
		exp = max
	}
	half := exp / 2
	jitter := time.Duration(rand.Int63n(int64(half) + 1)) //nolint:gosec // non-crypto jitter
	return half + jitter
}

// decode turns a record into the call that handles it.
func (oc *OrderConsumer) decode(topic string, value []byte) (func(context.Context) error, error) {
	if topic == topicPassesRevoked {
		n, err := decodePassesRevoked(value)
		return func(ctx context.Context) error { return oc.handler.OnPassesRevoked(ctx, n) }, err
	}
	data, err := decodeOrderEvent(topic, value)
	return func(ctx context.Context) error { return oc.dispatch(ctx, topic, data) }, err
}

// decodePassesRevoked reads and validates a revocation. Every field must be
// there: a missing count read as zero would return places that were used. Its
// errors name fields only, never values.
func decodePassesRevoked(value []byte) (repository.PassRevocation, error) {
	var none repository.PassRevocation
	var event CloudEvent
	if err := json.Unmarshal(value, &event); err != nil {
		return none, errors.New("unmarshal cloud event: invalid JSON or field type")
	}
	if event.Type != topicPassesRevoked {
		return none, errors.New("malformed event: unexpected type")
	}
	var data struct {
		OrderID      string          `json:"orderId"`
		UsedQuantity *int32          `json:"usedQuantity"`
		UsedSeatIDs  json.RawMessage `json:"usedSeatIds"`
		UsedUnknown  *bool           `json:"usedUnknown"`
	}
	if err := json.Unmarshal(event.Data, &data); err != nil {
		return none, errors.New("unmarshal event data: invalid JSON or field type")
	}
	if !isUUID(data.OrderID) {
		return none, errors.New("malformed event: orderId is not a UUID")
	}
	if data.UsedQuantity == nil || *data.UsedQuantity < 0 {
		return none, errors.New("malformed event: usedQuantity is missing or negative")
	}
	if data.UsedUnknown == nil {
		return none, errors.New("malformed event: usedUnknown is missing")
	}
	// null is an empty list, as Go writes a nil slice.
	var seatIDs []string
	if data.UsedSeatIDs == nil || json.Unmarshal(data.UsedSeatIDs, &seatIDs) != nil {
		return none, errors.New("malformed event: usedSeatIds is missing or not a list")
	}
	for _, id := range seatIDs {
		if !isUUID(id) {
			return none, errors.New("malformed event: usedSeatIds holds a value that is not a UUID")
		}
	}
	return repository.PassRevocation{
		OrderID:      data.OrderID,
		UsedQuantity: int(*data.UsedQuantity),
		UsedSeatIDs:  seatIDs,
		UsedUnknown:  *data.UsedUnknown,
	}, nil
}

// decodeOrderEvent reads and validates a record. Its errors mark records that no
// retry can fix; they name fields only, never values.
func decodeOrderEvent(topic string, value []byte) (OrderEventData, error) {
	var none OrderEventData
	var event CloudEvent
	if err := json.Unmarshal(value, &event); err != nil {
		// The decoder's error can quote the payload, so it is not passed on.
		return none, errors.New("unmarshal cloud event: invalid JSON or field type")
	}

	var data OrderEventData
	if err := json.Unmarshal(event.Data, &data); err != nil {
		return none, errors.New("unmarshal event data: invalid JSON or field type")
	}
	// "data": null decodes without error but names no order at all.
	if data.OrderID == "" && data.ReservationID == "" {
		return none, errors.New("malformed event: orderId and reservationId are both empty")
	}

	// Both ids are optional here, but one that is present is logged and queried.
	if data.OrderID != "" && !isUUID(data.OrderID) {
		return none, errors.New("malformed event: orderId is not a UUID")
	}
	if data.ReservationID != "" && !isUUID(data.ReservationID) {
		return none, errors.New("malformed event: reservationId is not a UUID")
	}

	// Finalizing writes orderId into a UUID column.
	if topic == "orders.order.completed" && data.ReservationID != "" && data.OrderID == "" {
		return none, errors.New("malformed event: completed order without an orderId")
	}
	return data, nil
}

func (oc *OrderConsumer) dispatch(ctx context.Context, topic string, data OrderEventData) error {
	// Only process events that carry a reservationId — GA orders without a
	// seated reservation are irrelevant to venue-service.
	if data.ReservationID == "" {
		return nil
	}

	switch topic {
	case "orders.order.cancelled":
		return oc.handler.OnOrderCancelled(ctx, data.ReservationID)
	case "orders.order.completed":
		return oc.handler.OnOrderCompleted(ctx, data.ReservationID, data.OrderID)
	default:
		oc.log.Warn("venue-service: unhandled kafka topic", zap.String("topic", topic))
	}
	return nil
}
