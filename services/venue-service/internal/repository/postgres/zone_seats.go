package postgres

import (
	"cmp"
	"context"
	"slices"

	"github.com/acme/venue-service/internal/repository"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func (r *SectionRepo) ZoneSeats(ctx context.Context, planID, sectionID string) ([]repository.ZoneSeat, error) {
	z, err := findZone(ctx, conn(ctx, r.pool), planID, sectionID)
	if err != nil {
		return nil, err
	}
	rows, err := conn(ctx, r.pool).Query(ctx, `SELECT id, seat_label, row_label, column_number, status
		FROM seats WHERE section_id = $1 AND plan_id = $2`, z.ID, planID)
	if err != nil {
		return nil, err
	}
	seats, err := pgx.CollectRows(rows, pgx.RowToStructByPos[repository.ZoneSeat])
	if err != nil {
		return nil, err
	}
	// The organizer selects ranges in the order returned here.
	slices.SortFunc(seats, func(a, b repository.ZoneSeat) int {
		if a.RowLabel == b.RowLabel {
			return cmp.Compare(a.ColumnNumber, b.ColumnNumber)
		}
		return repository.CompareRows(a.RowLabel, b.RowLabel)
	})
	return seats, nil
}

func (r *SectionRepo) SetClosed(ctx context.Context, planID, sectionID string, ids []string, all, closed bool) (repository.SeatChanges, error) {
	var result repository.SeatChanges
	if all == (len(ids) > 0) {
		return result, repository.ErrSeatSelection
	}
	for _, id := range ids {
		if uuid.Validate(id) != nil {
			return result, repository.ErrSeatSelection
		}
	}
	err := inTx(ctx, r.pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := lockPlan(ctx, tx, planID); err != nil {
			return err
		}
		z, err := findZone(ctx, tx, planID, sectionID)
		if err != nil {
			return err
		}
		if z.Type != repository.SectionTypeSeated {
			return repository.ErrLiveGA
		}
		result, err = changeSeats(ctx, tx, z, ids, all, closed)
		return err
	})
	return result, err
}

// Lock in purchase order, then change only free or blocked seats. A hold is
// protected until released or swept. Repeating a request is a no-op.
func changeSeats(ctx context.Context, tx pgx.Tx, z *repository.Section, ids []string, all, closed bool) (repository.SeatChanges, error) {
	out := repository.SeatChanges{Skipped: []repository.ZoneSeat{}}
	rows, err := tx.Query(ctx, `SELECT id, seat_label, row_label, column_number, status FROM seats
		WHERE plan_id = $1 AND section_id = $2 AND ($3 OR id = ANY($4::uuid[]))
		ORDER BY id FOR UPDATE`, z.PlanID, z.ID, all, ids)
	if err != nil {
		return out, err
	}
	seats, err := pgx.CollectRows(rows, pgx.RowToStructByPos[repository.ZoneSeat])
	if err != nil {
		return out, err
	}
	if !all && len(seats) != len(ids) {
		return out, repository.ErrSeatSelection
	}
	target := repository.SeatStatusAvailable
	if closed {
		target = repository.SeatStatusBlocked
	}
	var change, selected, owned []string
	for _, s := range seats {
		selected = append(selected, s.ID)
		switch s.Status {
		case repository.SeatStatusAvailable, repository.SeatStatusBlocked:
			if s.Status != target {
				change = append(change, s.ID)
			}
		default:
			out.Skipped = append(out.Skipped, s)
			if s.Status != repository.SeatStatusHeld {
				owned = append(owned, s.ID)
			}
		}
	}
	// A sold seat cannot be blocked now. Remember the request against its
	// reservation, so a refund leaves the seat closed.
	if closed && len(owned) > 0 {
		_, err = tx.Exec(ctx, `UPDATE seats SET close_requested_for = held_by WHERE id = ANY($1)`, owned)
	} else if !closed {
		_, err = tx.Exec(ctx, `UPDATE seats SET close_requested_for = NULL
			WHERE id = ANY($1) AND close_requested_for IS NOT NULL`, selected)
	}
	if err != nil {
		return out, err
	}
	if len(change) > 0 {
		tag, err := tx.Exec(ctx, `UPDATE seats SET status=$1,version=version+1,updated_at=now()
			WHERE id = ANY($2) AND status IN ('AVAILABLE','BLOCKED')`, target, change)
		if err != nil {
			return out, err
		}
		out.Changed = int(tag.RowsAffected())
	}
	return out, nil
}

// All additions go through this policy, including copies and extensions.
// A fixed-seat venue restriction belongs here once venues carry that property.
func (p lockedPlan) allowGrowth(z *repository.Section, hasPrice bool) error {
	if p.status == repository.PlanStatusDraft {
		return nil
	}
	if z.Type == repository.SectionTypeGA && (p.assignmentMode != "auto" || p.pricingMode == "seat") {
		return repository.ErrLiveGA
	}
	if p.pricingMode == "section" && !hasPrice {
		return repository.ErrZoneNeedsPrice
	}
	return nil
}

// Keep the physical grid and every existing id. Include the new strip in
// the reduction if one dimension grows while the other shrinks.
func resizeLive(ctx context.Context, tx pgx.Tx, p lockedPlan, old, next *repository.Section) ([]repository.ZoneSeat, error) {
	if old.Type == repository.SectionTypeGA {
		if err := p.allowGrowth(old, old.PriceTierID != ""); err != nil {
			return nil, err
		}
		return resizeStanding(ctx, tx, next)
	}
	rows, cols := next.RowCount, next.ColumnCount
	next.RowCount = max(old.RowCount, rows)
	next.ColumnCount = max(old.ColumnCount, cols)
	if rows > old.RowCount || cols > old.ColumnCount {
		if err := p.allowGrowth(old, old.PriceTierID != ""); err != nil {
			return nil, err
		}
		if err := extendSeats(ctx, tx, old.ID, old.PlanID, string(old.Type), old.PriceTierID, next.RowCount, next.ColumnCount, old.RowCount, old.ColumnCount); err != nil {
			return nil, err
		}
	}
	if rows >= old.RowCount && cols >= old.ColumnCount {
		return nil, nil
	}
	var surplus []string
	for row := rows + 1; row <= next.RowCount; row++ {
		surplus = append(surplus, seatRowLabel(row))
	}
	found, err := tx.Query(ctx, `SELECT id FROM seats WHERE section_id=$1 AND (column_number>$2 OR row_label=ANY($3))`, old.ID, cols, surplus)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(found, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	result, err := changeSeats(ctx, tx, old, ids, false, true)
	return result.Skipped, err
}

// Standing capacity is a headcount. Keep the physical places and their history,
// reopening blocked ones before adding new labels. The plan lock serializes
// edits and purchases, and the row locks protect against concurrent releases.
func resizeStanding(ctx context.Context, tx pgx.Tx, zone *repository.Section) ([]repository.ZoneSeat, error) {
	rows, err := tx.Query(ctx, `SELECT id,seat_label,row_label,column_number,status FROM seats
        WHERE section_id=$1 AND plan_id=$2 ORDER BY id FOR UPDATE`, zone.ID, zone.PlanID)
	if err != nil {
		return nil, err
	}
	places, err := pgx.CollectRows(rows, pgx.RowToStructByPos[repository.ZoneSeat])
	if err != nil {
		return nil, err
	}
	slices.SortFunc(places, func(a, b repository.ZoneSeat) int { return cmp.Compare(a.ColumnNumber, b.ColumnNumber) })
	var free, closed []string
	var protected []repository.ZoneSeat
	for _, place := range places {
		switch place.Status {
		case repository.SeatStatusAvailable:
			free = append(free, place.ID)
		case repository.SeatStatusBlocked:
			closed = append(closed, place.ID)
		default:
			protected = append(protected, place)
		}
	}
	// A request below the protected count succeeds only as far as is safe.
	var skipped []repository.ZoneSeat
	if zone.ColumnCount < len(protected) {
		skipped = protected[zone.ColumnCount:]
		zone.ColumnCount = len(protected)
	}
	target := zone.ColumnCount - len(protected)
	if target < len(free) {
		_, err = tx.Exec(ctx, `UPDATE seats SET status='BLOCKED', version=version+1, updated_at=now() WHERE id=ANY($1)`, free[target:])
	} else if target > len(free) {
		reopen := min(target-len(free), len(closed))
		if reopen > 0 {
			if _, err = tx.Exec(ctx, `UPDATE seats SET status='AVAILABLE', version=version+1, updated_at=now() WHERE id=ANY($1)`, closed[:reopen]); err != nil {
				return nil, err
			}
		}
		if extra := target - len(free) - reopen; extra > 0 {
			last := 0
			if len(places) > 0 {
				last = places[len(places)-1].ColumnNumber
			}
			err = extendSeats(ctx, tx, zone.ID, zone.PlanID, string(zone.Type), zone.PriceTierID, 1, last+extra, 0, last)
		}
	}
	return skipped, err
}

// A live hold protects the seat itself but does not prevent a move.
func allowMove(ctx context.Context, tx pgx.Tx, zoneID string) error {
	// Also serialize with reservations from older releases without a plan lock.
	if _, err := tx.Exec(ctx, `SELECT id FROM seats WHERE section_id=$1 ORDER BY id FOR UPDATE`, zoneID); err != nil {
		return err
	}
	var used bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM seats WHERE section_id=$1 AND status IN ('RESERVED','SOLD'))`, zoneID).Scan(&used)
	if err != nil {
		return err
	}
	if used {
		return repository.ErrZonePositionLocked
	}
	return nil
}
