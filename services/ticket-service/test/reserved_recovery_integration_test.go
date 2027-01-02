package integration_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acme/ticket-service/internal/cache"
	grpcserver "github.com/acme/ticket-service/internal/grpc"
	"github.com/acme/ticket-service/internal/reconciler"
	"github.com/acme/ticket-service/internal/repository"
	"github.com/alicebob/miniredis/v2"
	v1 "github.com/org/ticketing/libs/grpc-stubs/go/tickets/v1"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcmongo "github.com/testcontainers/testcontainers-go/modules/mongodb"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// gate pauses the first MongoDB command the driver is about to send that
// matches, so a test can hold an operation at an exact step (the command has
// not reached the server yet) while other work runs.
type gate struct {
	mu      sync.Mutex
	match   func(name string, cmd []byte) bool
	onHit   func()
	hit     chan struct{}
	release chan struct{}
}

func (g *gate) arm(match func(name string, cmd []byte) bool) *gate {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.match = match
	g.hit = make(chan struct{})
	g.release = make(chan struct{})
	return g
}

func (g *gate) monitor() *event.CommandMonitor {
	return &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		g.mu.Lock()
		if g.match == nil || !g.match(e.CommandName, e.Command) {
			g.mu.Unlock()
			return
		}
		g.match = nil // fire once
		hit, rel, onHit := g.hit, g.release, g.onHit
		g.mu.Unlock()
		if onHit != nil {
			onHit()
		}
		close(hit)
		<-rel
	}}
}

func cmdHas(name string, parts ...string) func(string, []byte) bool {
	return func(n string, cmd []byte) bool {
		if n != name {
			return false
		}
		for _, p := range parts {
			if !bytes.Contains(cmd, []byte(p)) {
				return false
			}
		}
		return true
	}
}

type recoveryEnv struct {
	repo    *repository.MongoTicketRepository
	quota   *cache.RedisQuotaManager
	tickets *mongo.Collection
	resv    *mongo.Collection
	rec     *reconciler.Reconciler
	gate    *gate
	rc      *redis.Client
	admin   *mongo.Database
	// quotaHook can pause the repository's Redis release calls.
	quotaHook *quotaHook
	// cached is the repository wrapped as cmd/server/main.go wraps it; the
	// ReserveQuota tests go through it so a stale cached ticket cannot hide.
	cached *repository.CachingTicketRepository
}

// server returns the gRPC server over the caching repository, as in production.
func (e *recoveryEnv) server() *grpcserver.TicketGrpcServer {
	return grpcserver.NewTicketGrpcServer(e.cached, zap.NewNop())
}

// quotaHook wraps the Redis quota manager so a test can hold the create's
// Redis clean-up (Release / Finalize) at an exact point.
type quotaHook struct {
	*cache.RedisQuotaManager
	mu   sync.Mutex
	fn   func(op string)
	lost map[string]bool // ops answered with an error without reaching Redis
}

// lose makes the named ops ("release", "finalize") fail before they reach
// Redis, as a lost connection would; call with no names to stop.
func (h *quotaHook) lose(ops ...string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lost = map[string]bool{}
	for _, o := range ops {
		h.lost[o] = true
	}
}

func (h *quotaHook) isLost(op string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lost[op]
}

func (h *quotaHook) set(fn func(op string)) {
	h.mu.Lock()
	h.fn = fn
	h.mu.Unlock()
}

func (h *quotaHook) call(op string) {
	h.mu.Lock()
	fn := h.fn
	h.mu.Unlock()
	if fn != nil {
		fn(op)
	}
}

func (h *quotaHook) Release(ctx context.Context, hd cache.Hold) (bool, error) {
	h.call("release")
	if h.isLost("release") {
		return false, errors.New("redis unavailable (test)")
	}
	return h.RedisQuotaManager.Release(ctx, hd)
}

func (h *quotaHook) Return(ctx context.Context, ticketID string, quantity, ceiling int) error {
	h.call("return")
	if h.isLost("return") {
		return errors.New("redis unavailable (test)")
	}
	return h.RedisQuotaManager.Return(ctx, ticketID, quantity, ceiling)
}

func (h *quotaHook) Finalize(ctx context.Context, hd cache.Hold) (bool, error) {
	h.call("finalize")
	if h.isLost("finalize") {
		return false, errors.New("redis unavailable (test)")
	}
	return h.RedisQuotaManager.Finalize(ctx, hd)
}

var (
	recoveryMongoOnce sync.Once
	recoveryMongoURL  *url.URL
	recoveryMongoErr  error
)

// sharedRecoveryMongo starts one MongoDB replica set for all recovery tests in
// the process (each test uses its own database), instead of one container per
// test; the container is removed when the test process exits.
func sharedRecoveryMongo(t *testing.T) *url.URL {
	t.Helper()
	recoveryMongoOnce.Do(func() {
		ctx := context.Background()
		c, err := tcmongo.Run(ctx, "mongo:7", tcmongo.WithReplicaSet("rs0"),
			testcontainers.WithCmdArgs("--setParameter", "enableTestCommands=1"))
		if err != nil {
			recoveryMongoErr = err
			return
		}
		uri, err := c.ConnectionString(ctx)
		if err != nil {
			recoveryMongoErr = err
			return
		}
		u, err := url.Parse(uri)
		if err != nil {
			recoveryMongoErr = err
			return
		}
		q := u.Query()
		q.Del("replicaSet")
		q.Set("directConnection", "true")
		u.RawQuery = q.Encode()
		recoveryMongoURL = u
	})
	require.NoError(t, recoveryMongoErr)
	return recoveryMongoURL
}

func newRecoveryEnv(t *testing.T, extra ...repository.Option) *recoveryEnv {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ctx := context.Background()

	u := sharedRecoveryMongo(t)

	mr, err := miniredis.Run()
	require.NoError(t, err)
	t.Cleanup(mr.Close)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rc.Close() })
	qm := cache.NewRedisQuotaManager(rc)

	hook := &quotaHook{RedisQuotaManager: qm}
	g := &gate{}
	// Repository client: its commands can be paused by the gate.
	client, err := mongo.Connect(options.Client().ApplyURI(u.String()).SetMonitor(g.monitor()))
	require.NoError(t, err)
	db := dbName(t.Name())
	t.Cleanup(func() {
		_ = client.Database(db).Drop(ctx)
		_ = client.Disconnect(ctx)
	})
	repo, err := repository.NewMongoTicketRepositoryWithClient(ctx, client, db,
		append([]repository.Option{repository.WithQuotaManager(hook), repository.WithLogger(zap.NewNop())}, extra...)...)
	require.NoError(t, err)

	raw, err := mongo.Connect(options.Client().ApplyURI(u.String()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Disconnect(ctx) })

	return &recoveryEnv{
		repo: repo, quota: qm, gate: g, rc: rc, admin: raw.Database("admin"), quotaHook: hook,
		cached:  repository.NewCachingTicketRepository(repo, cache.NewRedisSWRCache(rc), zap.NewNop()),
		tickets: raw.Database(db).Collection("tickets"),
		resv:    raw.Database(db).Collection("ticket_reservations"),
		rec:     reconciler.New(repo, repo, qm, rc, time.Minute, zap.NewNop()),
	}
}

func (e *recoveryEnv) seed(t *testing.T, id string, quota, maxPerUser int) {
	t.Helper()
	seedQuotaTicket(t, e.repo, id, "seller", "show", quota, maxPerUser)
	require.NoError(t, e.quota.Seed(context.Background(), id, quota, true))
}

// setReservedMinimum swaps the ticket validator's minimum for `reserved`. A
// minimum above the value a decrement would produce makes that decrement fail,
// which is how a failing compensation or settle is injected into the real code.
func (e *recoveryEnv) setReservedMinimum(t *testing.T, min int) {
	t.Helper()
	cmd := bson.D{
		{Key: "collMod", Value: "tickets"},
		{Key: "validator", Value: bson.M{"$jsonSchema": bson.M{
			"bsonType":   "object",
			"properties": bson.M{"reserved": bson.M{"bsonType": "int", "minimum": min}},
		}}},
		{Key: "validationLevel", Value: "strict"},
	}
	require.NoError(t, e.tickets.Database().RunCommand(context.Background(), cmd).Err())
}

// plantRow inserts a ledger row with the given id, so a create using that id
// fails at the ledger insert with a duplicate key.
func (e *recoveryEnv) plantRow(t *testing.T, id, ticketID string) {
	t.Helper()
	_, err := e.resv.InsertOne(context.Background(), bson.M{"_id": id, "ticketId": ticketID, "userId": "x",
		"quantity": int32(1), "status": "RELEASED", "createdAt": time.Now(), "updatedAt": time.Now()})
	require.NoError(t, err)
}

// leak reproduces the bug through the real CreateReservation: the ledger insert
// fails and the compensating decrement fails too, so `reserved` stays inflated.
func (e *recoveryEnv) leak(t *testing.T, ticketID, userID string, qty int) string {
	t.Helper()
	id := fmt.Sprintf("leak-%d", time.Now().UnixNano())
	e.plantRow(t, id, ticketID)
	before := e.reserved(t, ticketID)
	e.setReservedMinimum(t, before+qty)
	err := e.repo.CreateReservation(context.Background(),
		&repository.TicketReservation{ID: id, TicketID: ticketID, UserID: userID, Quantity: qty})
	e.setReservedMinimum(t, 0)
	require.Error(t, err, "insert must fail")
	require.Equal(t, before+qty, e.reserved(t, ticketID), "compensation must have failed")
	return id
}

func (e *recoveryEnv) hold(t *testing.T, id, ticketID, userID string, qty int) {
	t.Helper()
	require.NoError(t, e.repo.CreateReservation(context.Background(),
		&repository.TicketReservation{ID: id, TicketID: ticketID, UserID: userID, Quantity: qty}))
}

// ageHolds makes every pending hold on the ticket old enough for the reconciler
// to try it. Time only decides when recovery tries; tests that skip it call
// RecoverPendingHolds with a 1ns delay to show safety does not depend on it.
func (e *recoveryEnv) ageHolds(t *testing.T, ticketID string) {
	t.Helper()
	_, err := e.tickets.UpdateOne(context.Background(), bson.M{"_id": ticketID, "pendingHolds.0": bson.M{"$exists": true}},
		bson.M{"$set": bson.M{"pendingHolds.$[].at": time.Now().Add(-time.Hour)}})
	require.NoError(t, err)
}

func (e *recoveryEnv) reserved(t *testing.T, id string) int {
	t.Helper()
	tk, err := e.repo.FindByID(context.Background(), id)
	require.NoError(t, err)
	return tk.Reserved
}

func (e *recoveryEnv) pending(t *testing.T, id string) int {
	t.Helper()
	var d struct {
		P []bson.M `bson:"pendingHolds"`
	}
	require.NoError(t, e.tickets.FindOne(context.Background(), bson.M{"_id": id}).Decode(&d))
	return len(d.P)
}

func (e *recoveryEnv) avail(t *testing.T, id string) int {
	t.Helper()
	v, err := e.quota.Available(context.Background(), id)
	require.NoError(t, err)
	return v
}

func (e *recoveryEnv) heldByLedger(t *testing.T, id string) int {
	t.Helper()
	cur, err := e.resv.Find(context.Background(), bson.M{"ticketId": id, "status": "RESERVED"})
	require.NoError(t, err)
	var rows []repository.TicketReservation
	require.NoError(t, cur.All(context.Background(), &rows))
	n := 0
	for _, r := range rows {
		n += r.Quantity
	}
	return n
}

// ─── reproduction and basic recovery ─────────────────────────────────────────

func TestPendingHolds_ShouldReturnLeakedUnits_WhenCompensationFailed(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 10, 5)

	e.leak(t, "tk", "buyer", 2)
	require.Equal(t, 2, e.reserved(t, "tk"), "reproduction: counter inflated, no ledger hold")
	require.Equal(t, 0, e.heldByLedger(t, "tk"))

	// The reconciler pass before the hold is old enough only reproduces the drift
	// into Redis (it recomputes from the inflated counter).
	require.NoError(t, e.rec.Run(ctx))
	assert.Equal(t, 8, e.avail(t, "tk"))

	e.ageHolds(t, "tk")
	require.NoError(t, e.rec.Run(ctx))
	assert.Equal(t, 0, e.reserved(t, "tk"))
	assert.Equal(t, 0, e.pending(t, "tk"))
	assert.Equal(t, 10, e.avail(t, "tk"), "Redis follows without manual action")

	// Repeated recovery has no further effect.
	require.NoError(t, e.rec.Run(ctx))
	n, err := e.repo.RecoverPendingHolds(ctx, time.Nanosecond)
	require.NoError(t, err)
	assert.Equal(t, 0, n)
	assert.Equal(t, 0, e.reserved(t, "tk"))
}

func TestPendingHolds_ShouldKeepCommittedHolds_WhenLeakSharesTicket(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 10, 5)
	e.hold(t, "r1", "tk", "alice", 2)
	e.hold(t, "r2", "tk", "bob", 1)
	require.NoError(t, e.repo.FinalizeReservation(ctx, "r2", "order-1"))
	e.leak(t, "tk", "carol", 3)

	n, err := e.repo.RecoverPendingHolds(ctx, time.Nanosecond)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	tk, err := e.repo.FindByID(ctx, "tk")
	require.NoError(t, err)
	assert.Equal(t, 2, tk.Reserved, "alice's hold survives")
	assert.Equal(t, 1, tk.Sold)
	require.NoError(t, e.repo.ReleaseReservation(ctx, "r1"))
	require.NoError(t, e.repo.ReleaseReservation(ctx, "r1"), "replayed release")
	assert.Equal(t, 0, e.reserved(t, "tk"), "released once, never negative")
	require.NoError(t, e.repo.FinalizeReservation(ctx, "r2", "order-1"), "replayed finalize")
	tk, _ = e.repo.FindByID(ctx, "tk")
	assert.Equal(t, 1, tk.Sold)
}

// A committed hold whose pending entry could not be cleared: recovery must only
// drop the entry.
func TestPendingHolds_ShouldOnlyDropEntry_WhenHoldCommitted(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 10, 5)
	e.hold(t, "r1", "tk", "alice", 2)
	var row repository.TicketReservation
	require.NoError(t, e.resv.FindOne(ctx, bson.M{"_id": "r1"}).Decode(&row))
	require.NotEmpty(t, row.HoldToken)
	// Re-create the entry as it would be if the post-insert clean-up had failed.
	_, err := e.tickets.UpdateOne(ctx, bson.M{"_id": "tk"}, bson.M{"$push": bson.M{"pendingHolds": bson.M{
		"_id": row.HoldToken, "reservationId": "r1", "userId": "alice", "quantity": 2, "at": time.Now().Add(-time.Hour)}}})
	require.NoError(t, err)

	n, err := e.repo.RecoverPendingHolds(ctx, time.Nanosecond)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, 2, e.reserved(t, "tk"))
	assert.Equal(t, 0, e.pending(t, "tk"))
	found, err := e.repo.FindReservationByID(ctx, "r1")
	require.NoError(t, err)
	assert.Equal(t, repository.ReservationStatusReserved, found.Status)
}

// ─── in-flight create: real pauses ───────────────────────────────────────────

// Recovery runs while a create is paused after its increment and before its
// ledger insert, and recovery is told to act immediately (no reliance on age).
// The create must not commit afterwards and nothing may be returned twice.
func TestPendingHolds_ShouldFenceLateInsert_WhenRecoveryRunsMidCreate(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 10, 5)
	g := e.gate.arm(cmdHas("insert", "ticket_reservations", "late-1"))

	errCh := make(chan error, 1)
	go func() {
		errCh <- e.repo.CreateReservation(ctx, &repository.TicketReservation{ID: "late-1", TicketID: "tk", UserID: "u", Quantity: 2})
	}()
	<-g.hit
	require.Equal(t, 2, e.reserved(t, "tk"), "paused between increment and insert")

	n, err := e.repo.RecoverPendingHolds(ctx, time.Nanosecond)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, 0, e.reserved(t, "tk"))

	close(g.release) // the late insert now arrives
	require.Error(t, <-errCh, "a fenced create reports failure")
	assert.Equal(t, 0, e.reserved(t, "tk"), "late compensation found nothing to undo")
	assert.Equal(t, 0, e.heldByLedger(t, "tk"), "late insert did not commit")
	assert.Equal(t, 0, e.pending(t, "tk"))
}

// The creator's compensation arrives after recovery already returned the units.
func TestPendingHolds_ShouldNotDoubleReturn_WhenCompensationArrivesAfterRecovery(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 10, 5)
	e.plantRow(t, "dup-1", "tk")
	// The first update with $pull is the creator's compensation. Its filter holds
	// the token, not the reservation id, so match on "$pull" alone.
	g := e.gate.arm(func(n string, cmd []byte) bool {
		return n == "update" && bytes.Contains(cmd, []byte("$pull"))
	})
	errCh := make(chan error, 1)
	go func() {
		errCh <- e.repo.CreateReservation(ctx, &repository.TicketReservation{ID: "dup-1", TicketID: "tk", UserID: "u", Quantity: 2})
	}()
	<-g.hit
	require.Equal(t, 2, e.reserved(t, "tk"))

	n, err := e.repo.RecoverPendingHolds(ctx, time.Nanosecond)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	require.Equal(t, 0, e.reserved(t, "tk"))
	// Another hold lands between recovery and the late compensation.
	e.hold(t, "other", "tk", "bob", 3)

	close(g.release)
	require.Error(t, <-errCh)
	assert.Equal(t, 3, e.reserved(t, "tk"), "late compensation must not take bob's units")
}

// A create paused BEFORE its increment (after its checks) resumes after a
// recovery pass: it simply commits as a normal create.
func TestPendingHolds_ShouldStayWithinQuota_WhenCreateIsPausedBeforeIncrement(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	// Redis is deliberately generous: the Mongo guard alone must stop the late increment.
	seedQuotaTicket(t, e.repo, "tk", "seller", "show", 3, 3)
	require.NoError(t, e.quota.Seed(ctx, "tk", 100, true))
	g := e.gate.arm(cmdHas("update", "$push", "slow-1"))

	errCh := make(chan error, 1)
	go func() {
		errCh <- e.repo.CreateReservation(ctx, &repository.TicketReservation{ID: "slow-1", TicketID: "tk", UserID: "u", Quantity: 2})
	}()
	<-g.hit
	e.hold(t, "fast", "tk", "bob", 2)
	_, err := e.repo.RecoverPendingHolds(ctx, time.Nanosecond)
	require.NoError(t, err)

	close(g.release)
	// The increment is still guarded by quota, so it cannot oversell.
	slowErr := <-errCh
	assert.ErrorIs(t, slowErr, repository.ErrInsufficientQuota, "paused create re-checks quota atomically")
	assert.Equal(t, 2, e.reserved(t, "tk"))
	assert.Equal(t, 2, e.heldByLedger(t, "tk"))
}

// Ambiguous insert outcome (client gives up): the fence decides, no guessing.
func TestPendingHolds_ShouldReturnUnits_WhenInsertOutcomeIsUnknown(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := e.gate.arm(cmdHas("insert", "ticket_reservations", "amb-1"))
	g.onHit = cancel
	go func() { <-g.hit; close(g.release) }()

	err := e.repo.CreateReservation(ctx, &repository.TicketReservation{ID: "amb-1", TicketID: "tk", UserID: "u", Quantity: 2})
	require.Error(t, err)
	assert.Equal(t, 0, e.reserved(t, "tk"))
	assert.Equal(t, 0, e.pending(t, "tk"))
	assert.Equal(t, 0, e.heldByLedger(t, "tk"))
}

// ─── overlapping and failing recovery ────────────────────────────────────────

// Recovery A is paused after it fenced the hold and before it settles; a valid
// hold lands and recovery B settles. A then resumes: it must not touch the counter.
func TestPendingHolds_ShouldNotOverwrite_WhenRecoveriesOverlap(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 10, 5)
	e.leak(t, "tk", "ghost", 2)
	g := e.gate.arm(func(n string, cmd []byte) bool { return n == "update" && bytes.Contains(cmd, []byte("$pull")) })

	var wg sync.WaitGroup
	var nA int
	wg.Add(1)
	go func() {
		defer wg.Done()
		n, err := e.repo.RecoverPendingHolds(ctx, time.Nanosecond)
		assert.NoError(t, err)
		nA = n
	}()
	<-g.hit
	e.hold(t, "valid", "tk", "alice", 2)
	nB, err := e.repo.RecoverPendingHolds(ctx, time.Nanosecond)
	require.NoError(t, err)
	assert.Equal(t, 1, nB)
	close(g.release)
	wg.Wait()

	assert.Equal(t, 0, nA, "late recovery settles nothing")
	assert.Equal(t, 2, e.reserved(t, "tk"), "alice's committed units untouched")
	assert.Equal(t, 2, e.heldByLedger(t, "tk"))
}

func TestPendingHolds_ShouldApplyOnce_WhenReplicasRecoverConcurrently(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 10, 5)
	e.leak(t, "tk", "ghost", 3)
	e.hold(t, "r1", "tk", "alice", 1)

	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := e.repo.RecoverPendingHolds(ctx, time.Nanosecond)
			assert.NoError(t, err)
			mu.Lock()
			total += n
			mu.Unlock()
		}()
	}
	wg.Wait()
	assert.Equal(t, 1, total)
	assert.Equal(t, 1, e.reserved(t, "tk"))
}

func TestPendingHolds_ShouldConverge_WhenRecoveryFailsPartway(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "a", 10, 5)
	e.seed(t, "b", 10, 5)
	e.leak(t, "a", "ghost", 2)
	e.leak(t, "b", "ghost", 2)
	e.ageHolds(t, "a")
	e.ageHolds(t, "b")

	// With the floor at 1, settling ticket a (2 -> 0) is rejected after its fence
	// row was written, while ticket b (2 + 1 held -> 1) goes through.
	e.hold(t, "rb", "b", "alice", 1)
	e.setReservedMinimum(t, 1)
	_, err := e.repo.RecoverPendingHolds(ctx, time.Nanosecond)
	e.setReservedMinimum(t, 0)
	require.Error(t, err)
	assert.Equal(t, 2, e.reserved(t, "a"), "failed settle leaves the units unsellable, not freed")
	assert.Equal(t, 1, e.pending(t, "a"))
	assert.Equal(t, 1, e.reserved(t, "b"), "b recovered; alice's hold kept")

	// The crash-midway state (fence row written, units not returned) converges.
	require.NoError(t, e.rec.Run(ctx))
	assert.Equal(t, 0, e.reserved(t, "a"))
	assert.Equal(t, 1, e.reserved(t, "b"))
	assert.Equal(t, 10, e.avail(t, "a"))
	assert.Equal(t, 9, e.avail(t, "b"))
}

// Constant unrelated activity on the same ticket must not delay recovery.
func TestPendingHolds_ShouldRecover_WhileUnrelatedHoldsChurn(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 100, 100)
	e.leak(t, "tk", "ghost", 2)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			id := fmt.Sprintf("churn-%d", i)
			if err := e.repo.CreateReservation(ctx, &repository.TicketReservation{ID: id, TicketID: "tk", UserID: "c", Quantity: 1}); err == nil {
				_ = e.repo.ReleaseReservation(ctx, id)
			}
		}
	}()
	time.Sleep(300 * time.Millisecond)
	n, err := e.repo.RecoverPendingHolds(ctx, time.Nanosecond)
	require.NoError(t, err)
	close(stop)
	wg.Wait()
	assert.GreaterOrEqual(t, n, 1)
	assert.Equal(t, 0, e.pending(t, "tk"))
	assert.Equal(t, e.heldByLedger(t, "tk"), e.reserved(t, "tk"))
}

// Holds written by the previous version carry no pending entry and must be left alone.
func TestPendingHolds_ShouldLeaveUnits_WhenWrittenByPreviousVersion(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	e.seed(t, "tk", 10, 5)
	// Previous-version leak: counter incremented, no ledger row, no entry.
	_, err := e.tickets.UpdateOne(ctx, bson.M{"_id": "tk"}, bson.M{"$inc": bson.M{"reserved": 2, "version": 1}})
	require.NoError(t, err)
	// Previous-version hold: ledger row without tokens.
	_, err = e.tickets.UpdateOne(ctx, bson.M{"_id": "tk"}, bson.M{"$inc": bson.M{"reserved": 1, "version": 1}})
	require.NoError(t, err)
	_, err = e.resv.InsertOne(ctx, bson.M{"_id": "old", "ticketId": "tk", "userId": "u", "quantity": int32(1),
		"status": "RESERVED", "createdAt": time.Now(), "updatedAt": time.Now()})
	require.NoError(t, err)

	n, err := e.repo.RecoverPendingHolds(ctx, time.Nanosecond)
	require.NoError(t, err)
	assert.Equal(t, 0, n)
	assert.Equal(t, 3, e.reserved(t, "tk"), "unsellable, never oversold")
	require.NoError(t, e.repo.ReleaseReservation(ctx, "old"))
	assert.Equal(t, 2, e.reserved(t, "tk"))
}

// After an ambiguous insert failure the create fences itself, leaving a RELEASED
// row written by this very call. ReserveQuota must still answer Internal (as it
// does for any failed create), not "reservation no longer active", which
// order-service maps to a non-retryable idempotency error.
func TestReserveQuota_ShouldAnswerInternal_WhenOwnCreateFencedItself(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	// The create's own context ends mid-insert (as the insert's 30s bound would)
	// while the caller's context stays alive, so the follow-up read can succeed.
	cancelCreate := func() {}
	srv := grpcserver.NewTicketGrpcServer(&shortCreateRepo{MongoTicketRepository: e.repo, cancel: &cancelCreate}, zap.NewNop())
	g := e.gate.arm(cmdHas("insert", "ticket_reservations", "own-1"))
	g.onHit = func() { cancelCreate() }
	go func() { <-g.hit; close(g.release) }()

	_, err := srv.ReserveQuota(context.Background(), &v1.ReserveQuotaRequest{TicketId: "tk", ReservationId: "own-1", UserId: "u", Quantity: 2})
	require.Error(t, err)
	assert.Equal(t, codes.Internal, status.Code(err), "got %v", err)
	assert.NotContains(t, status.Convert(err).Message(), grpcserver.ReservationInactivePrefix)
	assert.Equal(t, 0, e.reserved(t, "tk"))

	// A later call reusing the id does see the dead row.
	_, err = srv.ReserveQuota(context.Background(), &v1.ReserveQuotaRequest{TicketId: "tk", ReservationId: "own-1", UserId: "u", Quantity: 2})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, status.Convert(err).Message(), grpcserver.ReservationInactivePrefix)
}

// shortCreateRepo runs CreateReservation on a child context the test can cancel.
type shortCreateRepo struct {
	*repository.MongoTicketRepository
	cancel *func()
}

func (r *shortCreateRepo) CreateReservation(ctx context.Context, res *repository.TicketReservation) error {
	child, cancel := context.WithCancel(ctx)
	*r.cancel = cancel
	defer cancel()
	return r.MongoTicketRepository.CreateReservation(child, res)
}

// ─── ReserveQuota with an ambiguous ledger insert ────────────────────────────

// buyerCount reads the buyer's per-ticket reserved count from Redis.
func (e *recoveryEnv) buyerCount(t *testing.T, ticketID, userID string) int {
	t.Helper()
	v, err := e.quota.BuyerHeld(context.Background(), ticketID, userID)
	require.NoError(t, err)
	return v
}

// failNextInsertWithWriteConcernError makes the server apply the next insert and
// then answer with write-concern error 64, which is how a create learns "the
// write may or may not have been applied".
func (e *recoveryEnv) failNextInsertWithWriteConcernError(t *testing.T) {
	t.Helper()
	require.NoError(t, e.admin.RunCommand(context.Background(), bson.D{
		{Key: "configureFailPoint", Value: "failCommand"},
		{Key: "mode", Value: bson.M{"times": 1}},
		{Key: "data", Value: bson.M{
			"failCommands":      bson.A{"insert"},
			"writeConcernError": bson.M{"code": 64, "errmsg": "waiting for replication timed out"},
		}},
	}).Err())
	t.Cleanup(func() {
		_ = e.admin.RunCommand(context.Background(), bson.D{
			{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"}}).Err()
	})
}

// reserveWithLandedInsertThen runs ReserveQuota for 2 of 10 (buyer limit 5)
// whose ledger insert is applied by the server but reported as ambiguous, pauses
// it just before the abort marker is written, runs `during`, then lets it finish.
func (e *recoveryEnv) reserveWithLandedInsertThen(t *testing.T, id string, expiresAt time.Time, during func()) (*v1.ReserveQuotaResponse, error) {
	t.Helper()
	srv := e.server()
	e.failNextInsertWithWriteConcernError(t)
	g := e.gate.arm(cmdHas("insert", "ticket_reservations", "abortToken"))
	req := &v1.ReserveQuotaRequest{TicketId: "tk", ReservationId: id, UserId: "u", Quantity: 2}
	if !expiresAt.IsZero() {
		req.ExpiresAt = timestamppb.New(expiresAt)
	}
	type result struct {
		resp *v1.ReserveQuotaResponse
		err  error
	}
	errCh := make(chan result, 1)
	go func() {
		resp, err := srv.ReserveQuota(context.Background(), req)
		errCh <- result{resp, err}
	}()
	select {
	case <-g.hit:
	case <-time.After(30 * time.Second):
		t.Fatal("create never reached the abort marker")
	}
	during()
	close(g.release)
	select {
	case r := <-errCh:
		return r.resp, r.err
	case <-time.After(30 * time.Second):
		t.Fatal("create did not finish")
		return nil, nil
	}
}

func (e *recoveryEnv) requireInactiveAnswer(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "got %v", err)
	assert.Contains(t, status.Convert(err).Message(), grpcserver.ReservationInactivePrefix)
}

// After an ambiguous insert the row proves only that the insert landed. If the
// reservation has since ended, the create answers as main does and gives nothing
// back: the path that ended the hold already returned the units.
func TestReserveQuota_ShouldAnswerInactive_WhenHoldReleasedDuringAmbiguousInsert(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	_, err := e.reserveWithLandedInsertThen(t, "amb-rel", time.Time{}, func() {
		require.NoError(t, e.repo.ReleaseReservation(context.Background(), "amb-rel"))
	})
	e.requireInactiveAnswer(t, err)
	assert.Equal(t, 0, e.reserved(t, "tk"))
	assert.Equal(t, 0, e.pending(t, "tk"))
	assert.Equal(t, 10, e.avail(t, "tk"))
	assert.Equal(t, 0, e.buyerCount(t, "tk", "u"))
}

func TestReserveQuota_ShouldAnswerInactive_WhenHoldFinalizedDuringAmbiguousInsert(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	_, err := e.reserveWithLandedInsertThen(t, "amb-fin", time.Time{}, func() {
		require.NoError(t, e.repo.FinalizeReservation(context.Background(), "amb-fin", "order-1"))
	})
	e.requireInactiveAnswer(t, err)
	tk, findErr := e.repo.FindByID(context.Background(), "tk")
	require.NoError(t, findErr)
	assert.Equal(t, 0, tk.Reserved)
	assert.Equal(t, 2, tk.Sold, "the sale keeps its units")
	assert.Equal(t, 0, e.pending(t, "tk"))
	assert.Equal(t, 8, e.avail(t, "tk"))
	assert.Equal(t, 0, e.buyerCount(t, "tk", "u"), "finalize already cleared the buyer's pending count")
}

func TestReserveQuota_ShouldAnswerInactive_WhenHoldExpiredDuringAmbiguousInsert(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	_, err := e.reserveWithLandedInsertThen(t, "amb-exp", time.Now().Add(-time.Minute), func() {
		n, sweepErr := e.repo.SweepExpiredReservations(context.Background())
		require.NoError(t, sweepErr)
		require.Equal(t, 1, n)
	})
	e.requireInactiveAnswer(t, err)
	assert.Equal(t, 0, e.reserved(t, "tk"))
	assert.Equal(t, 0, e.pending(t, "tk"))
	assert.Equal(t, 10, e.avail(t, "tk"))
	assert.Equal(t, 0, e.buyerCount(t, "tk", "u"))
}

// A landed insert whose hold is still live is a success, and keeps its debit.
func TestReserveQuota_ShouldSucceed_WhenAmbiguousInsertLandedAndHoldIsLive(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	resp, err := e.reserveWithLandedInsertThen(t, "amb-live", time.Time{}, func() {})
	require.NoError(t, err)
	assert.EqualValues(t, 8, resp.Remaining)
	assert.Equal(t, 2, e.reserved(t, "tk"))
	assert.Equal(t, 0, e.pending(t, "tk"))
	assert.Equal(t, 8, e.avail(t, "tk"))
	assert.Equal(t, 2, e.buyerCount(t, "tk", "u"))
}

// The ledger cannot be read right after the duplicate marker, so this create does
// not know whether the hold is real. It must not give Redis back; the follow-up
// read in ReserveQuota then finds the live row and answers success.
func TestReserveQuota_ShouldKeepRedisDebit_WhenOwnershipReadFails(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	resp, err := e.reserveWithLandedInsertThen(t, "amb-unk", time.Time{}, func() {
		// The next find (the ownership read after the duplicate marker) fails once.
		require.NoError(t, e.admin.RunCommand(context.Background(), bson.D{
			{Key: "configureFailPoint", Value: "failCommand"},
			{Key: "mode", Value: bson.M{"times": 1}},
			{Key: "data", Value: bson.M{"failCommands": bson.A{"find"}, "errorCode": 2}},
		}).Err())
	})
	require.NoError(t, err, "the row is live and matches, so the retry-safe answer is success")
	assert.EqualValues(t, 8, resp.Remaining, "remaining reflects the units this reservation holds")
	assert.Equal(t, 2, e.reserved(t, "tk"))
	assert.Equal(t, 1, e.pending(t, "tk"), "the entry stays until recovery resolves it")
	assert.Equal(t, 8, e.avail(t, "tk"), "Redis stays debited while ownership is unknown")
	assert.Equal(t, 2, e.buyerCount(t, "tk", "u"))
	assert.EqualValues(t, 8, e.replayRemaining(t, "amb-unk"), "replay before the pass")

	e.ageHolds(t, "tk")
	require.NoError(t, e.rec.Run(context.Background()))
	assert.Equal(t, 2, e.reserved(t, "tk"))
	assert.Equal(t, 0, e.pending(t, "tk"))
	assert.EqualValues(t, 8, e.replayRemaining(t, "amb-unk"), "replay after the pass")
}

// The insert landed but the abort marker cannot be written, so this create does
// not know the outcome. It must leave Redis debited (the row is live) and keep
// the entry, which recovery later drops.
func TestReserveQuota_ShouldKeepRedisDebit_WhenAbortMarkerCannotBeWrittenAndRowLanded(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	resp, err := e.reserveWithLandedInsertThen(t, "amb-mk", time.Time{}, func() {
		// The next insert, the abort marker, is rejected by the server.
		require.NoError(t, e.admin.RunCommand(context.Background(), bson.D{
			{Key: "configureFailPoint", Value: "failCommand"},
			{Key: "mode", Value: bson.M{"times": 1}},
			{Key: "data", Value: bson.M{"failCommands": bson.A{"insert"}, "errorCode": 2}},
		}).Err())
	})
	require.NoError(t, err, "the row is live and matches")
	assert.EqualValues(t, 8, resp.Remaining, "remaining reflects the units this reservation holds")
	assert.Equal(t, 2, e.reserved(t, "tk"))
	assert.Equal(t, 1, e.pending(t, "tk"))
	assert.Equal(t, 8, e.avail(t, "tk"))
	assert.Equal(t, 2, e.buyerCount(t, "tk", "u"))
	assert.EqualValues(t, 8, e.replayRemaining(t, "amb-mk"), "replay before the pass")

	e.ageHolds(t, "tk")
	require.NoError(t, e.rec.Run(context.Background()))
	assert.Equal(t, 2, e.reserved(t, "tk"))
	assert.Equal(t, 0, e.pending(t, "tk"))
	assert.EqualValues(t, 8, e.replayRemaining(t, "amb-mk"), "replay after the pass")
}

// The insert never landed (the create gave up) and the abort marker cannot be written either, so the
// attempt may still commit: Redis stays debited with the units Mongo still holds,
// and recovery later fences the attempt and returns them.
func TestReserveQuota_ShouldKeepRedisDebit_WhenInsertNeverLandedAndAbortMarkerCannotBeWritten(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	cancelCreate := func() {}
	srv := grpcserver.NewTicketGrpcServer(&shortCreateRepo{MongoTicketRepository: e.repo, cancel: &cancelCreate}, zap.NewNop())
	g := e.gate.arm(cmdHas("insert", "ticket_reservations", "unk-1"))
	g.onHit = func() { cancelCreate() }
	go func() {
		<-g.hit
		// The next insert, the abort marker, is rejected by the server.
		_ = e.admin.RunCommand(context.Background(), bson.D{
			{Key: "configureFailPoint", Value: "failCommand"},
			{Key: "mode", Value: bson.M{"times": 1}},
			{Key: "data", Value: bson.M{"failCommands": bson.A{"insert"}, "errorCode": 2}},
		}).Err()
		close(g.release)
	}()

	_, err := srv.ReserveQuota(context.Background(), &v1.ReserveQuotaRequest{TicketId: "tk", ReservationId: "unk-1", UserId: "u", Quantity: 2})
	require.Error(t, err)
	assert.Equal(t, codes.Internal, status.Code(err), "got %v", err)
	assert.Equal(t, 2, e.reserved(t, "tk"))
	assert.Equal(t, 1, e.pending(t, "tk"))
	assert.Equal(t, 8, e.avail(t, "tk"), "Redis stays debited while the outcome is unknown")
	assert.Equal(t, 2, e.buyerCount(t, "tk", "u"))

	e.ageHolds(t, "tk")
	_, recErr := e.repo.RecoverPendingHolds(context.Background(), time.Nanosecond)
	require.NoError(t, recErr)
	assert.Equal(t, 0, e.reserved(t, "tk"))
	assert.Equal(t, 0, e.pending(t, "tk"))
}

// Even when the attempt is known never to commit, a create whose own settle
// failed did not move the units out of `reserved`, so availability stays with
// the reconciler (it matches what MongoDB still holds) and only the buyer's
// count is cleared. The full reconciler pass then returns the units once.
func TestReserveQuota_ShouldLeaveAvailabilityToReconciler_WhenAbortKnownButSettleFails(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	e.plantRow(t, "set-fail", "tk")
	e.setReservedMinimum(t, 2)
	srv := e.server()
	_, err := srv.ReserveQuota(context.Background(), &v1.ReserveQuotaRequest{TicketId: "tk", ReservationId: "set-fail", UserId: "u", Quantity: 2})
	e.setReservedMinimum(t, 0)
	require.Error(t, err)
	e.requireState(t, 2, 1, 8, 0)

	e.ageHolds(t, "tk")
	require.NoError(t, e.rec.Run(context.Background()))
	e.requireState(t, 0, 0, 10, 0)
	require.NoError(t, e.rec.Run(context.Background()))
	e.requireState(t, 0, 0, 10, 0)
}

// requireState checks Mongo reserved / pending entries / Redis availability /
// the buyer's Redis count for ticket "tk" and buyer "u".
func (e *recoveryEnv) requireState(t *testing.T, reserved, pending, avail, buyer int) {
	t.Helper()
	got := fmt.Sprintf("reserved=%d pending=%d available=%d buyer=%d",
		e.reserved(t, "tk"), e.pending(t, "tk"), e.avail(t, "tk"), e.buyerCount(t, "tk", "u"))
	want := fmt.Sprintf("reserved=%d pending=%d available=%d buyer=%d", reserved, pending, avail, buyer)
	require.Equal(t, want, got)
}

// A full reconciler pass runs while the create is paused before its ledger
// insert: the pass fences and returns the units and rebuilds availability. The
// create then fails and must not add the units to availability again.
func TestReserveQuota_ShouldNotCreditAvailabilityTwice_WhenPassRunsBeforeCreateFails(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	srv := e.server()
	g := e.gate.arm(cmdHas("insert", "ticket_reservations", "pa-1"))
	errCh := make(chan error, 1)
	go func() {
		_, err := srv.ReserveQuota(context.Background(), &v1.ReserveQuotaRequest{TicketId: "tk", ReservationId: "pa-1", UserId: "u", Quantity: 2})
		errCh <- err
	}()
	<-g.hit
	e.requireState(t, 2, 1, 8, 2)
	e.ageHolds(t, "tk")
	require.NoError(t, e.rec.Run(context.Background()))
	e.requireState(t, 0, 0, 10, 2)
	close(g.release)
	require.Error(t, <-errCh)
	e.requireState(t, 0, 0, 10, 0)
	require.NoError(t, e.rec.Run(context.Background()))
	e.requireState(t, 0, 0, 10, 0)
}

// The create fails and settles before any pass: it returns the units to Redis
// itself, and a later pass changes nothing. The failed insert is ambiguous but
// did not land, so this goes through the fence rather than a direct decrement.
func TestReserveQuota_ShouldReleaseOnce_WhenCreateFailsBeforePass(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	require.NoError(t, e.admin.RunCommand(context.Background(), bson.D{
		{Key: "configureFailPoint", Value: "failCommand"},
		{Key: "mode", Value: bson.M{"times": 1}},
		{Key: "data", Value: bson.M{"failCommands": bson.A{"insert"}, "errorCode": 2}},
	}).Err())
	t.Cleanup(func() {
		_ = e.admin.RunCommand(context.Background(), bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"}}).Err()
	})
	srv := e.server()
	_, err := srv.ReserveQuota(context.Background(), &v1.ReserveQuotaRequest{TicketId: "tk", ReservationId: "bp-1", UserId: "u", Quantity: 2})
	require.Error(t, err)
	e.requireState(t, 0, 0, 10, 0)
	e.ageHolds(t, "tk")
	require.NoError(t, e.rec.Run(context.Background()))
	e.requireState(t, 0, 0, 10, 0)
	require.NoError(t, e.rec.Run(context.Background()))
	e.requireState(t, 0, 0, 10, 0)
}

// The counter increment is applied but reported as ambiguous. A full pass runs
// before the create clears its Redis state: the entry is recovered and
// availability rebuilt, and the create must then clear only the buyer's count.
func TestReserveQuota_ShouldNotCreditAvailabilityTwice_WhenIncrementIsAmbiguousAndPassRunsFirst(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	hit := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	e.quotaHook.set(func(op string) {
		once.Do(func() { close(hit); <-release })
	})
	require.NoError(t, e.admin.RunCommand(context.Background(), bson.D{
		{Key: "configureFailPoint", Value: "failCommand"},
		{Key: "mode", Value: bson.M{"times": 1}},
		{Key: "data", Value: bson.M{
			"failCommands":      bson.A{"update"},
			"writeConcernError": bson.M{"code": 64, "errmsg": "waiting for replication timed out"},
		}},
	}).Err())
	t.Cleanup(func() {
		_ = e.admin.RunCommand(context.Background(), bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"}}).Err()
	})
	srv := e.server()
	errCh := make(chan error, 1)
	go func() {
		_, err := srv.ReserveQuota(context.Background(), &v1.ReserveQuotaRequest{TicketId: "tk", ReservationId: "ai-1", UserId: "u", Quantity: 2})
		errCh <- err
	}()
	<-hit
	e.requireState(t, 2, 1, 8, 2)
	e.ageHolds(t, "tk")
	require.NoError(t, e.rec.Run(context.Background()))
	e.requireState(t, 0, 0, 10, 2)
	close(release)
	require.Error(t, <-errCh)
	e.requireState(t, 0, 0, 10, 0)
	require.NoError(t, e.rec.Run(context.Background()))
	e.requireState(t, 0, 0, 10, 0)
}

// An ambiguous increment that never landed leaves nothing in MongoDB; the
// create clears the buyer's count and the next pass restores availability.
func TestReserveQuota_ShouldRestoreAvailabilityByPass_WhenIncrementIsAmbiguousAndNeverLanded(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	require.NoError(t, e.admin.RunCommand(context.Background(), bson.D{
		{Key: "configureFailPoint", Value: "failCommand"},
		{Key: "mode", Value: bson.M{"times": 1}},
		{Key: "data", Value: bson.M{"failCommands": bson.A{"update"}, "errorCode": 2}},
	}).Err())
	t.Cleanup(func() {
		_ = e.admin.RunCommand(context.Background(), bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"}}).Err()
	})
	srv := e.server()
	_, err := srv.ReserveQuota(context.Background(), &v1.ReserveQuotaRequest{TicketId: "tk", ReservationId: "an-1", UserId: "u", Quantity: 2})
	require.Error(t, err)
	e.requireState(t, 0, 0, 8, 0)
	require.NoError(t, e.rec.Run(context.Background()))
	e.requireState(t, 0, 0, 10, 0)
	require.NoError(t, e.rec.Run(context.Background()))
	e.requireState(t, 0, 0, 10, 0)
}

// A rejected increment (the server says nothing was written) releases at once.
func TestReserveQuota_ShouldReleaseAtOnce_WhenIncrementIsDefinitelyRejected(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	e.setReservedMinimum(t, 100) // the increment fails document validation
	srv := e.server()
	_, err := srv.ReserveQuota(context.Background(), &v1.ReserveQuotaRequest{TicketId: "tk", ReservationId: "dr-1", UserId: "u", Quantity: 2})
	e.setReservedMinimum(t, 0)
	require.Error(t, err)
	e.requireState(t, 0, 0, 10, 0)
	require.NoError(t, e.rec.Run(context.Background()))
	e.requireState(t, 0, 0, 10, 0)
}

// Replaying a live reservation answers with the remaining quota including it.
func TestReserveQuota_ShouldReportRemainingWithReservation_WhenReplayed(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	srv := e.server()
	req := &v1.ReserveQuotaRequest{TicketId: "tk", ReservationId: "rp-1", UserId: "u", Quantity: 2}
	first, err := srv.ReserveQuota(context.Background(), req)
	require.NoError(t, err)
	assert.EqualValues(t, 8, first.Remaining)
	again, err := srv.ReserveQuota(context.Background(), req)
	require.NoError(t, err)
	assert.EqualValues(t, 8, again.Remaining)
	e.requireState(t, 2, 0, 8, 2)
}

// ─── Remaining through the caching wrapper ───────────────────────────────────

func (e *recoveryEnv) reserveReq(id string) *v1.ReserveQuotaRequest {
	return &v1.ReserveQuotaRequest{TicketId: "tk", ReservationId: id, UserId: "u", Quantity: 2}
}

// replayRemaining replays a reservation and returns the Remaining it reports.
func (e *recoveryEnv) replayRemaining(t *testing.T, id string) int32 {
	t.Helper()
	resp, err := e.server().ReserveQuota(context.Background(), e.reserveReq(id))
	require.NoError(t, err)
	return resp.Remaining
}

// cachedTicketEntry returns the raw cached ticket entry stored under the ticket's key.
func (e *recoveryEnv) cachedTicketEntry(t *testing.T) (string, string) {
	t.Helper()
	keys, err := e.rc.Keys(context.Background(), "*tk*").Result()
	require.NoError(t, err)
	var found []string
	for _, k := range keys {
		if !strings.HasPrefix(k, "ticket-service:{") && !strings.HasSuffix(k, ":lock") {
			found = append(found, k)
		}
	}
	require.Len(t, found, 1, "expected exactly one cached ticket entry, got %v", keys)
	v, err := e.rc.Get(context.Background(), found[0]).Result()
	require.NoError(t, err)
	return found[0], v
}

// With the production caching wrapper, the first ReserveQuota read fills the
// ticket cache and a reservation does not touch it, so Remaining has to come
// from a read that bypasses it.
func TestReserveQuota_ShouldReportFreshRemaining_WhenTicketIsCached(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)

	resp, err := e.server().ReserveQuota(context.Background(), e.reserveReq("fr-1"))
	require.NoError(t, err)
	assert.EqualValues(t, 8, resp.Remaining, "ordinary create")
	assert.EqualValues(t, 8, e.replayRemaining(t, "fr-1"), "replay")
	e.ageHolds(t, "tk")
	require.NoError(t, e.rec.Run(context.Background()))
	assert.EqualValues(t, 8, e.replayRemaining(t, "fr-1"), "replay after a reconciler pass")
}

// A reservation neither removes nor rewrites the cached ticket entry.
func TestReserveQuota_ShouldLeaveCachedTicketEntryUntouched(t *testing.T) {
	e := newRecoveryEnv(t)
	e.seed(t, "tk", 10, 5)
	_, err := e.cached.FindByID(context.Background(), "tk") // fills the cache
	require.NoError(t, err)
	key, before := e.cachedTicketEntry(t)
	ttlBefore, err := e.rc.PTTL(context.Background(), key).Result()
	require.NoError(t, err)

	_, err = e.server().ReserveQuota(context.Background(), e.reserveReq("ce-1"))
	require.NoError(t, err)
	e.replayRemaining(t, "ce-1")

	keyAfter, after := e.cachedTicketEntry(t)
	assert.Equal(t, key, keyAfter)
	assert.Equal(t, before, after, "entry was rewritten")
	ttlAfter, err := e.rc.PTTL(context.Background(), key).Result()
	require.NoError(t, err)
	assert.LessOrEqual(t, ttlAfter, ttlBefore, "entry was re-stored with a fresh TTL")
}
