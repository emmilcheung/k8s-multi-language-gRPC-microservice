package test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	appkafka "github.com/acme/venue-service/internal/kafka"
	"github.com/acme/venue-service/internal/repository"
	"github.com/acme/venue-service/internal/service"
)

type reservationHandler func(reservationID string) error

func (h reservationHandler) OnOrderCancelled(_ context.Context, reservationID string) error {
	return h(reservationID)
}

func (h reservationHandler) OnOrderCompleted(_ context.Context, reservationID, _ string) error {
	return h(reservationID)
}

func (h reservationHandler) OnPassesRevoked(_ context.Context, n repository.PassRevocation) error {
	return h(n.OrderID)
}

// quotingRepo fails as Postgres does on a malformed UUID: the error repeats it.
type quotingRepo struct {
	repository.ReservationRepository
}

func (quotingRepo) ReleaseReservation(_ context.Context, reservationID, _ string) error {
	if reservationID == idConflict {
		return repository.ErrReservationConflict
	}
	return fmt.Errorf("invalid input syntax for type uuid: %q", reservationID)
}

func (quotingRepo) FinalizeReservation(_ context.Context, reservationID, orderID string) error {
	if reservationID == idConflict {
		return repository.ErrReservationConflict
	}
	return fmt.Errorf("invalid input syntax for type uuid: %q %q", reservationID, orderID)
}

// idConflict names a reservation that is already in a final state.
const idConflict = "00000000-0000-4000-8000-000000000009"

const passesRevokedTopic = "attendance.order.passes_revoked"

var orderTopics = []string{"orders.order.cancelled", "orders.order.completed", passesRevokedTopic}

// revoked is a passes_revoked record with the given data.
func revoked(data string) string {
	return `{"specversion":"1.0","type":"` + passesRevokedTopic + `","time":"2026-01-01T00:00:00Z","data":` + data + `}`
}

func revokedData(orderID, usedQuantity, usedSeatIDs, usedUnknown string) string {
	return revoked(`{"orderId":` + orderID + `,"usedQuantity":` + usedQuantity +
		`,"usedSeatIds":` + usedSeatIDs + `,"usedUnknown":` + usedUnknown + `}`)
}

// orderConsumer builds the production consumer around the test's handler.
func orderConsumer(t *testing.T, brokers, group string, log *zap.Logger, handler appkafka.OrderEventHandler) func(context.Context) {
	t.Helper()
	producer, err := appkafka.NewProducer([]string{brokers}, log)
	require.NoError(t, err)
	t.Cleanup(producer.Close)
	consumer, err := appkafka.NewOrderConsumer([]string{brokers}, group, handler, producer, log)
	require.NoError(t, err)
	return consumer.Start
}

// markedToService sends the conflicting reservation and records carrying the
// marker through the real service handler, and the rest to the test's handler.
type markedToService struct {
	service *service.VenueService
	reservationHandler
}

func (h markedToService) OnOrderCancelled(ctx context.Context, reservationID string) error {
	if strings.Contains(reservationID, payloadMarker) || reservationID == idConflict {
		return h.service.OnOrderCancelled(ctx, reservationID)
	}
	return h.reservationHandler(reservationID)
}

func (h markedToService) OnOrderCompleted(ctx context.Context, reservationID, orderID string) error {
	if strings.Contains(reservationID+orderID, payloadMarker) || reservationID == idConflict {
		return h.service.OnOrderCompleted(ctx, reservationID, orderID)
	}
	return h.reservationHandler(reservationID)
}

// orderDeadLetterStart starts the consumer as the dead-letter harness needs it.
func orderDeadLetterStart(t *testing.T, brokers, group string, log *zap.Logger, handle func(string) error) func(context.Context) {
	t.Helper()
	return orderConsumer(t, brokers, group, log,
		markedToService{service.NewVenueService(quotingRepo{}, nil, log), handle})
}

func TestOrderConsumerDeadLetters(t *testing.T) {
	record := func(id string) []byte {
		return fmt.Appendf(nil, `{"specversion":"1.0","time":"2026-01-01T00:00:00Z","data":{"orderId":%q,"reservationId":%q}}`, id, id)
	}
	for _, source := range []string{"orders.order.cancelled", "orders.order.completed"} {
		t.Run(source, func(t *testing.T) {
			var onlyHere []string
			if source == "orders.order.completed" {
				onlyHere = []string{`{"specversion":"1.0","data":{"reservationId":"` + idBad + `"}}`}
			}
			runDeadLetterTests(t, consumerUnderTest{
				source:      source,
				alsoSources: orderTopics,
				deadLetters: []string{source + ".dlq"},
				attempts:    3,
				// Both topics share one code path; the second only has to show
				// that its own records reach its own .dlq.
				recordsOnly: source != "orders.order.cancelled",
				record:      record,
				malformed: append(onlyHere,
					`garbage`,
					`{"data":{"orderId":7331}}`,
					`{"`+payloadMarker,
					`{"specversion":"1.0","time":"`+payloadMarker+`","data":{}}`,
					`{"specversion":"1.0","data":"`+payloadMarker+`"}`,
					`{"specversion":"1.0","data":null}`,
					`{"specversion":"1.0","data":{"orderId":"`+idBad+`","reservationId":"`+payloadMarker+`"}}`,
					`{"specversion":"1.0","data":{"orderId":"`+payloadMarker+`","reservationId":"`+idBad+`"}}`,
					`{"specversion":"1.0","data":{"orderId":"`+payloadMarker+`","reservationId":null}}`,
				),
				refused: []string{string(record(idConflict))},
				// A general-admission order has no reservation and is not a failure.
				valid:       []string{idGood},
				validValues: []string{`{"specversion":"1.0","data":{"orderId":"` + idGood + `","reservationId":null}}`},
				start:       orderDeadLetterStart,
			})
		})
	}
}

func TestPassesRevokedDeadLetters(t *testing.T) {
	bad, marker := `"`+idBad+`"`, `"`+payloadMarker+`"`
	runDeadLetterTests(t, consumerUnderTest{
		source:      passesRevokedTopic,
		alsoSources: orderTopics,
		deadLetters: []string{passesRevokedTopic + ".dlq"},
		attempts:    3,
		record: func(id string) []byte {
			return []byte(revokedData(`"`+id+`"`, "0", "[]", "false"))
		},
		malformed: []string{
			`garbage`,
			`{"` + payloadMarker,
			`{"specversion":"1.0","type":"` + passesRevokedTopic + `","time":` + marker + `,"data":{}}`,
			revoked(marker),
			revoked(`null`),
			// Another event of the same order is not a revocation.
			strings.Replace(revokedData(bad, "0", "[]", "false"), passesRevokedTopic, payloadMarker, 1),
			revokedData(marker, "0", "[]", "false"),
			revokedData(`null`, "0", "["+bad+"]", "false"),
			revoked(`{"usedQuantity":0,"usedSeatIds":[` + bad + `],"usedUnknown":false}`),
			// A count that is not there must not be read as zero.
			revoked(`{"orderId":` + bad + `,"usedSeatIds":[],"usedUnknown":false}`),
			revokedData(bad, "null", "[]", "false"),
			revokedData(bad, "-1", "[]", "false"),
			revokedData(bad, "1.5", "[]", "false"),
			revokedData(bad, marker, "[]", "false"),
			revoked(`{"orderId":` + bad + `,"usedQuantity":0,"usedSeatIds":[]}`),
			revokedData(bad, "0", "[]", "null"),
			revokedData(bad, "0", "[]", marker),
			revoked(`{"orderId":` + bad + `,"usedQuantity":0,"usedUnknown":false}`),
			revokedData(bad, "0", marker, "false"),
			revokedData(bad, "1", "["+marker+"]", "false"),
			revokedData(bad, "1", "[null]", "false"),
			revokedData(bad, "1", "[7331]", "false"),
		},
		valid: []string{idGood},
		validValues: []string{
			revokedData(`"`+idGood+`"`, "1", `["`+idOther+`"]`, "false"),
			revokedData(`"`+idGood+`"`, "0", "null", "true"),
		},
		start: orderDeadLetterStart,
	})
}

// recordingHandler keeps what the consumer handed over.
type recordingHandler struct {
	mu        sync.Mutex
	cancelled []string
	revoked   []repository.PassRevocation
	// fail is what every revocation is answered with.
	fail error
}

func (h *recordingHandler) OnOrderCancelled(_ context.Context, reservationID string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cancelled = append(h.cancelled, reservationID)
	return nil
}

func (h *recordingHandler) OnOrderCompleted(context.Context, string, string) error { return nil }

func (h *recordingHandler) OnPassesRevoked(_ context.Context, n repository.PassRevocation) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.revoked = append(h.revoked, n)
	return h.fail
}

func (h *recordingHandler) seen() ([]string, []repository.PassRevocation) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.cancelled...), append([]repository.PassRevocation(nil), h.revoked...)
}

func TestPassesRevokedReachesTheHandler(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a Kafka broker")
	}
	b := startDeadLetterBroker(t)
	for _, topic := range orderTopics {
		b.createTopic(t, topic, sourcePartitions)
	}
	b.createTopic(t, passesRevokedTopic+".dlq", 1)
	// Also waits until the broker can answer for the group.
	b.skipExisting(t, "handed-over", passesRevokedTopic)

	offset := b.produce(t, passesRevokedTopic, 0,
		[]byte(revokedData(`"`+idGood+`"`, "3", `["`+idOther+`","`+idSlow+`"]`, "false")))
	handler := &recordingHandler{}
	ctx, cancel := context.WithCancel(context.Background())
	stop := startConsumer(t, orderConsumer(t, b.brokers, "handed-over", zap.NewNop(), handler), ctx, cancel)
	waitFor(t, "revocation not committed", func() bool {
		return b.committed(t, "handed-over", passesRevokedTopic, 0) == offset+1
	})
	stop()

	_, got := handler.seen()
	require.Equal(t, []repository.PassRevocation{{
		OrderID: idGood, UsedQuantity: 3, UsedSeatIDs: []string{idOther, idSlow},
	}}, got)
}

// publisherRecord is a record as attendance-service's PassesRevokedNotice wrote
// it, byte for byte: the contract between the two services.
func publisherRecord(id, emittedAt, data string) []byte {
	return []byte(`{"specversion":"1.0","type":"attendance.order.passes_revoked","source":"attendance-service","id":"` +
		id + `","time":"` + emittedAt + `","datacontenttype":"application/json","data":` + data + `}`)
}

func TestPassesRevokedReadsThePublisherRecords(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a Kafka broker")
	}
	b := startDeadLetterBroker(t)
	for _, topic := range orderTopics {
		b.createTopic(t, topic, sourcePartitions)
	}
	b.createTopic(t, passesRevokedTopic+".dlq", 1)
	const group = "publisher-records"
	b.skipExisting(t, group, passesRevokedTopic)

	const order = "7f1c2e4a-9b3d-4c6e-8a1f-2d5b7c9e0a11"
	const seat = "3a8d6f21-5c4b-4e9a-b7d2-1f0e6c8a9b33"
	var last int64
	for _, record := range [][]byte{
		publisherRecord("ed2e2eb4-d3d5-490f-a5ba-c5fe1951f57a", "2027-01-01T20:46:45.696909Z",
			`{"orderId":"`+order+`","usedQuantity":0,"usedSeatIds":[],"usedUnknown":false}`),
		publisherRecord("e8402c73-961c-43f6-9fec-72bf65cbd603", "2027-01-01T20:46:45.696944Z",
			`{"orderId":"`+order+`","usedQuantity":1,"usedSeatIds":["`+seat+`"],"usedUnknown":false}`),
		publisherRecord("f5e2d751-c20f-49c3-a4f4-e1da39e88157", "2027-01-01T20:46:45.696954Z",
			`{"orderId":"`+order+`","usedQuantity":1,"usedSeatIds":[],"usedUnknown":true}`),
	} {
		last = b.produce(t, passesRevokedTopic, 0, record)
	}
	handler := &recordingHandler{}
	ctx, cancel := context.WithCancel(context.Background())
	stop := startConsumer(t, orderConsumer(t, b.brokers, group, zap.NewNop(), handler), ctx, cancel)
	waitFor(t, "records not committed", func() bool {
		return b.committed(t, group, passesRevokedTopic, 0) == last+1
	})
	stop()

	_, got := handler.seen()
	require.Equal(t, []repository.PassRevocation{
		{OrderID: order, UsedSeatIDs: []string{}},
		{OrderID: order, UsedQuantity: 1, UsedSeatIDs: []string{seat}},
		{OrderID: order, UsedQuantity: 1, UsedSeatIDs: []string{}, UsedUnknown: true},
	}, got)
	require.Zero(t, b.count(t, passesRevokedTopic+".dlq"))
}

// A revocation that cannot be dead-lettered stops its own partition only.
func TestFailingRevocationLeavesOrderTopicsRunning(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a Kafka broker")
	}
	b := startDeadLetterBroker(t)
	for _, topic := range orderTopics {
		b.createTopic(t, topic, sourcePartitions)
	}
	dlq := passesRevokedTopic + ".dlq"
	b.createTopic(t, dlq, 1)
	b.breakTopic(t, dlq)

	const group = "one-failing-topic"
	b.skipExisting(t, group, passesRevokedTopic)
	failed := b.produce(t, passesRevokedTopic, 0, []byte(revokedData(`"`+idBad+`"`, "0", "[]", "false")))
	handler := &recordingHandler{fail: errors.New("handler failure")}
	ctx, cancel := context.WithCancel(context.Background())
	stop := startConsumer(t, orderConsumer(t, b.brokers, group, zap.NewNop(), handler), ctx, cancel)
	waitFor(t, "revocation not tried", func() bool {
		_, got := handler.seen()
		return len(got) >= 3
	})

	// Same partition number as the failing record, on another topic.
	cancelledAt := b.produce(t, "orders.order.cancelled", 0,
		[]byte(`{"specversion":"1.0","data":{"orderId":"`+idGood+`","reservationId":"`+idOther+`"}}`))
	waitFor(t, "cancellation not committed", func() bool {
		return b.committed(t, group, "orders.order.cancelled", 0) == cancelledAt+1
	})
	require.NotEqual(t, failed+1, b.committed(t, group, passesRevokedTopic, 0), "the failing revocation was committed")
	cancelled, _ := handler.seen()
	require.Equal(t, []string{idOther}, cancelled)

	b.healTopic(t, dlq)
	waitFor(t, "revocation not dead-lettered once the dlq recovered", func() bool {
		return b.committed(t, group, passesRevokedTopic, 0) == failed+1
	})
	stop()
	require.EqualValues(t, 1, b.count(t, dlq))
}

// The service starts before the publisher's topics are there.
func TestOrderTopicsAreReadWithoutTheRevocationTopic(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a Kafka broker")
	}
	b := startDeadLetterBroker(t)
	b.createTopic(t, "orders.order.cancelled", sourcePartitions)
	b.createTopic(t, "orders.order.completed", sourcePartitions)

	const group = "no-revocation-topic"
	b.skipExisting(t, group, "orders.order.cancelled")
	offset := b.produce(t, "orders.order.cancelled", 0,
		[]byte(`{"specversion":"1.0","data":{"orderId":"`+idGood+`","reservationId":"`+idOther+`"}}`))
	handler := &recordingHandler{}
	ctx, cancel := context.WithCancel(context.Background())
	stop := startConsumer(t, orderConsumer(t, b.brokers, group, zap.NewNop(), handler), ctx, cancel)
	waitFor(t, "cancellation not committed", func() bool {
		return b.committed(t, group, "orders.order.cancelled", 0) == offset+1
	})
	stop()
}
