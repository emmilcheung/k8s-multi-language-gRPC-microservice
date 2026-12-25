package integration_test

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/acme/ticket-service/internal/cache"
	"github.com/acme/ticket-service/internal/reconciler"
	"github.com/acme/ticket-service/internal/repository"
	v1 "github.com/org/ticketing/libs/grpc-stubs/go/tickets/v1"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// These tests cover the per-buyer Redis entries (one per create attempt, keyed
// by its holdToken). Each one drives the real create / release / finalize code
// and the full reconciler pass, through the same repository wiring production
// uses, and checks Mongo reserved, pending holds, Redis availability and the
// buyer's count after each step. Nothing here depends on elapsed time: entries
// are made due by moving their score, which only changes when they are looked at.

func holdIndexKey(ticketID string) string {
	return fmt.Sprintf("ticket-service:{%s}:hold-index", url.QueryEscape(ticketID))
}

func buyerHoldsKey(ticketID, userID string) string {
	return fmt.Sprintf("ticket-service:{%s}:buyer-holds:%s", url.QueryEscape(ticketID), url.QueryEscape(userID))
}

func availableKey(ticketID string) string {
	return fmt.Sprintf("ticket-service:{%s}:available", url.QueryEscape(ticketID))
}

// makeDue makes every Redis entry of the ticket due for a check now.
func (e *recoveryEnv) makeDue(t *testing.T, ticketID string) {
	t.Helper()
	ctx := context.Background()
	members, err := e.rc.ZRange(ctx, holdIndexKey(ticketID), 0, -1).Result()
	require.NoError(t, err)
	for _, m := range members {
		require.NoError(t, e.rc.ZAddXX(ctx, holdIndexKey(ticketID), redis.Z{Score: 1, Member: m}).Err())
	}
}

func (e *recoveryEnv) entries(t *testing.T, ticketID string) int {
	t.Helper()
	ctx := context.Background()
	keys, err := e.rc.Keys(ctx, fmt.Sprintf("ticket-service:{%s}:buyer-holds:*", url.QueryEscape(ticketID))).Result()
	require.NoError(t, err)
	total := 0
	for _, k := range keys {
		n, err := e.rc.HLen(ctx, k).Result()
		require.NoError(t, err)
		total += int(n)
	}
	return total
}

// pass makes the ticket's entries due and runs one full reconciler pass.
func (e *recoveryEnv) pass(t *testing.T, ticketID string) {
	t.Helper()
	e.makeDue(t, ticketID)
	e.ageHolds(t, ticketID)
	require.NoError(t, e.rec.Run(context.Background()))
}

// requireQuiet runs a pass and checks it moves nothing for the ticket and buyer.
func (e *recoveryEnv) requireQuiet(t *testing.T, ticketID, userID string) {
	t.Helper()
	snap := func() string {
		return fmt.Sprintf("reserved=%d pending=%d avail=%d buyer=%d entries=%d",
			e.reserved(t, ticketID), e.pending(t, ticketID), e.avail(t, ticketID),
			e.buyerCount(t, ticketID, userID), e.entries(t, ticketID))
	}
	before := snap()
	e.pass(t, ticketID)
	require.Equal(t, before, snap(), "a further pass must move nothing")
}

func (e *recoveryEnv) reserve(t *testing.T, srvReq *v1.ReserveQuotaRequest) error {
	t.Helper()
	_, err := e.server().ReserveQuota(context.Background(), srvReq)
	return err
}

func rq(ticket, id, user string, qty int32) *v1.ReserveQuotaRequest {
	return &v1.ReserveQuotaRequest{TicketId: ticket, ReservationId: id, UserId: user, Quantity: qty}
}

// ─── the original failure ────────────────────────────────────────────────────

// A release whose Redis step is lost leaves the buyer's count too high: the
// buyer is refused although they hold nothing. Recovery finds the entry's
// reservation ended and removes exactly that entry.
func TestBuyerHolds_ShouldRecoverCount_WhenReleaseIsLost(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 3)
	require.NoError(t, e.reserve(t, rq("tk", "r1", "u", 3)))
	e.quotaHook.lose("release")
	require.NoError(t, e.repo.ReleaseReservation(context.Background(), "r1"))
	e.quotaHook.lose()

	// Reproduction: nothing is held, yet the buyer is at their limit.
	e.requireState(t, 0, 0, 7, 3)
	assert.Error(t, e.reserve(t, rq("tk", "r2", "u", 1)), "buyer wrongly refused while the entry is stranded")

	e.pass(t, "tk")
	e.requireState(t, 0, 0, 10, 0)
	require.NoError(t, e.reserve(t, rq("tk", "r3", "u", 3)))
	e.requireState(t, 3, 0, 7, 3)
	e.requireQuiet(t, "tk", "u")
}

func TestBuyerHolds_ShouldRecoverCount_WhenFinalizeIsLost(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 3)
	require.NoError(t, e.reserve(t, rq("tk", "r1", "u", 3)))
	e.quotaHook.lose("finalize")
	require.NoError(t, e.repo.FinalizeReservation(context.Background(), "r1", "order-1"))
	e.quotaHook.lose()
	e.requireState(t, 0, 0, 7, 3) // reserved became sold; Redis still counts the buyer

	e.pass(t, "tk")
	// The units are sold: availability stays reduced, the buyer's count clears.
	e.requireState(t, 0, 0, 7, 0)
	e.requireQuiet(t, "tk", "u")
}

// A release or finalize repeated (or arriving after recovery) changes nothing.
func TestBuyerHolds_ShouldIgnoreRepeatedRelease_WhenEntryAlreadyGone(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	require.NoError(t, e.reserve(t, rq("tk", "r1", "u", 2)))
	e.quotaHook.lose("release")
	require.NoError(t, e.repo.ReleaseReservation(context.Background(), "r1"))
	e.quotaHook.lose()
	e.pass(t, "tk")
	require.NoError(t, e.reserve(t, rq("tk", "r2", "u", 2)))
	e.requireState(t, 2, 0, 8, 2)

	// Redis-level repeats of r1's release, with its own token: no effect.
	var row repository.TicketReservation
	require.NoError(t, e.resv.FindOne(context.Background(), bson.M{"_id": "r1"}).Decode(&row))
	h := cache.Hold{Token: row.HoldToken, TicketID: "tk", UserID: "u", ReservationID: "r1", Quantity: 2}
	for i := 0; i < 3; i++ {
		ok, err := e.quota.Release(context.Background(), h)
		require.NoError(t, err)
		assert.False(t, ok)
		ok, err = e.quota.Finalize(context.Background(), h)
		require.NoError(t, err)
		assert.False(t, ok)
	}
	e.requireState(t, 2, 0, 8, 2)
}

// ─── recovery must never take a live reservation's units ─────────────────────

func TestBuyerHolds_ShouldKeepLiveEntries_HoweverOldTheyAre(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	require.NoError(t, e.reserve(t, rq("tk", "live", "u", 2)))
	for i := 0; i < 3; i++ {
		e.pass(t, "tk")
		e.requireState(t, 2, 0, 8, 2)
	}
	// Once checked, a live entry is not looked at again until its recheck time.
	got, _, err := e.quota.DueHolds(context.Background(), "tk", time.Now(), 10)
	require.NoError(t, err)
	assert.Empty(t, got)

	require.NoError(t, e.repo.ReleaseReservation(context.Background(), "live"))
	e.requireState(t, 0, 0, 10, 0)
}

// Unrelated activity by the same buyer: a live hold and a stranded one share the
// buyer's count; only the stranded entry is removed.
func TestBuyerHolds_ShouldRemoveOnlyStrandedEntry_WhenSameBuyerHasLiveHold(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 20, 10)
	require.NoError(t, e.reserve(t, rq("tk", "live", "u", 3)))
	require.NoError(t, e.reserve(t, rq("tk", "dead", "u", 2)))
	e.quotaHook.lose("release")
	require.NoError(t, e.repo.ReleaseReservation(context.Background(), "dead"))
	e.quotaHook.lose()
	e.requireState(t, 3, 0, 15, 5)

	e.pass(t, "tk")
	e.requireState(t, 3, 0, 17, 3)
	e.requireQuiet(t, "tk", "u")
}

// ─── late Redis completion after recovery ────────────────────────────────────

// A release's Redis step is delayed past a whole recovery pass and the buyer's
// next hold. When it finally runs it finds its entry gone and changes nothing.
func TestBuyerHolds_ShouldNotLowerNewerHold_WhenReleaseArrivesAfterRecovery(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	require.NoError(t, e.reserve(t, rq("tk", "r1", "u", 2)))

	hit, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.quotaHook.set(func(op string) {
		if op == "release" {
			once.Do(func() { close(hit); <-release })
		}
	})
	done := make(chan error, 1)
	go func() { done <- e.repo.ReleaseReservation(context.Background(), "r1") }()
	<-hit

	// The ledger row has ended, the Redis step has not run yet.
	e.pass(t, "tk")
	e.requireState(t, 0, 0, 10, 0)
	require.NoError(t, e.reserve(t, rq("tk", "r2", "u", 2)))
	e.requireState(t, 2, 0, 8, 2)

	close(release)
	require.NoError(t, <-done)
	e.requireState(t, 2, 0, 8, 2)
	e.requireQuiet(t, "tk", "u")
}

// ─── a create paused longer than any window ──────────────────────────────────

// A create stalls after its Redis debit and Mongo increment, before the ledger
// insert. However many passes run meanwhile, recovery fences it and takes its
// entry; when it wakes its insert is refused and it gives back nothing twice.
func TestBuyerHolds_ShouldFenceCreate_WhenPausedBeforeInsertAcrossManyPasses(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	srv := e.server()
	g := e.gate.arm(cmdHas("insert", "ticket_reservations", "pz-1"))
	errCh := make(chan error, 1)
	go func() {
		_, err := srv.ReserveQuota(context.Background(), rq("tk", "pz-1", "u", 2))
		errCh <- err
	}()
	<-g.hit
	e.requireState(t, 2, 1, 8, 2)

	for i := 0; i < 3; i++ {
		e.pass(t, "tk")
		e.requireState(t, 0, 0, 10, 0)
	}
	// Meanwhile the buyer is not blocked and the units are not double-sold.
	require.NoError(t, e.reserve(t, rq("tk", "other", "u", 5)))
	e.requireState(t, 5, 0, 5, 5)

	close(g.release)
	require.Error(t, <-errCh, "the fenced create must fail")
	e.requireState(t, 5, 0, 5, 5)
	e.pass(t, "tk")
	e.requireState(t, 5, 0, 5, 5)
	e.requireQuiet(t, "tk", "u")
}

// Recovery overtakes a create before its Mongo increment: the entry is fenced
// and removed; the create then increments, finds the fence at the insert and
// settles its own units.
func TestBuyerHolds_ShouldFenceCreate_WhenPausedBeforeIncrement(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	srv := e.server()
	g := e.gate.arm(cmdHas("update", "$push", "pi-1"))
	errCh := make(chan error, 1)
	go func() {
		_, err := srv.ReserveQuota(context.Background(), rq("tk", "pi-1", "u", 2))
		errCh <- err
	}()
	<-g.hit
	e.requireState(t, 0, 0, 8, 2) // Redis debited, Mongo not yet

	e.pass(t, "tk")
	e.requireState(t, 0, 0, 10, 0)

	close(g.release)
	require.Error(t, <-errCh)
	e.requireState(t, 0, 0, 10, 0)
	e.requireQuiet(t, "tk", "u")
}

// ─── overlapping and interrupted recovery ────────────────────────────────────

func TestBuyerHolds_ShouldRemoveEachEntryOnce_WhenRecoveriesOverlap(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 40, 40)
	for i := 0; i < 10; i++ {
		require.NoError(t, e.reserve(t, rq("tk", fmt.Sprintf("o%d", i), "u", 2)))
	}
	require.NoError(t, e.reserve(t, rq("tk", "keep", "u", 3)))
	e.quotaHook.lose("release")
	for i := 0; i < 10; i++ {
		require.NoError(t, e.repo.ReleaseReservation(context.Background(), fmt.Sprintf("o%d", i)))
	}
	e.quotaHook.lose()
	e.requireState(t, 3, 0, 17, 23)

	e.makeDue(t, "tk")
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := e.repo.RecoverBuyerHolds(context.Background(), "tk", 100)
			assert.NoError(t, err)
		}()
	}
	wg.Wait()
	assert.Equal(t, 3, e.buyerCount(t, "tk", "u"), "only the live hold stays counted")
	e.pass(t, "tk")
	e.requireState(t, 3, 0, 37, 3)
	e.requireQuiet(t, "tk", "u")
}

// A pass whose Redis removal fails leaves the entries; a later pass finishes.
func TestBuyerHolds_ShouldConverge_WhenPassDiesHalfway(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 10)
	for i := 0; i < 3; i++ {
		require.NoError(t, e.reserve(t, rq("tk", fmt.Sprintf("d%d", i), "u", 1)))
	}
	e.quotaHook.lose("release")
	for i := 0; i < 3; i++ {
		require.NoError(t, e.repo.ReleaseReservation(context.Background(), fmt.Sprintf("d%d", i)))
	}
	e.quotaHook.lose("finalize") // recovery's own Redis step fails too
	e.pass(t, "tk")
	assert.Equal(t, 3, e.buyerCount(t, "tk", "u"), "nothing removed, nothing lost")

	e.quotaHook.lose()
	e.pass(t, "tk")
	e.requireState(t, 0, 0, 10, 0)
	e.requireQuiet(t, "tk", "u")
}

// ─── id shapes ───────────────────────────────────────────────────────────────

func TestBuyerHolds_ShouldNotCrossTickets_WhenIdsContainKeySeparators(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "a:b", 10, 5)
	e.seed(t, "a", 10, 5)
	u1, u2 := "u:{x}", "b:u:{x}"
	require.NoError(t, e.reserve(t, rq("a:b", "s1", u1, 2)))
	require.NoError(t, e.reserve(t, rq("a", "s2", u2, 3)))
	e.quotaHook.lose("release")
	require.NoError(t, e.repo.ReleaseReservation(context.Background(), "s1"))
	e.quotaHook.lose()

	e.pass(t, "a:b")
	e.pass(t, "a")
	assert.Equal(t, 0, e.buyerCount(t, "a:b", u1))
	assert.Equal(t, 3, e.buyerCount(t, "a", u2), "the other ticket's live entry is untouched")
	assert.Equal(t, 10, e.avail(t, "a:b"))
	assert.Equal(t, 7, e.avail(t, "a"))
}

// ─── ledger shapes ───────────────────────────────────────────────────────────

// A reservation row that carries no token (written by an older replica) or
// another attempt's token cannot be this entry's: the entry goes, the row stays.
func TestBuyerHolds_ShouldRemoveEntry_WhenRowBelongsToAnotherToken(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	require.NoError(t, e.reserve(t, rq("tk", "r1", "u", 2)))
	_, err := e.resv.UpdateOne(context.Background(), bson.M{"_id": "r1"}, bson.M{"$unset": bson.M{"holdToken": ""}})
	require.NoError(t, err)

	e.pass(t, "tk")
	assert.Equal(t, 0, e.buyerCount(t, "tk", "u"))
	assert.Equal(t, 0, e.entries(t, "tk"))
	// The row and its reserved units are untouched, and availability is
	// recomputed from them.
	e.requireState(t, 2, 0, 8, 0)
}

// An entry whose reservation row is missing and whose create is gone is fenced
// and removed, even if the Mongo side never recorded a pending hold for it.
func TestBuyerHolds_ShouldFenceAndRemove_WhenNoRowExists(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	h := cache.Hold{Token: "orphan", TicketID: "tk", UserID: "u", ReservationID: "ghost", Quantity: 2}
	require.NoError(t, e.quota.Reserve(context.Background(), h, 5, time.Now().Add(-time.Second)))
	e.requireState(t, 0, 0, 8, 2)

	e.pass(t, "tk")
	e.requireState(t, 0, 0, 10, 0)
	var row repository.TicketReservation
	require.NoError(t, e.resv.FindOne(context.Background(), bson.M{"_id": "ghost"}).Decode(&row))
	assert.Equal(t, "orphan", row.AbortToken, "the fence is what stops the attempt from committing later")
}

// ─── Redis loss ──────────────────────────────────────────────────────────────

// All Redis data is lost while holds are live. Availability is rebuilt from
// Mongo; the buyer's count restarts empty (MongoDB's quota guard still bounds
// the units), and the old holds' later release changes nothing in Redis.
func TestBuyerHolds_ShouldRebuildAvailability_WhenRedisLosesEverything(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	require.NoError(t, e.reserve(t, rq("tk", "r1", "u", 2)))
	require.NoError(t, e.rc.FlushAll(context.Background()).Err())

	require.NoError(t, e.rec.Run(context.Background()))
	assert.Equal(t, 8, e.avail(t, "tk"))
	assert.Equal(t, 0, e.buyerCount(t, "tk", "u"))

	require.NoError(t, e.repo.ReleaseReservation(context.Background(), "r1"))
	assert.Equal(t, 8, e.avail(t, "tk"), "no entry, so no credit; the pass restores it")
	e.pass(t, "tk")
	e.requireState(t, 0, 0, 10, 0)
}

// ─── scale ───────────────────────────────────────────────────────────────────

// About 2,000 entries over several tickets, half live and half ended. One full
// pass removes the ended ones, keeps the live ones, and finishes well inside a
// minute.
func TestBuyerHolds_ShouldFinishPassQuickly_WhenManyEntriesExist(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	const tickets, per = 10, 200
	var rows []any
	for ti := 0; ti < tickets; ti++ {
		tid := fmt.Sprintf("big-%d", ti)
		e.seed(t, tid, 1000, 1000)
		for i := 0; i < per; i++ {
			tok := fmt.Sprintf("%s-tok-%d", tid, i)
			rid := fmt.Sprintf("%s-r-%d", tid, i)
			h := cache.Hold{Token: tok, TicketID: tid, UserID: fmt.Sprintf("u%d", i%20), ReservationID: rid, Quantity: 1}
			require.NoError(t, e.quota.Reserve(ctx, h, 1000, time.Now().Add(-time.Second)))
			status := repository.ReservationStatusReserved
			if i%2 == 1 {
				status = repository.ReservationStatusReleased
			}
			rows = append(rows, bson.M{"_id": rid, "ticketId": tid, "userId": h.UserID, "quantity": int32(1),
				"status": status, "holdToken": tok, "createdAt": time.Now(), "updatedAt": time.Now()})
		}
	}
	_, err := e.resv.InsertMany(ctx, rows)
	require.NoError(t, err)

	start := time.Now()
	require.NoError(t, e.rec.Run(ctx))
	took := time.Since(start)
	t.Logf("one pass over %d entries took %s", tickets*per, took)
	assert.Less(t, took, time.Minute)

	for ti := 0; ti < tickets; ti++ {
		assert.Equal(t, per/2, e.entries(t, fmt.Sprintf("big-%d", ti)), "ended entries removed, live kept")
	}
}

// ─── availability is not overwritten with old values ─────────────────────────

// Recovery of buyer entries is slow work. A reservation that completes while it
// runs (for the ticket being checked and for another ticket) must keep its
// Redis change: availability written by the pass has to reflect MongoDB as of
// the write, not as of when the page of tickets was read.
func TestBuyerHolds_ShouldKeepAvailability_WhenHoldsCompleteDuringRecovery(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "a", 10, 5)
	e.seed(t, "b", 10, 5)
	for _, tk := range []string{"a", "b"} {
		require.NoError(t, e.reserve(t, rq(tk, "old-"+tk, "u", 2)))
		e.quotaHook.lose("release")
		require.NoError(t, e.repo.ReleaseReservation(context.Background(), "old-"+tk))
		e.quotaHook.lose()
		e.makeDue(t, tk)
	}

	// Pause the first ledger read recovery makes (not the expiry sweep's).
	g := e.gate.arm(func(name string, cmd []byte) bool {
		return cmdHas("find", "ticket_reservations")(name, cmd) && !bytes.Contains(cmd, []byte("expiresAt"))
	})
	done := make(chan error, 1)
	go func() { done <- e.rec.Run(context.Background()) }()
	select {
	case <-g.hit:
	case <-time.After(30 * time.Second):
		t.Fatal("recovery never started")
	}

	// While recovery is in progress, new holds complete on both tickets.
	require.NoError(t, e.reserve(t, rq("a", "new-a", "w", 1)))
	require.NoError(t, e.reserve(t, rq("b", "new-b", "w", 2)))
	close(g.release)
	require.NoError(t, <-done)

	assert.Equal(t, 9, e.avail(t, "a"), "a: 10 - 1 held")
	assert.Equal(t, 8, e.avail(t, "b"), "b: 10 - 2 held")
	assert.Equal(t, 0, e.buyerCount(t, "a", "u"))
	assert.Equal(t, 0, e.buyerCount(t, "b", "u"))
	assert.Equal(t, 1, e.buyerCount(t, "a", "w"))
	assert.Equal(t, 2, e.buyerCount(t, "b", "w"))
}

// ─── recovery latency ────────────────────────────────────────────────────────

// An entry seen live in one pass is due again before the next pass, so a release
// lost afterwards is picked up by that next pass, not 30 minutes later. Only the
// very first check (which production delays by two minutes) is moved by the test.
func TestBuyerHolds_ShouldBeDueAtNextPass_WhenSeenLiveThenReleaseIsLost(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 10, 5)
	require.NoError(t, e.reserve(t, rq("tk", "r1", "u", 2)))

	// First check, after the creation delay: live, kept.
	e.makeDue(t, "tk")
	require.NoError(t, e.rec.Run(ctx))
	e.requireState(t, 2, 0, 8, 2)

	e.quotaHook.lose("release")
	require.NoError(t, e.repo.ReleaseReservation(ctx, "r1"))
	e.quotaHook.lose()
	e.requireState(t, 0, 0, 8, 2) // stranded until the next pass looks

	// Without forcing anything: it is due once one reconcile interval has passed.
	got, _, err := e.quota.DueHolds(ctx, "tk", time.Now().Add(reconciler.DefaultInterval), 10)
	require.NoError(t, err)
	require.Len(t, got, 1, "an entry seen live must be due again within one interval")
	got, _, err = e.quota.DueHolds(ctx, "tk", time.Now(), 10)
	require.NoError(t, err)
	assert.Empty(t, got, "and is not re-read before that")
	assert.LessOrEqual(t, int64(repository.LiveHoldRecheckAfter), int64(reconciler.DefaultInterval))
}

// ─── scale with live entries ─────────────────────────────────────────────────

// Several thousand live entries are all read, via batched ledger reads, in one
// pass. Time per pass is logged.
func TestBuyerHolds_ShouldCheckThousandsOfLiveEntries_InOnePass(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	const tickets, per = 5, 1000
	var rows []any
	for ti := 0; ti < tickets; ti++ {
		tid := fmt.Sprintf("live-%d", ti)
		e.seed(t, tid, 5000, 5000)
		for i := 0; i < per; i++ {
			tok := fmt.Sprintf("%s-tok-%d", tid, i)
			rid := fmt.Sprintf("%s-r-%d", tid, i)
			h := cache.Hold{Token: tok, TicketID: tid, UserID: fmt.Sprintf("u%d", i%50), ReservationID: rid, Quantity: 1}
			require.NoError(t, e.quota.Reserve(ctx, h, 5000, time.Now().Add(-time.Second)))
			rows = append(rows, bson.M{"_id": rid, "ticketId": tid, "userId": h.UserID, "quantity": int32(1),
				"status": repository.ReservationStatusReserved, "holdToken": tok, "createdAt": time.Now(), "updatedAt": time.Now()})
		}
	}
	_, err := e.resv.InsertMany(ctx, rows)
	require.NoError(t, err)

	for pass := 1; pass <= 2; pass++ {
		e.makeDueAll(t, tickets)
		start := time.Now()
		require.NoError(t, e.rec.Run(ctx))
		t.Logf("pass %d over %d live entries took %s", pass, tickets*per, time.Since(start))
	}
	for ti := 0; ti < tickets; ti++ {
		assert.Equal(t, per, e.entries(t, fmt.Sprintf("live-%d", ti)), "live entries are all kept")
	}
}

func (e *recoveryEnv) makeDueAll(t *testing.T, tickets int) {
	t.Helper()
	for ti := 0; ti < tickets; ti++ {
		e.makeDue(t, fmt.Sprintf("live-%d", ti))
	}
}
