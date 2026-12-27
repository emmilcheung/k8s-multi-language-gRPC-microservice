package test

import (
	"context"
	"fmt"
	"testing"

	grpcserver "github.com/acme/venue-service/internal/grpc"
	"github.com/acme/venue-service/internal/repository"
	pgrepo "github.com/acme/venue-service/internal/repository/postgres"
	venuev1 "github.com/org/ticketing/libs/grpc-stubs/go/venue/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestSeatNames_TwelveRows(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ctx := context.Background()
	pool, planID, _ := setupHoldFixture(t, ctx)
	defer pool.Close()
	sections := pgrepo.NewSectionRepo(pool)
	reservations := pgrepo.NewReservationRepo(pool)
	srv := grpcserver.NewVenueGrpcServer(reservations, sections, pgrepo.NewPlanRepo(pool), &stubTicketClient{}, zap.NewNop())

	section := &repository.Section{PlanID: planID, Name: "Balcony", Type: repository.SectionTypeSeated, RowCount: 12, ColumnCount: 1}
	require.NoError(t, sections.CreateSection(ctx, section))
	require.NoError(t, sections.BulkInsertSeats(ctx, section.ID, planID, string(section.Type), "", 12, 1))

	// Use the same list as GraphQL and the same reservation responses as order-service.
	seats, err := sections.FindSeatsBySection(ctx, section.ID)
	require.NoError(t, err)
	require.Len(t, seats, 12)
	for i, seat := range seats {
		assert.Equal(t, fmt.Sprintf("R%dS1", i+1), seat.SeatLabel)
	}
	check := func(reservationID string, details []*venuev1.SeatDetail, want *repository.Seat) {
		t.Helper()
		require.Len(t, details, 1)
		assert.Equal(t, want.ID, details[0].SeatId)
		assert.Equal(t, want.SeatLabel, details[0].SeatLabel)
		assert.Equal(t, section.ID, details[0].SectionId)
		saved, err := reservations.FindReservationByID(ctx, reservationID)
		require.NoError(t, err)
		require.Len(t, saved.Items, 1)
		assert.Equal(t, want.ID, saved.Items[0].SeatID)
		assert.Equal(t, want.SeatLabel, saved.Items[0].SeatLabel)
	}
	req := autoAssignRequest(planID, section.ID, 1, 1)
	manual, err := srv.ReserveHeldSeats(ctx, &venuev1.ReserveHeldSeatsRequest{
		PlanId: planID, TicketId: req.TicketId, ReservationId: req.ReservationId,
		UserId: req.UserId, SeatIds: []string{seats[0].ID},
	})
	require.NoError(t, err)
	require.True(t, manual.Success)
	check(manual.ReservationId, manual.Seats, seats[0])

	free, err := sections.GetAvailableSeatsInSection(ctx, section.ID)
	require.NoError(t, err)
	require.Len(t, free, 11)
	assert.Equal(t, "R2S1", free[0].SeatLabel)
	auto, err := srv.AutoAssignAndReserve(ctx, autoAssignRequest(planID, section.ID, 2, 1))
	require.NoError(t, err)
	require.True(t, auto.Success)
	assert.Equal(t, "R2S1", auto.Seats[0].SeatLabel)
	check(auto.ReservationId, auto.Seats, seats[1])
}
