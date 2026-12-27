package service_test

import (
	"context"
	"testing"

	"github.com/acme/ticket-service/internal/service"
	"github.com/stretchr/testify/require"
)

func TestAutomaticPlanKeepsOnlyExplicitBuyerLimit(t *testing.T) {
	ctx := context.Background()
	for _, cap := range []int{0, 1, 5} {
		svc := newSvc(newMockRepo(), &mockPublisher{})
		ticket, err := svc.CreateTicket(ctx, service.CreateTicketInput{Title: "Show", Price: "10.00", UserID: "user-1", MaxPerUser: cap})
		require.NoError(t, err)
		require.Equal(t, max(1, cap), ticket.MaxPerUser, "unzoned GA default")
		linked, err := svc.UpdateTicket(ctx, service.UpdateTicketInput{ID: ticket.ID, Title: ticket.Title, Price: ticket.Price, UserID: ticket.UserID, SeatingPlanID: "auto-plan"})
		require.NoError(t, err)
		require.Equal(t, cap, linked.MaxPerUser)
	}
}
