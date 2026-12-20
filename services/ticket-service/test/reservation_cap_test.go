package integration_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	grpcserver "github.com/acme/ticket-service/internal/grpc"
	"github.com/acme/ticket-service/internal/repository"
	v1 "github.com/org/ticketing/libs/grpc-stubs/go/tickets/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The cap is lowered from 2 to 1 after the Redis gate admitted a request for 2.
// The guarded counter update must notice, the attempt's Redis hold must be
// rolled back exactly, and the revalidated request must be refused as a per-user
// limit violation — with nothing written.
func TestCreateReservation_ShouldRefuseAndRollBack_WhenCapDropsAfterRedisGate(t *testing.T) {
	uri := startPerfMongo(t)
	env, hook := redisHookedEnv(t, uri)
	env.seed(t, "cap", 4, 2)
	hook.after = func(attempt int) {
		if attempt == 1 {
			env.setCap(t, "cap", bson.M{"$set": bson.M{"maxPerUser": 1}})
		}
	}

	env.counter.reset()
	err := env.repo.CreateReservation(context.Background(), resvFor("r1", "cap", "u-1", 2))

	require.ErrorIs(t, err, repository.ErrPerUserLimitExceeded)
	assert.Equal(t, 1+1, env.commandCount("update"), "one guarded update (never repeated) plus the cap edit itself")
	assert.Zero(t, env.commandCount("insert"), "nothing inserted")
	env.assertLedgerMatchesCounters(t, "cap", 4, 0)
	assert.Equal(t, 4, env.redisAvailable(t, "cap"), "Redis availability restored exactly")
	assert.Equal(t, 0, env.redisUserReserved(t, "cap", "u-1"), "Redis per-user count restored exactly")
}

// A raised cap is revalidated and then succeeds exactly once, keeping the Redis
// hold taken for this request instead of releasing and debiting again.
func TestCreateReservation_ShouldSucceedOnce_WhenCapRisesAfterRedisGate(t *testing.T) {
	uri := startPerfMongo(t)
	env, hook := redisHookedEnv(t, uri)
	env.seed(t, "cap", 4, 2)
	hook.after = func(attempt int) {
		if attempt == 1 {
			env.setCap(t, "cap", bson.M{"$set": bson.M{"maxPerUser": 3}})
		}
	}

	require.NoError(t, env.repo.CreateReservation(context.Background(), resvFor("r1", "cap", "u-1", 2)))

	env.assertLedgerMatchesCounters(t, "cap", 4, 1)
	assert.Equal(t, 2, env.redisAvailable(t, "cap"), "only the revalidated hold remains")
	assert.Equal(t, 2, env.redisUserReserved(t, "cap", "u-1"))
	assert.EqualValues(t, 1, hook.reserveCalls.Load(), "one Redis debit per request")
	assert.Zero(t, hook.releaseCalls.Load(), "the valid hold is kept, not released and re-taken")
}

// A cap that keeps changing is not chased forever: the request fails after a
// bounded number of revalidations and the Redis hold is rolled back once.
func TestCreateReservation_ShouldGiveUp_WhenCapKeepsChanging(t *testing.T) {
	uri := startPerfMongo(t)
	env, hook := redisHookedEnv(t, uri)
	env.seed(t, "cap", 10, 2)
	guarded := 0
	env.counter.onStart = func(_ context.Context, e *event.CommandStartedEvent) {
		if isGuardedUpdate(e) {
			guarded++
			env.setCap(t, "cap", bson.M{"$set": bson.M{"maxPerUser": 2 + guarded}})
		}
	}

	env.counter.reset()
	err := env.repo.CreateReservation(context.Background(), resvFor("r1", "cap", "u-1", 2))

	require.Error(t, err)
	assert.NotErrorIs(t, err, repository.ErrInsufficientQuota)
	assert.NotErrorIs(t, err, repository.ErrPerUserLimitExceeded)
	assert.Equal(t, 3, guarded, "one guarded update per bounded attempt")
	env.assertLedgerMatchesCounters(t, "cap", 10, 0)
	assert.Equal(t, 10, env.redisAvailable(t, "cap"))
	assert.Equal(t, 0, env.redisUserReserved(t, "cap", "u-1"))
	assert.EqualValues(t, 1, hook.reserveCalls.Load())
	assert.EqualValues(t, 1, hook.releaseCalls.Load())
}

// Without Redis the same guard applies, and an absent maxPerUser field counts as
// 0 exactly as the ticket was decoded, so removing the field after the read
// cannot slip a reservation through.
func TestCreateReservation_ShouldRefuse_WhenCapFieldRemovedAfterRead(t *testing.T) {
	uri := startPerfMongo(t)
	env := newReservationEnv(t, uri, dbName(t.Name()), false)
	env.seed(t, "cap", 4, 2)

	env.counter.reset()
	_, err := env.repo.ReserveWithTicket(context.Background(), resvFor("r1", "cap", "u-1", 1), func(*repository.Ticket) error {
		env.setCap(t, "cap", bson.M{"$unset": bson.M{"maxPerUser": ""}})
		return nil
	})

	require.ErrorIs(t, err, repository.ErrPerUserLimitExceeded)
	env.assertLedgerMatchesCounters(t, "cap", 4, 0)
}

// Through the handler the cap drop surfaces as FailedPrecondition, not OK and
// not an internal error.
func TestReserveQuota_ShouldReturnFailedPrecondition_WhenCapDropsAfterRedisGate(t *testing.T) {
	uri := startPerfMongo(t)
	env, hook := redisHookedEnv(t, uri)
	env.seed(t, "cap", 4, 2)
	hook.after = func(attempt int) {
		if attempt == 1 {
			env.setCap(t, "cap", bson.M{"$set": bson.M{"maxPerUser": 1}})
		}
	}
	srv := grpcserver.NewTicketGrpcServer(env.repo, zap.NewNop())

	_, err := srv.ReserveQuota(context.Background(), &v1.ReserveQuotaRequest{
		TicketId: "cap", ReservationId: "r1", UserId: "u-1", Quantity: 2,
	})

	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "got %v", err)
	env.assertLedgerMatchesCounters(t, "cap", 4, 0)
	assert.Equal(t, 4, env.redisAvailable(t, "cap"))
	assert.Equal(t, 0, env.redisUserReserved(t, "cap", "u-1"))
}

// Peak sold-out traffic: a warm sold-out ticket costs one MongoDB read per
// request at the handler (it used to be two) and writes nothing, for both
// storage modes, with every error code and the ledger unchanged.
func TestReserveQuota_ShouldCostOneReadAndNoWrites_WhenSoldOutUnderConcurrency(t *testing.T) {
	uri := startPerfMongo(t)
	const requests = 100
	for _, withRedis := range []bool{false, true} {
		t.Run(map[bool]string{false: "mongo-only", true: "redis"}[withRedis], func(t *testing.T) {
			env := newReservationEnv(t, uri, dbName(t.Name()), withRedis)
			env.seed(t, "sold", 1, 1)
			require.NoError(t, env.repo.CreateReservation(context.Background(), resvFor("holder", "sold", "holder-user", 1)))
			srv := grpcserver.NewTicketGrpcServer(env.repo, zap.NewNop())

			env.counter.reset()
			codesSeen := make([]codes.Code, requests)
			var wg sync.WaitGroup
			for i := 0; i < requests; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, err := srv.ReserveQuota(context.Background(), &v1.ReserveQuotaRequest{
						TicketId: "sold", ReservationId: fmt.Sprintf("late-%d", i), UserId: fmt.Sprintf("u-%d", i), Quantity: 1,
					})
					codesSeen[i] = status.Code(err)
				}()
			}
			wg.Wait()

			counts, total := env.counter.snapshot()
			for i, c := range codesSeen {
				assert.Equal(t, codes.ResourceExhausted, c, "request %d", i)
			}
			assert.LessOrEqual(t, total, requests, "at most one MongoDB command per request: %v", counts)
			assert.Zero(t, counts["update"]+counts["insert"]+counts["aggregate"], "sold-out writes and counts nothing: %v", counts)
			env.assertLedgerMatchesCounters(t, "sold", 1, 1)
		})
	}
}

// Seated tickets are refused before anything is written, and a missing ticket
// still wins over every other check.
func TestReserveQuota_ShouldKeepErrorPrecedence_WhenSeatedOrMissing(t *testing.T) {
	uri := startPerfMongo(t)
	env := newReservationEnv(t, uri, dbName(t.Name()), true)
	env.seed(t, "seated", 5, 5)
	env.setCap(t, "seated", bson.M{"$set": bson.M{"seatingPlanId": "plan-1"}})
	srv := grpcserver.NewTicketGrpcServer(env.repo, zap.NewNop())

	env.counter.reset()
	_, err := srv.ReserveQuota(context.Background(), &v1.ReserveQuotaRequest{TicketId: "seated", ReservationId: "r1", UserId: "u-1", Quantity: 1})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Zero(t, env.commandCount("update")+env.commandCount("insert"))
	assert.Equal(t, 5, env.redisAvailable(t, "seated"), "Redis untouched")
	env.assertLedgerMatchesCounters(t, "seated", 5, 0)

	_, err = srv.ReserveQuota(context.Background(), &v1.ReserveQuotaRequest{TicketId: "nope", ReservationId: "r2", UserId: "u-1", Quantity: 1})
	assert.Equal(t, codes.NotFound, status.Code(err))
}
