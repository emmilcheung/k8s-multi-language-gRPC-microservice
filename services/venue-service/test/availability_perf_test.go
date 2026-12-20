package test

import (
	"context"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acme/venue-service/internal/hold"
	"github.com/acme/venue-service/internal/migrations"
	"github.com/acme/venue-service/internal/repository"
	pgrepo "github.com/acme/venue-service/internal/repository/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	"go.uber.org/zap"
)

// These tests guard GetAvailability against growing queries with the number of
// sections or held seats: a page that renders a seat map is hit by every buyer
// in an onsale, so its cost must not scale with how the venue is carved up.
//
// Every run provisions its own disposable PostgreSQL and Redis containers; the
// tests never connect to a user-supplied host, so they cannot migrate or write
// to a shared database. VENUE_PERF=1 additionally runs the latency report.

type availabilitySpec struct {
	name        string
	sections    int
	rows, cols  int // per section
	heldLive    int // HELD in PostgreSQL and the hold key exists in Redis
	heldExpired int // HELD in PostgreSQL but the Redis hold key is gone
	sold        int
}

func (s availabilitySpec) totalSeats() int { return s.sections * s.rows * s.cols }

// countingTracer counts every statement, and separately those that read seats.
type countingTracer struct{ total, seatReads atomic.Int64 }

func (c *countingTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	c.total.Add(1)
	if strings.Contains(strings.ToLower(d.SQL), "from seats") {
		c.seatReads.Add(1)
	}
	return ctx
}
func (c *countingTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// roundTripCounter counts network round trips: a pipeline is one, however many
// commands it carries.
type roundTripCounter struct{ n atomic.Int64 }

func (r *roundTripCounter) DialHook(next redis.DialHook) redis.DialHook { return next }
func (r *roundTripCounter) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error { r.n.Add(1); return next(ctx, cmd) }
}
func (r *roundTripCounter) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error { r.n.Add(1); return next(ctx, cmds) }
}

// startRedisContainer runs a throwaway Redis and returns its host:port. Extra
// args are passed to redis-server (for example --user ACL rules).
func startRedisContainer(t *testing.T, ctx context.Context, args ...string) string {
	t.Helper()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "redis:7-alpine",
			ExposedPorts: []string{"6379/tcp"},
			Cmd:          append([]string{"redis-server"}, args...),
			WaitingFor:   wait.ForLog("Ready to accept connections"),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Terminate(ctx) })
	host, err := c.Host(ctx)
	require.NoError(t, err)
	port, err := c.MappedPort(ctx, "6379/tcp")
	require.NoError(t, err)
	return fmt.Sprintf("%s:%s", host, port.Port())
}

type availabilityEnv struct {
	pool   *pgxpool.Pool
	rdb    *redis.Client
	tracer *countingTracer
	trips  *roundTripCounter
	mgr    *hold.Manager
	repo   *pgrepo.SectionRepo
	plans  *pgrepo.PlanRepo
	venue  string
}

func newAvailabilityEnv(t *testing.T, ctx context.Context) *availabilityEnv {
	t.Helper()

	c, err := tcpostgres.Run(ctx, "postgres:16-alpine",
		tcpostgres.WithDatabase("venue_test"),
		tcpostgres.WithUsername("venue_user"),
		tcpostgres.WithPassword("venue_pass"),
		tcpostgres.BasicWaitStrategies(),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Terminate(ctx) })
	connStr, err := c.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	require.NoError(t, migrations.Run(connStr, zap.NewNop()))

	tracer := &countingTracer{}
	cfg, err := pgxpool.ParseConfig(connStr)
	require.NoError(t, err)
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	addr := startRedisContainer(t, ctx)
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = rdb.Close() })
	trips := &roundTripCounter{}
	rdb.AddHook(trips)

	venue := &repository.Venue{
		OrganizerID: "00000000-0000-0000-0000-000000000001",
		Name:        "Availability Perf Arena", Capacity: 100, Timezone: "UTC",
	}
	require.NoError(t, pgrepo.NewVenueRepo(pool).Create(ctx, venue))

	repo := pgrepo.NewSectionRepo(pool)
	plans := pgrepo.NewPlanRepo(pool)
	return &availabilityEnv{
		pool: pool, rdb: rdb, tracer: tracer, trips: trips, repo: repo, plans: plans, venue: venue.ID,
		mgr: hold.NewManager(rdb, repo, plans, time.Hour, zap.NewNop()),
	}
}

// seed creates one plan and returns its id plus the expected status of every seat.
// Seats are assigned in a fixed order so repeated runs build identical fixtures.
func (e *availabilityEnv) seed(t *testing.T, ctx context.Context, spec availabilitySpec) (string, map[string]string) {
	t.Helper()
	p := &repository.SeatingPlan{
		VenueID: e.venue, TicketID: "00000000-0000-0000-0000-000000000002",
		OrganizerID: "00000000-0000-0000-0000-000000000001",
		Name:        spec.name, MaxSeatsPerOrder: 4,
	}
	require.NoError(t, e.plans.Create(ctx, p))
	for i := 0; i < spec.sections; i++ {
		sec := &repository.Section{
			PlanID: p.ID, Name: fmt.Sprintf("S%03d", i), Type: repository.SectionTypeSeated,
			RowCount: spec.rows, ColumnCount: spec.cols,
		}
		require.NoError(t, e.repo.CreateSection(ctx, sec))
		require.NoError(t, e.repo.BulkInsertSeats(ctx, sec.ID, p.ID, string(sec.Type), "", spec.rows, spec.cols))
	}

	rows, err := e.pool.Query(ctx, `SELECT id::text FROM seats WHERE plan_id = $1 ORDER BY section_id, row_label, column_number`, p.ID)
	require.NoError(t, err)
	var ids []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	require.Len(t, ids, spec.totalSeats())

	want := make(map[string]string, len(ids))
	for _, id := range ids {
		want[id] = "available"
	}
	// Spread the non-available seats across the whole plan, not one section.
	stride := len(ids) / max(1, spec.heldLive+spec.heldExpired+spec.sold)
	stride = max(stride, 1)
	next := 0
	assign := func(n int, status string, fn func(id string)) {
		for i := 0; i < n && next < len(ids); i++ {
			id := ids[next]
			want[id] = status
			fn(id)
			next += stride
		}
	}
	holdSQL := `UPDATE seats SET status='HELD', held_by=gen_random_uuid(), held_until=now()+interval '1 hour' WHERE id=$1`
	assign(spec.heldLive, "held", func(id string) {
		_, err := e.pool.Exec(ctx, holdSQL, id)
		require.NoError(t, err)
		require.NoError(t, e.rdb.Set(ctx, fmt.Sprintf("venue:{%s}:hold:%s", p.ID, id), "{}", time.Hour).Err())
	})
	assign(spec.heldExpired, "available", func(id string) {
		_, err := e.pool.Exec(ctx, holdSQL, id)
		require.NoError(t, err)
	})
	assign(spec.sold, "sold", func(id string) {
		_, err := e.pool.Exec(ctx, `UPDATE seats SET status='SOLD' WHERE id=$1`, id)
		require.NoError(t, err)
	})
	return p.ID, want
}

type availabilityRun struct {
	seatQueries, queries, redisTrips int64
	p50, p95                         time.Duration
}

func (e *availabilityEnv) measure(t *testing.T, ctx context.Context, planID string, warmup, samples int) availabilityRun {
	t.Helper()
	for i := 0; i < warmup; i++ {
		_, err := e.mgr.GetAvailability(ctx, planID)
		require.NoError(t, err)
	}
	// One counted call: the counts are per request and independent of sample count.
	q0, s0, r0 := e.tracer.total.Load(), e.tracer.seatReads.Load(), e.trips.n.Load()
	_, err := e.mgr.GetAvailability(ctx, planID)
	require.NoError(t, err)
	run := availabilityRun{
		queries:     e.tracer.total.Load() - q0,
		seatQueries: e.tracer.seatReads.Load() - s0,
		redisTrips:  e.trips.n.Load() - r0,
	}
	if samples == 0 {
		return run
	}
	d := make([]time.Duration, samples)
	for i := range d {
		start := time.Now()
		_, err := e.mgr.GetAvailability(ctx, planID)
		d[i] = time.Since(start)
		require.NoError(t, err)
	}
	sort.Slice(d, func(a, b int) bool { return d[a] < d[b] })
	// Nearest-rank percentile: the smallest sample with at least 95% of samples at or below it.
	run.p50, run.p95 = d[samples/2], d[int(math.Ceil(0.95*float64(samples)))-1]
	return run
}

// Another plan's seats must never leak into a snapshot, and a plan that does
// not exist must still fail before any seat is read.
func TestAvailability_IsScopedToThePlan(t *testing.T) {
	ctx := context.Background()
	env := newAvailabilityEnv(t, ctx)

	a, wantA := env.seed(t, ctx, availabilitySpec{name: "a", sections: 2, rows: 2, cols: 3, heldLive: 2, sold: 1})
	_, wantB := env.seed(t, ctx, availabilitySpec{name: "b", sections: 3, rows: 2, cols: 2, heldLive: 1})

	snap, err := env.mgr.GetAvailability(ctx, a)
	require.NoError(t, err)
	assert.Len(t, snap.SeatMap, len(wantA))
	for id := range wantB {
		assert.NotContains(t, snap.SeatMap, id)
	}

	before := env.tracer.seatReads.Load()
	_, err = env.mgr.GetAvailability(ctx, "00000000-0000-0000-0000-0000000000ff")
	require.ErrorIs(t, err, repository.ErrPlanNotFound)
	assert.Equal(t, before, env.tracer.seatReads.Load(), "unknown plan must not read seats")
}

// A cancelled request must fail rather than return a partial seat map.
func TestAvailability_CancelledContextFails(t *testing.T) {
	ctx := context.Background()
	env := newAvailabilityEnv(t, ctx)
	planID, _ := env.seed(t, ctx, availabilitySpec{name: "c", sections: 2, rows: 2, cols: 2, heldLive: 1})

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	_, err := env.mgr.GetAvailability(cctx, planID)
	require.Error(t, err)
}

// TestAvailability_PerfReport prints the numbers used to compare before/after.
// Run: VENUE_PERF=1 go test ./test -run PerfReport -v -count=1 (self-provisions its containers)
func TestAvailability_PerfReport(t *testing.T) {
	if os.Getenv("VENUE_PERF") != "1" {
		t.Skip("set VENUE_PERF=1 to run the latency report")
	}
	ctx := context.Background()
	env := newAvailabilityEnv(t, ctx)
	specs := []availabilitySpec{
		{name: "small", sections: 3, rows: 10, cols: 10, heldLive: 20, heldExpired: 10, sold: 20},
		{name: "large", sections: 40, rows: 25, cols: 20, heldLive: 1500, heldExpired: 500, sold: 2000},
		{name: "large-many-sections", sections: 200, rows: 5, cols: 20, heldLive: 1500, heldExpired: 500, sold: 2000},
	}
	const warmup, samples = 20, 200
	for _, spec := range specs {
		planID, _ := env.seed(t, ctx, spec)
		r := env.measure(t, ctx, planID, warmup, samples)
		t.Logf("PERF %-20s seats=%-6d sections=%-4d held=%-5d seatQueries=%-4d sqlTotal=%-4d redisTrips=%-5d p50=%v p95=%v",
			spec.name, spec.totalSeats(), spec.sections, spec.heldLive+spec.heldExpired,
			r.seatQueries, r.queries, r.redisTrips, r.p50, r.p95)
	}
}
