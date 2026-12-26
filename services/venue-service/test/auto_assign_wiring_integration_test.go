package test

import (
	"context"
	"testing"
	"time"

	grpcserver "github.com/acme/venue-service/internal/grpc"
	"github.com/acme/venue-service/internal/hold"
	"github.com/acme/venue-service/internal/repository"
	pgrepo "github.com/acme/venue-service/internal/repository/postgres"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The server is wired as in production, through the Redis-synced repository:
// an automatic reservation must leave Redis as a manual one does.
func TestAutoAssign_ShouldLeaveRedisAsAManualReservationDoes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ctx := context.Background()
	pool, planID, _ := setupHoldFixture(t, ctx)
	defer pool.Close()
	zone := addAutoAssignZone(t, ctx, pool, planID, 1, 6)

	rdb := redis.NewClient(&redis.Options{Addr: startRedisContainer(t, ctx)})
	t.Cleanup(func() { _ = rdb.Close() })
	sectionRepo := pgrepo.NewSectionRepo(pool)
	planRepo := pgrepo.NewPlanRepo(pool)
	mgr := hold.NewManager(rdb, sectionRepo, planRepo, time.Minute, zap.NewNop())
	repo := hold.NewRedisSyncedReservations(pgrepo.NewReservationRepo(pool), mgr)
	srv := grpcserver.NewVenueGrpcServer(repo, sectionRepo, planRepo, &stubTicketClient{}, zap.NewNop())

	expiresAt := time.Now().Add(16 * time.Minute)
	req := autoAssignRequest(planID, zone, 1, 2)
	req.ExpiresAt = timestamppb.New(expiresAt)
	auto, err := srv.AutoAssignAndReserve(ctx, req)
	require.NoError(t, err)
	require.Len(t, auto.Seats, 2)

	var manualSeat string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT id FROM seats WHERE section_id = $1 AND status = 'AVAILABLE' LIMIT 1`, zone).Scan(&manualSeat))
	manual := &repository.SeatReservation{
		ID: "eeeeeeee-0000-0000-0000-0000000000aa", PlanID: planID, TicketID: autoAssignTicketID,
		UserID: otherBuyer, Status: repository.ReservationStatusReserved, ExpiresAt: &expiresAt,
	}
	require.NoError(t, repo.AtomicReserveAndCreate(ctx, []string{manualSeat}, manual, "50.00", 0))

	redisState := func(seatID string) (string, string, time.Duration) {
		state, err := rdb.HGet(ctx, "venue:{"+planID+"}:seats", seatID).Result()
		require.NoError(t, err, "no Redis state for the seat")
		meta, err := rdb.Get(ctx, "venue:{"+planID+"}:hold:"+seatID).Result()
		require.NoError(t, err, "no Redis marker for the seat")
		ttl, err := rdb.TTL(ctx, "venue:{"+planID+"}:hold:"+seatID).Result()
		require.NoError(t, err)
		return state, meta, ttl
	}
	manualState, manualMeta, manualTTL := redisState(manualSeat)
	assert.Equal(t, `{"reservationId":"`+manual.ID+`"}`, manualMeta)
	for _, seat := range auto.Seats {
		state, meta, ttl := redisState(seat.SeatId)
		assert.Equal(t, manualState, state)
		assert.Equal(t, `{"reservationId":"`+req.ReservationId+`"}`, meta)
		assert.InDelta(t, manualTTL.Seconds(), ttl.Seconds(), 5)
	}
}

// holdingChosenSeatsRepo lets another buyer's hold land on the chosen seats of
// every attempt, after they were chosen and before they are reserved.
type holdingChosenSeatsRepo struct {
	*pgrepo.ReservationRepo
	t        *testing.T
	pool     *pgxpool.Pool
	attempts int
}

func (r *holdingChosenSeatsRepo) AutoAssignAndCreate(ctx context.Context, res *repository.SeatReservation, price string, maxPerUser int, choose repository.SeatChooser) error {
	return r.ReservationRepo.AutoAssignAndCreate(ctx, res, price, maxPerUser, func(free []*repository.Seat) ([]string, error) {
		ids, err := choose(free)
		if err == nil {
			r.attempts++
			_, execErr := r.pool.Exec(ctx, `UPDATE seats SET status = 'HELD', held_by = $1,
				held_until = now() + interval '10 minutes' WHERE id = ANY($2)`, otherBuyer, ids)
			require.NoError(r.t, execErr)
		}
		return ids, err
	})
}

func TestAutoAssign_AfterEveryAttemptCollides_SaysSoldOutOnlyWhenItIs(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for name, tc := range map[string]struct {
		seats   int
		soldOut bool
	}{
		"seats remain": {seats: 12},
		"none remain":  {seats: 6, soldOut: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			pool, planID, _ := setupHoldFixture(t, ctx)
			defer pool.Close()
			zone := addAutoAssignZone(t, ctx, pool, planID, 1, tc.seats)
			repo := &holdingChosenSeatsRepo{ReservationRepo: pgrepo.NewReservationRepo(pool), t: t, pool: pool}
			srv := grpcserver.NewVenueGrpcServer(repo, pgrepo.NewSectionRepo(pool), pgrepo.NewPlanRepo(pool), &stubTicketClient{}, zap.NewNop())

			resp, err := srv.AutoAssignAndReserve(ctx, autoAssignRequest(planID, zone, 1, 2))

			assert.Equal(t, 3, repo.attempts)
			if tc.soldOut {
				require.NoError(t, err)
				assert.False(t, resp.Success)
			} else {
				assert.Equal(t, codes.Aborted, status.Code(err), "six seats are free: got %v, %v", resp, err)
			}
			var reservations int
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM seat_reservations`).Scan(&reservations))
			assert.Zero(t, reservations)
		})
	}
}

// Several zones whose locks are held elsewhere must not take every connection:
// a purchase that needs no section lock still goes through.
func TestAutoAssign_ShouldLeaveConnectionsForOtherTraffic_WhenManyZonesAreBusy(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ctx := context.Background()
	pool, planID, seatIDs := setupHoldFixture(t, ctx)
	defer pool.Close()

	smallCfg := pool.Config().Copy()
	smallCfg.MaxConns = 3
	small, err := pgxpool.NewWithConfig(ctx, smallCfg)
	require.NoError(t, err)
	defer small.Close()

	sectionRepo := pgrepo.NewSectionRepo(small)
	repo := pgrepo.NewReservationRepo(small)
	srv := grpcserver.NewVenueGrpcServer(repo, sectionRepo, pgrepo.NewPlanRepo(small), &stubTicketClient{}, zap.NewNop())

	const zones = 5
	sections := make([]string, zones)
	other, err := pool.Begin(ctx) // stands for other replicas holding the locks
	require.NoError(t, err)
	defer other.Rollback(ctx) //nolint:errcheck
	for i := range sections {
		sections[i] = addAutoAssignZone(t, ctx, pool, planID, 1, 4)
		_, err = other.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('auto-assign:' || $1::text, 0))`, sections[i])
		require.NoError(t, err)
	}

	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	results := make(chan error, zones)
	for i, section := range sections {
		go func() {
			resp, err := srv.AutoAssignAndReserve(callCtx, autoAssignRequest(planID, section, i+1, 2))
			if err == nil && !resp.Success {
				err = status.Error(codes.Unknown, "refused")
			}
			results <- err
		}()
	}
	require.Eventually(t, func() bool {
		var waiting int
		err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`).Scan(&waiting)
		return err == nil && waiting > 0
	}, 10*time.Second, 20*time.Millisecond)
	time.Sleep(500 * time.Millisecond) // let every request get as far as it can

	unrelatedCtx, cancelUnrelated := context.WithTimeout(ctx, 2*time.Second)
	defer cancelUnrelated()
	expiresAt := time.Now().Add(16 * time.Minute)
	err = repo.AtomicReserveAndCreate(unrelatedCtx, seatIDs[:1], &repository.SeatReservation{
		ID: "eeeeeeee-0000-0000-0000-0000000000bb", PlanID: planID, TicketID: autoAssignTicketID,
		UserID: otherBuyer, Status: repository.ReservationStatusReserved, ExpiresAt: &expiresAt,
	}, "50.00", 0)
	assert.NoError(t, err, "an unrelated reservation must still get a connection")

	require.NoError(t, other.Rollback(ctx))
	for range sections {
		assert.NoError(t, <-results, "the waiting requests complete once the locks are free")
	}
}
