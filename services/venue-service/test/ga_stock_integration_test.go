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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

func TestGAPricedZones(t *testing.T) {
	f := newZoneFixture(t, startBackfillPool(t))
	ctx := context.Background()
	p := autoPlan(f, "section")
	sizes := []int{13, 27, 41}
	zones := make([]string, len(sizes))
	for i, n := range sizes {
		zones[i] = f.zone(p.ID, fmt.Sprintf(standing, fmt.Sprintf("Floor %d", i), n, 21+i))
	}
	f.expect(200, "POST", p.ID+"/activate", "")
	servers := []*grpcserver.VenueGrpcServer{}
	for range 2 {
		servers = append(servers, grpcserver.NewVenueGrpcServer(pgrepo.NewReservationRepo(f.pool), f.sections, f.plans, &stubTicketClient{}, zap.NewNop()))
	}
	type result struct {
		z   int
		res *venuev1.AutoAssignAndReserveResponse
		err error
	}
	out := make(chan result, len(zones)*60)
	start := make(chan struct{})
	for z := range zones {
		for i := range 60 {
			go func() {
				<-start
				res, err := servers[i%2].AutoAssignAndReserve(ctx, gaRequest(p, zones[z], 1))
				out <- result{z, res, err}
			}()
		}
	}
	close(start)
	sold := make([]int, len(zones))
	seen := map[string]bool{}
	for range len(zones) * 60 {
		r := <-out
		require.NoError(t, r.err)
		if !r.res.Success {
			continue
		}
		require.Len(t, r.res.Seats, 1)
		s := r.res.Seats[0]
		require.Equal(t, zones[r.z], s.SectionId)
		require.Equal(t, fmt.Sprintf("%d.00", 21+r.z), s.Price)
		require.False(t, seen[s.SeatId])
		seen[s.SeatId] = true
		sold[r.z]++
	}
	require.Equal(t, sizes, sold)
	mixed := autoPlan(f, "section")
	f.zone(mixed.ID, fmt.Sprintf(standing, "Floor", 2, 10))
	z := f.zone(mixed.ID, fmt.Sprintf(seated, "Balcony", 1, 8))
	f.expect(422, "POST", mixed.ID+"/activate", "")
	f.expect(200, "PATCH", mixed.ID+"/sections/"+z, `{"price":"33"}`)
	require.Empty(t, f.activateGraphQL(mixed.ID)["errors"])
	res, err := servers[0].AutoAssignAndReserve(ctx, gaRequest(mixed, z, 2))
	require.NoError(t, err)
	require.Len(t, res.Seats, 2)
	require.ElementsMatch(t, []string{"R1S4", "R1S5"}, []string{res.Seats[0].SeatLabel, res.Seats[1].SeatLabel})
}

func TestGALiveCapacity(t *testing.T) {
	f := newZoneFixture(t, startBackfillPool(t))
	ctx := context.Background()
	p := autoPlan(f, "section")
	main := f.zone(p.ID, fmt.Sprintf(standing, "Floor", 12, 25))
	f.expect(200, "POST", p.ID+"/activate", "")
	f.expect(422, "POST", p.ID+"/sections", `{"name":"No price","type":"ga","columnCount":3}`)
	repo := pgrepo.NewReservationRepo(f.pool)
	srv := grpcserver.NewVenueGrpcServer(repo, f.sections, f.plans, &stubTicketClient{}, zap.NewNop())
	path := p.ID + "/sections/" + main
	buy := func(q int32) *venuev1.AutoAssignAndReserveResponse {
		res, err := srv.AutoAssignAndReserve(ctx, gaRequest(p, main, q))
		require.NoError(t, err)
		require.True(t, res.Success)
		return res
	}
	sold := buy(2)
	require.NoError(t, repo.FinalizeReservation(ctx, sold.ReservationId, uuid.NewString()))
	pending := buy(2)
	free, err := f.sections.GetAvailableSeatsInSection(ctx, main)
	require.NoError(t, err)
	require.NoError(t, f.sections.HoldSeats(ctx, p.ID, []string{free[0].ID}, uuid.NewString(), time.Now().Add(time.Hour), 0))
	f.expect(409, "PATCH", path, `{"price":"24"}`)
	shrink := f.expect(200, "PATCH", path, `{"columnCount":2}`)
	require.EqualValues(t, 5, shrink["columnCount"])
	require.Len(t, shrink["skipped"], 3)
	require.Equal(t, 7, f.count("SELECT count(*) FROM seats WHERE section_id=$1 AND status='BLOCKED'", main))
	require.Equal(t, 2, f.count("SELECT count(*) FROM seats WHERE section_id=$1 AND status='SOLD'", main))
	require.NoError(t, repo.ReleaseReservation(ctx, pending.ReservationId, "CANCELLED"))
	buy(2)
	f.expect(200, "PATCH", path, `{"columnCount":8}`)
	require.Equal(t, 12, f.seats(main))
	buy(3)
	f.expect(200, "PATCH", path, `{"columnCount":16}`)
	require.Equal(t, 16, f.seats(main))
	require.Equal(t, "25.00", f.price(main))
	// Keep enough free places for this purchase whichever transaction wins.
	for _, step := range []struct {
		target int
		add    bool
	}{{16, true}, {20, false}, {14, false}} {
		ready := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			close(ready)
			res, err := srv.AutoAssignAndReserve(ctx, gaRequest(p, main, 1))
			if err == nil && (!res.Success || len(res.Seats) != 1 || res.Seats[0].Price != "25.00") {
				err = fmt.Errorf("unexpected purchase: %v", res)
			}
			done <- err
		}()
		<-ready
		if step.add {
			other := f.zone(p.ID, fmt.Sprintf(standing, "Rear", 3, 10))
			res, err := srv.AutoAssignAndReserve(ctx, gaRequest(p, other, 3))
			require.NoError(t, err)
			require.Len(t, res.Seats, 3)
			require.Equal(t, "10.00", res.Seats[0].Price)
		} else {
			f.expect(200, "PATCH", path, fmt.Sprintf(`{"columnCount":%d}`, step.target))
		}
		require.NoError(t, <-done)
		require.Equal(t, step.target, f.count("SELECT count(*) FROM seats WHERE section_id=$1 AND status!='BLOCKED'", main))
	}
	buy(3)
	empty, err := srv.AutoAssignAndReserve(ctx, gaRequest(p, main, 1))
	require.NoError(t, err)
	require.False(t, empty.Success)
}

func TestGABuyerLimit(t *testing.T) {
	f := newZoneFixture(t, startBackfillPool(t))
	ctx := context.Background()
	p := autoPlan(f, "section")
	front := f.zone(p.ID, fmt.Sprintf(standing, "Front", 40, 30))
	back := f.zone(p.ID, fmt.Sprintf(standing, "Back", 40, 20))
	balcony := f.zone(p.ID, `{"name":"Balcony","type":"seated","rowCount":2,"columnCount":12,"price":"40"}`)
	f.expect(200, "POST", p.ID+"/activate", "")
	repo := pgrepo.NewReservationRepo(f.pool)
	for _, switchOn := range []bool{false, true} {
		buyer := uuid.NewString()
		server := func(limit int32) *grpcserver.VenueGrpcServer {
			s := grpcserver.NewVenueGrpcServer(pgrepo.NewReservationRepo(f.pool), f.sections, f.plans, &limitTicketClient{max: limit}, zap.NewNop())
			if switchOn {
				s.EnforceSeatLimit()
			}
			return s
		}
		request := func(zone string, qty int32) *venuev1.AutoAssignAndReserveRequest {
			req := gaRequest(p, zone, qty)
			req.UserId = buyer
			return req
		}
		srv := server(3)
		reserve := func(zone string, qty int32) string {
			res, err := srv.AutoAssignAndReserve(ctx, request(zone, qty))
			require.NoError(t, err)
			require.True(t, res.Success)
			return res.ReservationId
		}
		limited := func(err error) {
			require.Equal(t, codes.FailedPrecondition, status.Code(err))
			require.Equal(t, grpcserver.SeatLimitExceededMessage, status.Convert(err).Message())
		}
		sold := reserve(front, 1)
		require.NoError(t, repo.FinalizeReservation(ctx, sold, uuid.NewString()))
		// Force independent section turns and independent server instances.
		type answer struct {
			res *venuev1.AutoAssignAndReserveResponse
			err error
		}
		answers := make(chan answer, 2)
		gate := make(chan struct{})
		for _, zone := range []string{front, back} {
			go func() {
				other := server(3)
				<-gate
				res, err := other.AutoAssignAndReserve(ctx, request(zone, 2))
				answers <- answer{res, err}
			}()
		}
		close(gate)
		a, b := <-answers, <-answers
		if a.err != nil {
			a, b = b, a
		}
		require.NoError(t, a.err)
		require.True(t, a.res.Success)
		limited(b.err)
		reserve(balcony, 3)
		extra, err := srv.AutoAssignAndReserve(ctx, request(balcony, 1))
		if switchOn {
			limited(err)
		} else {
			require.NoError(t, err)
			require.True(t, extra.Success)
		}
		require.NoError(t, repo.ReleaseReservation(ctx, a.res.ReservationId, "CANCELLED"))
		req := request(back, 2)
		req.ExpiresAt = timestamppb.New(time.Now().Add(-time.Minute))
		pending, err := srv.AutoAssignAndReserve(ctx, req)
		require.NoError(t, err)
		require.True(t, pending.Success)
		n, err := repo.SweepExpiredReservations(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		reserve(front, 2)
		_, err = srv.AutoAssignAndReserve(ctx, request(back, 1))
		limited(err)
		unlimited, err := server(0).AutoAssignAndReserve(ctx, request(back, 4))
		require.NoError(t, err)
		require.True(t, unlimited.Success)
	}
}
