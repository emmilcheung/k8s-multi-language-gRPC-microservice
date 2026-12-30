package test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	appkafka "github.com/acme/attendance-service/internal/kafka"
	"github.com/acme/attendance-service/internal/repository"
	"github.com/acme/attendance-service/internal/service"
)

type completedHandler func(ctx context.Context, data appkafka.OrderCompletedData) error

func (h completedHandler) OnOrderCompleted(ctx context.Context, data appkafka.OrderCompletedData) error {
	return h(ctx, data)
}

// quotingCredentials fails as a database does on a malformed value: the error
// repeats it.
type quotingCredentials struct {
	repository.CredentialRepository
}

func (quotingCredentials) FindByIssuanceKey(_ context.Context, key string) (*repository.AdmissionCredential, error) {
	return nil, fmt.Errorf("invalid input syntax for type uuid: %q", key)
}

func TestOrderConsumerDeadLetters(t *testing.T) {
	const id = "00000000-0000-4000-8000-0000000000aa"
	completed := func(orderID, ticketID, userID, rest string) string {
		return fmt.Sprintf(`{"specversion":"1.0","time":"2026-01-01T00:00:00Z","data":{"orderId":%q,"ticketId":%q,"userId":%q,%s}}`,
			orderID, ticketID, userID, rest)
	}
	runDeadLetterTests(t, consumerUnderTest{
		source:      appkafka.TopicOrderCompleted,
		alsoSources: []string{appkafka.TopicOrderRefunded},
		otherRecord: func(id string) []byte {
			return []byte(fmt.Sprintf(`{"specversion":"1.0","type":"orders.order.refunded","source":"order-service",
                "id":%[1]q,"time":"2026-01-01T00:00:00Z","data":{"orderId":%[2]q,"userId":%[1]q,"ticketId":%[1]q,
                "refundId":%[1]q,"paymentId":%[1]q,"amount":100,"quantity":1,"orderType":"GA","refundedAt":"2026-01-01T00:00:00Z"}}`, idGood, id))
		},
		deadLetters: []string{appkafka.TopicOrderCompletedDLQ, appkafka.TopicOrderRefunded + ".dlq"},
		attempts:    4,
		record: func(orderID string) []byte {
			return []byte(completed(orderID, idGood, idGood, `"quantity":1`))
		},
		malformed: []string{
			`{"` + payloadMarker,
			`{"specversion":"1.0","time":"` + payloadMarker + `","data":{}}`,
			`{"specversion":"1.0","data":"` + payloadMarker + `"}`,
			`{"specversion":"1.0","data":null}`,
			completed(payloadMarker, id, id, `"quantity":1`),
			completed(id, payloadMarker, id, `"quantity":1`),
			completed(id, id, payloadMarker, `"quantity":1`),
			completed(id, id, id, `"seatIds":["`+payloadMarker+`"]`),
			completed(id, id, id, `"seatIds":["`+payloadMarker+`","`+payloadMarker+`"]`),
			// Refused by the issuance service, not by decoding.
			completed(id, id, id, `"seatIds":["`+id+`","`+id+`"],"quantity":2`),
			completed(id, id, id, `"quantity":0`),
			// One seat in two spellings.
			completed(id, id, id, `"seatIds":["`+id+`","`+strings.ToUpper(id)+`"],"quantity":2`),
			// Beyond order-service's 32-bit quantity.
			completed(id, id, id, `"quantity":1000000000000000000`),
		},
		valid: []string{idGood},
		validValues: []string{
			// Seated, and general admission with neither seats nor a reservation.
			completed(idGood, id, id, `"reservationId":"`+id+`","seatIds":["`+id+`"],"quantity":1`),
			completed(idGood, id, id, `"reservationId":null,"seatIds":null,"quantity":2`),
		},
		start: func(t *testing.T, brokers, group string, log *zap.Logger, handle func(string) error) func(context.Context) {
			t.Helper()
			producer, err := appkafka.NewProducer([]string{brokers}, log)
			require.NoError(t, err)
			t.Cleanup(producer.Close)
			issuance := service.NewIssuanceService(quotingCredentials{}, nil, 0, log)
			consumer, err := appkafka.NewOrderConsumer([]string{brokers}, group,
				completedHandler(func(ctx context.Context, data appkafka.OrderCompletedData) error {
					if strings.Contains(fmt.Sprint(data), payloadMarker) || data.Quantity < 1 || data.OrderID == id && len(data.SeatIDs) > 1 {
						return issuance.OnOrderCompleted(ctx, data)
					}
					return handle(data.OrderID)
				}), func(_ context.Context, id string) error { return handle(id) }, producer, log)
			require.NoError(t, err)
			return consumer.Start
		},
	})
}
