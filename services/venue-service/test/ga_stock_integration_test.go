package test

import (
	"context"
	"fmt"
	"testing"
	"time"

	grpcserver "github.com/acme/venue-service/internal/grpc"
	"github.com/acme/venue-service/internal/repository"
	pgrepo "github.com/acme/venue-service/internal/repository/postgres"
	"github.com/google/uuid"
	venuev1 "github.com/org/ticketing/libs/grpc-stubs/go/venue/v1"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func autoPlan(f *zoneFixture, mode string) *repository.SeatingPlan {
	id := f.plan(mode)
	f.expect(200, "PUT", id, `{"name":"Automatic","assignmentMode":"auto"}`)
	p, err := f.plans.FindByID(context.Background(), id)
	require.NoError(f.t, err)
	return p
}

func gaRequest(p *repository.SeatingPlan, zone string, qty int32) *venuev1.AutoAssignAndReserveRequest {
	return &venuev1.AutoAssignAndReserveRequest{PlanId: p.ID, TicketId: p.TicketID, SectionId: zone, Quantity: qty, UserId: uuid.NewString(), ReservationId: uuid.NewString()}
}

const standing = `{"name":"%s","type":"ga","columnCount":%d,"price":"%d"}`

func TestGAAssignment(t *testing.T) {
	f := newZoneFixture(t, startBackfillPool(t))
	ctx := context.Background()
	p := autoPlan(f, "single")
	zone := f.zone(p.ID, fmt.Sprintf(standing, "Floor", 8, 21))
	f.expect(200, "POST", p.ID+"/activate", "")
	repo := pgrepo.NewReservationRepo(f.pool)
	srv := grpcserver.NewVenueGrpcServer(repo, f.sections, f.plans, &stubTicketClient{}, zap.NewNop())
	req := gaRequest(p, zone, 2)
	req.ExpiresAt = timestamppb.New(time.Now().Add(-time.Minute))
	results := make(chan *venuev1.AutoAssignAndReserveResponse, 2)
	for range 2 {
		go func() { res, _ := srv.AutoAssignAndReserve(ctx, req); results <- res }()
	}
	first, second := <-results, <-results
	require.True(t, first.GetSuccess())
	require.True(t, second.GetSuccess())
	require.Len(t, first.Seats, 2)
	require.ElementsMatch(t, first.Seats, second.Seats)
	// The bounded picker takes the first free places, not the centre block.
	require.ElementsMatch(t, []string{"GA1", "GA2"}, []string{first.Seats[0].SeatLabel, first.Seats[1].SeatLabel})
	rest, err := srv.AutoAssignAndReserve(ctx, gaRequest(p, zone, 6))
	require.NoError(t, err)
	require.True(t, rest.Success)
	n, err := repo.SweepExpiredReservations(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	again, err := srv.AutoAssignAndReserve(ctx, gaRequest(p, zone, 2))
	require.NoError(t, err)
	require.ElementsMatch(t, first.Seats, again.Seats)
	require.NoError(t, repo.ReleaseReservation(ctx, rest.ReservationId, "CANCELLED"))
	buy, err := srv.AutoAssignAndReserve(ctx, gaRequest(p, zone, 6))
	require.NoError(t, err)
	require.ElementsMatch(t, rest.Seats, buy.Seats)
}
