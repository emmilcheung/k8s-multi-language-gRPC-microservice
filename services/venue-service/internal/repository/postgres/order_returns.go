package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/acme/venue-service/internal/repository"
	"github.com/jackc/pgx/v5"
)

// returnBatch bounds how many orders one recovery pass works on per step.
const returnBatch = 100

// mirrorTimeout is the context deadline of the mirror write, which runs with the
// seats locked. The Redis client does not apply it to a socket read or write.
const mirrorTimeout = 2 * time.Second

// ReturnOrderPlaces stores the revocation in its own transaction first, so a
// later failure cannot lose it. The first revocation for an order wins.
func (r *ReservationRepo) ReturnOrderPlaces(ctx context.Context, n repository.PassRevocation, mirror repository.SeatMirror) (repository.ReturnOutcome, error) {
	used := n.UsedSeatIDs
	if used == nil {
		used = []string{}
	}
	if _, err := r.pool.Exec(ctx, `
		INSERT INTO order_returns (order_id, used_quantity, used_seat_ids, used_unknown)
		VALUES ($1, $2, $3::uuid[], $4)
		ON CONFLICT (order_id) DO NOTHING`,
		n.OrderID, n.UsedQuantity, used, n.UsedUnknown); err != nil {
		return "", fmt.Errorf("store revocation: %w", err)
	}
	outcome, err := r.applyReturn(ctx, n.OrderID)
	if err == nil {
		// Mirror at once; FinishOrderReturns repeats it until it has settled.
		err = r.mirrorReturn(ctx, n.OrderID, time.Hour, mirror)
	}
	if err != nil {
		return outcome, errors.Join(repository.ErrReturnDeferred, err)
	}
	return outcome, nil
}

// FinishOrderReturns is the recovery pass. One order's failure does not stop
// the others.
func (r *ReservationRepo) FinishOrderReturns(ctx context.Context, settle time.Duration, mirror repository.SeatMirror) error {
	// A revocation waits here when it arrived before the sale was recorded, or
	// when applying it failed.
	pending, err := r.orderIDs(ctx, `
		SELECT o.order_id FROM order_returns o
		WHERE o.applied_at IS NULL AND EXISTS (
			SELECT 1 FROM seat_reservations r WHERE r.order_id = o.order_id AND r.status = 'SOLD')
		ORDER BY o.received_at LIMIT $1`)
	if err != nil {
		return err
	}
	var failed []error
	for _, id := range pending {
		if _, err := r.applyReturn(ctx, id); err != nil {
			failed = append(failed, err)
		}
	}
	unsynced, err := r.orderIDs(ctx, `
		SELECT order_id FROM order_returns
		WHERE applied_at IS NOT NULL AND seats_synced_at IS NULL
		ORDER BY applied_at LIMIT $1`)
	if err != nil {
		return errors.Join(append(failed, err)...)
	}
	for _, id := range unsynced {
		if err := r.mirrorReturn(ctx, id, settle, mirror); err != nil {
			failed = append(failed, err)
		}
	}
	return errors.Join(failed...)
}

func (r *ReservationRepo) orderIDs(ctx context.Context, query string) ([]string, error) {
	rows, err := r.pool.Query(ctx, query, returnBatch)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// applyReturn returns the places of one stored revocation in one transaction.
// It locks the record, then the reservation, then the seats in id order, which
// is the order purchases and zone edits lock seats in.
func (r *ReservationRepo) applyReturn(ctx context.Context, orderID string) (repository.ReturnOutcome, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	n := repository.PassRevocation{OrderID: orderID}
	var applied *string
	if err := tx.QueryRow(ctx, `
		SELECT used_quantity, used_seat_ids::text[], used_unknown, outcome
		FROM order_returns WHERE order_id = $1 FOR UPDATE`, orderID).
		Scan(&n.UsedQuantity, &n.UsedSeatIDs, &n.UsedUnknown, &applied); err != nil {
		return "", err
	}
	if applied != nil {
		return repository.ReturnOutcome(*applied), nil
	}

	rows, err := tx.Query(ctx, `SELECT id FROM seat_reservations
		WHERE order_id = $1 AND status = 'SOLD' ORDER BY id FOR UPDATE`, orderID)
	if err != nil {
		return "", err
	}
	reservations, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", err
	}
	if len(reservations) == 0 {
		return repository.ReturnPending, nil
	}

	rows, err = tx.Query(ctx, `SELECT seat_id FROM seat_reservation_items
		WHERE reservation_id = ANY($1) AND returned_at IS NULL`, reservations)
	if err != nil {
		return "", err
	}
	sold, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", err
	}

	back, outcome := placesToReturn(n, sold)
	var returned []string
	if len(back) > 0 {
		if _, err := tx.Exec(ctx, `SELECT id FROM seats WHERE id = ANY($1) ORDER BY id FOR UPDATE`, back); err != nil {
			return "", err
		}
		// held_by = reservation id keeps this from touching a seat that another
		// buyer owns. A close requested by the organizer takes effect now.
		rows, err = tx.Query(ctx, `
			UPDATE seats s
			SET status = CASE WHEN s.close_requested_for = i.reservation_id THEN 'BLOCKED' ELSE 'AVAILABLE' END,
			    held_by = NULL, held_until = NULL, close_requested_for = NULL,
			    version = s.version + 1, updated_at = now()
			FROM seat_reservation_items i
			WHERE i.seat_id = s.id AND i.reservation_id = ANY($1) AND s.id = ANY($2)
			  AND s.status = 'SOLD' AND s.held_by = i.reservation_id
			RETURNING s.id`, reservations, back)
		if err != nil {
			return "", err
		}
		if returned, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return "", err
		}
	}
	if len(returned) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE seat_reservation_items SET returned_at = now()
			WHERE reservation_id = ANY($1) AND seat_id = ANY($2)`, reservations, returned); err != nil {
			return "", err
		}
		// A reservation with a used place stays SOLD.
		if _, err := tx.Exec(ctx, `UPDATE seat_reservations r SET status = 'RELEASED', updated_at = now()
			WHERE r.id = ANY($1) AND NOT EXISTS (SELECT 1 FROM seat_reservation_items i
				WHERE i.reservation_id = r.id AND i.returned_at IS NULL)`, reservations); err != nil {
			return "", err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE order_returns
		SET applied_at = now(), outcome = $2, seats_synced_at = CASE WHEN $3 THEN now() END
		WHERE order_id = $1`, orderID, string(outcome), len(returned) == 0); err != nil {
		return "", err
	}
	return outcome, tx.Commit(ctx)
}

// placesToReturn picks the sold places that no used pass can belong to. When the
// revocation does not account for every used pass by its seat, it picks none.
func placesToReturn(n repository.PassRevocation, sold []string) ([]string, repository.ReturnOutcome) {
	if n.UsedUnknown {
		return nil, repository.ReturnKeptUnknown
	}
	if n.UsedQuantity != len(n.UsedSeatIDs) {
		return nil, repository.ReturnKeptMismatch
	}
	unused := make(map[string]bool, len(sold))
	for _, id := range sold {
		unused[id] = true
	}
	for _, id := range n.UsedSeatIDs {
		id = strings.ToLower(id)
		if !unused[id] { // not in the order, or listed twice
			return nil, repository.ReturnKeptMismatch
		}
		delete(unused, id)
	}
	var back []string
	for _, id := range sold {
		if unused[id] {
			back = append(back, id)
		}
	}
	return back, repository.ReturnApplied
}

// mirrorReturn copies the current state of the order's returned seats to the
// mirror while holding their row locks, and records the copy as final once
// settle has passed, so that a write that overtook the first copy is corrected.
func (r *ReservationRepo) mirrorReturn(ctx context.Context, orderID string, settle time.Duration, mirror repository.SeatMirror) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var settled bool
	err = tx.QueryRow(ctx, `
		SELECT applied_at <= now() - make_interval(secs => $2)
		FROM order_returns
		WHERE order_id = $1 AND applied_at IS NOT NULL AND seats_synced_at IS NULL
		FOR UPDATE`, orderID, settle.Seconds()).Scan(&settled)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if mirror != nil {
		rows, err := tx.Query(ctx, `
			SELECT s.plan_id, s.id, r.id, s.status FROM seats s
			JOIN seat_reservation_items i ON i.seat_id = s.id
			JOIN seat_reservations r ON r.id = i.reservation_id
			WHERE r.order_id = $1 AND i.returned_at IS NOT NULL
			ORDER BY s.id FOR UPDATE OF s`, orderID)
		if err != nil {
			return err
		}
		plans := map[string][]repository.ReturnedSeat{}
		for rows.Next() {
			var planID string
			var seat repository.ReturnedSeat
			if err := rows.Scan(&planID, &seat.ID, &seat.ReservationID, &seat.Status); err != nil {
				rows.Close()
				return err
			}
			plans[planID] = append(plans[planID], seat)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		mirrorCtx, cancel := context.WithTimeout(ctx, mirrorTimeout)
		defer cancel()
		for planID, seats := range plans {
			if err := mirror(mirrorCtx, planID, seats); err != nil {
				return fmt.Errorf("mirror returned seats: %w", err)
			}
		}
	}
	// Without a mirror there is nothing to repeat.
	if settled || mirror == nil {
		if _, err := tx.Exec(ctx, `UPDATE order_returns SET seats_synced_at = now() WHERE order_id = $1`, orderID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
