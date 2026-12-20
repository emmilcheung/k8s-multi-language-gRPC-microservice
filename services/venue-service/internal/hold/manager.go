// Package hold implements the Redis-backed seat hold hot path for venue-service.
//
// Architecture:
//
//	Redis is the hot path for hold state (low-latency reads, TTL enforcement).
//	PostgreSQL remains the durable source of truth.
//	On every successful Redis hold, the PostgreSQL seats table is also updated
//	so the two stores stay in sync.
//
// Redis key layout (all keys share hash tag {planId} → same cluster slot):
//
//	venue:{planId}:seats                  HASH  seatId → stateByte
//	venue:{planId}:hold:{seatId}          STRING hold metadata JSON (TTL = holdTtlSec)
//	venue:{planId}:user-holds:{userId}    SET   seatIds held by user (TTL = holdTtlSec)
//	venue:{planId}:changes                PUBSUB channel for SSE notifications
//	venue:{planId}:version                STRING monotonic change counter (SSE cursor)
package hold

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/acme/venue-service/internal/repository"
	"github.com/acme/venue-service/internal/sse"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

// Errors returned by the hold manager (re-exported from repository for convenience).
var (
	ErrSeatNotAvailable  = repository.ErrSeatNotAvailable
	ErrSeatNotHeldByUser = repository.ErrSeatNotHeldByUser
	ErrPlanNotActive     = errors.New("seating plan is not active")
	// ErrSeatLimitUnavailable means the plan's per-buyer limit could not be
	// looked up, so the hold is refused rather than taken without a limit.
	ErrSeatLimitUnavailable = errors.New("per-buyer seat limit is unavailable")
)

// SeatLimitFunc returns how many seats one buyer may have on the plan; 0 means
// no limit.
type SeatLimitFunc func(ctx context.Context, plan *repository.SeatingPlan) (int, error)

// HoldMetadata is stored as JSON in venue:{planId}:hold:{seatId}.
type HoldMetadata struct {
	UserID    string    `json:"userId"`
	SessionID string    `json:"sessionId"`
	HeldAt    time.Time `json:"heldAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// HoldResult is returned by HoldSeats.
type HoldResult struct {
	Held      []string  `json:"held"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// SeatEntry is a single entry in the AvailabilitySnapshot seat map.
type SeatEntry struct {
	Status    string `json:"status"`    // lowercase: "available", "held", "reserved", etc.
	SectionID string `json:"sectionId"` // section this seat belongs to
}

// AvailabilitySnapshot is the return type for GetAvailability.
//
// Version is the plan's change counter at the moment the snapshot was read. It
// is the cursor an SSE client reconnects with: every change event carries the
// version it produced, so a client that has just resynced can discard any delta
// at or below the snapshot's version instead of applying it twice.
type AvailabilitySnapshot struct {
	PlanID   string               `json:"planId"`
	SeatMap  map[string]SeatEntry `json:"seatMap"`
	Counts   map[string]int       `json:"counts"`
	Version  uint64               `json:"version"`
	CachedAt time.Time            `json:"cachedAt"`
}

// ExtendedSectionRepo extends SectionRepository with methods needed only
// by the hold Manager (listing sections and sweeping expired holds).
type ExtendedSectionRepo interface {
	repository.SectionRepository
	FindSeatsByPlan(ctx context.Context, planID string) ([]*repository.Seat, error)
	SweepExpiredHolds(ctx context.Context) (int64, error)
}

// SeatEventPublisher is an optional in-process broadcaster used when Redis is
// not available. It receives the same JSON payloads that would otherwise be
// published to Redis pub/sub.
type SeatEventPublisher interface {
	Publish(planID, payload string)
}

// Manager coordinates the Redis + PostgreSQL hold hot path.
type Manager struct {
	redis       *redis.Client
	sectionRepo ExtendedSectionRepo
	planRepo    repository.PlanRepository
	log         *zap.Logger
	holdTTL     time.Duration

	// seatLimit is set only while the per-buyer limit is enforced.
	seatLimit SeatLimitFunc

	// broadcaster is used for in-process SSE fan-out when Redis is unavailable.
	// It may be nil.
	broadcaster SeatEventPublisher

	// localVersions is the change counter used when Redis is absent. With Redis
	// the counter lives there, because the cursor only means anything if every
	// pod derives it from the same place — a reconnecting client lands on a
	// different pod than the one it left.
	localVersionsMu sync.Mutex
	localVersions   map[string]*atomic.Uint64
}

// NewManager creates a new hold Manager.
// redisClient may be nil; in that case all operations fall through to PostgreSQL only.
// holdTTL is the duration for which held seats are reserved (e.g., 600*time.Second for 10 minutes).
func NewManager(
	redisClient *redis.Client,
	sectionRepo ExtendedSectionRepo,
	planRepo repository.PlanRepository,
	holdTTL time.Duration,
	log *zap.Logger,
) *Manager {
	if holdTTL <= 0 {
		holdTTL = 600 * time.Second // default 10 minutes
	}
	return &Manager{
		redis:         redisClient,
		sectionRepo:   sectionRepo,
		planRepo:      planRepo,
		holdTTL:       holdTTL,
		log:           log,
		localVersions: make(map[string]*atomic.Uint64),
	}
}

// WithBroadcaster attaches an in-process SSE broadcaster to the Manager.
// When Redis is unavailable, changes are published directly to the broadcaster.
func (m *Manager) WithBroadcaster(b SeatEventPublisher) {
	m.broadcaster = b
}

// WithSeatLimit makes every hold respect the per-buyer limit that f returns.
func (m *Manager) WithSeatLimit(f SeatLimitFunc) {
	m.seatLimit = f
}

// ── Key helpers ───────────────────────────────────────────────────────────────

func seatsHashKey(planID string) string {
	return fmt.Sprintf("venue:{%s}:seats", planID)
}

func holdMetaKey(planID, seatID string) string {
	return fmt.Sprintf("venue:{%s}:hold:%s", planID, seatID)
}

func userHoldsKey(planID, userID string) string {
	return fmt.Sprintf("venue:{%s}:user-holds:%s", planID, userID)
}

func versionKey(planID string) string {
	return fmt.Sprintf("venue:{%s}:version", planID)
}

func changesKey(planID string) string {
	return fmt.Sprintf("venue:{%s}:changes", planID)
}

// ── Public API ────────────────────────────────────────────────────────────────

// HoldSeats attempts to hold seatIDs for userID on planID.
//
// Behaviour:
//  1. Load the plan to get holdTtlSec and validate it is active.
//  2. If Redis is available: run Lua hold script for atomic cluster-safe hold.
//  3. Mirror the hold into PostgreSQL (seats table).
//  4. If Redis is unavailable: fall through to PostgreSQL-only hold path.
//
// Returns ErrSeatNotAvailable if any seat is already held/reserved/sold.
func (m *Manager) HoldSeats(ctx context.Context, planID, userID, sessionID string, seatIDs []string) (*HoldResult, error) {
	plan, err := m.planRepo.FindByID(ctx, planID)
	if err != nil {
		return nil, err
	}
	if plan.Status != repository.PlanStatusActive {
		return nil, ErrPlanNotActive
	}
	maxPerUser := 0
	if m.seatLimit != nil {
		if maxPerUser, err = m.seatLimit(ctx, plan); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrSeatLimitUnavailable, err)
		}
	}

	ttl := m.holdTTL
	expiresAt := time.Now().UTC().Add(ttl)

	if m.redis != nil {
		if err := m.redisHold(ctx, planID, userID, sessionID, seatIDs, ttl, expiresAt); err != nil {
			if errors.Is(err, ErrSeatNotAvailable) {
				return nil, err
			}
			// Redis error — fall through to DB-only path.
			m.log.Warn("redis hold failed, falling through to DB-only hold",
				zap.Error(err), zap.String("planId", planID))
		} else {
			// Redis hold succeeded — mirror into PostgreSQL.
			if dbErr := m.sectionRepo.HoldSeats(ctx, planID, seatIDs, userID, expiresAt, maxPerUser); dbErr != nil {
				// Roll back the Redis hold so the two stores stay consistent.
				if rollbackErr := m.redisReleaseHold(ctx, planID, userID, seatIDs); rollbackErr != nil {
					m.log.Error("failed to rollback redis hold after DB error",
						zap.Error(rollbackErr), zap.String("planId", planID))
				}
				return nil, dbErr
			}
			m.publishChange(ctx, planID, "hold", seatIDs)
			return &HoldResult{Held: seatIDs, ExpiresAt: expiresAt}, nil
		}
	}

	// PostgreSQL-only hold (Redis unavailable or Redis path fell through).
	if err := m.sectionRepo.HoldSeats(ctx, planID, seatIDs, userID, expiresAt, maxPerUser); err != nil {
		return nil, err
	}
	return &HoldResult{Held: seatIDs, ExpiresAt: expiresAt}, nil
}

// ReleaseHold releases seats held by userID.
// Idempotent: releasing seats not held by the user is a no-op.
func (m *Manager) ReleaseHold(ctx context.Context, planID, userID string, seatIDs []string) error {
	if m.redis != nil {
		if err := m.redisReleaseHold(ctx, planID, userID, seatIDs); err != nil {
			m.log.Warn("redis release failed, falling through to DB-only release",
				zap.Error(err), zap.String("planId", planID))
		}
	}
	if err := m.sectionRepo.ReleaseHold(ctx, seatIDs, userID); err != nil {
		return err
	}
	m.publishChange(ctx, planID, "release", seatIDs)
	return nil
}

// GetAvailability returns the availability snapshot for a plan by merging
// live Redis state (if available) with the PostgreSQL seats table.
func (m *Manager) GetAvailability(ctx context.Context, planID string) (*AvailabilitySnapshot, error) {
	// Validate plan exists.
	if _, err := m.planRepo.FindByID(ctx, planID); err != nil {
		return nil, err
	}

	// Read the cursor before the seats, never after. A version taken afterwards
	// could include a change that landed mid-walk and is therefore already
	// missing from the map the client is about to trust; taken first, the worst
	// case is the client re-applies a delta it already has, which is harmless.
	snap := &AvailabilitySnapshot{
		PlanID:   planID,
		SeatMap:  make(map[string]SeatEntry),
		Counts:   make(map[string]int),
		Version:  m.currentVersion(ctx, planID),
		CachedAt: time.Now().UTC(),
	}

	seats, err := m.sectionRepo.FindSeatsByPlan(ctx, planID)
	if err != nil {
		return nil, err
	}

	// A seat PostgreSQL still shows HELD may have outlived its hold in Redis;
	// the sweeper only catches up later. Look those up together, not one by one.
	expired, err := m.expiredHolds(ctx, planID, seats)
	if err != nil {
		return nil, err
	}

	for _, seat := range seats {
		status := strings.ToLower(string(seat.Status))
		// Hold key gone but PostgreSQL still HELD: report AVAILABLE (lazy cleanup).
		// A seat whose lookup failed is not in the set and keeps the PostgreSQL status.
		if expired[seat.ID] {
			status = strings.ToLower(string(repository.SeatStatusAvailable))
		}
		snap.SeatMap[seat.ID] = SeatEntry{Status: status, SectionID: seat.SectionID}
		snap.Counts[status]++
	}

	return snap, nil
}

// holdCheckBatch bounds how many EXISTS commands share one pipeline, so a plan
// with many held seats neither costs a round trip per seat nor builds one
// unbounded request.
const holdCheckBatch = 1000

// expiredHolds returns the ids of seats PostgreSQL shows HELD whose hold key is
// confirmed gone from Redis. A seat is reported only on a successful reply of
// 0; without Redis, or when the reply is missing or failed, the PostgreSQL
// status stands, because freeing a seat someone may still hold is the unsafe
// direction. All keys share the plan's hash tag, so each pipeline stays on one
// cluster slot. An error is returned only when the caller's own context ended.
func (m *Manager) expiredHolds(ctx context.Context, planID string, seats []*repository.Seat) (map[string]bool, error) {
	if m.redis == nil {
		return nil, nil
	}
	var held []string
	for _, seat := range seats {
		if seat.Status == repository.SeatStatusHeld {
			held = append(held, seat.ID)
		}
	}
	expired := make(map[string]bool)
	for start := 0; start < len(held); start += holdCheckBatch {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch := held[start:min(start+holdCheckBatch, len(held))]
		pipe := m.redis.Pipeline()
		cmds := make([]*redis.IntCmd, len(batch))
		for i, id := range batch {
			cmds[i] = pipe.Exists(ctx, holdMetaKey(planID, id))
		}
		_, execErr := pipe.Exec(ctx)
		// The caller giving up is not a Redis outage: surface it rather than
		// answering with a snapshot built from replies that never arrived.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if execErr != nil {
			// Exec reports the first failed command. A server reply error (for
			// example NOPERM on one key) leaves the other replies valid, so those
			// stay usable. Any other error is a transport failure, and go-redis
			// may then leave unread commands looking successful with a zero
			// result, which would read as "key gone"; trust none of them.
			var replyErr redis.Error
			if !errors.As(execErr, &replyErr) {
				continue
			}
		}
		for i, cmd := range cmds {
			if cmd.Err() == nil && cmd.Val() == 0 {
				expired[batch[i]] = true
			}
		}
	}
	return expired, nil
}

// SweepExpiredHolds releases PostgreSQL held seats whose held_until has passed.
// Called periodically by the Sweeper goroutine.
func (m *Manager) SweepExpiredHolds(ctx context.Context) (int64, error) {
	return m.sectionRepo.SweepExpiredHolds(ctx)
}

// ── Redis Lua scripts ─────────────────────────────────────────────────────────

// luaHold atomically holds a batch of seats.
//
// KEYS[1]: seatsHash  (venue:{planId}:seats)
// ARGV[1]: userID
// ARGV[2]: sessionID
// ARGV[3]: heldAt ISO8601
// ARGV[4]: expiresAt ISO8601
// ARGV[5]: ttlSec (integer string)
// ARGV[6..N]: pairs of (seatId, holdMetaKey)
//
// Returns "ok" on success or "conflict:<seatId>" if any seat is not AVAILABLE.
//
// A held ('1') or reserved ('2') seat blocks only while its marker key exists;
// the key's TTL is the hold or reservation expiry. Once it is gone the seat is
// treated as free and PostgreSQL, the source of truth, makes the final call.
// Expiry is therefore lazy: no sweep has to run before a seat can be taken again.
// A sold ('3') seat always blocks.
var luaHold = redis.NewScript(`
local seatsHash = KEYS[1]
local userId    = ARGV[1]
local sessionId = ARGV[2]
local heldAt    = ARGV[3]
local expiresAt = ARGV[4]
local ttlSec    = tonumber(ARGV[5])
local meta = '{"userId":"' .. userId .. '","sessionId":"' .. sessionId .. '","heldAt":"' .. heldAt .. '","expiresAt":"' .. expiresAt .. '"}'

local argLen = #ARGV
local n = (argLen - 5) / 2

-- Phase 1: validate all seats are free (absent, '0', or a lapsed hold/reservation)
for i = 1, n do
    local seatId  = ARGV[5 + (i-1)*2 + 1]
    local metaKey = ARGV[5 + (i-1)*2 + 2]
    local state   = redis.call('HGET', seatsHash, seatId)
    if state ~= false and state ~= '0' then
        if state == '3' or redis.call('EXISTS', metaKey) == 1 then
            return 'conflict:' .. seatId
        end
    end
end

-- Phase 2: apply hold
for i = 1, n do
    local seatId  = ARGV[5 + (i-1)*2 + 1]
    local metaKey = ARGV[5 + (i-1)*2 + 2]
    redis.call('HSET', seatsHash, seatId, '1')
    redis.call('SET', metaKey, meta, 'EX', ttlSec)
end

return 'ok'
`)

// luaRelease atomically releases held seats back to AVAILABLE.
//
// KEYS[1]: seatsHash
// ARGV[1]: userID
// ARGV[2..N]: pairs of (seatId, holdMetaKey)
//
// Seats whose hold metadata belongs to a different user are skipped, and so are
// seats that are no longer held (reserved or sold seats are never released here).
var luaRelease = redis.NewScript(`
local seatsHash = KEYS[1]
local userId    = ARGV[1]

local argLen = #ARGV
local n = (argLen - 1) / 2

for i = 1, n do
    local seatId  = ARGV[1 + (i-1)*2 + 1]
    local metaKey = ARGV[1 + (i-1)*2 + 2]
    if redis.call('HGET', seatsHash, seatId) == '1' then
        local raw = redis.call('GET', metaKey)
        if raw ~= false then
            if string.find(raw, '"userId":"' .. userId .. '"', 1, true) then
                redis.call('HSET', seatsHash, seatId, '0')
                redis.call('DEL', metaKey)
            end
        else
            -- Hold TTL already expired — safe to mark available
            redis.call('HSET', seatsHash, seatId, '0')
        end
    end
end
return 'ok'
`)

// ── internal helpers ──────────────────────────────────────────────────────────

func (m *Manager) redisHold(
	ctx context.Context,
	planID, userID, sessionID string,
	seatIDs []string,
	ttl time.Duration,
	expiresAt time.Time,
) error {
	now := time.Now().UTC()
	heldAt := now.Format(time.RFC3339)
	expiresAtStr := expiresAt.Format(time.RFC3339)
	ttlSec := int64(ttl.Seconds())

	keys := []string{seatsHashKey(planID)}
	args := []interface{}{
		userID,
		sessionID,
		heldAt,
		expiresAtStr,
		fmt.Sprintf("%d", ttlSec),
	}
	for _, id := range seatIDs {
		args = append(args, id, holdMetaKey(planID, id))
	}

	result, err := luaHold.Run(ctx, m.redis, keys, args...).Text()
	if err != nil {
		return fmt.Errorf("redis hold script error: %w", err)
	}
	if result != "ok" {
		// result is "conflict:<seatId>"
		return ErrSeatNotAvailable
	}

	// Maintain user-holds set (advisory, non-fatal on error).
	userHolds := userHoldsKey(planID, userID)
	pipe := m.redis.Pipeline()
	for _, id := range seatIDs {
		pipe.SAdd(ctx, userHolds, id)
	}
	pipe.Expire(ctx, userHolds, ttl)
	if _, pipeErr := pipe.Exec(ctx); pipeErr != nil {
		m.log.Warn("failed to update user-holds set", zap.Error(pipeErr))
	}

	return nil
}

func (m *Manager) redisReleaseHold(ctx context.Context, planID, userID string, seatIDs []string) error {
	keys := []string{seatsHashKey(planID)}
	args := []interface{}{userID}
	for _, id := range seatIDs {
		args = append(args, id, holdMetaKey(planID, id))
	}

	result, err := luaRelease.Run(ctx, m.redis, keys, args...).Text()
	if err != nil {
		return fmt.Errorf("redis release script error: %w", err)
	}
	if result != "ok" {
		return fmt.Errorf("redis release unexpected result: %s", result)
	}

	// Remove from user-holds set (advisory).
	userHolds := userHoldsKey(planID, userID)
	pipe := m.redis.Pipeline()
	for _, id := range seatIDs {
		pipe.SRem(ctx, userHolds, id)
	}
	if _, pipeErr := pipe.Exec(ctx); pipeErr != nil {
		m.log.Warn("failed to update user-holds set on release", zap.Error(pipeErr))
	}

	return nil
}

// localCounter returns the in-process counter for planID, creating it on first
// use. Only reached when Redis is absent.
func (m *Manager) localCounter(planID string) *atomic.Uint64 {
	m.localVersionsMu.Lock()
	defer m.localVersionsMu.Unlock()

	c, ok := m.localVersions[planID]
	if !ok {
		c = &atomic.Uint64{}
		m.localVersions[planID] = c
	}
	return c
}

// nextVersion allocates the version for a change about to be published.
// Versions are per plan and strictly increasing; 0 means "no version", which is
// what a caller sees if Redis refuses the INCR.
func (m *Manager) nextVersion(ctx context.Context, planID string) uint64 {
	if m.redis == nil {
		return m.localCounter(planID).Add(1)
	}

	v, err := m.redis.Incr(ctx, versionKey(planID)).Result()
	if err != nil {
		// A change that cannot be numbered is still worth delivering — the
		// client just cannot tell whether it already has it. Better a delta the
		// client may re-apply than a seat change it never sees.
		m.log.Warn("failed to allocate change version",
			zap.Error(err), zap.String("planId", planID))
		return 0
	}
	return uint64(v)
}

// currentVersion reads the plan's change counter without advancing it. An
// unseen plan has no key yet, which reads as 0 — the correct starting cursor.
func (m *Manager) currentVersion(ctx context.Context, planID string) uint64 {
	if m.redis == nil {
		return m.localCounter(planID).Load()
	}

	v, err := m.redis.Get(ctx, versionKey(planID)).Uint64()
	if err != nil {
		if !errors.Is(err, redis.Nil) {
			m.log.Warn("failed to read change version",
				zap.Error(err), zap.String("planId", planID))
		}
		return 0
	}
	return v
}

func (m *Manager) publishChange(ctx context.Context, planID, event string, seatIDs []string) {
	payload, err := json.Marshal(map[string]interface{}{
		"event":   event,
		"seatIds": seatIDs,
		"v":       m.nextVersion(ctx, planID),
		"ts":      time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return
	}

	if m.redis != nil {
		if pubErr := m.redis.Publish(ctx, changesKey(planID), string(payload)).Err(); pubErr != nil {
			m.log.Warn("failed to publish seat change", zap.Error(pubErr), zap.String("planId", planID))
		}
		// Redis pub/sub takes care of delivering to SSE subscribers.
		return
	}

	// No Redis — publish directly to the in-process broadcaster if attached.
	if m.broadcaster != nil {
		m.broadcaster.Publish(planID, sse.FormatChange(payload))
	}
}
