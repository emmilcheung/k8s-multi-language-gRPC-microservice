package deadletter_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	appkafka "github.com/acme/ticket-service/internal/kafka"
	"github.com/acme/ticket-service/internal/search"
)

// The consumers accept only UUIDs, so the harness's short names are sent as
// UUIDs and turned back into names for the handler.
var idNames sync.Map

func testID(name string) string {
	id := uuid.NewSHA1(uuid.Nil, []byte(name)).String()
	idNames.Store(id, name)
	return id
}

func testName(id string) string {
	if name, ok := idNames.Load(id); ok {
		return name.(string)
	}
	return id
}

// finalizeReserver hands each finalized reservation id to the test.
type finalizeReserver func(reservationID string) error

func (f finalizeReserver) ReserveTicket(context.Context, string, string) error { return nil }
func (f finalizeReserver) ReleaseTicket(context.Context, string) error         { return nil }
func (f finalizeReserver) ReleaseReservation(context.Context, string) error    { return nil }

func (f finalizeReserver) FinalizeReservation(_ context.Context, reservationID, _ string) error {
	return f(testName(reservationID))
}

func (f finalizeReserver) RecordPassesRevoked(context.Context, string, int, bool) error { return nil }

func TestOrderConsumerDeadLetters(t *testing.T) {
	const source = appkafka.TopicOrderCompleted
	runDeadLetterTests(t, consumerUnderTest{
		source:      source,
		alsoSources: []string{appkafka.TopicOrderCreated, appkafka.TopicOrderCancelled},
		deadLetters: []string{source + ".dlq"},
		attempts:    3,
		record: func(id string) []byte {
			return fmt.Appendf(nil, `{"data":{"orderId":%q,"reservationId":%q,"seatIds":null}}`, testID(id), testID(id))
		},
		malformed: []string{
			`{"` + payloadMarker,
			`{"data":"` + payloadMarker + `"}`,
			`{"data":{"orderId":"` + payloadMarker + `"}}`,
			`{"data":{"reservationId":"` + payloadMarker + `"}}`,
		},
		valid: []string{"good"},
		start: func(t *testing.T, brokers, group string, log *zap.Logger, handle func(string) error) func(context.Context) {
			t.Helper()
			producer, err := appkafka.NewProducer([]string{brokers}, log)
			require.NoError(t, err)
			t.Cleanup(producer.Close)
			consumer, err := appkafka.NewOrderConsumer([]string{brokers}, group,
				finalizeReserver(handle), producer, log)
			require.NoError(t, err)
			return consumer.Start
		},
	})
}

// fakeOpenSearch answers index requests with what handle says about the document
// id. A rejection quotes the document, as OpenSearch's mapping errors do.
func fakeOpenSearch(t *testing.T, handle func(id string) error) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var doc struct {
			Title string `json:"title"`
		}
		_ = json.NewDecoder(r.Body).Decode(&doc)
		w.Header().Set("Content-Type", "application/json")
		if err := handle(testName(path.Base(r.URL.Path))); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": http.StatusBadRequest,
				"error": map[string]any{
					"type":   "mapper_parsing_exception",
					"reason": "Preview of field's value: '" + doc.Title + "'",
				},
			})
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"result":"created"}`))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestSearchIndexerDeadLetters(t *testing.T) {
	const source = appkafka.TopicTicketUpdated
	record := func(id string) []byte {
		return fmt.Appendf(nil, `{"data":{"id":%q,"title":%q,"price":%q,"version":1}}`,
			testID(id), payloadMarker, payloadMarker)
	}
	runDeadLetterTests(t, consumerUnderTest{
		source:      source,
		alsoSources: []string{appkafka.TopicTicketCreated},
		deadLetters: []string{source + ".dlq"},
		attempts:    3,
		record:      record,
		malformed: []string{
			`{"` + payloadMarker,
			`{"data":"` + payloadMarker + `"}`,
			// Decodes, but OpenSearch rejects it: see "rejected" below.
			string(record("rejected")),
		},
		valid:      []string{"good"},
		fixedGroup: "ticket-service-search-indexer",
		start: func(t *testing.T, brokers, _ string, log *zap.Logger, handle func(string) error) func(context.Context) {
			t.Helper()
			producer, err := appkafka.NewProducer([]string{brokers}, log)
			require.NoError(t, err)
			t.Cleanup(producer.Close)
			client, err := search.NewClient(fakeOpenSearch(t, func(id string) error {
				if id == "rejected" {
					return fmt.Errorf("rejected")
				}
				return handle(id)
			}), "tickets", log)
			require.NoError(t, err)
			indexer, err := search.NewIndexer(client, []string{brokers}, log, appkafka.SecurityConfig{}, producer)
			require.NoError(t, err)
			return func(ctx context.Context) { _ = indexer.Run(ctx) }
		},
	})
}
