package reconciler_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/acme/ticket-service/internal/cache"
	"github.com/acme/ticket-service/internal/reconciler"
	"github.com/acme/ticket-service/internal/repository"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// ─── in-memory stubs ─────────────────────────────────────────────────────────

// stubTicketRepo is a minimal in-memory TicketRepository for unit tests.
// Only FindAll is exercised by the reconciler; all other methods panic if called
// unexpectedly so test failures surface clearly.
type stubTicketRepo struct {
	tickets []*repository.Ticket
}

func (s *stubTicketRepo) Create(_ context.Context, _ *repository.Ticket) error {
	panic("stubTicketRepo.Create not implemented")
}
func (s *stubTicketRepo) FindByID(_ context.Context, _ string) (*repository.Ticket, error) {
	panic("stubTicketRepo.FindByID not implemented")
}
func (s *stubTicketRepo) FindByIDUncached(_ context.Context, _ string) (*repository.Ticket, error) {
	panic("stubTicketRepo.FindByIDUncached not implemented")
}
func (s *stubTicketRepo) FindByIDs(_ context.Context, _ []string) ([]*repository.Ticket, error) {
	panic("stubTicketRepo.FindByIDs not implemented")
}
func (s *stubTicketRepo) FindAll(_ context.Context, p repository.PaginationParams) ([]*repository.Ticket, error) {
	// Simple pagination: find the offset by cursor (p.After) and return up to p.Limit tickets.
	limit := p.Limit
	if limit <= 0 {
		limit = 20
	}
	start := 0
	if p.After != "" {
		for i, t := range s.tickets {
			if t.ID == p.After {
				start = i + 1
				break
			}
		}
	}
	end := start + limit
	if end > len(s.tickets) {
		end = len(s.tickets)
	}
	return s.tickets[start:end], nil
}
func (s *stubTicketRepo) Update(_ context.Context, _ *repository.Ticket) error {
	panic("stubTicketRepo.Update not implemented")
}
func (s *stubTicketRepo) ReserveTicket(_ context.Context, _, _ string) error {
	panic("stubTicketRepo.ReserveTicket not implemented")
}
func (s *stubTicketRepo) ReleaseTicket(_ context.Context, _ string) error {
	panic("stubTicketRepo.ReleaseTicket not implemented")
}
func (s *stubTicketRepo) CreateReservation(_ context.Context, _ *repository.TicketReservation) error {
	panic("stubTicketRepo.CreateReservation not implemented")
}
func (s *stubTicketRepo) FindReservationByID(_ context.Context, _ string) (*repository.TicketReservation, error) {
	panic("stubTicketRepo.FindReservationByID not implemented")
}
func (s *stubTicketRepo) ReleaseReservation(_ context.Context, _ string) error {
	panic("stubTicketRepo.ReleaseReservation not implemented")
}
func (s *stubTicketRepo) FinalizeReservation(_ context.Context, _, _ string) error {
	panic("stubTicketRepo.FinalizeReservation not implemented")
}
func (s *stubTicketRepo) Ping(_ context.Context) error  { return nil }
func (s *stubTicketRepo) Close(_ context.Context) error { return nil }

// stubSweeper records that SweepExpiredReservations was called and returns a
// configurable count/error.
type stubSweeper struct {
	callCount int
	returnN   int
	returnErr error
}

func (s *stubSweeper) SweepExpiredReservations(_ context.Context) (int, error) {
	s.callCount++
	return s.returnN, s.returnErr
}

// countingSeedQuotaManager wraps a real RedisQuotaManager and counts how many
// times Seed is called with force=true so tests can assert it was not called
// unnecessarily.
type countingSeedQuotaManager struct {
	cache.QuotaManager
	forceSeedCount int
}

func (c *countingSeedQuotaManager) Seed(ctx context.Context, ticketID string, available int, force bool) error {
	if force {
		c.forceSeedCount++
	}
	return c.QuotaManager.Seed(ctx, ticketID, available, force)
}

// ─── helpers ─────────────────────────────────────────────────────────────────

func newTestRedisQuotaManager(t *testing.T) (*cache.RedisQuotaManager, *redis.Client, func()) {
	t.Helper()
	mr, err := miniredis.Run()
	require.NoError(t, err)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	qm := cache.NewRedisQuotaManager(client)
	cleanup := func() {
		_ = client.Close()
		mr.Close()
	}
	return qm, client, cleanup
}

func newTestLogger(t *testing.T) *zap.Logger {
	t.Helper()
	log, err := zap.NewDevelopment()
	require.NoError(t, err)
	return log
}

// gaTicket returns a GA ticket (SeatingPlanID="") with the given quota/reserved/sold.
func gaTicket(id string, quota, reserved, sold int) *repository.Ticket {
	return &repository.Ticket{
		ID:       id,
		Quota:    quota,
		Reserved: reserved,
		Sold:     sold,
	}
}

// ─── tests ────────────────────────────────────────────────────────────────────

// TestReconciler_Run_ShouldReseedMissingKey verifies that when the Redis key
// for a GA ticket is absent the reconciler seeds it with the correct value.
func TestReconciler_Run_ShouldReseedMissingKey(t *testing.T) {
	qm, rdb, cleanup := newTestRedisQuotaManager(t)
	defer cleanup()

	// quota=5, reserved=1, sold=1 → expected available=3
	repo := &stubTicketRepo{tickets: []*repository.Ticket{gaTicket("t1", 5, 1, 1)}}
	sweeper := &stubSweeper{}
	log := newTestLogger(t)

	r := reconciler.New(repo, sweeper, qm, rdb, 0, log)
	require.NoError(t, r.Run(context.Background()))

	avail, err := qm.Available(context.Background(), "t1")
	require.NoError(t, err)
	assert.Equal(t, 3, avail)
}

// TestReconciler_Run_ShouldForceCorrectDrift verifies that when the Redis key
// exists but has a wrong value the reconciler force-corrects it.
func TestReconciler_Run_ShouldForceCorrectDrift(t *testing.T) {
	qm, rdb, cleanup := newTestRedisQuotaManager(t)
	defer cleanup()

	ctx := context.Background()

	// Pre-seed Redis with a wrong value (10 instead of 3).
	require.NoError(t, qm.Seed(ctx, "t2", 10, false))

	// quota=5, reserved=1, sold=1 → expected available=3
	repo := &stubTicketRepo{tickets: []*repository.Ticket{gaTicket("t2", 5, 1, 1)}}
	sweeper := &stubSweeper{}
	log := newTestLogger(t)

	r := reconciler.New(repo, sweeper, qm, rdb, 0, log)
	require.NoError(t, r.Run(ctx))

	avail, err := qm.Available(ctx, "t2")
	require.NoError(t, err)
	assert.Equal(t, 3, avail, "Redis should be force-corrected to 3")
}

// TestReconciler_Run_ShouldSkipSeatedTickets verifies that tickets with a
// non-empty SeatingPlanID are ignored by the reconciler (venue-service manages
// those).
func TestReconciler_Run_ShouldSkipSeatedTickets(t *testing.T) {
	qm, rdb, cleanup := newTestRedisQuotaManager(t)
	defer cleanup()

	seatedTicket := &repository.Ticket{
		ID:            "seated-1",
		SeatingPlanID: "plan-abc",
		Quota:         100,
		Reserved:      0,
		Sold:          0,
	}
	repo := &stubTicketRepo{tickets: []*repository.Ticket{seatedTicket}}
	sweeper := &stubSweeper{}
	log := newTestLogger(t)

	r := reconciler.New(repo, sweeper, qm, rdb, 0, log)
	require.NoError(t, r.Run(context.Background()))

	// The Redis key must NOT have been created for the seated ticket.
	_, err := qm.Available(context.Background(), "seated-1")
	assert.ErrorIs(t, err, cache.ErrKeyNotInitialised,
		"reconciler must not seed Redis for seated tickets")
}

// TestReconciler_Run_ShouldNotOverwriteCorrectKey verifies that when the Redis
// value already matches MongoDB truth the reconciler does not call Seed with
// force=true.
func TestReconciler_Run_ShouldNotOverwriteCorrectKey(t *testing.T) {
	baseQM, rdb, cleanup := newTestRedisQuotaManager(t)
	defer cleanup()

	ctx := context.Background()

	// Pre-seed Redis with the correct value.
	require.NoError(t, baseQM.Seed(ctx, "t3", 3, false))

	counting := &countingSeedQuotaManager{QuotaManager: baseQM}

	// quota=5, reserved=1, sold=1 → available=3 (matches Redis)
	repo := &stubTicketRepo{tickets: []*repository.Ticket{gaTicket("t3", 5, 1, 1)}}
	sweeper := &stubSweeper{}
	log := newTestLogger(t)

	r := reconciler.New(repo, sweeper, counting, rdb, 0, log)
	require.NoError(t, r.Run(ctx))

	avail, err := baseQM.Available(ctx, "t3")
	require.NoError(t, err)
	assert.Equal(t, 3, avail, "correct key must remain unchanged")
	assert.Equal(t, 0, counting.forceSeedCount, "Seed(force=true) must not be called when value is correct")
}

// TestReconciler_Run_ShouldCallSweeper verifies that the sweeper interface is
// invoked during each Run() pass.
func TestReconciler_Run_ShouldCallSweeper(t *testing.T) {
	qm, rdb, cleanup := newTestRedisQuotaManager(t)
	defer cleanup()

	repo := &stubTicketRepo{tickets: []*repository.Ticket{}}
	sweeper := &stubSweeper{returnN: 2}
	log := newTestLogger(t)

	r := reconciler.New(repo, sweeper, qm, rdb, 0, log)
	require.NoError(t, r.Run(context.Background()))

	assert.Equal(t, 1, sweeper.callCount, "sweeper must be called exactly once per Run")
}

// TestReconciler_RunIfLeader_ShouldSkipWhenAnotherReplicaHoldsTheLock verifies
// that a replica which loses the leader election does no reconciliation work at
// all. Without leader election every replica runs a full pass every tick, which
// is N times the Mongo pagination and N times the Redis writes.
func TestReconciler_RunIfLeader_ShouldSkipWhenAnotherReplicaHoldsTheLock(t *testing.T) {
	qm, rdb, cleanup := newTestRedisQuotaManager(t)
	defer cleanup()

	ctx := context.Background()

	repo := &stubTicketRepo{tickets: []*repository.Ticket{gaTicket("t1", 5, 1, 1)}}
	sweeper := &stubSweeper{}
	log := newTestLogger(t)

	r := reconciler.New(repo, sweeper, qm, rdb, time.Minute, log)

	// Simulate another replica already holding the lock.
	require.NoError(t, rdb.Set(ctx, "ticket-service:reconciler:leader", "some-other-replica-token", time.Minute).Err())

	// Call the method under test.
	require.NoError(t, r.RunIfLeader(ctx), "losing the leader election is not an error")

	// Assert the pass did NOT run.
	assert.Equal(t, 0, sweeper.callCount, "a non-leader replica must not sweep expired reservations")

	// The Redis availability key for t1 must still be absent.
	_, err := qm.Available(ctx, "t1")
	assert.ErrorIs(t, err, cache.ErrKeyNotInitialised, "a non-leader replica must not reseed Redis keys")
}

// ─── transient read failures ─────────────────────────────────────────────────

// seedRecorder is a QuotaManager whose Available fails with a transient error
// and which records every Seed.
type seedRecorder struct {
	cache.QuotaManager
	availErr error
	seeds    []int
}

func (s *seedRecorder) Available(_ context.Context, _ string) (int, error) {
	return -1, s.availErr
}
func (s *seedRecorder) Seed(_ context.Context, _ string, available int, _ bool) error {
	s.seeds = append(s.seeds, available)
	return nil
}

type failingFindRepo struct {
	*stubTicketRepo
	err error
}

func (f *failingFindRepo) FindAll(_ context.Context, _ repository.PaginationParams) ([]*repository.Ticket, error) {
	return nil, f.err
}

func TestRun_ShouldNotWriteAvailability_WhenRedisReadFailsTransiently(t *testing.T) {
	qm := &seedRecorder{availErr: assert.AnError}
	repo := &stubTicketRepo{tickets: []*repository.Ticket{gaTicket("t1", 10, 2, 1)}}
	rec := reconciler.New(repo, &stubSweeper{}, qm, nil, time.Minute, zap.NewNop())

	require.NoError(t, rec.Run(context.Background()))
	assert.Empty(t, qm.seeds, "a failed Redis read must not turn into a reseed or force-correct")
}

func TestRun_ShouldNotWriteAvailability_WhenMongoReadFailsTransiently(t *testing.T) {
	qm := &seedRecorder{availErr: cache.ErrKeyNotInitialised}
	repo := &failingFindRepo{stubTicketRepo: &stubTicketRepo{}, err: assert.AnError}
	rec := reconciler.New(repo, &stubSweeper{}, qm, nil, time.Minute, zap.NewNop())

	require.Error(t, rec.Run(context.Background()))
	assert.Empty(t, qm.seeds, "a failed Mongo read must not write any availability")
}

// hungrySweeper reports every ticket as having more due entries than any batch,
// so one ticket always uses its whole allowance.
type hungrySweeper struct {
	stubSweeper
	checked map[string]int
}

func (h *hungrySweeper) RecoverBuyerHolds(_ context.Context, ticketID string, limit int) (repository.BuyerHoldStats, error) {
	h.checked[ticketID] += limit
	return repository.BuyerHoldStats{Checked: limit, Kept: limit}, nil
}

// Entries of tickets with a lot of due work must not starve the tickets behind
// them: when a pass runs out of budget, the next one resumes where it stopped.
func TestReconciler_Run_ShouldResumeBuyerHoldChecks_WhenPassRunsOutOfBudget(t *testing.T) {
	qm, rdb, cleanup := newTestRedisQuotaManager(t)
	defer cleanup()

	var tickets []*repository.Ticket
	for i := 0; i < 14; i++ {
		tickets = append(tickets, gaTicket(fmt.Sprintf("t%02d", i), 10, 0, 0))
	}
	sw := &hungrySweeper{checked: map[string]int{}}
	r := reconciler.New(&stubTicketRepo{tickets: tickets}, sw, qm, rdb, 0, newTestLogger(t))

	require.NoError(t, r.Run(context.Background()))
	assert.Positive(t, sw.checked["t00"])
	assert.Zero(t, sw.checked["t13"], "the first pass ran out of budget before the last tickets")

	require.NoError(t, r.Run(context.Background()))
	assert.Positive(t, sw.checked["t13"], "the next pass reaches the tickets the first one skipped")
	assert.Equal(t, 1000, sw.checked["t13"], "starting with them, before going back to the front")
}

// If the ticket a pass stopped at is gone (deleted or turned into a seated
// ticket) by the next pass, buyer-entry checks start again from the first ticket
// rather than being skipped.
func TestReconciler_Run_ShouldRestartBuyerHoldChecks_WhenResumeTicketIsGone(t *testing.T) {
	qm, rdb, cleanup := newTestRedisQuotaManager(t)
	defer cleanup()

	var tickets []*repository.Ticket
	for i := 0; i < 14; i++ {
		tickets = append(tickets, gaTicket(fmt.Sprintf("t%02d", i), 10, 0, 0))
	}
	repo := &stubTicketRepo{tickets: tickets}
	sw := &hungrySweeper{checked: map[string]int{}}
	r := reconciler.New(repo, sw, qm, rdb, 0, newTestLogger(t))

	require.NoError(t, r.Run(context.Background()))
	require.Zero(t, sw.checked["t13"])
	first := sw.checked["t00"]

	// t10 is where the pass stopped; remove it.
	repo.tickets = append(append([]*repository.Ticket{}, tickets[:10]...), tickets[11:]...)
	require.NoError(t, r.Run(context.Background()))
	assert.Greater(t, sw.checked["t00"], first, "checks restart from the top instead of being skipped")
}

// A pass that ran out of budget on one replica is continued by whichever replica
// leads the next one, so rotating leaders cannot keep skipping the same tickets.
func TestReconciler_Run_ShouldResumeBuyerHoldChecks_WhenLeaderChanges(t *testing.T) {
	qm, rdb, cleanup := newTestRedisQuotaManager(t)
	defer cleanup()

	var tickets []*repository.Ticket
	for i := 0; i < 14; i++ {
		tickets = append(tickets, gaTicket(fmt.Sprintf("t%02d", i), 10, 0, 0))
	}
	repo := &stubTicketRepo{tickets: tickets}
	sw := &hungrySweeper{checked: map[string]int{}}
	// A new replica (a fresh Reconciler) leads every pass.
	for pass := 0; pass < 4; pass++ {
		r := reconciler.New(repo, sw, qm, rdb, 0, newTestLogger(t))
		require.NoError(t, r.Run(context.Background()))
	}
	for _, tk := range tickets {
		assert.Positive(t, sw.checked[tk.ID], "ticket %s was skipped by rotating leaders", tk.ID)
	}
}

// pagedSweeper reads full pages whose members are mostly stale (few valid
// entries) before it finds work, like an index with many members whose entry is
// gone. Checked counts members read.
type pagedSweeper struct {
	stubSweeper
	calls   int
	removed int
}

func (p *pagedSweeper) RecoverBuyerHolds(_ context.Context, _ string, limit int) (repository.BuyerHoldStats, error) {
	p.calls++
	if p.calls <= 3 {
		return repository.BuyerHoldStats{Checked: limit}, nil // a full page, none of it valid
	}
	p.removed++
	return repository.BuyerHoldStats{Checked: 1, Removed: 1}, nil
}

func TestReconciler_Run_ShouldKeepReading_WhenFullPagesAreStale(t *testing.T) {
	qm, rdb, cleanup := newTestRedisQuotaManager(t)
	defer cleanup()
	sw := &pagedSweeper{}
	r := reconciler.New(&stubTicketRepo{tickets: []*repository.Ticket{gaTicket("t", 10, 0, 0)}}, sw, qm, rdb, 0, newTestLogger(t))
	require.NoError(t, r.Run(context.Background()))
	assert.Equal(t, 1, sw.removed, "the entry behind three stale pages is reached in the same pass")
}
