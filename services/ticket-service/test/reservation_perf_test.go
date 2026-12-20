package integration_test

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acme/ticket-service/internal/cache"
	"github.com/acme/ticket-service/internal/repository"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcmongo "github.com/testcontainers/testcontainers-go/modules/mongodb"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// These tests guard the CreateReservation path: the number of MongoDB commands
// a reservation costs, and that the inventory counters on the ticket always
// agree with the reservation ledger — including when the reservation insert
// fails after the counter was already incremented and must be compensated.
//
// Every run starts its own disposable single-node MongoDB replica set and never
// connects to a user-supplied host. TICKET_PERF=1 additionally prints the
// command-count / latency report used to compare a base and a candidate build.

// commandCounter counts commands sent to MongoDB, by name, for one database.
type commandCounter struct {
	db     string
	mu     sync.Mutex
	counts map[string]int
}

var ignoredCommands = map[string]bool{
	"hello": true, "isMaster": true, "ismaster": true, "endSessions": true,
	"ping": true, "saslStart": true, "saslContinue": true, "buildInfo": true,
}

func (c *commandCounter) monitor() *event.CommandMonitor {
	return &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		if e.DatabaseName != c.db || ignoredCommands[e.CommandName] {
			return
		}
		c.mu.Lock()
		c.counts[e.CommandName]++
		c.mu.Unlock()
	}}
}

func (c *commandCounter) reset() {
	c.mu.Lock()
	c.counts = map[string]int{}
	c.mu.Unlock()
}

func (c *commandCounter) snapshot() (map[string]int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]int{}
	total := 0
	for k, v := range c.counts {
		out[k] = v
		total += v
	}
	return out, total
}

type reservationEnv struct {
	repo    *repository.MongoTicketRepository
	raw     *mongo.Database // unmonitored view of the same database, for assertions
	counter *commandCounter
	quota   cache.QuotaManager // nil when running Mongo-only
}

// perfMongoURI starts a disposable replica-set container once per test binary
// run and returns a direct-connection URI (see newRepoForReservationTests for
// why directConnection is required).
func startPerfMongo(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	c, err := tcmongo.Run(ctx, "mongo:7", tcmongo.WithReplicaSet("rs0"))
	require.NoError(t, err, "start MongoDB container")
	t.Cleanup(func() { _ = c.Terminate(ctx) })
	uri, err := c.ConnectionString(ctx)
	require.NoError(t, err)
	u, err := url.Parse(uri)
	require.NoError(t, err)
	q := u.Query()
	q.Del("replicaSet")
	q.Set("directConnection", "true")
	u.RawQuery = q.Encode()
	return u.String()
}

func newReservationEnv(t *testing.T, uri, db string, withRedis bool) *reservationEnv {
	t.Helper()
	ctx := context.Background()
	counter := &commandCounter{db: db, counts: map[string]int{}}

	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetMonitor(counter.monitor()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Disconnect(ctx) })

	env := &reservationEnv{counter: counter, raw: client.Database(db)}
	var opts []repository.Option
	if withRedis {
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = rdb.Close() })
		env.quota = cache.NewRedisQuotaManager(rdb)
		opts = append(opts, repository.WithQuotaManager(env.quota))
	}
	repo, err := repository.NewMongoTicketRepositoryWithClient(ctx, client, db, opts...)
	require.NoError(t, err)
	env.repo = repo
	return env
}

func (e *reservationEnv) seed(t *testing.T, id string, quota, maxPerUser int) {
	t.Helper()
	require.NoError(t, e.repo.Create(context.Background(), &repository.Ticket{
		ID: id, Title: "perf", Price: "10.00", UserID: "organizer-1", Quota: quota, MaxPerUser: maxPerUser,
	}))
	if e.quota != nil {
		require.NoError(t, e.quota.Seed(context.Background(), id, quota, true))
	}
}

func resvFor(id, ticketID, userID string, qty int) *repository.TicketReservation {
	exp := time.Now().UTC().Add(15 * time.Minute)
	return &repository.TicketReservation{
		ID: id, TicketID: ticketID, UserID: userID, Quantity: qty, ExpiresAt: &exp,
	}
}

// assertLedgerMatchesCounters verifies the persisted ticket totals equal what
// the reservation ledger says, and that no reservation document is duplicated
// or orphaned. wantReservations is the number of successful reservations.
func (e *reservationEnv) assertLedgerMatchesCounters(t *testing.T, ticketID string, quota, wantReservations int) {
	t.Helper()
	ctx := context.Background()

	var ticket repository.Ticket
	require.NoError(t, e.raw.Collection("tickets").FindOne(ctx, bson.M{"_id": ticketID}).Decode(&ticket))

	cur, err := e.raw.Collection("ticket_reservations").Find(ctx, bson.M{"ticketId": ticketID})
	require.NoError(t, err)
	var docs []repository.TicketReservation
	require.NoError(t, cur.All(ctx, &docs))

	seen := map[string]bool{}
	active := 0
	for _, d := range docs {
		assert.False(t, seen[d.ID], "duplicate reservation document %s", d.ID)
		seen[d.ID] = true
		if d.Status == repository.ReservationStatusReserved {
			active += d.Quantity
		}
	}
	assert.Len(t, docs, wantReservations, "reservation documents persisted")
	assert.Equal(t, active, ticket.Reserved, "ticket.reserved must equal the sum of RESERVED reservations")
	assert.LessOrEqual(t, ticket.Reserved+ticket.Sold, quota, "never oversold")
}

// ─── Behaviour guards ─────────────────────────────────────────────────────────

func TestCreateReservation_ShouldGrantExactlyOne_WhenManyRequestLastTicketConcurrently(t *testing.T) {
	uri := startPerfMongo(t)
	for _, withRedis := range []bool{false, true} {
		t.Run(fmt.Sprintf("redis=%v", withRedis), func(t *testing.T) {
			env := newReservationEnv(t, uri, dbName(t.Name()), withRedis)
			env.seed(t, "last", 1, 1)

			const n = 40
			var ok, soldOut, other atomic.Int32
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					err := env.repo.CreateReservation(context.Background(),
						resvFor(fmt.Sprintf("r-%d", i), "last", fmt.Sprintf("u-%d", i), 1))
					switch err {
					case nil:
						ok.Add(1)
					case repository.ErrInsufficientQuota:
						soldOut.Add(1)
					default:
						other.Add(1)
					}
				}(i)
			}
			close(start)
			wg.Wait()

			assert.EqualValues(t, 1, ok.Load(), "exactly one buyer gets the last ticket")
			assert.EqualValues(t, n-1, soldOut.Load(), "everyone else sees ErrInsufficientQuota")
			assert.EqualValues(t, 0, other.Load())
			env.assertLedgerMatchesCounters(t, "last", 1, 1)
		})
	}
}

func TestCreateReservation_ShouldNotDoubleCount_WhenSameReservationIDIsRetried(t *testing.T) {
	uri := startPerfMongo(t)
	for _, withRedis := range []bool{false, true} {
		t.Run(fmt.Sprintf("redis=%v", withRedis), func(t *testing.T) {
			env := newReservationEnv(t, uri, dbName(t.Name()), withRedis)
			env.seed(t, "dup", 10, 5)
			ctx := context.Background()

			require.NoError(t, env.repo.CreateReservation(ctx, resvFor("same-id", "dup", "u-1", 2)))
			for i := 0; i < 3; i++ {
				// The retry fails at the insert (duplicate _id) after the counter
				// was incremented; the increment must be compensated. The caller
				// (gRPC layer) turns this into an idempotent success.
				err := env.repo.CreateReservation(ctx, resvFor("same-id", "dup", "u-1", 2))
				require.Error(t, err)
				assert.True(t, mongo.IsDuplicateKeyError(err), "retry must surface the duplicate-key error, got %v", err)
			}
			env.assertLedgerMatchesCounters(t, "dup", 10, 1)

			// A different buyer replaying someone else's id must not leak inventory either.
			err := env.repo.CreateReservation(ctx, resvFor("same-id", "dup", "u-2", 3))
			require.Error(t, err)
			env.assertLedgerMatchesCounters(t, "dup", 10, 1)
			if withRedis {
				avail, avErr := env.quota.Available(ctx, "dup")
				require.NoError(t, avErr)
				assert.Equal(t, 8, avail, "Redis availability must be restored after failed inserts")
			}
		})
	}
}

func TestCreateReservation_ShouldCompensate_WhenInsertFailsAfterCounterIncrement(t *testing.T) {
	uri := startPerfMongo(t)
	env := newReservationEnv(t, uri, dbName(t.Name()), false)
	env.seed(t, "comp", 3, 3)
	ctx := context.Background()

	require.NoError(t, env.repo.CreateReservation(ctx, resvFor("a", "comp", "u-1", 1)))
	// Concurrent duplicate-id attempts race the increment/compensate pairs
	// against a legitimate reservation for the last two tickets.
	var wg sync.WaitGroup
	var okLast atomic.Int32
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = env.repo.CreateReservation(ctx, resvFor("a", "comp", "u-1", 1))
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := env.repo.CreateReservation(ctx, resvFor("b", "comp", "u-2", 2)); err == nil {
			okLast.Add(1)
		}
	}()
	wg.Wait()

	// Transient inflation from an in-flight failed attempt may reject "b"; what
	// must hold afterwards is that every counter agrees with the ledger.
	env.assertLedgerMatchesCounters(t, "comp", 3, 1+int(okLast.Load()))
}

// ─── Command-count / latency report ──────────────────────────────────────────

func nearestRank(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	return sorted[idx]
}

func report(t *testing.T, label string, env *reservationEnv, ops int, lat []time.Duration) {
	t.Helper()
	counts, total := env.counter.snapshot()
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	names := make([]string, 0, len(counts))
	for k := range counts {
		names = append(names, k)
	}
	sort.Strings(names)
	by := ""
	for _, k := range names {
		by += fmt.Sprintf(" %s=%.2f", k, float64(counts[k])/float64(ops))
	}
	t.Logf("PERF %-28s n=%-4d cmds/op=%.2f [%s ] p95=%v (nearest-rank, n=%d)",
		label, ops, float64(total)/float64(ops), by, nearestRank(lat, 0.95), len(lat))
}

func TestReservationPerf_ShouldReportCommandCountsAndLatency(t *testing.T) {
	if os.Getenv("TICKET_PERF") != "1" {
		t.Skip("set TICKET_PERF=1 to run the reservation command-count report")
	}
	uri := startPerfMongo(t)
	ctx := context.Background()

	for _, withRedis := range []bool{false, true} {
		mode := map[bool]string{false: "mongo-only", true: "redis+mongo"}[withRedis]
		env := newReservationEnv(t, uri, fmt.Sprintf("perf_%v", withRedis), withRedis)

		// Successful reservations: 300 distinct buyers on a large ticket, plus
		// 3 existing reservations per buyer population so the per-user sum reads real data.
		const nOK = 300
		env.seed(t, "ok", 100000, 10)
		env.counter.reset()
		lat := make([]time.Duration, 0, nOK)
		for i := 0; i < nOK; i++ {
			s := time.Now()
			require.NoError(t, env.repo.CreateReservation(ctx, resvFor(fmt.Sprintf("ok-%d", i), "ok", fmt.Sprintf("u-%d", i%50), 1)))
			lat = append(lat, time.Since(s))
		}
		report(t, mode+" success", env, nOK, lat)

		// Duplicate retries of an already-successful reservation id.
		const nDup = 100
		env.counter.reset()
		lat = lat[:0]
		for i := 0; i < nDup; i++ {
			s := time.Now()
			err := env.repo.CreateReservation(ctx, resvFor(fmt.Sprintf("ok-%d", i), "ok", fmt.Sprintf("u-%d", i%50), 1))
			require.Error(t, err)
			lat = append(lat, time.Since(s))
		}
		report(t, mode+" duplicate-retry", env, nDup, lat)

		// Sold out.
		const nSold = 200
		env.seed(t, "sold", 1, 1)
		require.NoError(t, env.repo.CreateReservation(ctx, resvFor("sold-0", "sold", "owner", 1)))
		env.counter.reset()
		lat = lat[:0]
		for i := 0; i < nSold; i++ {
			s := time.Now()
			err := env.repo.CreateReservation(ctx, resvFor(fmt.Sprintf("so-%d", i), "sold", fmt.Sprintf("u-%d", i), 1))
			require.ErrorIs(t, err, repository.ErrInsufficientQuota)
			lat = append(lat, time.Since(s))
		}
		report(t, mode+" sold-out", env, nSold, lat)

		// Contention: 20 rounds, each 32 buyers racing for the last ticket.
		const rounds, par = 20, 32
		for r := 0; r < rounds; r++ {
			env.seed(t, fmt.Sprintf("cont-%d", r), 1, 1)
		}
		env.counter.reset()
		var mu sync.Mutex
		lat = lat[:0]
		wins := 0
		for r := 0; r < rounds; r++ {
			tid := fmt.Sprintf("cont-%d", r)
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := 0; i < par; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					s := time.Now()
					err := env.repo.CreateReservation(ctx, resvFor(fmt.Sprintf("c-%d-%d", r, i), tid, fmt.Sprintf("u-%d", i), 1))
					d := time.Since(s)
					mu.Lock()
					lat = append(lat, d)
					if err == nil {
						wins++
					}
					mu.Unlock()
				}(i)
			}
			close(start)
			wg.Wait()
		}
		require.Equal(t, rounds, wins, "exactly one winner per round")
		report(t, mode+" contention(32 racers)", env, rounds*par, lat)
	}
}
