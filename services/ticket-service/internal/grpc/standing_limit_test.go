package grpcserver

import (
	"context"
	"testing"

	v1 "github.com/org/ticketing/libs/grpc-stubs/go/tickets/v1"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestGetTicketReturnsBuyerLimit(t *testing.T) {
	s := NewTicketGrpcServer(&dupRepo{}, zap.NewNop())
	ticket, err := s.GetTicket(context.Background(), &v1.GetTicketRequest{TicketId: "t1"})
	require.NoError(t, err)
	require.EqualValues(t, 4, ticket.MaxPerUser)
}
