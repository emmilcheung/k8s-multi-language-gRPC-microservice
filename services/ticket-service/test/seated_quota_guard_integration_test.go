package integration_test

import (
	"context"
	"testing"
	"time"

	"github.com/acme/ticket-service/internal/repository"
	"github.com/stretchr/testify/require"
)

// A GA request may have passed the gRPC check before the plan was attached.
// Exercise the write directly so the earlier check cannot hide a missing guard.
func TestAttachedPlanRejectsQuotaAtCounterWrite(t *testing.T) {
	_, repo, cleanup := setupGrpcServerWithReplica(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	ticket := &repository.Ticket{
		ID: "seated", Title: "Concert", Price: "25.00", UserID: "owner",
		Quota: 5, MaxPerUser: 3, SeatingPlanID: "plan",
	}
	require.NoError(t, repo.Create(ctx, ticket))
	err := repo.CreateReservation(ctx, &repository.TicketReservation{
		ID: "reservation", TicketID: ticket.ID, UserID: "buyer", Quantity: 1,
	})
	require.ErrorIs(t, err, repository.ErrInsufficientQuota)
	current, err := repo.FindByIDUncached(ctx, ticket.ID)
	require.NoError(t, err)
	require.Zero(t, current.Reserved)
}
