package test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	grpcserver "github.com/acme/venue-service/internal/grpc"
	"github.com/acme/venue-service/internal/repository"
	pgrepo "github.com/acme/venue-service/internal/repository/postgres"
	"github.com/jackc/pgx/v5/pgxpool"
	venuev1 "github.com/org/ticketing/libs/grpc-stubs/go/venue/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const autoAssignTicketID = "00000000-0000-0000-0000-000000000002"

// addAutoAssignZone adds a rows×cols section to the fixture's plan.
func addAutoAssignZone(t *testing.T, ctx context.Context, pool *pgxpool.Pool, planID string, rows, cols int) string {
	t.Helper()
	sectionRepo := pgrepo.NewSectionRepo(pool)
	sec := &repository.Section{PlanID: planID, Name: "Zone", Type: repository.SectionTypeSeated, RowCount: rows, ColumnCount: cols}
	require.NoError(t, sectionRepo.CreateSection(ctx, sec))
	tier := &repository.PriceTier{PlanID: planID, Name: "Zone", Price: "50.00"}
	require.NoError(t, pgrepo.NewPriceTierRepo(pool).Create(ctx, tier))
	for r := 0; r < rows; r++ {
		for c := 1; c <= cols; c++ {
			row := string(rune('A' + r))
			require.NoError(t, sectionRepo.UpsertSeat(ctx, &repository.Seat{
				SectionID: sec.ID, PlanID: planID, PriceTierID: tier.ID, SeatLabel: fmt.Sprintf("%s%d", row, c), RowLabel: row, ColumnNumber: c,
			}))
		}
	}
	return sec.ID
}

func autoAssignRequest(planID, sectionID string, buyer, quantity int) *venuev1.AutoAssignAndReserveRequest {
	return &venuev1.AutoAssignAndReserveRequest{
		PlanId:        planID,
		TicketId:      autoAssignTicketID,
		SectionId:     sectionID,
		ReservationId: fmt.Sprintf("eeeeeeee-0000-0000-0000-%012d", buyer),
		UserId:        fmt.Sprintf("ffffffff-0000-0000-0000-%012d", buyer),
		Quantity:      int32(quantity),
	}
}

// staleReadSectionRepo lets another buyer commit between a request's read of the
// free seats and its reserve: the collision two simultaneous buyers hit by chance.
type staleReadSectionRepo struct {
	repository.SectionRepository
	once      sync.Once
	afterRead func()
}

func (r *staleReadSectionRepo) GetAvailableSeatsInSection(ctx context.Context, sectionID string) ([]*repository.Seat, error) {
	seats, err := r.SectionRepository.GetAvailableSeatsInSection(ctx, sectionID)
	r.once.Do(r.afterRead)
	return seats, err
}

func TestAutoAssign_ShouldAssignOtherSeats_WhenAnotherBuyerTakesTheChosenOnesFirst(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ctx := context.Background()
	pool, planID, _ := setupHoldFixture(t, ctx)
	defer pool.Close()
	zone := addAutoAssignZone(t, ctx, pool, planID, 1, 6)

	reservationRepo := pgrepo.NewReservationRepo(pool)
	sectionRepo := pgrepo.NewSectionRepo(pool)
	planRepo := pgrepo.NewPlanRepo(pool)
	first := grpcserver.NewVenueGrpcServer(reservationRepo, sectionRepo, planRepo, &stubTicketClient{}, zap.NewNop())

	var firstSeats []*venuev1.SeatDetail
	stale := &staleReadSectionRepo{SectionRepository: sectionRepo, afterRead: func() {
		resp, err := first.AutoAssignAndReserve(ctx, autoAssignRequest(planID, zone, 1, 2))
		require.NoError(t, err)
		require.True(t, resp.Success)
		firstSeats = resp.Seats
	}}
	second := grpcserver.NewVenueGrpcServer(reservationRepo, stale, planRepo, &stubTicketClient{}, zap.NewNop())

	resp, err := second.AutoAssignAndReserve(ctx, autoAssignRequest(planID, zone, 2, 2))

	require.NoError(t, err)
	require.True(t, resp.Success, "four seats are still free, so a collision must not read as sold out")
	require.Len(t, resp.Seats, 2)
	for _, a := range firstSeats {
		for _, b := range resp.Seats {
			assert.NotEqual(t, a.SeatId, b.SeatId)
		}
	}
}

// A seated plan also accepts manual holds, so a hold can take a chosen seat
// without going through auto-assign at all.
func TestAutoAssign_ShouldAssignOtherSeats_WhenTheChosenOnesAreHeld(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ctx := context.Background()
	pool, planID, _ := setupHoldFixture(t, ctx)
	defer pool.Close()
	zone := addAutoAssignZone(t, ctx, pool, planID, 1, 6)
	sectionRepo := pgrepo.NewSectionRepo(pool)

	stale := &staleReadSectionRepo{SectionRepository: sectionRepo, afterRead: func() {
		_, err := pool.Exec(ctx, `UPDATE seats SET status = 'HELD', held_by = $1, held_until = now() + interval '10 minutes'
			WHERE section_id = $2 AND column_number IN (3, 4)`, otherBuyer, zone)
		require.NoError(t, err)
	}}
	srv := grpcserver.NewVenueGrpcServer(pgrepo.NewReservationRepo(pool), stale, pgrepo.NewPlanRepo(pool), &stubTicketClient{}, zap.NewNop())

	resp, err := srv.AutoAssignAndReserve(ctx, autoAssignRequest(planID, zone, 1, 2))

	require.NoError(t, err)
	require.True(t, resp.Success)
	assert.Len(t, resp.Seats, 2)
}

func TestAutoAssign_SimultaneousBuyersGetExactlyTheSeatsThatExist(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	const rows, cols, quantity = 4, 10, 2
	const sales = rows * cols / quantity

	for name, buyers := range map[string]int{
		"demand below supply":  sales - 5,
		"demand equals supply": sales,
		"demand above supply":  sales * 4,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			callCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			pool, planID, _ := setupHoldFixture(t, ctx)
			defer pool.Close()
			zone := addAutoAssignZone(t, ctx, pool, planID, rows, cols)
			srv := grpcserver.NewVenueGrpcServer(pgrepo.NewReservationRepo(pool), pgrepo.NewSectionRepo(pool), pgrepo.NewPlanRepo(pool), &stubTicketClient{}, zap.NewNop())

			responses := make([]*venuev1.AutoAssignAndReserveResponse, buyers)
			errs := make([]error, buyers)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := 0; i < buyers; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					responses[i], errs[i] = srv.AutoAssignAndReserve(callCtx, autoAssignRequest(planID, zone, i+1, quantity))
				}(i)
			}
			began := time.Now()
			close(start)
			wg.Wait()
			t.Logf("%d buyers answered in %s", buyers, time.Since(began))

			sold := map[string]bool{}
			succeeded := 0
			for i, resp := range responses {
				require.NoError(t, errs[i])
				if !resp.Success {
					assert.Empty(t, resp.Seats)
					continue
				}
				succeeded++
				require.Len(t, resp.Seats, quantity)
				for _, seat := range resp.Seats {
					assert.False(t, sold[seat.SeatId], "seat %s sold twice", seat.SeatLabel)
					sold[seat.SeatId] = true
				}
			}
			assert.Equal(t, min(buyers, sales), succeeded)

			var reservedSeats, reservations, items int
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM seats WHERE section_id = $1 AND status = 'RESERVED'`, zone).Scan(&reservedSeats))
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM seat_reservations`).Scan(&reservations))
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM seat_reservation_items`).Scan(&items))
			assert.Equal(t, succeeded*quantity, reservedSeats)
			assert.Equal(t, succeeded, reservations)
			assert.Equal(t, succeeded*quantity, items)
		})
	}
}

// Identical requests racing each other are one purchase: every one of them must
// get the same seats, including when those were the last ones.
func TestAutoAssign_SimultaneousDuplicatesGetTheSameReservation(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ctx := context.Background()
	pool, planID, _ := setupHoldFixture(t, ctx)
	defer pool.Close()
	zone := addAutoAssignZone(t, ctx, pool, planID, 1, 2)
	srv := grpcserver.NewVenueGrpcServer(pgrepo.NewReservationRepo(pool), pgrepo.NewSectionRepo(pool), pgrepo.NewPlanRepo(pool), &stubTicketClient{}, zap.NewNop())

	const copies = 8
	responses := make([]*venuev1.AutoAssignAndReserveResponse, copies)
	errs := make([]error, copies)
	var wg sync.WaitGroup
	for i := 0; i < copies; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			responses[i], errs[i] = srv.AutoAssignAndReserve(ctx, autoAssignRequest(planID, zone, 1, 2))
		}(i)
	}
	wg.Wait()

	for i, resp := range responses {
		require.NoError(t, errs[i])
		assert.True(t, resp.Success)
		assert.Len(t, resp.Seats, 2)
	}
}

// Waiting for the section's turn must end with the caller's deadline and leave
// nothing reserved.
func TestAutoAssign_ShouldGiveUpAtTheDeadline_WhileAnotherRequestHoldsTheSection(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ctx := context.Background()
	pool, planID, _ := setupHoldFixture(t, ctx)
	defer pool.Close()
	zone := addAutoAssignZone(t, ctx, pool, planID, 1, 6)
	srv := grpcserver.NewVenueGrpcServer(pgrepo.NewReservationRepo(pool), pgrepo.NewSectionRepo(pool), pgrepo.NewPlanRepo(pool), &stubTicketClient{}, zap.NewNop())

	// Another process holding the section's lock.
	other, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer other.Rollback(ctx) //nolint:errcheck
	_, err = other.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('auto-assign:' || $1::text, 0))`, zone)
	require.NoError(t, err)

	callCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	_, err = srv.AutoAssignAndReserve(callCtx, autoAssignRequest(planID, zone, 1, 2))
	assert.Equal(t, codes.DeadlineExceeded, status.Code(err), "got %v", err)

	require.NoError(t, other.Rollback(ctx))
	var reservations int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM seat_reservations`).Scan(&reservations))
	assert.Zero(t, reservations)

	resp, err := srv.AutoAssignAndReserve(ctx, autoAssignRequest(planID, zone, 1, 2))
	require.NoError(t, err)
	assert.True(t, resp.Success, "the abandoned wait must give the turn back")
}
