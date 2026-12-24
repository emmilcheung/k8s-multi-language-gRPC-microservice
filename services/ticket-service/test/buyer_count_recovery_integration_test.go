package integration_test

import (
	"context"
	"errors"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acme/ticket-service/internal/cache"
	"github.com/acme/ticket-service/internal/reconciler"
	"github.com/acme/ticket-service/internal/repository"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcmongo "github.com/testcontainers/testcontainers-go/modules/mongodb"
	"go.uber.org/zap"
)

// flakyQuota fails Release on demand without applying it, like a Redis outage
// at the moment the compensating release runs.
type flakyQuota struct {
	cache.QuotaManager
	failRelease atomic.Bool
}

func (f *flakyQuota) Release(ctx context.Context, ticketID, userID string, quantity int) error {
	if f.failRelease.Load() {
		return errors.New("redis unavailable")
	}
	return f.QuotaManager.Release(ctx, ticketID, userID, quantity)
}

// hookedRepairer runs a hook before each repair attempt, to place an action
// in the window between the ledger read and the compare-and-set.
type hookedRepairer struct {
	*cache.RedisQuotaManager
	before func()
	failN  atomic.Int32 // remaining repair calls that fail
}

func (h *hookedRepairer) RepairBuyerCount(ctx context.Context, ticketID, userID string, observed, target int) (bool, error) {
	if h.before != nil {
		h.before()
	}
	if h.failN.Load() > 0 {
		h.failN.Add(-1)
		return false, errors.New("crash during repair")
	}
	return h.RedisQuotaManager.RepairBuyerCount(ctx, ticketID, userID, observed, target)
}

type buyerRig struct {
	repo  *repository.MongoTicketRepository
	qm    *cache.RedisQuotaManager
	flaky *flakyQuota
	mr    *miniredis.Miniredis
	now   time.Time
}

func newBuyerRig(t *testing.T) *buyerRig {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ctx := context.Background()
	mongoContainer, err := tcmongo.Run(ctx, "mongo:7", tcmongo.WithReplicaSet("rs0"))
	require.NoError(t, err)
	uri, err := mongoContainer.ConnectionString(ctx)
	require.NoError(t, err)
	u, err := url.Parse(uri)
	require.NoError(t, err)
	q := u.Query()
	q.Del("replicaSet")
	q.Set("directConnection", "true")
	u.RawQuery = q.Encode()

	mr, err := miniredis.Run()
	require.NoError(t, err)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	qm := cache.NewRedisQuotaManager(client)
	flaky := &flakyQuota{QuotaManager: qm}

	repo, err := repository.NewMongoTicketRepository(ctx, u.String(), dbName(t.Name()), repository.WithQuotaManager(flaky))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = repo.Close(ctx)
		_ = client.Close()
		mr.Close()
		_ = mongoContainer.Terminate(ctx)
	})
	return &buyerRig{repo: repo, qm: qm, flaky: flaky, mr: mr, now: time.Now()}
}

// reconcile runs one pass as if BuyerSettleWindow plus a margin has elapsed
// since the last hold, for both the Redis touch markers and the ledger rows.
func (b *buyerRig) reconcile(t *testing.T, quota cache.QuotaManager, settled bool) {
	t.Helper()
	if settled {
		b.mr.FastForward(cache.BuyerSettleWindow + time.Second)
		b.now = b.now.Add(cache.BuyerSettleWindow + time.Minute)
	}
	rec := reconciler.New(b.repo, b.repo, quota, nil, time.Minute, zap.NewNop()).
		WithClock(func() time.Time { return b.now })
	require.NoError(t, rec.Run(context.Background()))
}

func (b *buyerRig) hold(id, user string, qty int) error {
	return b.repo.CreateReservation(context.Background(), &repository.TicketReservation{
		ID: id, TicketID: "bc-ticket", UserID: user, Quantity: qty,
	})
}

// strand reproduces the failure: buyer holds 1 legitimately, then a second
// hold fails at the ledger insert (duplicate reservation id) while the
// compensating Redis release is also failing.
func (b *buyerRig) strand(t *testing.T, maxPerUser int) {
	t.Helper()
	seedQuotaTicketWithRedis(t, b.repo, "bc-ticket", "seller", "Show", 10, maxPerUser)
	require.NoError(t, b.hold("res-a", "buyer", 1))
	b.flaky.failRelease.Store(true)
	require.Error(t, b.hold("res-a", "buyer", 1), "duplicate id must fail at the ledger insert")
	b.flaky.failRelease.Store(false)
}

func TestBuyerCount_ShouldRefuseWronglyAndRecover_WhenReleaseFailedEarlier(t *testing.T) {
	b := newBuyerRig(t)
	b.strand(t, 2)

	// Buyer really holds 1 of 2 but the stranded unit makes Redis refuse them.
	assert.ErrorIs(t, b.hold("res-b", "buyer", 1), repository.ErrPerUserLimitExceeded,
		"precondition: wrongful refusal while the count is inflated")

	b.reconcile(t, b.qm, true)

	require.NoError(t, b.hold("res-b", "buyer", 1), "buyer is below their limit and must be admitted")
	assert.ErrorIs(t, b.hold("res-c", "buyer", 1), repository.ErrPerUserLimitExceeded,
		"limit of 2 must still hold after repair")
}

func TestBuyerCount_ShouldPreservePriorHolds_WhenRepairing(t *testing.T) {
	b := newBuyerRig(t)
	b.strand(t, 2)
	b.reconcile(t, b.qm, true)

	// res-a (1 unit) is still held: exactly one more is admitted, not two.
	require.NoError(t, b.hold("res-b", "buyer", 1))
	assert.ErrorIs(t, b.hold("res-c", "buyer", 1), repository.ErrPerUserLimitExceeded)
}

func TestBuyerCount_ShouldNotRepair_WhileCountMayBelongToInFlightHold(t *testing.T) {
	b := newBuyerRig(t)
	b.strand(t, 2)

	// Not settled yet: the touch marker is live, so refusal stays temporary.
	b.reconcile(t, b.qm, false)
	assert.ErrorIs(t, b.hold("res-b", "buyer", 1), repository.ErrPerUserLimitExceeded)
}

func TestBuyerCount_ShouldKeepConcurrentHold_WhenHoldLandsDuringRepair(t *testing.T) {
	b := newBuyerRig(t)
	b.strand(t, 3) // ledger: 1 unit, Redis count: 2

	h := &hookedRepairer{RedisQuotaManager: b.qm}
	var once atomic.Bool
	h.before = func() {
		if once.CompareAndSwap(false, true) {
			// A valid hold by the same buyer lands after the ledger was read
			// and before the compare-and-set: Redis 3, ledger now 2.
			require.NoError(t, b.hold("res-race", "buyer", 1))
		}
	}
	b.reconcile(t, h, true)
	assert.ErrorIs(t, b.hold("res-x", "buyer", 1), repository.ErrPerUserLimitExceeded,
		"the racing hold must be kept: count is not lowered below it")

	// Once settled, the stranded unit is recovered; the buyer holds 2 of 3.
	b.reconcile(t, b.qm, true)
	require.NoError(t, b.hold("res-y", "buyer", 1))
	assert.ErrorIs(t, b.hold("res-z", "buyer", 1), repository.ErrPerUserLimitExceeded)
}

func TestBuyerCount_ShouldBeStable_WhenRepairRepeats(t *testing.T) {
	b := newBuyerRig(t)
	b.strand(t, 2)
	b.reconcile(t, b.qm, true)
	b.reconcile(t, b.qm, true)
	b.reconcile(t, b.qm, true)

	require.NoError(t, b.hold("res-b", "buyer", 1))
	assert.ErrorIs(t, b.hold("res-c", "buyer", 1), repository.ErrPerUserLimitExceeded)
}

func TestBuyerCount_ShouldRecover_WhenRepairFailsPartway(t *testing.T) {
	b := newBuyerRig(t)
	b.strand(t, 2)

	h := &hookedRepairer{RedisQuotaManager: b.qm}
	h.failN.Store(1)
	b.reconcile(t, h, true) // repair errors out; nothing applied
	assert.ErrorIs(t, b.hold("res-b", "buyer", 1), repository.ErrPerUserLimitExceeded,
		"a failed repair must leave the count untouched (no oversell, no partial write)")

	b.reconcile(t, h, true) // next pass completes
	require.NoError(t, b.hold("res-b", "buyer", 1))
	assert.ErrorIs(t, b.hold("res-c", "buyer", 1), repository.ErrPerUserLimitExceeded)
}
