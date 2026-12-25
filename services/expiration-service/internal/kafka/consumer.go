package kafka

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"time"

	confluent "github.com/confluentinc/confluent-kafka-go/v2/kafka"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

const (
	maxRetries     = 3
	baseRetryDelay = 1 * time.Second
	maxRetryDelay  = 30 * time.Second
)

// OrderCreatedHandler is the callback invoked when an orders.order.created event arrives.
type OrderCreatedHandler func(ctx context.Context, data OrderCreatedData) error

// Consumer wraps the Confluent Kafka consumer for the orders.order.created topic.
type Consumer struct {
	c        *confluent.Consumer
	producer *Producer
	log      *zap.Logger
	closeOnce sync.Once
}

// NewConsumer creates a Kafka consumer subscribed to TopicOrderCreated.
// producer is used to route failed messages to the DLQ after retries are exhausted.
func NewConsumer(brokers []string, groupID string, producer *Producer, log *zap.Logger, security ...SecurityConfig) (*Consumer, error) {
	brokersStr := joinBrokers(brokers)

	configMap := &confluent.ConfigMap{
		"bootstrap.servers":       brokersStr,
		"group.id":                groupID,
		"auto.offset.reset":       "earliest",
		"enable.auto.commit":      false, // Manual offset commit after successful processing
		"session.timeout.ms":      30000,
		"max.poll.interval.ms":    300000,
		"fetch.wait.max.ms":       500,
		"socket.keepalive.enable": true,
	}
	if err := firstSecurityConfig(security).Apply(configMap); err != nil {
		return nil, fmt.Errorf("configure kafka consumer security: %w", err)
	}

	c, err := confluent.NewConsumer(configMap)
	if err != nil {
		return nil, fmt.Errorf("create kafka consumer: %w", err)
	}

	if err := c.Subscribe(TopicOrderCreated, nil); err != nil {
		c.Close() //nolint:errcheck
		return nil, fmt.Errorf("subscribe to %s: %w", TopicOrderCreated, err)
	}

	return &Consumer{c: c, producer: producer, log: log}, nil
}

// Start begins consuming messages and calls handler for each valid OrderCreated event.
// It blocks until ctx is cancelled. Offset is committed only after successful handler execution
// or after a successful DLQ write.
func (c *Consumer) Start(ctx context.Context, handler OrderCreatedHandler) {
	c.log.Info("kafka consumer started", zap.String("topic", TopicOrderCreated))

	held := heldPartitions{}
	for {
		select {
		case <-ctx.Done():
			c.log.Info("kafka consumer stopping")
			c.Close()
			return
		default:
		}

		held.release(c.c, c.log)
		msg, err := c.c.ReadMessage(500 * time.Millisecond)
		if err != nil {
			if kafkaErr, ok := err.(confluent.Error); ok && kafkaErr.Code() == confluent.ErrTimedOut {
				// No message available within poll timeout — normal, continue.
				continue
			}
			c.log.Error("kafka read error", zap.Error(err))
			continue
		}

		if err := c.processMessage(ctx, msg, handler); err != nil {
			// A shutdown cut the processing short: leave the record for the next run.
			if ctx.Err() != nil {
				continue
			}
			c.log.Error("message not dead-lettered, it will be read again",
				zap.String("topic", TopicOrderCreated),
				zap.Int32("partition", msg.TopicPartition.Partition),
				zap.Int64("offset", int64(msg.TopicPartition.Offset)),
				zap.Error(err),
			)
			held.hold(c.c, msg, c.log)
			continue
		}
		held.forget(msg.TopicPartition)

		// Commit only after successful processing or a successful DLQ write.
		if _, err := c.c.CommitMessage(msg); err != nil {
			c.log.Error("failed to commit kafka offset", zap.Error(err))
		}
	}
}

// processMessage handles one record and dead-letters it if it cannot be processed.
// A nil return means the offset may be committed.
func (c *Consumer) processMessage(ctx context.Context, msg *confluent.Message, handler OrderCreatedHandler) error {
	processCtx, span := startKafkaConsumerSpan(ctx, TopicOrderCreated, msg.Headers)
	defer span.End()

	processErr := c.handle(ctx, processCtx, msg, handler)
	if processErr == nil {
		return nil
	}
	recordSpanError(span, processErr)

	// A failure caused by shutting down says nothing about the record.
	if ctx.Err() != nil {
		return fmt.Errorf("context cancelled while processing: %w", ctx.Err())
	}
	if c.producer == nil {
		return fmt.Errorf("no DLQ producer configured: %w", processErr)
	}
	if dlqErr := c.producer.PublishToDLQ(processCtx, msg, processErr); dlqErr != nil {
		recordSpanError(span, dlqErr)
		return fmt.Errorf("publish to DLQ failed (original error: %w): %v", processErr, dlqErr)
	}
	c.log.Error("message routed to DLQ",
		zap.String("topic", TopicOrderCreated),
		zap.Int32("partition", msg.TopicPartition.Partition),
		zap.Int64("offset", int64(msg.TopicPartition.Offset)),
		zap.Error(processErr),
	)
	return nil
}

// handle deserialises a record and runs the handler with up to maxRetries attempts,
// with exponential back-off and full jitter. A malformed record is not retried, and
// none of its values are put in the error.
func (c *Consumer) handle(ctx, processCtx context.Context, msg *confluent.Message, handler OrderCreatedHandler) error {
	// The decoder's errors can quote the payload, so they are not passed on.
	var envelope CloudEvent
	if err := json.Unmarshal(msg.Value, &envelope); err != nil {
		return errors.New("unmarshal cloud event: invalid JSON or field type")
	}

	var data OrderCreatedData
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		return errors.New("unmarshal order created data: invalid JSON or field type")
	}
	// The order id is logged and becomes the scheduler's task id.
	if !isUUID(data.OrderID) {
		return errors.New("malformed event: orderId is not a UUID")
	}
	// The task id is compared as text: one order, one spelling, one task.
	data.OrderID = uuid.MustParse(data.OrderID).String()
	// Checked here so that a bad date is not retried like a scheduler failure.
	if _, err := data.Expiry(); err != nil {
		return err
	}

	var lastErr error
	for attempt := 0; attempt < maxRetries; attempt++ {
		if attempt > 0 {
			// exponential back-off with full jitter (was quadratic attempt*attempt*100ms)
			delay := exponentialBackoffWithJitter(attempt, baseRetryDelay, maxRetryDelay)
			c.log.Warn("order created handler failed, retrying",
				zap.String("orderId", data.OrderID),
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

		if err := handler(processCtx, data); err != nil {
			lastErr = err
			continue
		}
		return nil // success
	}
	return fmt.Errorf("handler failed after %d attempts: %w", maxRetries, lastErr)
}

// isUUID reports whether s is a UUID in the 36-character form order-service
// writes. uuid.Parse alone also accepts wrappers it does not check.
func isUUID(s string) bool {
	_, err := uuid.Parse(s)
	return len(s) == 36 && err == nil
}

// exponentialBackoffWithJitter returns a duration using full-jitter exponential back-off.
// Formula: rand in [base*2^attempt/2, base*2^attempt], capped at max.
func exponentialBackoffWithJitter(attempt int, base, max time.Duration) time.Duration {
	exp := base * (1 << attempt) // base * 2^attempt
	if exp > max {
		exp = max
	}
	half := exp / 2
	jitter := time.Duration(rand.Int63n(int64(half) + 1)) //nolint:gosec // non-crypto jitter
	return half + jitter
}

// Close closes the underlying Kafka consumer.
func (c *Consumer) Close() {
	c.closeOnce.Do(func() {
		if err := c.c.Close(); err != nil {
			c.log.Error("failed to close kafka consumer", zap.Error(err))
		}
	})
}
