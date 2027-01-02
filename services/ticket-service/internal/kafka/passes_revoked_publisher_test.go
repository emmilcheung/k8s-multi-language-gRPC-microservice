package kafka

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// These records are the output of attendance-service's PassesRevokedNotice for
// the order id 0F8FAD5B-D9CB-469F-A165-70867728950E, copied byte for byte. The
// last one is the "noneUsed" record as Postgres prints it from the jsonb outbox
// column the relay reads (keys reordered, spaces added); it is written by hand,
// not captured from a database.
func TestPassesRevokedNotice_AsPublished(t *testing.T) {
	const order = "0f8fad5b-d9cb-469f-a165-70867728950e"
	for _, tc := range []struct{ name, payload, want string }{
		{
			name:    "no pass used",
			payload: `{"specversion":"1.0","type":"attendance.order.passes_revoked","source":"attendance-service","id":"3d69b13b-ba87-423b-acb4-49c8254dda79","time":"2027-01-01T20:47:40.530596Z","datacontenttype":"application/json","data":{"orderId":"0f8fad5b-d9cb-469f-a165-70867728950e","usedQuantity":0,"usedSeatIds":[],"usedUnknown":false}}`,
			want:    order + " 0 false",
		},
		{
			name:    "a used place without a seat",
			payload: `{"specversion":"1.0","type":"attendance.order.passes_revoked","source":"attendance-service","id":"3a7bf525-cfc3-4e61-a447-9164268b20c3","time":"2027-01-01T20:47:40.530646Z","datacontenttype":"application/json","data":{"orderId":"0f8fad5b-d9cb-469f-a165-70867728950e","usedQuantity":1,"usedSeatIds":[],"usedUnknown":false}}`,
			want:    order + " 1 false",
		},
		{
			name:    "a used seat",
			payload: `{"specversion":"1.0","type":"attendance.order.passes_revoked","source":"attendance-service","id":"31016d0b-3cfc-44b3-9584-977dc9758a8b","time":"2027-01-01T20:47:40.530658Z","datacontenttype":"application/json","data":{"orderId":"0f8fad5b-d9cb-469f-a165-70867728950e","usedQuantity":1,"usedSeatIds":["3b241101-e2bb-4255-8caf-4136c566a962"],"usedUnknown":false}}`,
			want:    order + " 1 false",
		},
		{
			name:    "a used pass that cannot be tied to its place",
			payload: `{"specversion":"1.0","type":"attendance.order.passes_revoked","source":"attendance-service","id":"53951a63-8797-4ca0-99e7-7f08e7a783fe","time":"2027-01-01T20:47:40.53067Z","datacontenttype":"application/json","data":{"orderId":"0f8fad5b-d9cb-469f-a165-70867728950e","usedQuantity":1,"usedSeatIds":[],"usedUnknown":true}}`,
			want:    order + " 1 true",
		},
		{
			name:    "as stored in jsonb",
			payload: `{"id": "3d69b13b-ba87-423b-acb4-49c8254dda79", "data": {"orderId": "0f8fad5b-d9cb-469f-a165-70867728950e", "usedSeatIds": [], "usedUnknown": false, "usedQuantity": 0}, "time": "2027-01-01T20:47:40.530596Z", "type": "attendance.order.passes_revoked", "source": "attendance-service", "specversion": "1.0", "datacontenttype": "application/json"}`,
			want:    order + " 0 false",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reserver := &passesReserver{}
			consumer := &OrderConsumer{reserver: reserver, log: zap.NewNop()}
			require.NoError(t, consumer.Handle(context.Background(), "attendance.order.passes_revoked", []byte(tc.payload)))
			assert.Equal(t, []string{tc.want}, reserver.calls)
		})
	}
}
