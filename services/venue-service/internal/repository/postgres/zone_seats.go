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
	var change []string
	for _, s := range seats {
		switch s.Status {
		case repository.SeatStatusAvailable, repository.SeatStatusBlocked:
			if s.Status != target {
				change = append(change, s.ID)
			}
		default:
			out.Skipped = append(out.Skipped, s)
		}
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
	if z.Type != repository.SectionTypeSeated {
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
	if old.Type != repository.SectionTypeSeated {
		return nil, repository.ErrLiveGA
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
