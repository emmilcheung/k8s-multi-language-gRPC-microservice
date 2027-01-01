package kafka

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	confluent "github.com/confluentinc/confluent-kafka-go/v2/kafka"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// ---------------------------------------------------------------------------
// Test doubles
// ---------------------------------------------------------------------------

type fakeReader struct {
	messages  []*confluent.Message
	pos       int
	committed int
	settled   func() // called once the loop has decided the record's fate
}

func (f *fakeReader) ReadMessage(_ time.Duration) (*confluent.Message, error) {
	if f.pos >= len(f.messages) {
		// Signal end-of-messages as a timeout so the loop keeps running until
		// the context is cancelled.
		return nil, confluent.NewError(confluent.ErrTimedOut, "", false)
	}
	msg := f.messages[f.pos]
	f.pos++
	return msg, nil
}

func (f *fakeReader) Assignment() ([]confluent.TopicPartition, error) { return nil, nil }
func (f *fakeReader) Pause(_ []confluent.TopicPartition) error        { return nil }
func (f *fakeReader) Resume(_ []confluent.TopicPartition) error       { return nil }
func (f *fakeReader) SeekPartitions(p []confluent.TopicPartition) ([]confluent.TopicPartition, error) {
	return p, nil
}

func (f *fakeReader) CommitMessage(_ *confluent.Message) ([]confluent.TopicPartition, error) {
	f.committed++
	if f.settled != nil {
		f.settled()
	}
	return nil, nil
}

type fakePublisher struct {
	err       error
	published int
	failed    func() // called after a failed publish
}

func (p *fakePublisher) PublishToDLQ(_ *confluent.Message, _ error) error {
	p.published++
	if p.err != nil && p.failed != nil {
		p.failed()
	}
	return p.err
}

type fakeHandler struct {
	err   error
	calls int
	// failFirst makes the handler fail the first N calls, then succeed.
	failFirst int
}

func (h *fakeHandler) OnOrderCompleted(_ context.Context, _ OrderCompletedData) error {
	h.calls++
	if h.failFirst > 0 && h.calls <= h.failFirst {
		return h.err
	}
	if h.failFirst == 0 {
		return h.err
	}
	return nil
}

type validatingFakeHandler struct {
	calls int
}

func (h *validatingFakeHandler) OnOrderCompleted(_ context.Context, data OrderCompletedData) error {
	h.calls++
	if data.OrderID == "" || data.TicketID == "" {
		return fmt.Errorf("issuance: malformed event: orderId and ticketId are required (orderID=%q ticketID=%q)",
			data.OrderID, data.TicketID)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// buildMessage wraps an OrderCompletedData in a CloudEvent envelope and
// returns a confluent.Message ready for the consumer loop.
func buildMessage(t *testing.T) *confluent.Message {
	t.Helper()
	return buildMessageWithData(t, OrderCompletedData{
		OrderID:  "00000000-0000-4000-8000-000000000001",
		UserID:   "00000000-0000-4000-8000-000000000002",
		TicketID: "00000000-0000-4000-8000-000000000003",
	})
}

func buildMessageWithData(t *testing.T, data any) *confluent.Message {
	t.Helper()
	payload, err := json.Marshal(data)
	require.NoError(t, err)
	envelope, err := json.Marshal(CloudEvent{
		SpecVersion:     "1.0",
		Type:            "orders.order.completed",
		Source:          "test",
		ID:              "test-id",
		Time:            time.Now(),
		DataContentType: "application/json",
		Data:            payload,
	})
	require.NoError(t, err)
	topic := TopicOrderCompleted
	return &confluent.Message{
		TopicPartition: confluent.TopicPartition{Topic: &topic},
		Value:          envelope,
	}
}

func buildMalformedEnvelopeMessage(t *testing.T) *confluent.Message {
	t.Helper()
	topic := TopicOrderCompleted
	return &confluent.Message{
		TopicPartition: confluent.TopicPartition{Topic: &topic},
		Value:          []byte(`{"specversion":"1.0","type":"orders.order.completed",`),
	}
}

func buildInvalidDataPayloadMessage(t *testing.T) *confluent.Message {
	t.Helper()
	return buildMessageWithData(t, json.RawMessage(`"not-an-object"`))
}

func buildIncompleteDataMessage(t *testing.T) *confluent.Message {
	t.Helper()
	return buildMessageWithData(t, map[string]any{
		"userId":   "user-1",
		"ticketId": "ticket-1",
		"quantity": 1,
		"version":  1,
	})
}

func newConsumer(t *testing.T, h OrderEventHandler, p dlqPublisher) *OrderConsumer {
	t.Helper()
	c, err := NewOrderConsumer(
		[]string{"localhost:9092"},
		"test-group",
		h, func(context.Context, string) error { return errors.New("unexpected refund") },
		p,
		zap.NewNop(),
	)
	require.NoError(t, err)
	return c
}

// runUntilSettled runs the loop until it commits or fails to dead-letter. The
// limit is far above the retry back-off, which shutting down must not cut short
// here: a record interrupted by shutdown is neither published nor committed.
func runUntilSettled(c *OrderConsumer, reader *fakeReader, pub *fakePublisher) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	reader.settled, pub.failed = cancel, cancel
	c.loop(ctx, reader)
}

// ---------------------------------------------------------------------------
// Issue 1a: no commit when DLQ publish fails
// ---------------------------------------------------------------------------

func TestLoop_NoDLQ_NoCommit_WhenDLQPublishFails(t *testing.T) {
	reader := &fakeReader{messages: []*confluent.Message{buildMessage(t)}}
	pub := &fakePublisher{err: errors.New("dlq broker unavailable")}
	h := &fakeHandler{err: errors.New("handler failure")} // always fails → triggers DLQ

	c := newConsumer(t, h, pub)

	// Give the loop enough time to process the one message, then cancel.
	runUntilSettled(c, reader, pub)

	assert.Equal(t, 1, pub.published, "expected exactly one DLQ publish attempt")
	assert.Equal(t, 0, reader.committed, "offset must NOT be committed when DLQ publish fails")
}

// ---------------------------------------------------------------------------
// Issue 1b: commit IS performed after successful processing
// ---------------------------------------------------------------------------

func TestLoop_CommitsOffset_AfterSuccessfulProcessing(t *testing.T) {
	reader := &fakeReader{messages: []*confluent.Message{buildMessage(t)}}
	pub := &fakePublisher{}
	h := &fakeHandler{} // err == nil → success on first call

	c := newConsumer(t, h, pub)

	runUntilSettled(c, reader, pub)

	assert.Equal(t, 0, pub.published, "DLQ must not be published on success")
	assert.Equal(t, 1, reader.committed, "offset must be committed after successful processing")
}

// ---------------------------------------------------------------------------
// Issue 1c: commit IS performed when processing fails but DLQ succeeds
// ---------------------------------------------------------------------------

func TestLoop_CommitsOffset_WhenProcessingFailsButDLQSucceeds(t *testing.T) {
	reader := &fakeReader{messages: []*confluent.Message{buildMessage(t)}}
	pub := &fakePublisher{} // DLQ publish succeeds
	h := &fakeHandler{err: errors.New("handler failure")}

	c := newConsumer(t, h, pub)

	runUntilSettled(c, reader, pub)

	assert.Equal(t, 1, pub.published, "DLQ must be published once")
	assert.Equal(t, 1, reader.committed, "offset must be committed after successful DLQ forward")
}

// ---------------------------------------------------------------------------
// Issue 1f: malformed envelope JSON is rejected, routed to DLQ, and committed
// ---------------------------------------------------------------------------

func TestLoop_CommitsOffset_WhenEnvelopeJSONIsMalformed(t *testing.T) {
	reader := &fakeReader{messages: []*confluent.Message{buildMalformedEnvelopeMessage(t)}}
	pub := &fakePublisher{}
	h := &fakeHandler{}

	c := newConsumer(t, h, pub)

	runUntilSettled(c, reader, pub)

	assert.Equal(t, 1, pub.published, "malformed envelope must be published to DLQ once")
	assert.Equal(t, 1, reader.committed, "offset must be committed after DLQ forward")
	assert.Equal(t, 0, h.calls, "handler must not be called for malformed envelope JSON")
}

// ---------------------------------------------------------------------------
// Issue 1f: invalid data payload JSON is rejected, routed to DLQ, and committed
// ---------------------------------------------------------------------------

func TestLoop_CommitsOffset_WhenDataJSONIsInvalid(t *testing.T) {
	reader := &fakeReader{messages: []*confluent.Message{buildInvalidDataPayloadMessage(t)}}
	pub := &fakePublisher{}
	h := &fakeHandler{}

	c := newConsumer(t, h, pub)

	runUntilSettled(c, reader, pub)

	assert.Equal(t, 1, pub.published, "malformed data must be published to DLQ once")
	assert.Equal(t, 1, reader.committed, "offset must be committed after DLQ forward")
	assert.Equal(t, 0, h.calls, "handler must not be called for malformed data JSON")
}

// ---------------------------------------------------------------------------
// Issue 1g: syntactically valid data missing required identifiers is rejected,
// routed to DLQ, and committed
// ---------------------------------------------------------------------------

func TestLoop_CommitsOffset_WhenDataIsIncompleteButValidJSON(t *testing.T) {
	reader := &fakeReader{messages: []*confluent.Message{buildIncompleteDataMessage(t)}}
	pub := &fakePublisher{}
	h := &validatingFakeHandler{}

	c := newConsumer(t, h, pub)

	runUntilSettled(c, reader, pub)

	assert.Equal(t, 1, pub.published, "incomplete payload must be published to DLQ once")
	assert.Equal(t, 1, reader.committed, "offset must be committed after DLQ forward")
	assert.Equal(t, 0, h.calls, "a record without its identifiers can never succeed, so it is not retried")
}

// ---------------------------------------------------------------------------
// Issue 1d: retry path — handler eventually succeeds, offset committed once
// ---------------------------------------------------------------------------

func TestProcessMessage_RetriesUntilSuccess(t *testing.T) {
	const failFirst = 2
	h := &fakeHandler{err: errors.New("transient"), failFirst: failFirst}
	pub := &fakePublisher{}
	c := newConsumer(t, h, pub)

	// Build the raw message directly to call processMessage.
	msg := buildMessage(t)
	err := c.processMessage(context.Background(), msg)

	require.NoError(t, err, "processMessage should succeed after retries")
	assert.Equal(t, failFirst+1, h.calls, "handler should be called failFirst+1 times total")
	assert.Equal(t, 0, pub.published, "DLQ must not be used when handler eventually succeeds")
}

// ---------------------------------------------------------------------------
// Issue 1e: context cancellation unblocks retry sleep
// ---------------------------------------------------------------------------

func TestProcessMessage_RespectsContextCancellation_DuringRetry(t *testing.T) {
	h := &fakeHandler{err: errors.New("always fails")}
	pub := &fakePublisher{}
	c := newConsumer(t, h, pub)

	msg := buildMessage(t)

	// Cancel very quickly — the test should not block for baseRetryDelay (500ms).
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := c.processMessage(ctx, msg)
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.Less(t, elapsed, 300*time.Millisecond,
		"retry sleep must be interrupted by context cancellation; took %s", elapsed)
}

func TestRefundDispatch(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	topic := TopicOrderRefunded
	valid := fmt.Sprintf(`{"specversion":"1.0","source":"order-service","type":"orders.order.refunded","id":%[1]q,
 "time":"2026-01-01T00:00:00Z","data":{"orderId":%[1]q,"paymentId":%[1]q,"refundId":%[1]q,"userId":%[1]q,
 "ticketId":%[1]q,"quantity":2,"amount":100,"refundedAt":"2026-01-01T00:00:00Z"}}`, id)
	for _, field := range []string{"", "orderId", "refundId", "paymentId", "userId", "ticketId", "amount", "refundedAt", "source", "type"} {
		t.Run("invalid_"+field, func(t *testing.T) {
			record := valid
			if field != "" {
				record = strings.Replace(valid, `"`+field+`":`, `"`+field+`":"private","ignored":`, 1)
			}
			msg := &confluent.Message{TopicPartition: confluent.TopicPartition{Topic: &topic}, Value: []byte(record)}
			completed, pub := &fakeHandler{}, &fakePublisher{}
			c := newConsumer(t, completed, pub)
			calls := 0
			c.refund = func(_ context.Context, orderID string) error {
				calls++
				require.Equal(t, id, orderID)
				if calls == 1 {
					return errors.New("transient database failure")
				}
				return nil
			}
			reader := &fakeReader{messages: []*confluent.Message{msg}}
			runUntilSettled(c, reader, pub)
			require.Equal(t, 1, reader.committed)
			require.Zero(t, completed.calls)
			if field == "" {
				require.Equal(t, 2, calls)
				require.Zero(t, pub.published)
			} else {
				require.Zero(t, calls)
				require.Equal(t, 1, pub.published)
				err := c.processMessage(context.Background(), msg)
				require.Error(t, err)
				require.NotContains(t, err.Error(), "private")
				require.NotContains(t, err.Error(), id)
			}
		})
	}
}
