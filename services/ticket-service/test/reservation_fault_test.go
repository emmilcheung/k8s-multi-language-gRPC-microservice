package integration_test

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/acme/ticket-service/internal/repository"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// Fault injection uses MongoDB failCommand fail points (the container is
// started with enableTestCommands). errorCode 2 (BadValue) is not retryable, so
// the driver's own retry logic does not mask the fault: whatever retrying the
// tests observe is the repository's.

// failCommands makes matching commands fail with a non-retryable error. With
// skip == 0 only the next `times` matching commands fail; with skip > 0 that
// many matching commands succeed first and every later one fails (MongoDB does
// not combine skip and times). The fail point is switched off when the test ends.
func failCommands(t *testing.T, env *reservationEnv, names []string, skip, times int) {
	t.Helper()
	failCommandsWithCode(t, env, names, skip, times, 2)
}

// failCommandsWithCode is failCommands with a chosen server error code.
func failCommandsWithCode(t *testing.T, env *reservationEnv, names []string, skip, times, code int) {
	t.Helper()
	admin := env.raw.Client().Database("admin")
	mode := bson.D{{Key: "times", Value: times}}
	if skip > 0 {
		mode = bson.D{{Key: "skip", Value: skip}}
	}
	require.NoError(t, admin.RunCommand(context.Background(), bson.D{
		{Key: "configureFailPoint", Value: "failCommand"},
		{Key: "mode", Value: mode},
		{Key: "data", Value: bson.D{
			{Key: "failCommands", Value: names},
			{Key: "errorCode", Value: code},
		}},
	}).Err())
	t.Cleanup(func() {
		_ = admin.RunCommand(context.Background(), bson.D{
			{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"},
		}).Err()
	})
}

func (e *reservationEnv) redisUserReserved(t *testing.T, ticketID, userID string) int {
	t.Helper()
	v, err := e.rdb.Get(context.Background(), "ticket-service:{"+ticketID+"}:user-reserved:"+userID).Result()
	if errors.Is(err, redis.Nil) {
		return 0
	}
	require.NoError(t, err)
	n, err := strconv.Atoi(v)
	require.NoError(t, err)
	return n
}

func (e *reservationEnv) redisAvailable(t *testing.T, ticketID string) int {
	t.Helper()
	n, err := e.quota.Available(context.Background(), ticketID)
	require.NoError(t, err)
	return n
}

func (e *reservationEnv) commandCount(name string) int {
	counts, _ := e.counter.snapshot()
	return counts[name]
}

// With Redis configured, a transient failure of the first ticket read skips the
// Redis gate and the read is retried once; Mongo's guarded update still decides
// the reservation. This is how the path behaved before the read was shared, so
// it must keep working.
func TestCreateReservation_ShouldRecover_WhenTransientTicketReadFailsWithRedisConfigured(t *testing.T) {
	uri := startPerfMongo(t)
	env := newReservationEnv(t, uri, dbName(t.Name()), true)
	env.seed(t, "tr", 5, 5)
	ctx := context.Background()

	failCommands(t, env, []string{"find"}, 0, 1)
	env.counter.reset()
	require.NoError(t, env.repo.CreateReservation(ctx, resvFor("r1", "tr", "u-1", 2)))

	assert.Equal(t, 2, env.commandCount("find"), "failed read is retried exactly once")
	assert.Equal(t, 1, env.commandCount("update"), "the guarded update is not retried")
	assert.Equal(t, 1, env.commandCount("insert"), "the insert is not retried")
	env.assertLedgerMatchesCounters(t, "tr", 5, 1)
	// The gate was skipped, so Redis was not charged for this reservation; the
	// reconciler later corrects availability from Mongo (quota - reserved - sold).
	assert.Equal(t, 5, env.redisAvailable(t, "tr"))
	assert.Equal(t, 0, env.redisUserReserved(t, "tr", "u-1"))
}

// Without Redis there was never a retry: a failed read is returned and nothing
// is written.
func TestCreateReservation_ShouldReturnError_WhenTransientTicketReadFailsWithoutRedis(t *testing.T) {
	uri := startPerfMongo(t)
	env := newReservationEnv(t, uri, dbName(t.Name()), false)
	env.seed(t, "tr", 5, 5)

	failCommands(t, env, []string{"find"}, 0, 1)
	env.counter.reset()
	err := env.repo.CreateReservation(context.Background(), resvFor("r1", "tr", "u-1", 2))

	require.Error(t, err)
	assert.NotErrorIs(t, err, repository.ErrTicketNotFound)
	assert.Equal(t, 1, env.commandCount("find"))
	assert.Zero(t, env.commandCount("update")+env.commandCount("insert"), "no write after a failed read")
	env.assertLedgerMatchesCounters(t, "tr", 5, 0)
}

// A missing ticket and a cancelled caller are answers, not transient faults:
// neither may be retried against Mongo, and neither may touch Redis or write.
func TestCreateReservation_ShouldNotRetryRead_WhenTicketMissingOrContextCancelled(t *testing.T) {
	uri := startPerfMongo(t)
	env := newReservationEnv(t, uri, dbName(t.Name()), true)
	env.seed(t, "present", 5, 5)

	env.counter.reset()
	err := env.repo.CreateReservation(context.Background(), resvFor("r1", "absent", "u-1", 1))
	require.ErrorIs(t, err, repository.ErrTicketNotFound)
	assert.Equal(t, 1, env.commandCount("find"), "not-found is final")

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	env.counter.reset()
	err = env.repo.CreateReservation(cancelled, resvFor("r2", "present", "u-1", 1))
	require.ErrorIs(t, err, context.Canceled)
	assert.LessOrEqual(t, env.commandCount("find"), 1, "a cancelled caller is not retried")
	assert.Zero(t, env.commandCount("update")+env.commandCount("insert"))
	assert.Equal(t, 5, env.redisAvailable(t, "present"))
	env.assertLedgerMatchesCounters(t, "present", 5, 0)
}

// Failure after the guarded inventory update: the counter was incremented, the
// insert fails, and the increment must be rolled back exactly once — in Mongo
// and in Redis — without retrying either write.
func TestCreateReservation_ShouldRestoreInventory_WhenInsertFailsAfterGuardedUpdate(t *testing.T) {
	uri := startPerfMongo(t)
	for _, withRedis := range []bool{false, true} {
		name := map[bool]string{false: "mongo-only", true: "redis"}[withRedis]
		t.Run(name, func(t *testing.T) {
			env := newReservationEnv(t, uri, dbName(t.Name()), withRedis)
			env.seed(t, "fa", 3, 3)
			ctx := context.Background()
			require.NoError(t, env.repo.CreateReservation(ctx, resvFor("ok-1", "fa", "u-1", 1)))

			failCommands(t, env, []string{"insert"}, 0, 1)
			env.counter.reset()
			err := env.repo.CreateReservation(ctx, resvFor("lost", "fa", "u-1", 2))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "insert reservation")

			assert.Equal(t, 1, env.commandCount("insert"), "insert is not retried")
			assert.Equal(t, 2, env.commandCount("update"), "one guarded increment and one compensation")
			env.assertLedgerMatchesCounters(t, "fa", 3, 1)
			var tk repository.Ticket
			require.NoError(t, env.raw.Collection("tickets").FindOne(ctx, bson.M{"_id": "fa"}).Decode(&tk))
			assert.Equal(t, 1, tk.Reserved)
			if withRedis {
				assert.Equal(t, 2, env.redisAvailable(t, "fa"), "Redis availability restored")
				assert.Equal(t, 1, env.redisUserReserved(t, "fa", "u-1"), "Redis per-user counter restored")
			}

			// The failed attempt left nothing behind: the same buyer can still
			// take the remaining inventory, and no more.
			require.NoError(t, env.repo.CreateReservation(ctx, resvFor("ok-2", "fa", "u-1", 2)))
			err = env.repo.CreateReservation(ctx, resvFor("ok-3", "fa", "u-2", 1))
			require.ErrorIs(t, err, repository.ErrInsufficientQuota)
			env.assertLedgerMatchesCounters(t, "fa", 3, 2)
		})
	}
}

// When the compensating decrement fails too, `reserved` stays inflated with no
// reservation document behind it. The caller still gets the insert error and the
// failure is logged at ERROR; Redis is released regardless. Nothing repairs the
// Mongo counter afterwards — the reconciler only corrects Redis from Mongo — so
// this test documents what is surfaced, not a fix.
func TestCreateReservation_ShouldLogError_WhenCompensationAlsoFails(t *testing.T) {
	uri := startPerfMongo(t)
	core, logs := observer.New(zap.ErrorLevel)
	env := newReservationEnv(t, uri, dbName(t.Name()), true, repository.WithLogger(zap.New(core)))
	env.seed(t, "cf", 3, 3)
	ctx := context.Background()

	// Matching commands in order: guarded update (skipped, succeeds), then the
	// insert and the compensating update both fail.
	failCommands(t, env, []string{"update", "insert"}, 1, 0)
	err := env.repo.CreateReservation(ctx, resvFor("lost", "cf", "u-1", 2))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "insert reservation", "the insert error is returned, not the compensation error")

	entries := logs.FilterMessage("failed to compensate ticket reserved counter after reservation insert failure").All()
	require.Len(t, entries, 1, "a failed compensation must be logged at ERROR")
	assert.Equal(t, "cf", entries[0].ContextMap()["ticketId"])

	assert.Equal(t, 3, env.redisAvailable(t, "cf"), "Redis is released even though Mongo is not")
	var tk repository.Ticket
	require.NoError(t, env.raw.Collection("tickets").FindOne(ctx, bson.M{"_id": "cf"}).Decode(&tk))
	assert.Equal(t, 2, tk.Reserved, "inflated counter: known gap, only the log reveals it")
	n, err := env.raw.Collection("ticket_reservations").CountDocuments(ctx, bson.M{"ticketId": "cf"})
	require.NoError(t, err)
	assert.Zero(t, n, "no orphan reservation document")
}
