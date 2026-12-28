package integration_test

import (
	"testing"

	"github.com/acme/ticket-service/internal/repository"
	"github.com/stretchr/testify/require"
)

func TestMongoUnlimitedOnlyForDefaultedAutomaticPlan(t *testing.T) {
	_, repo, cleanup := setupGrpcServerWithReplica(t)
	defer cleanup()
	ctx := t.Context()
	for _, tc := range []struct {
		id, mode, plan     string
		defaulted, allowed bool
	}{
		{"automatic", repository.TicketTypeSeatedAuto, "p", true, true},
		{"explicit", repository.TicketTypeSeatedAuto, "p", false, false},
		{"manual", repository.TicketTypeSeatedManual, "p", true, false},
		{"unattached", repository.TicketTypeSeatedAuto, "", true, false},
		{"ga", "", "", true, false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			ticket := &repository.Ticket{ID: tc.id, Title: "Concert", Price: "20.00", UserID: "owner", DefaultedMaxPerUser: tc.defaulted}
			require.NoError(t, repo.Create(ctx, ticket))
			ticket.TicketType, ticket.SeatingPlanID, ticket.MaxPerUser = tc.mode, tc.plan, 0
			err := repo.Update(ctx, ticket)
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "Document failed validation")
			}
			stored, err := repo.FindByIDUncached(ctx, ticket.ID)
			require.NoError(t, err)
			require.Equal(t, tc.allowed, stored.MaxPerUser == 0)
		})
	}
}
