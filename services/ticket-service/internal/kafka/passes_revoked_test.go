package kafka

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type passesReserver struct {
	TicketReserver // the other notices are not delivered here
	calls          []string
	err            error
}

func (r *passesReserver) RecordPassesRevoked(_ context.Context, orderID string, used int, unknown bool) error {
	r.calls = append(r.calls, fmt.Sprintf("%s %d %t", orderID, used, unknown))
	return r.err
}

func TestPassesRevokedNotice(t *testing.T) {
	const order, seat = "0c000000-0000-4000-8000-000000000001", "0d000000-0000-4000-8000-000000000001"
	notice := func(data string) string { return `{"data":{` + data + `}}` }
	valid := `"orderId":"` + order + `","usedQuantity":2,"usedUnknown":false`

	for _, tc := range []struct {
		name      string
		payload   string
		want      []string
		fails     bool
		malformed bool // sent to the dead letter without retries
	}{
		{name: "with used seats", payload: notice(valid + `,"usedSeatIds":["` + seat + `"]`), want: []string{order + " 2 false"}},
		{name: "no seat ids", payload: notice(valid), want: []string{order + " 2 false"}},
		{name: "null seat ids", payload: notice(valid + `,"usedSeatIds":null`), want: []string{order + " 2 false"}},
		{name: "unknown used", payload: notice(`"orderId":"` + order + `","usedQuantity":0,"usedUnknown":true`), want: []string{order + " 0 true"}},
		{name: "not JSON", payload: `secret-marker`, fails: true},
		{name: "no data", payload: `{"orderId":"` + order + `"}`, fails: true},
		{name: "no orderId", payload: notice(`"usedQuantity":0,"usedUnknown":false`), fails: true},
		{name: "no usedQuantity", payload: notice(`"orderId":"` + order + `","usedUnknown":false`), fails: true},
		{name: "null usedQuantity", payload: notice(`"orderId":"` + order + `","usedQuantity":null,"usedUnknown":false`), fails: true},
		{name: "no usedUnknown", payload: notice(`"orderId":"` + order + `","usedQuantity":0`), fails: true},
		{name: "negative count", payload: notice(`"orderId":"` + order + `","usedQuantity":-1,"usedUnknown":false`), fails: true},
		{name: "fractional count", payload: notice(`"orderId":"` + order + `","usedQuantity":1.5,"usedUnknown":false`), fails: true},
		{name: "count too large", payload: notice(`"orderId":"` + order + `","usedQuantity":1e40,"usedUnknown":false`), fails: true},
		{name: "count as text", payload: notice(`"orderId":"` + order + `","usedQuantity":"secret-marker","usedUnknown":false`), fails: true},
		{name: "bad orderId", payload: notice(`"orderId":"secret-marker","usedQuantity":0,"usedUnknown":false`), fails: true, malformed: true},
		{name: "bad seat id", payload: notice(valid + `,"usedSeatIds":["secret-marker"]`), fails: true, malformed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reserver := &passesReserver{}
			consumer := &OrderConsumer{reserver: reserver, log: zap.NewNop()}
			err := consumer.Handle(context.Background(), TopicPassesRevoked, []byte(tc.payload))
			assert.Equal(t, tc.want, reserver.calls)
			if !tc.fails {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "secret-marker")
			assert.Equal(t, tc.malformed, errors.Is(err, ErrMalformedID))
		})
	}
}

func TestPassesRevokedNotice_ShouldFail_WhenItCannotBeRecorded(t *testing.T) {
	down := errors.New("database down")
	consumer := &OrderConsumer{reserver: &passesReserver{err: down}, log: zap.NewNop()}
	err := consumer.Handle(context.Background(), TopicPassesRevoked,
		[]byte(`{"data":{"orderId":"0c000000-0000-4000-8000-000000000001","usedQuantity":0,"usedUnknown":false}}`))
	require.ErrorIs(t, err, down)
}
