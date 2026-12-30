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
//	ticket-service:{T}:available         STRING int  quota - reserved - sold
//	ticket-service:{T}:buyer-holds:{U}   HASH        holdToken -> "<qty>:<reservationId>"  (one hash per buyer)
//	ticket-service:{T}:hold-index        ZSET        "<len(user)>:<user><holdToken>" scored by the time it is next due for a check (ms)
//
// There is no stored sum. A buyer's count is the sum of the quantities in their
// own hash, added up by the script that checks the limit, so the count can never
// disagree with the entries behind it: losing the hash forgets those holds, and
// removing one hold by its token subtracts nothing from any other. One entry
// exists per create attempt (the holdToken). Removing an entry is by token and
// happens at most once, so a release that runs twice, late, or after recovery
// cannot lower anyone else's units.
// The index member names the buyer as well as the token, so recovery finds an
// entry without any ticket-wide hash. Reserve puts back index members of the
// buyer's entries that are missing, whether or not the attempt is accepted.
// The keys carry live inventory state and have no TTL.
//
// The older per-buyer integer key (ticket-service:{T}:user-reserved:{U}) is no
// longer read or written; see docs/plan/quota-reservation-design.md.

func tag(id string) string { return url.QueryEscape(id) }

func availableKey(ticketID string) string {
	return fmt.Sprintf("ticket-service:{%s}:available", tag(ticketID))
}

func holdIndexKey(ticketID string) string {
	return fmt.Sprintf("ticket-service:{%s}:hold-index", tag(ticketID))
}

func buyerHoldsKey(ticketID, userID string) string {
	return fmt.Sprintf("ticket-service:{%s}:buyer-holds:%s", tag(ticketID), tag(userID))
}

// memberPrefix is the part of an index member that names the buyer.
func memberPrefix(userID string) string {
	return fmt.Sprintf("%d:%s", len(userID), userID)
}

func decodeMember(m string) (userID, token string, ok bool) {
	n, rest, found := strings.Cut(m, ":")
	if !found {
		return "", "", false
	}
	ulen, err := strconv.Atoi(n)
	if err != nil || ulen < 0 || ulen >= len(rest) {
		return "", "", false
	}
	return rest[:ulen], rest[ulen:], true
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

func (h Hold) member() string { return memberPrefix(h.UserID) + h.Token }

func (h Hold) encode() string {
	return fmt.Sprintf("%d:%s", h.Quantity, h.ReservationID)
}

func decodeEntry(v string) (qty int, reservationID string, ok bool) {
	a, rest, found := strings.Cut(v, ":")
	if !found {
		return 0, "", false
	}
	q, err := strconv.Atoi(a)
	if err != nil || q < 0 {
		return 0, "", false
	}
	return q, rest, true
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

	// Return adds quantity places a refund gave back to availability, but never
	// past ceiling, which is availability as MongoDB has it after the return:
	// whoever reseeded the counter since then has counted them already. An absent
	// key stays absent.
	Return(ctx context.Context, ticketID string, quantity, ceiling int) error

	// Available returns the current availability counter. Returns -1 and
	// ErrKeyNotInitialised if the key is absent.
	Available(ctx context.Context, ticketID string) (int, error)
}

// ---------------------------------------------------------------------------
// Redis implementation
// ---------------------------------------------------------------------------

// reserveScript KEYS: available, buyer-holds, hold-index.
// ARGV: token, quantity, maxPerUser, due(ms), encoded entry, index member prefix.
// It adds up the buyer's own entries and puts back any of their index members
// that are missing, before it decides, so a refused attempt repairs the index too.
// Returns -2 (availability key absent), -1 (not enough), -3 (buyer limit),
// otherwise the remaining availability (0 when the token was already present).
var reserveScript = redis.NewScript(`
local held = 0
local entries = redis.call('HGETALL', KEYS[2])
for i = 1, #entries, 2 do
  local q = string.match(entries[i + 1], '^(%d+):')
  held = held + (tonumber(q) or 0)
  redis.call('ZADD', KEYS[3], 'NX', ARGV[4], ARGV[6] .. entries[i])
end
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
if held + qty > tonumber(ARGV[3]) then
  return -3
end
redis.call('DECRBY', KEYS[1], qty)
redis.call('HSET', KEYS[2], ARGV[1], ARGV[5])
redis.call('ZADD', KEYS[3], ARGV[4], ARGV[6] .. ARGV[1])
return avail - qty
`)

// removeHoldScript KEYS: available, buyer-holds, hold-index.
// ARGV: token, credit ("1" returns the units to availability), index member.
// It removes the entry only if it exists in that buyer's hash, and does the
// credit in the same step, so it takes effect at most once.
var removeHoldScript = redis.NewScript(`
local v = redis.call('HGET', KEYS[2], ARGV[1])
redis.call('ZREM', KEYS[3], ARGV[3])
if v == false then return 0 end
redis.call('HDEL', KEYS[2], ARGV[1])
local q = string.match(v, '^(%d+):')
if q == nil then return 0 end
if ARGV[2] == '1' and redis.call('EXISTS', KEYS[1]) == 1 then
  redis.call('INCRBY', KEYS[1], tonumber(q))
end
return 1
`)

// returnScript KEYS: available. ARGV: quantity, ceiling.
var returnScript = redis.NewScript(`
local v = redis.call('GET', KEYS[1])
if v == false then return 0 end
local add = math.min(tonumber(ARGV[1]), tonumber(ARGV[2]) - tonumber(v))
if add <= 0 then return 0 end
redis.call('INCRBY', KEYS[1], add)
return add
`)

// deferHoldScript KEYS: buyer-holds, hold-index. ARGV: token, due(ms), index member.
// Moves a still-present entry's next check; never adds one.
var deferHoldScript = redis.NewScript(`
if redis.call('HEXISTS', KEYS[1], ARGV[1]) == 1 then
  redis.call('ZADD', KEYS[2], 'XX', ARGV[2], ARGV[3])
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
	return []string{availableKey(h.TicketID), buyerHoldsKey(h.TicketID, h.UserID), holdIndexKey(h.TicketID)}
}

// Reserve runs the atomic reserve Lua script.
func (m *RedisQuotaManager) Reserve(ctx context.Context, h Hold, maxPerUser int, due time.Time) error {
	if h.Token == "" || h.Quantity <= 0 {
		return errors.New("redis reserve: hold needs a token and a positive quantity")
	}
	result, err := reserveScript.Run(ctx, m.client, holdKeys(h), h.Token, h.Quantity, maxPerUser, due.UnixMilli(), h.encode(), memberPrefix(h.UserID)).Int()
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
	n, err := removeHoldScript.Run(ctx, m.client, holdKeys(h), h.Token, credit, h.member()).Int()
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

// Return credits returned places; see QuotaManager.
func (m *RedisQuotaManager) Return(ctx context.Context, ticketID string, quantity, ceiling int) error {
	err := returnScript.Run(ctx, m.client, []string{availableKey(ticketID)}, quantity, ceiling).Err()
	if err != nil && !errors.Is(err, redis.Nil) {
		return fmt.Errorf("redis return script: %w", err)
	}
	return nil
}

// HoldRecovery is implemented by quota managers that can list and re-schedule
// the entries recovery has to check. The no-Redis manager does not implement it.
type HoldRecovery interface {
	// DueHolds reads up to limit index members of the ticket that are due at now,
	// oldest due first. It returns the entries that still exist and how many
	// members it read, which can be more: members whose entry is already gone are
	// dropped. Callers decide whether more may be due from the number read, never
	// from the number returned.
	DueHolds(ctx context.Context, ticketID string, now time.Time, limit int) (holds []Hold, read int, err error)
	// DeferHold moves the next check of a still-present entry to due.
	DeferHold(ctx context.Context, h Hold, due time.Time) error
}

// DueHolds lists due entries from the ticket's index; see HoldRecovery. Each member names the
// buyer and the token; the quantity and reservation come from that buyer's hash.
func (m *RedisQuotaManager) DueHolds(ctx context.Context, ticketID string, now time.Time, limit int) ([]Hold, int, error) {
	members, err := m.client.ZRangeByScore(ctx, holdIndexKey(ticketID), &redis.ZRangeBy{
		Min: "-inf", Max: strconv.FormatInt(now.UnixMilli(), 10), Count: int64(limit),
	}).Result()
	if err != nil {
		return nil, 0, fmt.Errorf("redis list due holds: %w", err)
	}
	read := len(members)
	if read == 0 {
		return nil, 0, nil
	}
	type pending struct {
		member, user, token string
		cmd                 *redis.StringCmd
	}
	ps := make([]pending, 0, len(members))
	var orphans []any
	pipe := m.client.Pipeline()
	for _, mem := range members {
		u, tok, ok := decodeMember(mem)
		if !ok {
			orphans = append(orphans, mem)
			continue
		}
		ps = append(ps, pending{member: mem, user: u, token: tok, cmd: pipe.HGet(ctx, buyerHoldsKey(ticketID, u), tok)})
	}
	if len(ps) > 0 {
		if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
			return nil, read, fmt.Errorf("redis read holds: %w", err)
		}
	}
	out := make([]Hold, 0, len(ps))
	for _, p := range ps {
		v, err := p.cmd.Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return nil, read, fmt.Errorf("redis read hold: %w", err)
		}
		qty, resID, ok := decodeEntry(v)
		if err != nil || !ok {
			// Indexed but no entry (forgotten or already removed): nothing is
			// held, so drop the index member.
			orphans = append(orphans, p.member)
			continue
		}
		out = append(out, Hold{Token: p.token, TicketID: ticketID, UserID: p.user, ReservationID: resID, Quantity: qty})
	}
	if len(orphans) > 0 {
		if err := m.client.ZRem(ctx, holdIndexKey(ticketID), orphans...).Err(); err != nil {
			return nil, read, fmt.Errorf("redis drop orphan index members: %w", err)
		}
	}
	return out, read, nil
}

// DeferHold re-schedules an entry's next check.
func (m *RedisQuotaManager) DeferHold(ctx context.Context, h Hold, due time.Time) error {
	err := deferHoldScript.Run(ctx, m.client, []string{buyerHoldsKey(h.TicketID, h.UserID), holdIndexKey(h.TicketID)}, h.Token, due.UnixMilli(), h.member()).Err()
	if err != nil && !errors.Is(err, redis.Nil) {
		return fmt.Errorf("redis defer hold script: %w", err)
	}
	return nil
}

// BuyerHeld returns the buyer's count: the sum of their own entries.
func (m *RedisQuotaManager) BuyerHeld(ctx context.Context, ticketID, userID string) (int, error) {
	vals, err := m.client.HVals(ctx, buyerHoldsKey(ticketID, userID)).Result()
	if err != nil {
		return 0, fmt.Errorf("redis read buyer holds: %w", err)
	}
	n := 0
	for _, v := range vals {
		if q, _, ok := decodeEntry(v); ok {
			n += q
		}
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
