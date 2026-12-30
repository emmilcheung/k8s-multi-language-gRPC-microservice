package kafka

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"strings"
	"time"

	confluent "github.com/confluentinc/confluent-kafka-go/v2/kafka"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// kafkaReader is the subset of confluent.Consumer used in the message loop.
// Extracted as an interface to allow unit testing without a real broker.
type kafkaReader interface {
	ReadMessage(timeout time.Duration) (*confluent.Message, error)
	CommitMessage(msg *confluent.Message) ([]confluent.TopicPartition, error)
	partitionController
}

// dlqPublisher copies a record that cannot be processed to its dead-letter topic.
type dlqPublisher interface {
	PublishToDLQ(source *confluent.Message, processingErr error) error
}

// ErrMalformedEvent marks a record that no retry can fix.
var ErrMalformedEvent = errors.New("malformed event")

const (
	TopicOrderRefunded = "orders.order.refunded"

	maxRetries     = 3
	baseRetryDelay = 500 * time.Millisecond
	maxRetryDelay  = 30 * time.Second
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

// OrderCompletedData carries the relevant fields from orders.order.completed.
type OrderCompletedData struct {
	OrderID       string `json:"orderId"`
	UserID        string `json:"userId"`
	TicketID      string `json:"ticketId"`
	ReservationID string `json:"reservationId"`
	Quantity      int    `json:"quantity"`
	Version       int    `json:"version"`
	// SeatIDs is non-empty for seated orders; one credential is issued per seat.
	// For GA orders SeatIDs is empty and one credential is issued per Quantity unit.
	SeatIDs []string `json:"seatIds"`
}

// validate rejects a record that no retry can fix. reservationId is not checked
// because this service does not use it. The error names the field only, never
// the value.
func (d OrderCompletedData) validate() error {
	// order-service holds quantity in a 32-bit int. Far larger values cannot even
	// be allocated for and would crash the consumer on every read.
	if d.Quantity > math.MaxInt32 {
		return fmt.Errorf("%w: quantity is out of range", ErrMalformedEvent)
	}
	for _, id := range []struct{ field, value string }{
		{"orderId", d.OrderID}, {"ticketId", d.TicketID}, {"userId", d.UserID},
	} {
		if !isUUID(id.value) {
			return fmt.Errorf("%w: %s is not a UUID", ErrMalformedEvent, id.field)
		}
	}
	for _, seatID := range d.SeatIDs {
		if !isUUID(seatID) {
			return fmt.Errorf("%w: seatIds has an entry that is not a UUID", ErrMalformedEvent)
		}
	}
	return nil
}

// isUUID reports whether s is a UUID in the 36-character form order-service
// writes. uuid.Parse alone also accepts wrappers it does not check.
func isUUID(s string) bool {
	_, err := uuid.Parse(s)
	return len(s) == 36 && err == nil
}

// OrderEventHandler is implemented by the service layer to process completed order events.
type OrderEventHandler interface {
	OnOrderCompleted(ctx context.Context, data OrderCompletedData) error
}

// OrderConsumer processes both orders topics with the same retry and DLQ rules.
type OrderConsumer struct {
	brokers  string
	groupID  string
	handler  OrderEventHandler
	refund   func(context.Context, string) error
	producer dlqPublisher
	log      *zap.Logger
	security SecurityConfig
}

// NewOrderConsumer creates a new OrderConsumer.
func NewOrderConsumer(
	brokers []string,
	groupID string,
	handler OrderEventHandler,
	refund func(context.Context, string) error,
	producer dlqPublisher,
	log *zap.Logger,
	security ...SecurityConfig,
) (*OrderConsumer, error) {
	sec := SecurityConfig{SecurityProtocol: "PLAINTEXT"}
	if len(security) > 0 {
		sec = security[0]
	}
	return &OrderConsumer{
		brokers:  strings.Join(brokers, ","),
		groupID:  groupID,
		handler:  handler,
		refund:   refund,
		producer: producer,
		log:      log,
		security: sec,
	}, nil
}

// Start begins consuming messages. Blocks until ctx is cancelled.
func (c *OrderConsumer) Start(ctx context.Context) {
	configMap := &confluent.ConfigMap{
		"bootstrap.servers":    c.brokers,
		"group.id":             c.groupID,
		"auto.offset.reset":    "earliest",
		"enable.auto.commit":   false,
		"session.timeout.ms":   30000,
		"max.poll.interval.ms": 300000,
	}
	if err := c.security.Apply(configMap); err != nil {
		c.log.Error("kafka consumer: security config error", zap.Error(err))
		return
	}

	consumer, err := confluent.NewConsumer(configMap)
	if err != nil {
		c.log.Error("kafka consumer: failed to create consumer", zap.Error(err))
		return
	}
	defer consumer.Close() //nolint:errcheck

	topics := []string{TopicOrderCompleted, TopicOrderRefunded}
	if err := consumer.SubscribeTopics(topics, nil); err != nil {
		c.log.Error("kafka consumer: failed to subscribe", zap.Error(err))
		return
	}

	c.log.Info("kafka consumer: started", zap.Strings("topics", topics), zap.String("group", c.groupID))
	c.loop(ctx, consumer)
}

// loop is the consume-process-commit cycle. Extracted to allow unit testing
// against the kafkaReader interface without a real broker.
func (c *OrderConsumer) loop(ctx context.Context, reader kafkaReader) {
	held := heldPartitions{}
	for {
		select {
		case <-ctx.Done():
			c.log.Info("kafka consumer: context cancelled, stopping")
			return
		default:
		}

		held.release(reader, c.log)
		msg, err := reader.ReadMessage(100 * time.Millisecond)
		if err != nil {
			if kafkaErr, ok := err.(confluent.Error); ok && kafkaErr.Code() == confluent.ErrTimedOut {
				continue
			}
			c.log.Error("kafka consumer: read error", zap.Error(err))
			continue
		}

		if processErr := c.processMessage(ctx, msg); processErr != nil {
			// A shutdown cut the retries short: leave the record for the next run.
			if ctx.Err() != nil {
				continue
			}
			c.log.Error("kafka consumer: processing failed, sending to DLQ",
				zap.Error(processErr),
				zap.String("topic", *msg.TopicPartition.Topic),
				zap.Int32("partition", msg.TopicPartition.Partition),
				zap.Int64("offset", int64(msg.TopicPartition.Offset)),
			)
			if dlqErr := c.producer.PublishToDLQ(msg, processErr); dlqErr != nil {
				c.log.Error("kafka consumer: DLQ publish failed, record will be read again", zap.Error(dlqErr),
					zap.String("topic", *msg.TopicPartition.Topic),
					zap.Int32("partition", msg.TopicPartition.Partition),
					zap.Int64("offset", int64(msg.TopicPartition.Offset)),
				)
				held.hold(reader, msg, c.log)
				continue
			}
		}
		held.forget(msg.TopicPartition)

		if _, commitErr := reader.CommitMessage(msg); commitErr != nil {
			c.log.Error("kafka consumer: commit failed", zap.Error(commitErr))
		}
	}
}

func (c *OrderConsumer) processMessage(ctx context.Context, msg *confluent.Message) error {
	var envelope CloudEvent
	if err := json.Unmarshal(msg.Value, &envelope); err != nil {
		// The decoder's error can quote the payload, so it is not passed on.
		return errors.New("unmarshal cloud event: invalid JSON or field type")
	}

	topic := *msg.TopicPartition.Topic
	if topic == TopicOrderRefunded {
		var data struct {
			OrderCompletedData
			Amount     int32     `json:"amount"`
			RefundID   string    `json:"refundId"`
			PaymentID  string    `json:"paymentId"`
			RefundedAt time.Time `json:"refundedAt"`
		}
		if envelope.Type != topic || envelope.Source != "order-service" || envelope.SpecVersion != "1.0" ||
			!isUUID(envelope.ID) || envelope.Time.IsZero() || json.Unmarshal(envelope.Data, &data) != nil ||
			!isUUID(data.RefundID) || !isUUID(data.PaymentID) || data.RefundedAt.IsZero() || data.Quantity < 1 || data.Amount < 1 {
			return fmt.Errorf("%w: invalid order refund", ErrMalformedEvent)
		}
		if err := data.validate(); err != nil {
			return err
		}
		return c.retry(ctx, func() error {
			if err := c.refund(ctx, data.OrderID); err != nil {
				// Database errors can quote row contents.
				return errors.New("record order refund failed")
			}
			return nil
		})
	}
	if topic != TopicOrderCompleted || (envelope.Type != "" && envelope.Type != topic) {
		return fmt.Errorf("%w: unexpected order topic or type", ErrMalformedEvent)
	}
	var data OrderCompletedData
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		return errors.New("unmarshal order completed data: invalid JSON or field type")
	}
	// Checked before the handler, whose errors and logs quote these ids.
	if err := data.validate(); err != nil {
		return err
	}

	return c.retry(ctx, func() error { return c.handler.OnOrderCompleted(ctx, data) })
}

func (c *OrderConsumer) retry(ctx context.Context, handle func() error) error {
	var lastErr error
	delay := baseRetryDelay
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			jitter := time.Duration(rand.Int63n(int64(delay / 2)))
			select {
			case <-ctx.Done():
				return fmt.Errorf("kafka consumer: context cancelled during retry: %w", ctx.Err())
			case <-time.After(delay + jitter):
			}
			delay = min(delay*2, maxRetryDelay)
		}
		if err := handle(); err != nil {
			if errors.Is(err, ErrMalformedEvent) {
				return fmt.Errorf("kafka consumer: %w", err)
			}
			lastErr = err
			c.log.Warn("kafka consumer: handler error, retrying",
				zap.Error(err),
				zap.Int("attempt", attempt+1),
			)
			continue
		}
		return nil
	}
	return fmt.Errorf("kafka consumer: max retries exceeded: %w", lastErr)
}
