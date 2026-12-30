// Package reconciler provides a background worker that corrects Redis quota
// drift versus MongoDB on a periodic schedule.
//
// On each tick the reconciler performs three operations:
//  1. Expire stale RESERVED reservations whose expiresAt has passed.
//  2. Reseed lost Redis availability keys for GA tickets where the key is absent.
//  3. Force-correct Redis availability keys whose value differs from the
//     authoritative MongoDB value (quota - reserved - sold).
//
// After availability has been recomputed for every ticket, the entries behind
// the per-buyer Redis counts are checked against the reservation ledger (see
// MongoTicketRepository.RecoverBuyerHolds). That recovery never changes
// availability, so it does not have to run first, and the time it takes cannot
// make the MongoDB values used for availability old.
//
// A pass only runs on the replica holding the leader lease (one interval, not
// released after a pass). A tick just before it expires finds it held, so
// passes can be two intervals apart, and a crashed leader's pass waits for the
// lease; a stranded entry is therefore removed within one interval plus 2
// minutes normally and within two intervals plus 2 minutes after a missed tick
// or a change of leader. A ticket needing k turns of 1,000 reads while every
// ticket stays busy adds k·max(1, floor((N-2)/9)+1) passes for N tickets. This
// assumes the position is read and written successfully, passes do not overlap
// and the ticket order is stable; overlapping leaders can overwrite the position
// and a cancellation during the write may still leave it applied (see the
// design document, section 5.4, for the derivation and its assumptions).
package reconciler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/acme/ticket-service/internal/cache"
	"github.com/acme/ticket-service/internal/repository"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

const (
	// DefaultInterval is the default reconciliation cadence.
	DefaultInterval = 5 * time.Minute

	// pageSize is the number of tickets fetched per FindAll page.
	pageSize = 50

	// leaderLockKey is the Redis key every ticket-service replica contends for
	// before running a reconciliation pass.
	leaderLockKey = "ticket-service:reconciler:leader"

	// holdResumeKey holds the ticket at which the next pass resumes buyer-entry
	// recovery. It is in Redis, not in the process, because a different replica
	// may lead the next pass.
	holdResumeKey = "ticket-service:reconciler:hold-resume"
	holdResumeTTL = 24 * time.Hour

	// endResumeKey holds the last ticket whose pending ends the previous pass
	// looked at, for the same reason.
	endResumeKey = "ticket-service:reconciler:end-resume"
)

// releaseLeaderScript deletes the leader lock only if it still holds our token,
// so a pod whose lock already expired cannot delete its successor's lock. Same
// compare-and-delete pattern as cache/swr_cache.go's releaseLockScript.
var releaseLeaderScript = redis.NewScript(
	`if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("DEL", KEYS[1]) else return 0 end`)

// ReservationExpirer is implemented by any type that can sweep stale RESERVED
// reservations. MongoTicketRepository satisfies this interface via its
// SweepExpiredReservations method.
type ReservationExpirer interface {
	SweepExpiredReservations(ctx context.Context) (int, error)
}

// PendingHoldRecoverer is optionally implemented by the sweeper. It settles
// holds whose reserved-counter increment was never matched by a ledger row nor
// compensated (a failed compensation), returning their units.
type PendingHoldRecoverer interface {
	RecoverPendingHolds(ctx context.Context, retryAfter time.Duration) (int, error)
}

// BuyerHoldRecoverer checks a ticket's due per-buyer Redis entries against the
// reservation ledger and removes the ones whose reservation can no longer be
// active. MongoTicketRepository implements it.
type BuyerHoldRecoverer interface {
	RecoverBuyerHolds(ctx context.Context, ticketID string, limit int) (repository.BuyerHoldStats, error)
}

// PendingEndRecoverer settles reservation ends whose counter update was lost
// (see MongoTicketRepository.RecoverPendingEnds). It looks at a bounded number
// of tickets after the given id and returns the id to continue from.
type PendingEndRecoverer interface {
	RecoverPendingEnds(ctx context.Context, after string, tickets int, retryAfter time.Duration) (string, int, error)
}

const (
	// holdBatch is how many entries one check call examines; their ledger rows
	// are read with one query.
	holdBatch = 200
	// holdsPerTicket caps the entries examined per ticket in one pass.
	holdsPerTicket = 1000
	// holdsPerPass caps the entries examined in one pass over all tickets.
	holdsPerPass = 10000
)

// PassReturnRecoverer returns the places of refunded orders that could not be
// returned when their notice or their sale arrived.
type PassReturnRecoverer interface {
	RecoverPassReturns(ctx context.Context) (int, error)
}

// Reconciler is a background worker that corrects Redis quota drift.
type Reconciler struct {
	repo     repository.TicketRepository
	sweeper  ReservationExpirer
	quota    cache.QuotaManager
	redis    *redis.Client
	interval time.Duration
	log      *zap.Logger

	// holdResume is the in-process fallback for holdResumeKey (no Redis client,
	// or Redis unreachable): the ticket at which the next pass resumes
	// buyer-entry recovery after a pass ran out of budget, so tickets behind the
	// ones with many entries are reached in later passes. Empty means start from
	// the top.
	holdResume string
	// endResume is the same fallback for endResumeKey.
	endResume string
}

// New creates a new Reconciler. interval must be > 0; if zero the
// DefaultInterval is used.
func New(
	repo repository.TicketRepository,
	sweeper ReservationExpirer,
	quota cache.QuotaManager,
	redisClient *redis.Client,
	interval time.Duration,
	log *zap.Logger,
) *Reconciler {
	if interval <= 0 {
		interval = DefaultInterval
	}
	return &Reconciler{
		repo:     repo,
		sweeper:  sweeper,
		quota:    quota,
		redis:    redisClient,
		interval: interval,
		log:      log,
	}
}

// Start blocks until ctx is cancelled, running a full reconciliation pass on
// each tick. The first pass runs after one interval (not immediately) so that
// the service has time to warm up.
func (r *Reconciler) Start(ctx context.Context) {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	r.log.Info("quota reconciler started", zap.Duration("interval", r.interval))
	for {
		select {
		case <-ctx.Done():
			r.log.Info("quota reconciler stopped")
			return
		case <-ticker.C:
			if err := r.runIfLeader(ctx); err != nil {
				r.log.Error("quota reconciler run failed", zap.Error(err))
			}
		}
	}
}

// runIfLeader runs one reconciliation pass, but only on the replica that wins
// the Redis leader lock for this tick.
//
// The lock TTL equals the reconciliation interval and the lock is deliberately
// NOT released after a successful pass. Releasing it would let the next
// replica's ticker -- which fires at a different offset -- immediately start a
// second, redundant pass inside the same interval, which is the duplicated work
// this lock exists to prevent. On a failed pass the lock IS released, so another
// replica retries at its next tick rather than waiting out the TTL. If the
// leader crashes mid-pass the TTL expires and another replica takes over.
func (r *Reconciler) runIfLeader(ctx context.Context) error {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Errorf("reconciler: generate leader token: %w", err)
	}
	token := hex.EncodeToString(buf)

	acquired, err := r.redis.SetNX(ctx, leaderLockKey, token, r.interval).Result()
	if err != nil {
		return fmt.Errorf("reconciler: acquire leader lock: %w", err)
	}
	if !acquired {
		r.log.Debug("reconciler: another replica holds the leader lock this tick")
		return nil
	}

	if runErr := r.Run(ctx); runErr != nil {
		if relErr := releaseLeaderScript.Run(ctx, r.redis, []string{leaderLockKey}, token).Err(); relErr != nil {
			r.log.Warn("reconciler: release leader lock after failed pass", zap.Error(relErr))
		}
		return runErr
	}
	return nil
}

// RunIfLeader is the exported entry point for tests; Start uses runIfLeader.
func (r *Reconciler) RunIfLeader(ctx context.Context) error { return r.runIfLeader(ctx) }

// Run executes one full reconciliation pass. It is exported so tests can call
// it directly without the ticker overhead.
//
// The three phases are:
//  1. Sweep expired RESERVED reservations.
//  2. Reseed missing Redis availability keys (force=false).
//  3. Force-correct Redis availability keys that differ from MongoDB truth.
func (r *Reconciler) Run(ctx context.Context) error {
	// ── Phase 1: expire stale reservations ────────────────────────────────────
	expired, sweepErr := r.sweeper.SweepExpiredReservations(ctx)
	if sweepErr != nil {
		r.log.Error("reconciler: sweep expired reservations failed", zap.Error(sweepErr))
		// Non-fatal: continue to quota correction phases.
	} else {
		r.log.Info("reconciler: swept expired reservations", zap.Int("count", expired))
	}

	// Give back units leaked by a failed compensation BEFORE availability is
	// recomputed below, so Redis follows the repaired counter in the same pass.
	if rep, ok := r.sweeper.(PendingHoldRecoverer); ok {
		if n, repErr := rep.RecoverPendingHolds(ctx, repository.DefaultPendingHoldRetryAfter); repErr != nil {
			r.log.Error("reconciler: recover pending holds failed", zap.Error(repErr))
		} else if n > 0 {
			r.log.Warn("reconciler: settled pending holds", zap.Int("holds", n))
		}
	}

	// Apply the counter changes of reservations that ended without their ticket
	// update, for the same reason: before availability is recomputed. Whatever
	// this bounded pass leaves keeps `reserved` too high, so availability stays
	// too low, never too high.
	if rec, ok := r.sweeper.(PendingEndRecoverer); ok {
		r.recoverPendingEnds(ctx, rec)
	}

	// After the ends, so a sale that was just counted can be returned.
	if rec, ok := r.sweeper.(PassReturnRecoverer); ok {
		recoverPassReturns(ctx, rec, r.log)
	}

	// ── Phase 2 & 3: paginate tickets and reconcile Redis ─────────────────────
	// Availability is recomputed first and without any slow work in between, so
	// the MongoDB values written to Redis are as fresh as they always were.
	// Buyer-entry recovery never changes availability, so it runs afterwards.
	var gaTickets []string
	var cursor string
	for {
		page, err := r.repo.FindAll(ctx, repository.PaginationParams{
			After: cursor,
			Limit: pageSize,
		})
		if err != nil {
			return fmt.Errorf("reconciler: list tickets: %w", err)
		}

		for _, t := range page {
			// Seated tickets bypass the GA quota path; skip them entirely.
			if t.SeatingPlanID != "" {
				continue
			}
			gaTickets = append(gaTickets, t.ID)
			available := t.Quota - t.Reserved - t.Sold
			r.reconcileTicket(ctx, t.ID, available)
		}

		if len(page) < pageSize {
			// Last page — no more tickets.
			break
		}
		last := page[len(page)-1]
		cursor = repository.EncodeCursor(last.CreatedAt, last.ID)
	}

	// ── Phase 4: check the per-buyer entries against the ledger ───────────────
	if holds, ok := r.sweeper.(BuyerHoldRecoverer); ok {
		r.recoverAllBuyerHolds(ctx, holds, gaTickets)
	}
	return nil
}

// recoverPendingEnds runs one bounded step of pending-end recovery, continuing
// where the previous pass (on any replica) stopped.
func (r *Reconciler) recoverPendingEnds(ctx context.Context, rec PendingEndRecoverer) {
	after := r.loadResume(ctx, endResumeKey, r.endResume)
	next, n, err := rec.RecoverPendingEnds(ctx, after, 0, repository.DefaultPendingHoldRetryAfter)
	if err != nil {
		r.log.Error("reconciler: recover pending ends failed", zap.Error(err))
	}
	if n > 0 {
		r.log.Warn("reconciler: settled pending reservation ends", zap.Int("ends", n))
	}
	if ctx.Err() != nil {
		return // keep the position this pass started from
	}
	r.endResume = next
	r.saveResume(ctx, endResumeKey, next)
}

// recoverAllBuyerHolds checks due entries ticket by ticket within the pass
// budget. It starts at the ticket where the previous pass stopped (or at the
// first ticket if that one no longer exists). A pass stops either because the
// budget ran out before a ticket was reached (that ticket is next), or inside a
// ticket the budget cut short while it may still have due entries (that same
// ticket is next, with a full allowance). A ticket that used its whole
// allowance does not hold the position, so one busy ticket cannot starve the
// others. The position is written only once the pass's outcome is known: a pass
// interrupted by cancellation leaves the position it started from.
func (r *Reconciler) recoverAllBuyerHolds(ctx context.Context, holds BuyerHoldRecoverer, tickets []string) {
	if len(tickets) == 0 {
		return
	}
	resume := r.loadHoldResume(ctx)
	start := 0
	for i, id := range tickets {
		if id == resume {
			start = i
			break
		}
	}
	budget := holdsPerPass
	for n := 0; n < len(tickets); n++ {
		if ctx.Err() != nil {
			return
		}
		id := tickets[(start+n)%len(tickets)]
		if budget <= 0 {
			r.storeHoldResume(ctx, id)
			return
		}
		used, cut := r.recoverBuyerHolds(ctx, holds, id, budget)
		budget -= used
		if ctx.Err() != nil {
			return
		}
		if cut {
			r.storeHoldResume(ctx, id)
			return
		}
	}
	r.storeHoldResume(ctx, "")
}

// loadHoldResume returns the ticket the previous pass stopped at, wherever that
// pass ran. Empty if there is none or it cannot be read.
func (r *Reconciler) loadHoldResume(ctx context.Context) string {
	return r.loadResume(ctx, holdResumeKey, r.holdResume)
}

func (r *Reconciler) loadResume(ctx context.Context, key, local string) string {
	if r.redis == nil {
		return local
	}
	id, err := r.redis.Get(ctx, key).Result()
	if err != nil {
		if !errors.Is(err, redis.Nil) {
			r.log.Warn("reconciler: read resume position", zap.String("key", key), zap.Error(err))
			return local
		}
		return ""
	}
	return id
}

// storeHoldResume records where the next pass continues ("" clears it). A failed
// write only means the next pass starts from the first ticket (or from this
// replica's own position if it leads again).
func (r *Reconciler) storeHoldResume(ctx context.Context, id string) {
	r.holdResume = id
	r.saveResume(ctx, holdResumeKey, id)
}

func (r *Reconciler) saveResume(ctx context.Context, key, id string) {
	if r.redis == nil {
		return
	}
	var err error
	if id == "" {
		err = r.redis.Del(ctx, key).Err()
	} else {
		err = r.redis.Set(ctx, key, id, holdResumeTTL).Err()
	}
	if err != nil {
		r.log.Warn("reconciler: store resume position", zap.String("key", key), zap.Error(err))
	}
}

// recoverBuyerHolds reads one ticket's due index members, up to the ticket and
// pass limits, and returns how many it read. cut is true when the pass budget,
// not the ticket's own allowance, ended the turn while the ticket may still
// have due entries. Whether to read another batch
// depends on how many members the last batch read, not on how many were still
// valid: members whose entry is already gone leave the index but may hide more
// due members behind them. Members read count against the limits, so a run of
// stale members is bounded too.
func (r *Reconciler) recoverBuyerHolds(ctx context.Context, holds BuyerHoldRecoverer, ticketID string, budget int) (used int, cut bool) {
	limit := holdsPerTicket
	if budget < limit {
		limit = budget
	}
	removed := 0
	drained := false
	for used < limit {
		batch := holdBatch
		if limit-used < batch {
			batch = limit - used
		}
		st, err := holds.RecoverBuyerHolds(ctx, ticketID, batch)
		used += st.Checked
		removed += st.Removed
		if err != nil {
			r.log.Error("reconciler: recover buyer holds failed", zap.String("ticketID", ticketID), zap.Error(err))
			drained = true // do not retry a failing ticket first next pass
			break
		}
		if st.Checked < batch {
			drained = true // fewer members than asked for were read: nothing else is due
			break
		}
	}
	if removed > 0 {
		r.log.Warn("reconciler: removed stranded per-buyer holds",
			zap.String("ticketID", ticketID), zap.Int("holds", removed))
	}
	return used, !drained && limit < holdsPerTicket
}

// reconcileTicket checks the Redis availability for a single ticket and
// reseeds or force-corrects it when needed.
func (r *Reconciler) reconcileTicket(ctx context.Context, ticketID string, available int) {
	redisAvail, err := r.quota.Available(ctx, ticketID)
	if errors.Is(err, cache.ErrKeyNotInitialised) {
		// Phase 2: key absent — reseed without overwriting any surviving key.
		if seedErr := r.quota.Seed(ctx, ticketID, available, false); seedErr != nil {
			r.log.Error("reconciler: reseed missing key failed",
				zap.String("ticketID", ticketID),
				zap.Error(seedErr),
			)
		} else {
			r.log.Info("reconciler: reseeded missing Redis key",
				zap.String("ticketID", ticketID),
				zap.Int("available", available),
			)
		}
		return
	}
	if err != nil {
		r.log.Error("reconciler: read Redis available failed",
			zap.String("ticketID", ticketID),
			zap.Error(err),
		)
		return
	}

	// Phase 3: key exists but value is wrong — force-correct it.
	if redisAvail != available {
		if seedErr := r.quota.Seed(ctx, ticketID, available, true); seedErr != nil {
			r.log.Error("reconciler: force-correct Redis key failed",
				zap.String("ticketID", ticketID),
				zap.Int("redisAvail", redisAvail),
				zap.Int("expected", available),
				zap.Error(seedErr),
			)
		} else {
			r.log.Info("reconciler: force-corrected Redis drift",
				zap.String("ticketID", ticketID),
				zap.Int("was", redisAvail),
				zap.Int("now", available),
			)
		}
	}
}
