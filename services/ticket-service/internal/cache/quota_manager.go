package cache

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// Key layout. Every key of a ticket carries the ticket in a hash tag, so the
// scripts below touch one Cluster slot. Ticket and user IDs are escaped with
// url.QueryEscape before they enter a key, so no ID can contain a separator
// and two different (ticket, user) pairs can never name the same key. Nothing
// ever parses an ID back out of a key.
//
//	ticket-service:{T}:available        STRING int  quota - reserved - sold
//	ticket-service:{T}:holds            HASH        holdToken -> "<qty>:<len(user)>:<user><reservationId>"
//	ticket-service:{T}:hold-index       ZSET        holdToken scored by the time it is next due for a check (ms)
//	ticket-service:{T}:buyer-held:{U}   STRING int  sum of this buyer's entries in holds
//
// One entry in holds exists per create attempt (the holdToken), and buyer-held
// is changed only by the scripts that add or remove an entry, in the same step.
// Removing an entry is by token and happens at most once, so a release that
// runs twice, late, or after recovery cannot lower anyone else's units.
// The keys carry live inventory state and have no TTL.
//
// The older per-buyer integer key (ticket-service:{T}:user-reserved:{U}) is no
// longer read or written; see docs/plan/quota-reservation-design.md.

func tag(id string) string { return url.QueryEscape(id) }

func availableKey(ticketID string) string {
	return fmt.Sprintf("ticket-service:{%s}:available", tag(ticketID))
}

func holdsKey(ticketID string) string {
	return fmt.Sprintf("ticket-service:{%s}:holds", tag(ticketID))
}

func holdIndexKey(ticketID string) string {
	return fmt.Sprintf("ticket-service:{%s}:hold-index", tag(ticketID))
}

func buyerHeldKey(ticketID, userID string) string {
	return fmt.Sprintf("ticket-service:{%s}:buyer-held:%s", tag(ticketID), tag(userID))
}

// Hold identifies one create attempt's claim on a ticket: the units it debited
// from Redis and the buyer they count against. Token is unique per attempt.
type Hold struct {
	Token         string
	TicketID      string
	UserID        string
	ReservationID string
	Quantity      int
}

func (h Hold) encode() string {
	return fmt.Sprintf("%d:%d:%s%s", h.Quantity, len(h.UserID), h.UserID, h.ReservationID)
}

func decodeHold(ticketID, token, v string) (Hold, bool) {
	a, rest, ok := strings.Cut(v, ":")
	if !ok {
		return Hold{}, false
	}
	b, rest, ok := strings.Cut(rest, ":")
	if !ok {
		return Hold{}, false
	}
	qty, err1 := strconv.Atoi(a)
	ulen, err2 := strconv.Atoi(b)
	if err1 != nil || err2 != nil || ulen < 0 || ulen > len(rest) {
		return Hold{}, false
	}
	return Hold{Token: token, TicketID: ticketID, UserID: rest[:ulen], ReservationID: rest[ulen:], Quantity: qty}, true
}

// Sentinel errors returned by the Lua scripts.
var (
	// ErrQuotaInsufficient is returned when the requested quantity exceeds available inventory.
	ErrQuotaInsufficient = errors.New("redis quota: insufficient availability")
	// ErrUserLimitExceeded is returned when the per-user cap would be breached.
	ErrUserLimitExceeded = errors.New("redis quota: per-user limit exceeded")
	// ErrKeyNotInitialised is returned when the availability key does not exist.
	// The caller should re-seed Redis from the durable store and retry.
	ErrKeyNotInitialised = errors.New("redis quota: availability key not found — reseed required")
)

// QuotaManager defines the cluster-safe Redis operations for quota management.
// All implementations must be safe for concurrent use.
type QuotaManager interface {
	// Seed sets the availability counter for a ticket. Idempotent: if the key
	// already exists the value is only updated if force is true.
	Seed(ctx context.Context, ticketID string, available int, force bool) error

	// Reserve atomically debits availability and records h as an entry of the
	// buyer's count, due for a recovery check at due. Returns ErrQuotaInsufficient or
	// ErrUserLimitExceeded on rejection and ErrKeyNotInitialised if the
	// availability key is absent (nothing is recorded then). If h.Token is
	// already recorded it succeeds without debiting again.
	Reserve(ctx context.Context, h Hold, maxPerUser int, due time.Time) error

	// Release removes h's entry from the buyer's count and, only when this call
	// removed it, returns its units to availability. It reports whether it
	// removed the entry. A missing entry (already released, recovered, or never
	// recorded) is a no-op: availability then stays as it is until the
	// reconciler recomputes it.
	Release(ctx context.Context, h Hold) (bool, error)

	// Finalize removes h's entry from the buyer's count without touching
	// availability (the units were sold, or whoever moved them in MongoDB owns
	// availability). It reports whether it removed the entry.
	Finalize(ctx context.Context, h Hold) (bool, error)

	// Available returns the current availability counter. Returns -1 and
	// ErrKeyNotInitialised if the key is absent.
	Available(ctx context.Context, ticketID string) (int, error)
}

// ---------------------------------------------------------------------------
// Redis implementation
// ---------------------------------------------------------------------------

// reserveScript KEYS: available, holds, hold-index, buyer-held.
// ARGV: token, quantity, maxPerUser, due(ms), encoded entry.
// Returns -2 (availability key absent), -1 (not enough), -3 (buyer limit),
// otherwise the remaining availability (0 when the token was already present).
var reserveScript = redis.NewScript(`
if redis.call('HEXISTS', KEYS[2], ARGV[1]) == 1 then
  return 0
end
local avail = redis.call('GET', KEYS[1])
if avail == false then
  return -2
end
avail = tonumber(avail)
local qty = tonumber(ARGV[2])
if avail < qty then
  return -1
end
local held = tonumber(redis.call('GET', KEYS[4]) or 0)
if held + qty > tonumber(ARGV[3]) then
  return -3
end
redis.call('DECRBY', KEYS[1], qty)
redis.call('INCRBY', KEYS[4], qty)
redis.call('HSET', KEYS[2], ARGV[1], ARGV[5])
redis.call('ZADD', KEYS[3], ARGV[4], ARGV[1])
return avail - qty
`)

// removeHoldScript KEYS: available, holds, hold-index, buyer-held.
// ARGV: token, user id, credit ("1" returns the units to availability).
// It removes the entry only if it exists and belongs to that user, and does the
// count and the credit in the same step, so it takes effect at most once.
var removeHoldScript = redis.NewScript(`
local v = redis.call('HGET', KEYS[2], ARGV[1])
if v == false then return 0 end
local q, ulen, rest = string.match(v, '^(%d+):(%d+):(.*)$')
if q == nil then return 0 end
if string.sub(rest, 1, tonumber(ulen)) ~= ARGV[2] then return 0 end
q = tonumber(q)
redis.call('HDEL', KEYS[2], ARGV[1])
redis.call('ZREM', KEYS[3], ARGV[1])
local held = tonumber(redis.call('GET', KEYS[4]) or 0) - q
if held > 0 then
  redis.call('SET', KEYS[4], held)
else
  redis.call('DEL', KEYS[4])
end
if ARGV[3] == '1' and redis.call('EXISTS', KEYS[1]) == 1 then
  redis.call('INCRBY', KEYS[1], q)
end
return 1
`)

// deferHoldScript KEYS: holds, hold-index. ARGV: token, due(ms).
// Moves a still-present entry's next check; never adds one.
var deferHoldScript = redis.NewScript(`
if redis.call('HEXISTS', KEYS[1], ARGV[1]) == 1 then
  redis.call('ZADD', KEYS[2], 'XX', ARGV[2], ARGV[1])
  return 1
end
return 0
`)

// RedisQuotaManager is the production Redis implementation of QuotaManager.
type RedisQuotaManager struct {
	client *redis.Client
}

// NewRedisQuotaManager creates a new RedisQuotaManager.
func NewRedisQuotaManager(client *redis.Client) *RedisQuotaManager {
	return &RedisQuotaManager{client: client}
}

// Seed sets the availability counter for a ticket.
// If force is false and the key already exists the call is a no-op.
func (m *RedisQuotaManager) Seed(ctx context.Context, ticketID string, available int, force bool) error {
	key := availableKey(ticketID)
	if force {
		return m.client.Set(ctx, key, available, 0).Err()
	}
	// SET NX — only set if the key does not already exist.
	return m.client.SetNX(ctx, key, available, 0).Err()
}

func holdKeys(h Hold) []string {
	return []string{availableKey(h.TicketID), holdsKey(h.TicketID), holdIndexKey(h.TicketID), buyerHeldKey(h.TicketID, h.UserID)}
}

// Reserve runs the atomic reserve Lua script.
func (m *RedisQuotaManager) Reserve(ctx context.Context, h Hold, maxPerUser int, due time.Time) error {
	if h.Token == "" || h.Quantity <= 0 {
		return errors.New("redis reserve: hold needs a token and a positive quantity")
	}
	result, err := reserveScript.Run(ctx, m.client, holdKeys(h), h.Token, h.Quantity, maxPerUser, due.UnixMilli(), h.encode()).Int()
	if err != nil && !errors.Is(err, redis.Nil) {
		return fmt.Errorf("redis reserve script: %w", err)
	}
	switch result {
	case -2:
		return ErrKeyNotInitialised
	case -1:
		return ErrQuotaInsufficient
	case -3:
		return ErrUserLimitExceeded
	}
	return nil
}

func (m *RedisQuotaManager) remove(ctx context.Context, h Hold, credit string) (bool, error) {
	if h.Token == "" {
		return false, nil // a hold made without a Redis entry has nothing to remove
	}
	n, err := removeHoldScript.Run(ctx, m.client, holdKeys(h), h.Token, h.UserID, credit).Int()
	if err != nil && !errors.Is(err, redis.Nil) {
		return false, fmt.Errorf("redis remove hold script: %w", err)
	}
	return n == 1, nil
}

// Release removes the entry and returns its units to availability.
func (m *RedisQuotaManager) Release(ctx context.Context, h Hold) (bool, error) {
	return m.remove(ctx, h, "1")
}

// Finalize removes the entry and leaves availability alone.
func (m *RedisQuotaManager) Finalize(ctx context.Context, h Hold) (bool, error) {
	return m.remove(ctx, h, "0")
}

// HoldRecovery is implemented by quota managers that can list and re-schedule
// the entries recovery has to check. The no-Redis manager does not implement it.
type HoldRecovery interface {
	// DueHolds returns up to limit entries of the ticket whose check is due at now,
	// oldest due first.
	DueHolds(ctx context.Context, ticketID string, now time.Time, limit int) ([]Hold, error)
	// DeferHold moves the next check of a still-present entry to due.
	DeferHold(ctx context.Context, h Hold, due time.Time) error
}

// DueHolds lists due entries from the ticket's index.
func (m *RedisQuotaManager) DueHolds(ctx context.Context, ticketID string, now time.Time, limit int) ([]Hold, error) {
	tokens, err := m.client.ZRangeByScore(ctx, holdIndexKey(ticketID), &redis.ZRangeBy{
		Min: "-inf", Max: strconv.FormatInt(now.UnixMilli(), 10), Count: int64(limit),
	}).Result()
	if err != nil {
		return nil, fmt.Errorf("redis list due holds: %w", err)
	}
	if len(tokens) == 0 {
		return nil, nil
	}
	vals, err := m.client.HMGet(ctx, holdsKey(ticketID), tokens...).Result()
	if err != nil {
		return nil, fmt.Errorf("redis read holds: %w", err)
	}
	out := make([]Hold, 0, len(tokens))
	for i, raw := range vals {
		v, ok := raw.(string)
		if !ok {
			// Indexed but absent from holds: nothing is held; drop the index member.
			if err := m.client.ZRem(ctx, holdIndexKey(ticketID), tokens[i]).Err(); err != nil {
				return nil, fmt.Errorf("redis drop orphan index member: %w", err)
			}
			continue
		}
		h, ok := decodeHold(ticketID, tokens[i], v)
		if !ok {
			continue
		}
		out = append(out, h)
	}
	return out, nil
}

// DeferHold re-schedules an entry's next check.
func (m *RedisQuotaManager) DeferHold(ctx context.Context, h Hold, due time.Time) error {
	err := deferHoldScript.Run(ctx, m.client, []string{holdsKey(h.TicketID), holdIndexKey(h.TicketID)}, h.Token, due.UnixMilli()).Err()
	if err != nil && !errors.Is(err, redis.Nil) {
		return fmt.Errorf("redis defer hold script: %w", err)
	}
	return nil
}

// BuyerHeld returns the buyer's count: the sum of their entries.
func (m *RedisQuotaManager) BuyerHeld(ctx context.Context, ticketID, userID string) (int, error) {
	n, err := m.client.Get(ctx, buyerHeldKey(ticketID, userID)).Int()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("redis get buyer held: %w", err)
	}
	return n, nil
}

// Available returns the current availability counter for a ticket.
func (m *RedisQuotaManager) Available(ctx context.Context, ticketID string) (int, error) {
	val, err := m.client.Get(ctx, availableKey(ticketID)).Int()
	if errors.Is(err, redis.Nil) {
		return -1, ErrKeyNotInitialised
	}
	if err != nil {
		return -1, fmt.Errorf("redis get available: %w", err)
	}
	return val, nil
}
