package test

// Redis writes that were prepared before a return and arrive after it.

import (
	"context"
	"testing"
	"time"

	"github.com/acme/venue-service/internal/reconciler"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// A finalize call that stalls between its commit and its Redis write must not
// change a seat the reservation has since given back, whoever has it now.
func TestOrderReturnsRefuseALateSoldWrite(t *testing.T) {
	env := newReturnsEnv(t)
	const unsynced = `SELECT count(*) FROM order_returns WHERE order_id = $1 AND seats_synced_at IS NULL`

	for _, tc := range []struct {
		name string
		// then acts after the return has settled, before the sold write lands.
		then   func(r *returnsRig, next *placedOrder)
		places string // the seat afterwards
	}{
		{"nobody has the seat", func(*returnsRig, *placedOrder) {}, "AVAILABLE/0"},
		{"the next buyer holds it", func(r *returnsRig, next *placedOrder) {
			_, err := r.mgr.HoldSeats(r.ctx, r.plan.ID, next.buyer, "next", next.seats)
			require.NoError(r.t, err)
		}, "HELD/1"},
		{"the next buyer has reserved it", func(r *returnsRig, next *placedOrder) {
			require.NoError(r.t, r.reserve(next))
		}, "RESERVED/2"},
		// Closing a free seat writes PostgreSQL only.
		{"the organizer has closed it", func(r *returnsRig, next *placedOrder) {
			r.close(true, next.seats...)
		}, "BLOCKED/0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fault := &redisFault{}
			r := newReturnsRig(t, env, chosenSeats, 2)
			r.wire(env.client(t, fault))
			first, next := r.newOrder(1), r.newOrder(1)
			require.NoError(t, r.reserve(first))
			var before string
			fault.onSold = func() {
				r.revoked(first)
				// As if the settle interval had passed.
				_, err := r.pool.Exec(r.ctx, `UPDATE order_returns SET applied_at = now() - interval '61 seconds'
					WHERE order_id = $1`, first.id)
				require.NoError(t, err)
				require.NoError(t, r.repo.FinishOrderReturns(r.ctx, time.Minute, nil))
				require.Zero(t, r.count(unsynced, first.id))
				tc.then(r, next)
				before = r.fingerprint()
			}
			r.completed(first)

			require.Nil(t, fault.onSold, "the sold write was not reached")
			require.Equal(t, before, r.fingerprint())
			require.Equal(t, tc.places, r.places()[0])
		})
	}

	// The return is committed but has not reached Redis, so nothing there says
	// the seat was given back: the next buyer's hold must still survive.
	t.Run("the next buyer holds it before Redis knows of the return", func(t *testing.T) {
		fault := &redisFault{}
		r := newReturnsRig(t, env, chosenSeats, 2)
		r.wire(env.client(t, fault))
		first, next := r.newOrder(1), r.newOrder(1)
		require.NoError(t, r.reserve(first))
		marker := "venue:{" + r.plan.ID + "}:hold:" + first.seats[0]
		var before string
		fault.onSold = func() {
			fault.down.Store(true)
			r.revoked(first)
			fault.down.Store(false)
			// The reservation's time in Redis has run out.
			require.NoError(t, r.rdb.Del(r.ctx, marker).Err())
			_, err := r.mgr.HoldSeats(r.ctx, r.plan.ID, next.buyer, "next", next.seats)
			require.NoError(t, err)
			before = r.fingerprint()
		}
		r.completed(first)

		require.Equal(t, before, r.fingerprint())
		require.Equal(t, "HELD/1", r.places()[0])
		r.recoverReturns()
		require.Equal(t, "HELD/1", r.places()[0])
	})

	t.Run("a used place of the same reservation is still marked sold", func(t *testing.T) {
		fault := &redisFault{}
		r := newReturnsRig(t, env, chosenSeats, 2)
		r.wire(env.client(t, fault))
		o := r.newOrder(2)
		require.NoError(t, r.reserve(o))
		fault.onSold = func() { r.revoked(o, o.seats[0]) }
		r.completed(o)
		require.Equal(t, []string{"SOLD/3", "AVAILABLE/0"}, r.places())
	})
}

// beforeSeedScript runs once, before the first script of the client that has it.
type beforeSeedScript struct{ run func() }

func (h *beforeSeedScript) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *beforeSeedScript) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *beforeSeedScript) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if h.run != nil && (cmd.Name() == "evalsha" || cmd.Name() == "eval") {
			run := h.run
			h.run = nil
			run()
		}
		return next(ctx, cmd)
	}
}

// The reconciler reads a sold seat, the seat is returned while the plan's hash
// is missing, and only then does the seed land.
func TestOrderReturnsSurviveAStaleSeed(t *testing.T) {
	env := newReturnsEnv(t)
	for _, tc := range []struct {
		name   string
		closed bool
		places []string
	}{
		{"open seat", false, []string{"AVAILABLE/0", "AVAILABLE/0"}},
		{"seat closed while sold", true, []string{"BLOCKED/4", "AVAILABLE/0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReturnsRig(t, env, chosenSeats, 2)
			a := r.newOrder(1)
			require.NoError(t, r.reserve(a))
			r.completed(a)
			if tc.closed {
				r.close(true, a.seats...)
			}
			require.NoError(t, r.rdb.Del(r.ctx, r.hashKey()).Err())

			seed := &beforeSeedScript{run: func() {
				r.revoked(a)
				_, err := r.pool.Exec(r.ctx, `UPDATE order_returns SET applied_at = now() - interval '61 seconds'
					WHERE order_id = $1`, a.id)
				require.NoError(t, err)
				require.NoError(t, r.repo.FinishOrderReturns(r.ctx, time.Minute, nil))
				// The return does not wait for a hash that may never be seeded.
				require.Zero(t, r.count(`SELECT count(*) FROM order_returns
					WHERE order_id = $1 AND seats_synced_at IS NULL`, a.id))
				require.Zero(t, r.rdb.Exists(r.ctx, r.hashKey()).Val())
			}}
			rebuild := reconciler.NewReconciler(env.client(t, seed), r.plans, r.sections, time.Hour, zap.NewNop())
			require.NoError(t, rebuild.Run(r.ctx))
			require.Nil(t, seed.run, "the seed was not reached")
			r.recoverReturns()

			require.Equal(t, tc.places, r.places())
			if !tc.closed {
				_, err := r.mgr.HoldSeats(r.ctx, r.plan.ID, r.newOrder(1).buyer, "next", a.seats)
				require.NoError(t, err)
			}
		})
	}
}
