package hold

import (
	"context"
	"fmt"
	"time"

	"github.com/acme/venue-service/internal/repository"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

// Redis seat states, matching the reconciler's encoding.
const (
	redisStateAvailable = "0"
	redisStateReserved  = "2"
	redisStateSold      = "3"
	redisStateBlocked   = "4"
)

// RedisSyncedReservations keeps the Redis seat-state hash in step with
// reservation changes committed to PostgreSQL. PostgreSQL stays the source of
// truth: a Redis write that fails is logged and left for the reconciler, never
// returned to the caller.
//
// Without it a reserved seat still looks "held" in Redis, so a cancelled
// order's seats stay blocked until the old hold's timer runs out, and a sold
// seat stops being blocked in Redis once that timer has run out.
type RedisSyncedReservations struct {
	// Named, not embedded: a method added to the interface must be written
	// here, or the build fails, instead of skipping the Redis update unnoticed.
	inner repository.ReservationRepository
	mgr   *Manager
}

var _ repository.ReservationRepository = (*RedisSyncedReservations)(nil)

// NewRedisSyncedReservations wraps inner so that reserve, release and finalize
// also update the Manager's Redis seat state.
func NewRedisSyncedReservations(inner repository.ReservationRepository, mgr *Manager) *RedisSyncedReservations {
	return &RedisSyncedReservations{inner: inner, mgr: mgr}
}

// CreateReservation passes through: the caller has already reserved the seats.
func (r *RedisSyncedReservations) CreateReservation(ctx context.Context, res *repository.SeatReservation) error {
	return r.inner.CreateReservation(ctx, res)
}

// FindReservationByID passes through.
func (r *RedisSyncedReservations) FindReservationByID(ctx context.Context, id string) (*repository.SeatReservation, error) {
	return r.inner.FindReservationByID(ctx, id)
}

// AutoAssignAndCreate marks the chosen seats reserved in Redis, as
// AtomicReserveAndCreate does for seats the buyer chose.
func (r *RedisSyncedReservations) AutoAssignAndCreate(ctx context.Context, res *repository.SeatReservation, ticketBasePrice string, maxPerUser int, choose repository.SeatChooser) error {
	if err := r.inner.AutoAssignAndCreate(ctx, res, ticketBasePrice, maxPerUser, choose); err != nil {
		return err
	}
	r.mgr.markReserved(ctx, res.PlanID, res.ID, itemSeatIDs(res), res.ExpiresAt)
	return nil
}

// AtomicReserveAndCreate marks the seats reserved in Redis until the
// reservation expires, so lapsed reservations become free lazily, like holds.
func (r *RedisSyncedReservations) AtomicReserveAndCreate(ctx context.Context, seatIDs []string, res *repository.SeatReservation, ticketBasePrice string, maxPerUser int) error {
	if err := r.inner.AtomicReserveAndCreate(ctx, seatIDs, res, ticketBasePrice, maxPerUser); err != nil {
		return err
	}
	r.mgr.markReserved(ctx, res.PlanID, res.ID, seatIDs, res.ExpiresAt)
	return nil
}

// ReleaseReservation frees the seats in Redis, but only when this call is the
// one that moved the reservation out of RESERVED. A redelivered release must
// not wipe a newer hold on the same seats.
func (r *RedisSyncedReservations) ReleaseReservation(ctx context.Context, reservationID, reason string) error {
	before, findErr := r.FindReservationByID(ctx, reservationID)
	if err := r.inner.ReleaseReservation(ctx, reservationID, reason); err != nil {
		return err
	}
	if findErr == nil && before.Status == repository.ReservationStatusReserved {
		r.mgr.setSeatState(ctx, before.PlanID, itemSeatIDs(before), redisStateAvailable)
	}
	return nil
}

// FinalizeReservation marks the seats sold in Redis.
func (r *RedisSyncedReservations) FinalizeReservation(ctx context.Context, reservationID, orderID string) error {
	if err := r.inner.FinalizeReservation(ctx, reservationID, orderID); err != nil {
		return err
	}
	res, err := r.FindReservationByID(ctx, reservationID)
	if err != nil {
		r.mgr.log.Warn("could not load finalized reservation to sync redis", zap.Error(err),
			zap.String("reservationId", reservationID))
		return nil
	}
	// Already returned again: the return has written the seats' state.
	if res.Status != repository.ReservationStatusSold {
		return nil
	}
	r.mgr.markSold(ctx, res.PlanID, res.ID, res.UserID, itemSeatIDs(res))
	return nil
}

// ReturnOrderPlaces also frees the returned seats in Redis.
func (r *RedisSyncedReservations) ReturnOrderPlaces(ctx context.Context, n repository.PassRevocation, _ repository.SeatMirror) (repository.ReturnOutcome, error) {
	return r.inner.ReturnOrderPlaces(ctx, n, r.mirror())
}

// FinishOrderReturns also repeats the Redis writes of recent returns.
func (r *RedisSyncedReservations) FinishOrderReturns(ctx context.Context, settle time.Duration, _ repository.SeatMirror) error {
	return r.inner.FinishOrderReturns(ctx, settle, r.mirror())
}

func (r *RedisSyncedReservations) mirror() repository.SeatMirror {
	if r.mgr.redis == nil {
		return nil
	}
	return r.mgr.mirrorReturned
}

func itemSeatIDs(res *repository.SeatReservation) []string {
	ids := make([]string, len(res.Items))
	for i, it := range res.Items {
		ids[i] = it.SeatID
	}
	return ids
}

// markReserved sets seats to reserved, with a marker key that expires with the
// reservation. A reservation without an expiry blocks until released.
func (m *Manager) markReserved(ctx context.Context, planID, reservationID string, seatIDs []string, expiresAt *time.Time) {
	if m.redis == nil || len(seatIDs) == 0 {
		return
	}
	var ttl time.Duration
	if expiresAt != nil {
		ttl = time.Until(*expiresAt)
		if ttl <= 0 {
			// Already lapsed: leave the seats to the free-on-expiry rule.
			return
		}
	}
	meta := fmt.Sprintf(`{"reservationId":%q}`, reservationID)
	pipe := m.redis.TxPipeline()
	for _, id := range seatIDs {
		pipe.HSet(ctx, seatsHashKey(planID), id, redisStateReserved)
		pipe.Set(ctx, holdMetaKey(planID, id), meta, ttl)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		m.log.Warn("failed to mark seats reserved in redis", zap.Error(err), zap.String("planId", planID))
	}
}

// returnRecordTTL is how long Redis remembers that a reservation gave a seat
// back. It only has to outlast a write that was started before the return.
const returnRecordTTL = 24 * time.Hour

// ReturnRecordKey names the Redis hash of the seats a reservation has given
// back. Each field is a seat id and holds the state the seat had just after.
// A write that was prepared before the return checks it, in the same script
// that writes, and leaves such a seat alone.
func ReturnRecordKey(planID, reservationID string) string {
	return fmt.Sprintf("venue:{%s}:returned:%s", planID, reservationID)
}

// luaSold marks the seats of a finalized reservation sold. The write may arrive
// late, so it skips a seat the reservation has given back, and a seat that
// another buyer holds or has reserved.
//
// KEYS[1]: seatsHash, KEYS[2]: return record, KEYS[3..]: hold keys
// ARGV: reservationId, userId, the sold state, then the seat ids
var luaSold = redis.NewScript(`
for i = 4, #ARGV do
    local seatId  = ARGV[i]
    local holdKey = KEYS[i-1]
    if redis.call('HEXISTS', KEYS[2], seatId) == 0 then
        local state = redis.call('HGET', KEYS[1], seatId)
        local meta  = redis.call('GET', holdKey)
        local others = meta and (state == '1' or state == '2')
            and not string.find(meta, '"reservationId":"' .. ARGV[1] .. '"', 1, true)
            and not string.find(meta, '"userId":"' .. ARGV[2] .. '"', 1, true)
        if not others then
            redis.call('HSET', KEYS[1], seatId, ARGV[3])
            redis.call('DEL', holdKey)
        end
    end
end
return 0
`)

func (m *Manager) markSold(ctx context.Context, planID, reservationID, userID string, seatIDs []string) {
	if m.redis == nil || len(seatIDs) == 0 {
		return
	}
	keys := []string{seatsHashKey(planID), ReturnRecordKey(planID, reservationID)}
	args := []any{reservationID, userID, redisStateSold}
	for _, id := range seatIDs {
		keys = append(keys, holdMetaKey(planID, id))
		args = append(args, id)
	}
	if err := luaSold.Run(ctx, m.redis, keys, args...).Err(); err != nil {
		m.log.Warn("failed to sync sold seats to redis", zap.Error(err), zap.String("planId", planID))
	}
}

// setSeatState sets seats to a state that needs no marker key (available).
func (m *Manager) setSeatState(ctx context.Context, planID string, seatIDs []string, state string) {
	if m.redis == nil || len(seatIDs) == 0 {
		return
	}
	pipe := m.redis.TxPipeline()
	for _, id := range seatIDs {
		pipe.HSet(ctx, seatsHashKey(planID), id, state)
		pipe.Del(ctx, holdMetaKey(planID, id))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		m.log.Warn("failed to sync seat state to redis", zap.Error(err),
			zap.String("planId", planID), zap.String("state", state))
	}
}

// luaReturn records which reservation gave each seat back, then writes the
// state of the seats. A missing hash is left missing: a partial one would stop
// the reconciler from seeding it. The record is written either way, so that a
// seed read before the return cannot bring the sale back.
//
// KEYS[1]: seatsHash, then for each seat its hold key and its return record
// ARGV[1]: record lifetime in seconds, then pairs of (seatId, mode), where mode
// is the state to write, "h" or "r" for a seat another buyer now holds or has
// reserved, on which only a stale "sold" is replaced, or "s" for a seat sold
// again, which is only recorded. A live hold ('1') is never overwritten.
//
// Returns the ids of the seats that became available.
var luaReturn = redis.NewScript(`
local freed = {}
local seeded = redis.call('EXISTS', KEYS[1]) == 1
for i = 1, (#ARGV - 1) / 2 do
    local seatId  = ARGV[i*2]
    local mode    = ARGV[i*2 + 1]
    local holdKey = KEYS[i*2]
    local record  = KEYS[i*2 + 1]
    redis.call('HSET', record, seatId, mode == '4' and '4' or '0')
    redis.call('EXPIRE', record, ARGV[1])
    if seeded and mode ~= 's' then
        local state = redis.call('HGET', KEYS[1], seatId)
        if mode == 'h' or mode == 'r' then
            if state == '3' then
                redis.call('HSET', KEYS[1], seatId, mode == 'r' and '2' or '0')
            end
        elseif state ~= '1' then
            redis.call('HSET', KEYS[1], seatId, mode)
            redis.call('DEL', holdKey)
            if mode == '0' and state ~= '0' then
                freed[#freed+1] = seatId
            end
        end
    end
end
return freed
`)

// mirrorReturned implements repository.SeatMirror.
func (m *Manager) mirrorReturned(ctx context.Context, planID string, seats []repository.ReturnedSeat) error {
	if len(seats) == 0 {
		return nil
	}
	keys := []string{seatsHashKey(planID)}
	args := []any{int(returnRecordTTL.Seconds())}
	for _, seat := range seats {
		var mode string
		switch seat.Status {
		case repository.SeatStatusAvailable:
			mode = redisStateAvailable
		case repository.SeatStatusBlocked:
			mode = redisStateBlocked
		case repository.SeatStatusHeld:
			mode = "h"
		case repository.SeatStatusReserved:
			mode = "r"
		default: // sold again: the new sale owns the seat
			mode = "s"
		}
		keys = append(keys, holdMetaKey(planID, seat.ID), ReturnRecordKey(planID, seat.ReservationID))
		args = append(args, seat.ID, mode)
	}
	freed, err := luaReturn.Run(ctx, m.redis, keys, args...).StringSlice()
	if err != nil {
		return err
	}
	if len(freed) > 0 {
		m.publishChange(ctx, planID, "release", freed)
	}
	return nil
}
