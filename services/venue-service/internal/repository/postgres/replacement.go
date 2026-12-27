package postgres

import (
	"context"
	"errors"

	"github.com/acme/venue-service/internal/repository"
	"github.com/jackc/pgx/v5"
)

// ReplacePausedPlan retires an unused paused plan and provisions its successor
// under the same lock used by activation and purchases. If attaching the ticket
// fails after commit, the organizer can retry and recover the same draft.
func (r *SectionRepo) ReplacePausedPlan(ctx context.Context, planID, ticketID string) (string, error) {
	var id string
	err := inTx(ctx, r.pool, func(ctx context.Context, tx pgx.Tx) error {
		p, err := lockPlan(ctx, tx, planID)
		if err != nil {
			return err
		}
		if p.status != repository.PlanStatusInactive {
			return repository.ErrReplacementUnsafe
		}
		source, err := NewPlanRepo(r.pool).FindByID(ctx, planID)
		if err != nil {
			return err
		}
		if source.TicketID == "" || source.TicketID != ticketID {
			return repository.ErrPlanNotFound
		}
		err = tx.QueryRow(ctx, `SELECT replacement_id FROM plan_replacements WHERE source_id = $1`, planID).Scan(&id)
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// Lock seats in the same order as older reservation writers, too.
		if _, err := tx.Exec(ctx, `SELECT id FROM seats WHERE plan_id = $1 ORDER BY id FOR UPDATE`, planID); err != nil {
			return err
		}
		var used bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM seat_reservations WHERE plan_id = $1)
			    OR EXISTS (SELECT 1 FROM seats WHERE plan_id = $1 AND status IN ('SOLD','RESERVED','HELD'))`, planID).Scan(&used); err != nil {
			return err
		}
		if used {
			return repository.ErrReplacementUnsafe
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO seating_plans(venue_id,ticket_id,organizer_id,name,max_seats_per_order,assignment_mode,pricing_mode)
			SELECT venue_id,ticket_id,organizer_id,
			       CASE WHEN name LIKE '% Replacement' THEN name ELSE name || ' Replacement' END,
			       max_seats_per_order,assignment_mode,pricing_mode
			FROM seating_plans WHERE id = $1 RETURNING id`, planID).Scan(&id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO plan_replacements(source_id, replacement_id) VALUES ($1,$2)`, planID, id); err != nil {
			return err
		}
		_, err = provisionSections(ctx, tx, id, source.VenueID)
		return err
	})
	return id, err
}
