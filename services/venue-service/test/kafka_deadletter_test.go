package test

import (
	"context"
	"fmt"
	"strings"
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
				alsoSources: []string{"orders.order.cancelled", "orders.order.completed"},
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
				start: func(t *testing.T, brokers, group string, log *zap.Logger, handle func(string) error) func(context.Context) {
					t.Helper()
					producer, err := appkafka.NewProducer([]string{brokers}, log)
					require.NoError(t, err)
					t.Cleanup(producer.Close)
					consumer, err := appkafka.NewOrderConsumer([]string{brokers}, group,
						markedToService{service.NewVenueService(quotingRepo{}, nil, log), handle}, producer, log)
					require.NoError(t, err)
					return consumer.Start
				},
			})
		})
	}
}
