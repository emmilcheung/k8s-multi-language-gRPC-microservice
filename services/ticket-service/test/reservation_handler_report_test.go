package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acme/ticket-service/internal/cache"
	grpcserver "github.com/acme/ticket-service/internal/grpc"
	"github.com/acme/ticket-service/internal/repository"
	"github.com/alicebob/miniredis/v2"
	v1 "github.com/org/ticketing/libs/grpc-stubs/go/tickets/v1"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.uber.org/zap"
)

// hookedQuota runs after() once a Redis reservation succeeded and before the
// repository continues, which is the window in which an operator can change the
// per-user cap. It makes that interleaving deterministic.
//
// reserveCalls and releaseCalls count every Redis debit and release the
// repository attempts. releaseFn, when set, replaces Release (the inner manager
// is not called), to simulate a release whose outcome is unknown.
type hookedQuota struct {
	cache.QuotaManager
	after        func(attempt int)
	calls        int
	releaseFn    func(ctx context.Context) error
	reserveCalls atomic.Int32
	releaseCalls atomic.Int32
	releaseCtxOK atomic.Int32 // releases that ran with a live (not cancelled) context
}

func (h *hookedQuota) Release(ctx context.Context, ticketID, userID string, qty int) error {
	h.releaseCalls.Add(1)
	if ctx.Err() == nil {
		h.releaseCtxOK.Add(1)
	}
	if h.releaseFn != nil {
		return h.releaseFn(ctx)
	}
	return h.QuotaManager.Release(ctx, ticketID, userID, qty)
}

func (h *hookedQuota) Reserve(ctx context.Context, ticketID, userID string, qty, maxPerUser int) error {
	h.reserveCalls.Add(1)
	err := h.QuotaManager.Reserve(ctx, ticketID, userID, qty, maxPerUser)
	if err == nil && h.after != nil {
		h.calls++
		h.after(h.calls)
	}
	return err
}

func (e *reservationEnv) setCap(t *testing.T, ticketID string, update bson.M) {
	t.Helper()
	// Bypass validation so a legacy document without maxPerUser can be simulated.
	_, err := e.raw.Collection("tickets").UpdateOne(context.Background(), bson.M{"_id": ticketID}, update,
		options.UpdateOne().SetBypassDocumentValidation(true))
	require.NoError(t, err)
}

// redisHookedEnv returns an env whose repository goes through a hookedQuota.
func redisHookedEnv(t *testing.T, uri string, extra ...repository.Option) (*reservationEnv, *hookedQuota) {
	t.Helper()
	env := newReservationEnv(t, uri, dbName(t.Name()), true)
	hook := &hookedQuota{QuotaManager: env.quota}
	repo, err := repository.NewMongoTicketRepositoryWithClient(context.Background(), env.raw.Client(), env.raw.Name(),
		append([]repository.Option{repository.WithQuotaManager(hook)}, extra...)...)
	require.NoError(t, err)
	env.repo = repo
	return env, hook
}

// TICKET_HANDLER_CMP=1 prints, for the ReserveQuota handler and for the bare
// repository, how many MongoDB commands each scenario costs per call. The test
// only uses APIs that exist on every revision so one file builds against any of
// them (TICKET_PERF_REV labels the output).

type handlerLine struct {
	Rev, Mode, Stack, Scenario string
	N                          int
	CmdsPerOp                  float64
	ByCmd                      map[string]float64
	P50us, P95us               int64
}

func printHandlerLine(t *testing.T, mode, stack, scenario string, env *reservationEnv, lat []time.Duration) {
	t.Helper()
	counts, total := env.counter.snapshot()
	n := len(lat)
	by := map[string]float64{}
	for k, v := range counts {
		by[k] = float64(v) / float64(n)
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	line := handlerLine{Rev: os.Getenv("TICKET_PERF_REV"), Mode: mode, Stack: stack, Scenario: scenario, N: n,
		CmdsPerOp: float64(total) / float64(n), ByCmd: by,
		P50us: nearestRank(lat, 0.50).Microseconds(), P95us: nearestRank(lat, 0.95).Microseconds()}
	b, err := json.Marshal(line)
	require.NoError(t, err)
	t.Logf("HANDLERJSON %s", b)
}

func TestReservationHandlerCompare_ShouldReportCommandsPerRequest(t *testing.T) {
	if os.Getenv("TICKET_HANDLER_CMP") != "1" {
		t.Skip("set TICKET_HANDLER_CMP=1 to print the handler/repository command report")
	}
	uri := startPerfMongo(t)
	ctx := context.Background()

	for _, withRedis := range []bool{false, true} {
		mode := map[bool]string{false: "mongo-only", true: "redis+mongo"}[withRedis]
		env := newReservationEnv(t, uri, fmt.Sprintf("cmp_%v", withRedis), withRedis)
		hook := &hookedQuota{QuotaManager: env.quota}
		if withRedis {
			repo, err := repository.NewMongoTicketRepositoryWithClient(ctx, env.raw.Client(), env.raw.Name(), repository.WithQuotaManager(hook))
			require.NoError(t, err)
			env.repo = repo
		}
		cmr := miniredis.RunT(t)
		crdb := redis.NewClient(&redis.Options{Addr: cmr.Addr()})
		t.Cleanup(func() { _ = crdb.Close() })
		tcache := cache.NewRedisCache(crdb)

		type stack struct {
			name string
			srv  *grpcserver.TicketGrpcServer
			warm func(ticket string)
		}
		direct := grpcserver.NewTicketGrpcServer(env.repo, zap.NewNop())
		cached := grpcserver.NewTicketGrpcServer(repository.NewCachingTicketRepository(env.repo, tcache, zap.NewNop()), zap.NewNop())
		stacks := []stack{
			{"repo", nil, nil},
			{"handler", direct, nil},
			{"handler+cache-warm", cached, func(tk string) { _, _ = cached.GetTicket(ctx, &v1.GetTicketRequest{TicketId: tk}) }},
			{"handler+cache-cold", cached, func(tk string) { require.NoError(t, tcache.InvalidateTicket(ctx, tk)) }},
		}

		call := func(s stack, ticket, id, user string, qty int32) error {
			if s.srv == nil {
				return env.repo.CreateReservation(ctx, resvFor(id, ticket, user, int(qty)))
			}
			_, err := s.srv.ReserveQuota(ctx, &v1.ReserveQuotaRequest{TicketId: ticket, ReservationId: id, UserId: user, Quantity: qty})
			return err
		}
		measure := func(s stack, scenario string, n int, prep func(i int), op func(i int) error) {
			env.counter.reset()
			lat := make([]time.Duration, n)
			for i := 0; i < n; i++ {
				if prep != nil {
					prep(i)
				}
				st := time.Now()
				_ = op(i)
				lat[i] = time.Since(st)
			}
			printHandlerLine(t, mode, s.name, scenario, env, lat)
		}

		for si, s := range stacks {
			tk := fmt.Sprintf("s%d", si)
			warm := func(string) {}
			if s.warm != nil {
				warm = s.warm
			}
			const n = 100
			env.seed(t, tk, 1000, 1000)
			warm(tk)
			measure(s, "success", n, func(int) { warm(tk) }, func(i int) error { return call(s, tk, fmt.Sprintf("%s-ok-%d", tk, i), fmt.Sprintf("u-%d", i), 1) })
			measure(s, "retry-same-id", n, func(int) { warm(tk) }, func(i int) error { return call(s, tk, fmt.Sprintf("%s-ok-%d", tk, i), fmt.Sprintf("u-%d", i), 1) })

			// Sold out: Redis availability agrees (hot) or its key is absent (cold).
			for _, hot := range []bool{true, false} {
				if !withRedis && !hot {
					continue
				}
				so := fmt.Sprintf("%s-so-%v", tk, hot)
				env.seed(t, so, 1, 1)
				require.NoError(t, env.repo.CreateReservation(ctx, resvFor(so+"-h", so, "holder", 1)))
				if withRedis && !hot {
					require.NoError(t, env.rdb.Del(ctx, "ticket-service:{"+so+"}:available").Err())
				}
				name := map[bool]string{true: "sold-out-hot", false: "sold-out-cold"}[hot]
				if !withRedis {
					name = "sold-out"
				}
				warm(so)
				measure(s, name, n, func(int) { warm(so) }, func(i int) error { return call(s, so, fmt.Sprintf("%s-%d", so, i), fmt.Sprintf("u-%d", i), 1) })
			}

			// Per-user cap rejection: user already holds the cap.
			capT := tk + "-cap"
			env.seed(t, capT, 100, 1)
			require.NoError(t, env.repo.CreateReservation(ctx, resvFor(capT+"-h", capT, "greedy", 1)))
			warm(capT)
			measure(s, "user-cap-rejection", n, func(int) { warm(capT) }, func(i int) error { return call(s, capT, fmt.Sprintf("%s-%d", capT, i), "greedy", 1) })

			// Cap lowered between the Redis gate and the guarded write (Redis only:
			// that is the window the cap guard closes). Reports whether the request
			// was wrongly accepted ("accepted") and the resulting persisted state.
			if withRedis {
				cd := tk + "-capdrop"
				env.seed(t, cd, 1000, 2)
				warm(cd)
				var accepted atomic.Int32
				i := 0
				hook.after = func(int) {
					_, err := env.raw.Collection("tickets").UpdateOne(ctx, bson.M{"_id": cd}, bson.M{"$set": bson.M{"maxPerUser": 1}},
						options.UpdateOne().SetBypassDocumentValidation(true))
					require.NoError(t, err)
				}
				env.counter.reset()
				lat := make([]time.Duration, 0, 20)
				for r := 0; r < 20; r++ {
					env.raw.Collection("tickets").UpdateOne(ctx, bson.M{"_id": cd}, bson.M{"$set": bson.M{"maxPerUser": 2}}) //nolint:errcheck
					st := time.Now()
					if call(s, cd, fmt.Sprintf("%s-%d", cd, i), fmt.Sprintf("cdu-%d", r), 2) == nil {
						accepted.Add(1)
					}
					lat = append(lat, time.Since(st))
					i++
				}
				hook.after = nil
				var tkDoc repository.Ticket
				require.NoError(t, env.raw.Collection("tickets").FindOne(ctx, bson.M{"_id": cd}).Decode(&tkDoc))
				t.Logf("CAPDROP rev=%s stack=%s accepted=%d/20 reserved=%d", os.Getenv("TICKET_PERF_REV"), s.name, accepted.Load(), tkDoc.Reserved)
				printHandlerLine(t, mode, s.name, "cap-drop-20-rounds(includes 20 cap edits each way)", env, lat)
			}

			// Contention: 20 tickets with one unit; 32 racers each, 8 rounds in flight.
			const rounds, par = 20, 32
			for r := 0; r < rounds; r++ {
				env.seed(t, fmt.Sprintf("%s-c%d", tk, r), 1, 1)
				warm(fmt.Sprintf("%s-c%d", tk, r))
			}
			env.counter.reset()
			lat := make([]time.Duration, rounds*par)
			var wins atomic.Int32
			var wg sync.WaitGroup
			for i := 0; i < rounds*par; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					r, b := i/par, i%par
					st := time.Now()
					err := call(s, fmt.Sprintf("%s-c%d", tk, r), fmt.Sprintf("%s-c-%d-%d", tk, r, b), fmt.Sprintf("cu-%d", b), 1)
					lat[i] = time.Since(st)
					if err == nil {
						wins.Add(1)
					}
				}()
			}
			wg.Wait()
			require.EqualValues(t, rounds, wins.Load(), "exactly one winner per round")
			printHandlerLine(t, mode, s.name, "contention-32", env, lat)
		}
	}
}
