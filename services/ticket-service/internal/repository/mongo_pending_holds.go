package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.uber.org/zap"
)

// DefaultPendingHoldRetryAfter is how old a pending hold must be before the
// reconciler tries to resolve it. It is a politeness delay only: resolving a hold
// that is still in flight is safe (see resolvePendingHold), it just turns that
// create into a spurious failure, so the delay is set well above the normal
// duration of a create.
const DefaultPendingHoldRetryAfter = 2 * time.Minute

// postIncrementTimeout bounds the follow-up writes of a create.
const postIncrementTimeout = 30 * time.Second

// pendingHold is one element of the ticket document's pendingHolds array. It is
// written in the SAME atomic update that increments `reserved`, so the counter
// can never be ahead of the entries by more than a crash-free window of zero:
// every unit of `reserved` added by this code path is described by an entry
// until that entry is settled.
//
// ID is a per-attempt token, not the reservation ID, so two attempts that reuse a
// reservation ID (idempotent retries) never share an entry.
type pendingHold struct {
	ID            string    `bson:"_id"`
	ReservationID string    `bson:"reservationId"`
	UserID        string    `bson:"userId"`
	Quantity      int       `bson:"quantity"`
	At            time.Time `bson:"at"`
}

func newPendingHold(token string, res *TicketReservation, at time.Time) pendingHold {
	return pendingHold{ID: token, ReservationID: res.ID, UserID: res.UserID, Quantity: res.Quantity, At: at}
}

// definiteWriteFailure reports whether err proves the server did NOT apply the
// write (duplicate key or another server-side rejection). Network
// errors, timeouts and cancellations are ambiguous: the insert may still land.
func definiteWriteFailure(err error) bool {
	if mongo.IsNetworkError(err) || mongo.IsTimeout(err) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if mongo.IsDuplicateKeyError(err) {
		return true
	}
	var we mongo.WriteException
	return errors.As(err, &we) && len(we.WriteErrors) > 0 && we.WriteConcernError == nil
}

// settlePendingHold removes the pending entry `token` from the ticket and, when
// giveBack is true, lowers `reserved` by the entry's quantity in the SAME atomic
// update. The filter requires the entry to still be present, so the units are
// given back at most once however many callers (the creator's own compensation,
// replicas, repeated recovery) reach this point, and a late caller is a no-op.
// It reports whether this call was the one that settled the entry.
func (r *MongoTicketRepository) settlePendingHold(ctx context.Context, ticketID string, h pendingHold, giveBack bool) (bool, error) {
	update := bson.M{"$pull": bson.M{"pendingHolds": bson.M{"_id": h.ID}}}
	if giveBack {
		update["$inc"] = bson.M{"reserved": -h.Quantity, "version": 1}
		update["$set"] = bson.M{"updatedAt": time.Now().UTC()}
	}
	res, err := r.collection.UpdateOne(ctx, bson.M{
		"_id":          ticketID,
		"pendingHolds": bson.M{"$elemMatch": bson.M{"_id": h.ID, "quantity": h.Quantity}},
	}, update)
	if err != nil {
		return false, err
	}
	return res.MatchedCount > 0, nil
}

// holdOutcome is what resolvePendingHold learned about the create attempt that
// recorded a pending hold, independent of whether settling the entry worked.
type holdOutcome int

const (
	// holdUnknown: the ledger could not be read or fenced, so the attempt may
	// still have committed or may still commit.
	holdUnknown holdOutcome = iota
	// holdAborted: the attempt never produced a row and now never can.
	holdAborted
	// holdCommitted: the attempt's own ledger row exists (Status is its status).
	holdCommitted
)

// holdResolution is the result of resolvePendingHold. Settled reports whether
// this call removed the entry; it can be false while the outcome is known.
type holdResolution struct {
	Outcome holdOutcome
	Status  ReservationStatus
	Settled bool
}

// resolvePendingHold decides, without relying on time or on knowing whether the
// creator is alive, whether pending hold h became a real reservation, and
// settles it accordingly.
//
// It first tries to insert a terminal ledger row under the hold's reservation
// ID, marked with the hold's token. The ledger's unique _id makes this a fence:
//   - If the insert succeeds, the creator's own ledger insert can no longer
//     succeed (it would hit the duplicate _id), so the hold can never become
//     real and its units are returned.
//   - If it hits a duplicate, the row that holds the ID is read: if it carries
//     this hold's token the hold is real (the creator's insert landed) and only
//     the entry is removed; any other row means this attempt never produced a
//     row and never can, so the units are returned.
//
// Every outcome ends in settlePendingHold, which is at-most-once, so racing
// resolvers, a creator finishing late, or a crash between the two steps
// (the marker row records that units still have to be returned) all converge.
func (r *MongoTicketRepository) resolvePendingHold(ctx context.Context, ticketID string, h pendingHold) (holdResolution, error) {
	outcome, status, err := r.fenceHold(ctx, ticketID, h)
	switch outcome {
	case holdAborted:
		settled, settleErr := r.settlePendingHold(ctx, ticketID, h, true)
		return holdResolution{Outcome: holdAborted, Settled: settled}, settleErr
	case holdCommitted:
		settled, settleErr := r.settlePendingHold(ctx, ticketID, h, false)
		return holdResolution{Outcome: holdCommitted, Status: status, Settled: settled}, settleErr
	}
	return holdResolution{Outcome: holdUnknown}, err
}

// fenceHold is the ledger fence shared by pending-hold recovery and buyer-count
// recovery. It tries to insert a terminal row under the hold's reservation ID
// marked with the hold's token; the unique _id decides whether the attempt can
// still commit (see resolvePendingHold). It changes nothing on the ticket.
func (r *MongoTicketRepository) fenceHold(ctx context.Context, ticketID string, h pendingHold) (holdOutcome, ReservationStatus, error) {
	now := time.Now().UTC()
	marker := &TicketReservation{
		ID: h.ReservationID, TicketID: ticketID, UserID: h.UserID, Quantity: h.Quantity,
		Status: ReservationStatusReleased, AbortToken: h.ID, CreatedAt: now, UpdatedAt: now,
	}
	_, insErr := r.reservations.InsertOne(ctx, marker)
	switch {
	case insErr == nil:
		return holdAborted, "", nil
	case mongo.IsDuplicateKeyError(insErr):
		var row TicketReservation
		if err := r.reservations.FindOne(ctx, bson.M{"_id": h.ReservationID}).Decode(&row); err != nil {
			// Not knowing who owns the row: leave the entry for a later pass.
			return holdUnknown, "", fmt.Errorf("read reservation holding id: %w", err)
		}
		if row.HoldToken == h.ID {
			return holdCommitted, row.Status, nil
		}
		return holdAborted, "", nil
	default:
		return holdUnknown, "", fmt.Errorf("insert abort marker: %w", insErr)
	}
}

// RecoverPendingHolds resolves pending holds older than retryAfter on every
// ticket. It returns how many were settled by this call. Safety does not depend
// on retryAfter or on any clock; see resolvePendingHold.
func (r *MongoTicketRepository) RecoverPendingHolds(ctx context.Context, retryAfter time.Duration) (int, error) {
	if retryAfter <= 0 {
		retryAfter = DefaultPendingHoldRetryAfter
	}
	cutoff := time.Now().UTC().Add(-retryAfter)

	cur, err := r.collection.Find(ctx, bson.M{
		"pendingHolds": bson.M{"$elemMatch": bson.M{"at": bson.M{"$lt": cutoff}}},
	})
	if err != nil {
		return 0, fmt.Errorf("recover pending holds: list tickets: %w", err)
	}
	var docs []struct {
		ID           string        `bson:"_id"`
		PendingHolds []pendingHold `bson:"pendingHolds"`
	}
	if err := cur.All(ctx, &docs); err != nil {
		return 0, fmt.Errorf("recover pending holds: decode: %w", err)
	}

	settled := 0
	var firstErr error
	for _, d := range docs {
		for _, h := range d.PendingHolds {
			if !h.At.Before(cutoff) {
				continue
			}
			res, err := r.resolvePendingHold(ctx, d.ID, h)
			if err != nil {
				r.log.Error("resolve pending hold failed",
					zap.String("ticketId", d.ID), zap.String("reservationId", h.ReservationID), zap.Error(err))
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if res.Settled {
				settled++
			}
		}
	}
	return settled, firstErr
}
